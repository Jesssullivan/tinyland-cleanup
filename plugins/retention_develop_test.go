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

// A bare repository has no .git to judge, and its commits may be nowhere else.
func TestRetentionKeepsABareRepository(t *testing.T) {
	for name, tc := range map[string]struct {
		at   string
		skip string // a folder that is not made
		keep bool
	}{
		"in a folder":             {at: "scratch/work.git", keep: true},
		"the entry itself":        {at: ".", keep: true},
		"a pytest fixture":        {at: "pytest-of-x/pytest-3/t0/origin.git"},
		"a HEAD with no objects":  {at: "scratch/notes", skip: "objects"},
		"a HEAD beside no refs":   {at: "scratch/notes", skip: "refs"},
		"inside a fixture's .git": {at: "pytest-of-x/pytest-3/t0/r/.git/modules/m"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, pressure := range []bool{false, true} {
				f := newPressureFixture(t)
				f.used = 99 * pfGiB
				f.cfg.Retention.TmpAgents.Pressure.Enabled = pressure
				f.cfg.Retention.TmpAgents.Delete = !pressure
				dir := filepath.Join(f.root, "nix-shell.bare")
				repo := filepath.Join(dir, tc.at)
				f.file(filepath.Join(repo, "HEAD"), 8)
				for _, d := range []string{"objects", "refs"} {
					if d == tc.skip {
						continue
					}
					if err := os.MkdirAll(filepath.Join(repo, d), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if git, _, found := strings.Cut(repo, "/modules/"); found {
					f.file(filepath.Join(git, "config"), 8)
				}
				tg := retTarget(t, f.plan(), dir)
				f.cleanup()
				if _, err := os.Lstat(dir); (err == nil) != tc.keep {
					t.Errorf("pressure %t: kept %t, reason %q", pressure, err == nil, tg.Reason)
				}
				if tc.keep && !strings.Contains(tg.Reason, "a bare repository") {
					t.Errorf("pressure %t: reason %q", pressure, tg.Reason)
				}
			}
		})
	}
}

func TestRetentionKeepsAJujutsuOrMercurialRepository(t *testing.T) {
	for _, name := range []string{".jj", ".hg"} {
		f := newRetFixture(t)
		f.cfg.Retention.TmpAgents.Delete = true
		dir := filepath.Join(f.root, "nix-shell.other")
		f.file(filepath.Join(dir, "w", name, "store"), 1)
		f.cleanup()
		if !pathExists(dir) {
			t.Errorf("tree with a %s repository removed", name)
		}
	}
}

// The temp lane takes nix-shell.* folders too, at its own age.
func TestTempLaneKeepsAgentSessionDataInANixRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "nix-shell.Ab12")
	old := time.Now().Add(-48 * time.Hour)
	transcript := filepath.Join(root, "w", ".claude", "projects", "p", "s.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for p := transcript; len(p) >= len(root); p = filepath.Dir(p) {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if why := (&DevArtifactsPlugin{}).nixTempRootContentKeepReason(context.Background(), root, 24*time.Hour); !strings.Contains(why, "agent-session directory") {
		t.Fatalf("reason %q", why)
	}
}

// keep_if_contains names files that may be the only copy. One that lies loose in
// the root is no less so than one in a folder.
func TestPressureKeepsALooseFileWithAKeepName(t *testing.T) {
	f := newPressureFixture(t)
	f.used = 99 * pfGiB
	f.cfg.Retention.TmpAgents.Pressure.IncludeFiles = true
	f.cfg.Retention.TmpAgents.Pressure.AllNames = true
	f.cfg.Retention.TmpAgents.Pressure.KeepIfContains = []string{"*.mp4"}
	loose, other, folder := filepath.Join(f.root, "render.mp4"), filepath.Join(f.root, "notes.txt"), filepath.Join(f.root, "work")
	f.file(loose, 8)
	f.file(other, 8)
	f.file(filepath.Join(folder, "a", "render.mp4"), 8)
	f.run()
	for path, keep := range map[string]bool{loose: true, folder: true, other: false} {
		if _, err := os.Lstat(path); (err == nil) != keep {
			t.Errorf("%s kept %t, want %t", filepath.Base(path), err == nil, keep)
		}
	}
}
