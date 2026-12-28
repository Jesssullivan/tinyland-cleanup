//go:build linux

package plugins

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A live session may have an old folder only as its TMPDIR: no cwd, no open
// file and no command line there. These tests start such processes and run
// each lane that removes temp folders against the real /proc.

// TestTmpdirHelperProcess is not a test: it is the process the tests start.
func TestTmpdirHelperProcess(t *testing.T) {
	switch os.Getenv("TMPDIR_HELPER") {
	case "":
		return
	case "undumpable": // refuses its owner cwd, fd and environ
		const prSetDumpable = 4
		if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0); errno != 0 {
			os.Exit(2)
		}
	}
	fmt.Println("ready")
	time.Sleep(10 * time.Minute)
	os.Exit(0)
}

// startTmpdirHelper starts cmd in its own process group, writes script to its
// stdin, waits for its "ready" line and returns a function that ends the group.
func startTmpdirHelper(t *testing.T, cmd *exec.Cmd, script string) (stop func()) {
	t.Helper()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop = func() {
		if !stopped {
			stopped = true
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
		}
	}
	t.Cleanup(stop)
	// The pipe stays open: a shell that reads its end would exit.
	if _, err := in.Write([]byte(script)); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("helper not ready: %q %v", line, err)
	}
	return stop
}

func tmpdirHelper(mode string, env ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestTmpdirHelperProcess$")
	cmd.Env = append(append(os.Environ(), "TMPDIR_HELPER="+mode), env...)
	return cmd
}

func oldEmptyFolder(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	return dir
}

type tmpdirScan func(ctx context.Context, opts bbActivityOptions) *bbActivity

// tmpdirPasses are the two retention passes with their delete flags on. run
// removes what the pass takes.
var tmpdirPasses = map[string]func(t *testing.T, scan tmpdirScan) (root string, run func()){
	"24 hour rule": func(t *testing.T, scan tmpdirScan) (string, func()) {
		f := newRetFixture(t)
		f.cfg.Retention.TmpAgents.Delete = true
		f.plugin.gcrootsDir = filepath.Join(t.TempDir(), "auto")
		f.plugin.activity = scan
		return f.root, func() { f.cleanup() }
	},
	"pressure pass": func(t *testing.T, scan tmpdirScan) (string, func()) {
		f := newPressureFixture(t)
		f.plugin.activity = scan
		f.plugin.removeAll = os.RemoveAll // the volume stays full, so the pass takes all it may
		return f.root, func() { f.run() }
	},
}

func quickProcRounds(t *testing.T) {
	t.Helper()
	delay := procRoundDelay
	procRoundDelay = time.Millisecond
	t.Cleanup(func() { procRoundDelay = delay })
}

func TestLiveTmpdirHoldsAnOldEmptyFolder(t *testing.T) {
	quickProcRounds(t)
	helper := func(env func(dir string) string) func(*testing.T, string) func() {
		return func(t *testing.T, dir string) func() {
			return startTmpdirHelper(t, tmpdirHelper("hold", env(dir)), "")
		}
	}
	cases := []struct {
		name  string
		start func(t *testing.T, dir string) (stop func())
		keep  bool
	}{
		{"nix-shell.tmpdir", helper(func(dir string) string { return "TMPDIR=" + dir }), true},
		{"nix-shell.tmp", helper(func(dir string) string { return "TMP=" + dir }), true},
		{"nix-shell.temp", helper(func(dir string) string { return "TEMP=" + dir }), true},
		{"nix-shell.parent", helper(func(dir string) string { return "TMPDIR=" + dir + "/gone" }), true},
		// Every shell on a dev seat names the root. That holds no folder in it.
		{"nix-shell.root-only", helper(func(dir string) string { return "TMPDIR=" + filepath.Dir(dir) }), false},
		// A shell that sets TMPDIR after it started does not show it, because
		// /proc keeps the environment of its exec. A command it runs does.
		{"nix-shell.late", func(t *testing.T, dir string) func() {
			return startTmpdirHelper(t, exec.Command("/bin/sh"), "TMPDIR='"+dir+"'; export TMPDIR\n"+
				"TMPDIR_HELPER=hold '"+os.Args[0]+"' '-test.run=^TestTmpdirHelperProcess$'\n")
		}, true},
	}
	check := func(t *testing.T, root string, kept func(dir string) bool) {
		t.Helper()
		var stops []func()
		for _, tc := range cases {
			stops = append(stops, tc.start(t, oldEmptyFolder(t, root, tc.name)))
		}
		for _, tc := range cases {
			if got := kept(filepath.Join(root, tc.name)); got != tc.keep {
				t.Errorf("%s kept %t while its process runs, want %t", tc.name, got, tc.keep)
			}
		}
		for _, stop := range stops {
			stop()
		}
	}
	for name, pass := range tmpdirPasses {
		t.Run(name, func(t *testing.T) {
			root, run := pass(t, realProcActivity)
			ran := false
			check(t, root, func(dir string) bool {
				if !ran {
					run()
					ran = true
				}
				return pathExists(dir)
			})
			// The processes were the only thing that kept the folders.
			run()
			for _, tc := range cases {
				if pathExists(filepath.Join(root, tc.name)) {
					t.Errorf("%s stayed after its process ended", tc.name)
				}
			}
		})
	}
	t.Run("temp lane", func(t *testing.T) {
		root := resolvedOrSelf(t.TempDir())
		inventory := func() map[string]string {
			// The error is about other processes of this host.
			held, _ := temporaryRootActivityFromProc(context.Background(), "/proc", []string{root}, "/home/x", nil, nil)
			return held
		}
		var held map[string]string
		check(t, root, func(dir string) bool {
			if held == nil {
				held = inventory()
			}
			return held[dir] != ""
		})
		if after := inventory(); len(after) != 0 {
			t.Errorf("held after the processes ended: %d folders", len(after))
		}
	})
}

// A process of this user that refuses its environment may have any folder as
// its TMPDIR, so nothing goes while it runs.
func TestUnreadableProcessKeepsEveryTmpdir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every process")
	}
	quickProcRounds(t)
	for name, pass := range tmpdirPasses {
		t.Run(name, func(t *testing.T) {
			cmd := tmpdirHelper("undumpable")
			// Other processes of this host may be unreadable too. Only this one
			// counts here.
			scan := func(ctx context.Context, opts bbActivityOptions) *bbActivity {
				a := bbScanProc(ctx, "/proc", os.Getpid(), os.Geteuid(), opts)
				var own []string
				for _, why := range a.incomplete {
					if strings.HasPrefix(why, fmt.Sprintf("pid %d ", cmd.Process.Pid)) {
						own = append(own, why)
					}
				}
				a.incomplete, a.refresh = own, nil
				return a
			}
			root, run := pass(t, scan)
			dir := oldEmptyFolder(t, root, "nix-shell.any")
			stop := startTmpdirHelper(t, cmd, "")
			if run(); !pathExists(dir) {
				t.Fatal("a folder went while a process could not be read")
			}
			stop()
			if run(); pathExists(dir) {
				t.Fatal("the folder stayed after the process ended")
			}
		})
	}
}
