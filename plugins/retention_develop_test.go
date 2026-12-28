//go:build linux || darwin

package plugins

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jesssullivan/tinyland-cleanup/config"
)

// The folder of a nix develop shell is empty while the shell runs. Its name
// carries the shell's pid, and its environment or an open file can name it.
func TestRetentionNixDevelopFolders(t *testing.T) {
	now := time.Now()
	for name, tc := range map[string]struct {
		procs []bbProc
		held  bool
		keep  string
	}{
		"nobody":                       {},
		"a TMPDIR points there":        {held: true, keep: "live reference"},
		"its shell runs":               {procs: []bbProc{{pid: 77, start: now.Add(-time.Hour)}}, keep: "nix develop shell pid 77"},
		"its shell, start unknown":     {procs: []bbProc{{pid: 77}}, keep: "nix develop shell pid 77"},
		"the pid was used again":       {procs: []bbProc{{pid: 77, start: now.Add(time.Hour)}}},
		"another process runs":         {procs: []bbProc{{pid: 770, start: now.Add(-time.Hour)}}},
		"an interactive shell is open": {procs: []bbProc{{pid: 9, start: now.Add(-time.Hour), cmdline: "bash --rcfile ROOT/nix-shell.Xy"}}, keep: "nix develop shell pid 9"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, pressure := range []bool{false, true} {
				f := newPressureFixture(t)
				f.cfg.Retention.TmpAgents.Pressure.Enabled = pressure
				f.cfg.Retention.TmpAgents.Delete = !pressure
				f.cfg.Retention.TmpAgents.NameGlobs = []string{"nix-shell.*", "nix-develop-*"}
				dir := filepath.Join(f.root, "nix-develop-77-1234")
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				for _, p := range tc.procs {
					p.cmdline = strings.ReplaceAll(p.cmdline, "ROOT", f.root)
					f.procs = append(f.procs, p)
				}
				if tc.held {
					f.held[dir] = "pid 5 has TMPDIR there"
				}
				tg := retTarget(t, f.plan(), dir)
				f.cleanup()
				_, err := os.Lstat(dir)
				if kept := err == nil; kept != (tc.keep != "") {
					t.Fatalf("pressure %t: kept %t, reason %q", pressure, kept, tg.Reason)
				}
				if tc.keep != "" && !strings.Contains(tg.Reason, tc.keep) {
					t.Fatalf("pressure %t: reason %q, want %q", pressure, tg.Reason, tc.keep)
				}
			}
		})
	}
}

func TestRetentionNixDevelopIsOptIn(t *testing.T) {
	f := newRetFixture(t)
	f.cfg.Retention.TmpAgents.Delete = true
	dir := filepath.Join(f.root, "nix-develop-77-1234")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f.cleanup()
	if _, err := os.Lstat(dir); err != nil {
		t.Fatal("the default name_globs took a nix-develop folder")
	}
}

func TestRetentionSaysWhenItKeepsEverything(t *testing.T) {
	f := newRetFixture(t)
	f.incomplete = "pid 9 (pause) fd unreadable"
	var log bytes.Buffer
	f.plugin.Cleanup(context.Background(), LevelNone, f.cfg, slog.New(slog.NewTextHandler(&log, nil)))
	if n := strings.Count(log.String(), "every tree kept: activity inventory incomplete: pid 9 (pause)"); n != 1 || !strings.Contains(log.String(), "level=WARN") {
		t.Fatalf("%d lines in:\n%s", n, log.String())
	}
}

// diskFixture has a root with its own quota under a mount point with another
// reading. Each removal takes 5 GiB from both.
func diskFixture(t *testing.T, root, disk uint64) (*pressureFixture, *uint64) {
	f := newPressureFixture(t)
	f.used = root * pfGiB
	mount := filepath.Dir(resolvedOrSelf(f.root))
	f.plugin.mountPoints = func() ([]string, error) { return []string{"/", mount, "/elsewhere"}, nil }
	used := disk * pfGiB
	f.plugin.statfs = func(p string) (bbUsage, error) {
		switch p {
		case mount:
			return bbUsage{BytesTotal: 100 * pfGiB, BytesUsed: used}, nil
		case f.root:
			return bbUsage{BytesTotal: 100 * pfGiB, BytesUsed: f.used}, nil
		}
		return bbUsage{}, errors.New("read the wrong path " + p)
	}
	f.plugin.removeAll = func(p string) error {
		f.removed = append(f.removed, filepath.Base(p))
		f.used -= 5 * pfGiB
		used -= 5 * pfGiB
		return os.RemoveAll(p)
	}
	pc := &f.cfg.Retention.TmpAgents.Pressure
	pc.DiskUsedPercent, pc.DiskStopPercent = 92, 88
	f.entry("job-a", 5)
	f.entry("job-b", 4)
	f.entry("job-c", 3)
	f.entry("job-d", 2)
	return f, &used
}

func TestRetentionPressureStartsOnAFullDisk(t *testing.T) {
	t.Run("root under its line", func(t *testing.T) {
		f, _ := diskFixture(t, 79, 95)
		f.run() // 95 -> 90 -> 85
		f.want("job-a", "job-b")
	})
	t.Run("both under their lines", func(t *testing.T) {
		f, _ := diskFixture(t, 79, 91)
		f.run()
		f.want()
	})
	t.Run("only the root is full", func(t *testing.T) {
		f, _ := diskFixture(t, 90, 91) // the disk did not start the pass
		f.run()
		f.want("job-a")
	})
	t.Run("both are full", func(t *testing.T) {
		f, _ := diskFixture(t, 90, 99) // the root clears first
		f.run()
		f.want("job-a", "job-b", "job-c")
	})
	t.Run("off by default", func(t *testing.T) {
		f, _ := diskFixture(t, 79, 99)
		def := config.DefaultConfig().Retention.TmpAgents.Pressure
		f.cfg.Retention.TmpAgents.Pressure.DiskUsedPercent = def.DiskUsedPercent
		f.cfg.Retention.TmpAgents.Pressure.DiskStopPercent = def.DiskStopPercent
		f.run()
		f.want()
	})
	t.Run("disk unreadable", func(t *testing.T) {
		f, _ := diskFixture(t, 79, 99)
		f.plugin.mountPoints = func() ([]string, error) { return nil, errors.New("no table") }
		if res := f.run(); len(res.warnings) != 1 {
			t.Fatalf("warnings %v", res.warnings)
		}
		f.want()
	})
	t.Run("a held entry stays", func(t *testing.T) {
		f, _ := diskFixture(t, 79, 95)
		f.held[filepath.Join(f.root, "job-a")] = "pid 5 holds it"
		f.run()
		f.want("job-b", "job-c")
	})
	t.Run("plan projects the disk", func(t *testing.T) {
		f, _ := diskFixture(t, 79, 95)
		res := f.plugin.pressureCycle(context.Background(), f.cfg, false, retDiscard())
		if len(res.targets) != 4 || len(f.removed) != 0 {
			t.Fatalf("%d targets, removed %v", len(res.targets), f.removed)
		}
	})
}

func TestRetentionPressureDiskValidation(t *testing.T) {
	for _, tc := range []struct {
		used, stop float64
		ok         bool
	}{{0, 0, true}, {92, 0, true}, {92, 90, true}, {92, 92, true}, {92, 93, false}, {0, 5, false}, {-1, 0, false}, {101, 0, false}} {
		cfg := config.DefaultConfig()
		pc := &cfg.Retention.TmpAgents.Pressure
		pc.Enabled, pc.DiskUsedPercent, pc.DiskStopPercent = true, tc.used, tc.stop
		if err := cfg.Retention.Validate(); (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}
