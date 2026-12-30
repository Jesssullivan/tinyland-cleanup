package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jesssullivan/tinyland-cleanup/config"
)

func releasedRootFixture(t *testing.T) (string, string, config.DevArtifactsConfig) {
	t.Helper()
	scan := t.TempDir()
	root := filepath.Join(scan, "owned-candidate")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	receipt, _ := json.Marshal(temporaryCustodyReceipt{Path: canonicalTempArtifactPath(root), OwnerUID: os.Geteuid(), State: "released", Receipt: "TIN-5128 owned fixture release"})
	if err := os.WriteFile(filepath.Join(root, disposableTempReceipt), receipt, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "artifact"), []byte("rebuildable fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	ageFixture(t, root)
	cfg := config.DefaultConfig().DevArtifacts
	cfg.TempRootCleanup = true
	cfg.TempScanPaths = []string{scan}
	cfg.TempArtifactStaleAfter = "7d"
	return scan, root, cfg
}
func ageFixture(t *testing.T, root string) {
	t.Helper()
	old := time.Now().Add(-8 * 24 * time.Hour)
	if err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return os.Chtimes(path, old, old)
	}); err != nil {
		t.Fatal(err)
	}
}
func custodyTestPlugin() *DevArtifactsPlugin {
	return &DevArtifactsPlugin{tempActivity: func(context.Context, []string, string) (map[string]string, error) { return map[string]string{}, nil }}
}
func TestConfiguredTempActivityPaths(t *testing.T) {
	scan := t.TempDir()
	root := filepath.Join(scan, "job")
	output := "bash bash -c tool --root=" + filepath.Join(root, "output") + "\n"
	roots := tempArtifactRootsFromProcessOutput(output, []string{scan}, "")
	if temporaryRootActivityReason(roots, root) == "" {
		t.Fatal("configured root reference missed")
	}
	files := "p123\x00\nn" + filepath.Join(root, "has spaces", "output") + "\x00\n"
	if temporaryRootActivityReason(tempRootsFromOpenFiles(files, []string{scan}, ""), root) == "" {
		t.Fatal("open file in configured root missed")
	}
	if temporaryRootActivityReason(tempRootsFromOpenFiles("p123\x00n"+scan+"-neighbor/job\x00", []string{scan}, ""), root) != "" {
		t.Fatal("prefix collision protected unrelated root")
	}
}
func TestDisposableTempRootSafeguards(t *testing.T) {
	cases := []string{"released", "missing receipt", "unreleased", "foreign receipt", "missing uid", "git clean", "git ignored", "nested git", "recent child", "protected child", "unknown activity", "active cwd", "replaced identity", "disabled"}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			scan, root, cfg := releasedRootFixture(t)
			p := custodyTestPlugin()
			oldInfo, _ := os.Lstat(root)
			switch name {
			case "missing receipt":
				os.Remove(filepath.Join(root, disposableTempReceipt))
			case "unreleased":
				os.WriteFile(filepath.Join(root, disposableTempReceipt), []byte(fmt.Sprintf(`{"path":%q,"owner_uid":%d,"state":"active","receipt":"fixture"}`, canonicalTempArtifactPath(root), os.Geteuid())), 0600)
			case "missing uid":
				os.WriteFile(filepath.Join(root, disposableTempReceipt), []byte(fmt.Sprintf(`{"path":%q,"state":"released","receipt":"fixture"}`, canonicalTempArtifactPath(root))), 0600)
			case "foreign receipt":
				os.WriteFile(filepath.Join(root, disposableTempReceipt), []byte(fmt.Sprintf(`{"path":%q,"owner_uid":%d,"state":"released","receipt":"fixture"}`, canonicalTempArtifactPath(root), os.Geteuid()+1)), 0600)
			case "git clean", "git ignored":
				os.Mkdir(filepath.Join(root, ".git"), 0700)
				ageFixture(t, root)
			case "nested git":
				os.MkdirAll(filepath.Join(root, "nested", ".git"), 0700)
				ageFixture(t, root)
			case "recent child":
				os.WriteFile(filepath.Join(root, "artifact"), []byte("new activity"), 0600)
				old := time.Now().Add(-8 * 24 * time.Hour)
				os.Chtimes(root, old, old)
			case "protected child":
				cfg.ProtectPaths = []string{filepath.Join(root, "artifact")}
			case "unknown activity":
				p.tempActivity = func(context.Context, []string, string) (map[string]string, error) {
					return nil, fmt.Errorf("inventory denied")
				}
			case "active cwd":
				p.tempActivity = func(context.Context, []string, string) (map[string]string, error) {
					return map[string]string{canonicalTempArtifactPath(root): "cwd held"}, nil
				}
			case "replaced identity":
				os.Rename(root, root+"-preserved")
				os.Mkdir(root, 0700)
				if p.recheckTemporaryRoot(context.Background(), root, oldInfo, 7*24*time.Hour, cfg) == "" {
					t.Fatal("replacement identity allowed")
				}
				return
			case "disabled":
				cfg.TempRootCleanup = false
			}
			var targets []CleanupTarget
			p.planDisposableTemporaryRoots(context.Background(), scan, "", LevelCritical, cfg, nil, &targets, newDevArtifactScanBudget(cfg))
			if name == "released" {
				if len(targets) != 1 || targets[0].Action != "delete" {
					t.Fatalf("released fixture not eligible: %#v", targets)
				}
			} else {
				for _, target := range targets {
					if target.Action == "delete" {
						t.Fatalf("protected fixture eligible: %#v", target)
					}
				}
			}
		})
	}
}
func TestDisposableTempRootRechecksAfterPlan(t *testing.T) {
	scan, root, cfg := releasedRootFixture(t)
	p := custodyTestPlugin()
	calls := 0
	p.tempActivity = func(context.Context, []string, string) (map[string]string, error) {
		calls++
		if calls > 1 {
			return map[string]string{canonicalTempArtifactPath(root): "new open file"}, nil
		}
		return map[string]string{}, nil
	}
	p.removeAll = func(string) error { t.Fatal("deleted root after it became active"); return nil }
	freed := p.cleanDisposableTemporaryRoots(context.Background(), scan, "", LevelCritical, cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), newDevArtifactScanBudget(cfg))
	if freed != 0 || !pathExists(root) || calls < 2 {
		t.Fatalf("fresh protection failed: freed %d calls %d", freed, calls)
	}
}
func TestDisposableTempRootDeletesOwnedIdleFixture(t *testing.T) {
	scan, root, cfg := releasedRootFixture(t)
	p := custodyTestPlugin()
	freed := p.cleanDisposableTemporaryRoots(context.Background(), scan, "", LevelCritical, cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), newDevArtifactScanBudget(cfg))
	if pathExists(root) || freed <= 0 {
		t.Fatalf("owned fixture not reaped: freed %d", freed)
	}
}

func TestTemporaryProcActivityCustody(t *testing.T) {
	proc := newFakeProcTree(t).dir
	scan := t.TempDir()
	root := filepath.Join(scan, "job")
	// The root exists so it canonicalizes like the scan path (Darwin /var).
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	process := filepath.Join(proc, "123")
	if err := os.MkdirAll(filepath.Join(process, "fd"), 0700); err != nil {
		t.Fatal(err)
	}
	status := fmt.Sprintf("Uid: %d %d %d %d\n", os.Geteuid(), os.Geteuid(), os.Geteuid(), os.Geteuid())
	if err := os.WriteFile(filepath.Join(process, "status"), []byte(status), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(process, "cwd")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "has spaces"), filepath.Join(process, "fd", "7")); err != nil {
		t.Fatal(err)
	}
	roots, err := temporaryRootActivityFromProc(context.Background(), proc, []string{scan}, "", nil, nil)
	if err != nil || temporaryRootActivityReason(roots, root) == "" {
		t.Fatalf("own cwd/fd reference missed: %#v %v", roots, err)
	}
	os.WriteFile(filepath.Join(process, "status"), []byte("ownership unreadable"), 0600)
	if _, err := temporaryRootActivityFromProc(context.Background(), proc, []string{scan}, "", nil, nil); err == nil {
		t.Fatal("unknown process ownership accepted")
	}
	os.WriteFile(filepath.Join(process, "status"), []byte(fmt.Sprintf("Uid: %d %d %d %d\n", os.Geteuid()+1, os.Geteuid()+1, os.Geteuid()+1, os.Geteuid()+1)), 0600)
	roots, err = temporaryRootActivityFromProc(context.Background(), proc, []string{scan}, "", nil, nil)
	if err != nil || len(roots) != 0 {
		t.Fatalf("foreign process treated as own: %#v %v", roots, err)
	}
}

// fakeProcTree lays out /proc-shaped fixtures for temporaryRootActivityFromProc.
type fakeProcTree struct {
	t   *testing.T
	dir string
}

func newFakeProcTree(t *testing.T) *fakeProcTree {
	t.Helper()
	f := &fakeProcTree{t: t, dir: t.TempDir()}
	f.mountedAs("rw")
	return f
}

// mountedAs gives the tree a mount table that names it as a /proc with these
// options.
func (f *fakeProcTree) mountedAs(options string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Join(f.dir, "self"), 0o755); err != nil {
		f.t.Fatal(err)
	}
	line := "1 0 0:24 / " + resolvedOrSelf(f.dir) + " rw - proc proc " + options + "\n1 0 0:24 / " + f.dir + " rw - proc proc " + options + "\n"
	if err := os.WriteFile(filepath.Join(f.dir, "self", "mountinfo"), []byte(line), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// add writes one process: status (ownership), stat (comm and state), an
// optional cwd link and one fd link per entry of fds. It returns the
// process directory.
func (f *fakeProcTree) add(pid, uid int, comm, state, cwd string, fds ...string) string {
	f.t.Helper()
	process := filepath.Join(f.dir, strconv.Itoa(pid))
	if err := os.MkdirAll(filepath.Join(process, "fd"), 0o700); err != nil {
		f.t.Fatal(err)
	}
	status := fmt.Sprintf("Name:\t%s\nUid:\t%d\t%d\t%d\t%d\n", comm, uid, uid, uid, uid)
	stat := fmt.Sprintf("%d (%s) %s 1 %d %d 0\n", pid, comm, state, pid, pid)
	for name, body := range map[string]string{"status": status, "stat": stat} {
		if err := os.WriteFile(filepath.Join(process, name), []byte(body), 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	if cwd != "" {
		if err := os.Symlink(cwd, filepath.Join(process, "cwd")); err != nil {
			f.t.Fatal(err)
		}
	}
	for i, target := range fds {
		if err := os.Symlink(target, filepath.Join(process, "fd", strconv.Itoa(i+3))); err != nil {
			f.t.Fatal(err)
		}
	}
	return process
}

// fixtureTailscaledPID is the main process of tailscaled.service in these tests.
const fixtureTailscaledPID = 2319

// tailscaledShell is the command line of tailscaled's process of a shell, as read
// on sting (1.98.9) on December 30, 2026 but for the names in it.
const tailscaledShell = "/usr/sbin/tailscaled\x00be-child\x00ssh\x00--login-shell=/bin/bash\x00--uid=1000\x00--gid=1000\x00--groups=1000,10\x00--local-user=me\x00--home-dir=/home/me\x00--remote-user=tag:dev\x00--remote-ip=100.64.0.1\x00--has-tty=true\x00--tty-name=pts/13\x00--is-selinux-enforcing\x00--force-v1-behavior\x00--shell\x00"

// addTailscaled adds tailscaled as honey has it, a root child of pid 1, and its
// process pid of a shell session of uid.
func (f *fakeProcTree) addTailscaled(pid, uid int, cwd string) string {
	f.t.Helper()
	addStatusProc(f, 1, 0, "systemd", 0)
	addStatusProc(f, fixtureTailscaledPID, 1, "tailscaled", 0)
	d := addStatusProc(f, pid, fixtureTailscaledPID, "tailscaled", uid)
	if err := os.MkdirAll(filepath.Join(f.dir, "net"), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "net", "unix"), []byte("Num RefCount Protocol Flags Type St Inode Path\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
	stat := fmt.Sprintf("%d (tailscaled) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 9000 0 0\n", pid)
	if err := os.WriteFile(filepath.Join(d, "stat"), []byte(stat), 0o600); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "cmdline"), []byte(tailscaledShell), 0o600); err != nil {
		f.t.Fatal(err)
	}
	if cwd != "" {
		if err := os.Symlink(cwd, filepath.Join(d, "cwd")); err != nil {
			f.t.Fatal(err)
		}
	}
	return d
}

// denyProcReads makes cwd and fd reads of the given process directories fail
// with EACCES, as the kernel does for a non-dumpable process. The fixture
// cannot use file modes for this: the status file must stay readable, and
// root ignores modes.
func denyProcReads(t *testing.T, cwd []string, fd []string) {
	t.Helper()
	denied := func(path string, dirs []string) bool {
		for _, d := range dirs {
			if path == d || strings.HasPrefix(path, d+string(os.PathSeparator)) {
				return true
			}
		}
		return false
	}
	readlink, readDir := tempProcReadlink, tempProcReadDir
	t.Cleanup(func() { tempProcReadlink, tempProcReadDir = readlink, readDir })
	tempProcReadlink = func(path string) (string, error) {
		if filepath.Base(path) == "cwd" && denied(filepath.Dir(path), cwd) {
			return "", &fs.PathError{Op: "readlink", Path: path, Err: fs.ErrPermission}
		}
		if filepath.Base(filepath.Dir(path)) == "fd" && denied(filepath.Dir(filepath.Dir(path)), fd) {
			return "", &fs.PathError{Op: "readlink", Path: path, Err: fs.ErrPermission}
		}
		return readlink(path)
	}
	tempProcReadDir = func(path string) ([]os.DirEntry, error) {
		if filepath.Base(path) == "fd" && denied(filepath.Dir(path), fd) {
			return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrPermission}
		}
		return readDir(path)
	}
}

// A listed non-dumpable helper (tailscaled's SSH incubator on sting) and a
// zombie leave the inventory complete; any other unreadable owned process does
// not. The user manager needs its proof (proc_user_manager_linux_test.go).
func TestTemporaryProcActivityUninspectableComms(t *testing.T) {
	scan := t.TempDir()
	held := filepath.Join(scan, "nix-shell.held")
	partly := filepath.Join(scan, "nix-shell.partly")
	for _, root := range []string{filepath.Join(held, "src"), partly} {
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	uid := os.Geteuid()
	proc := newFakeProcTree(t)
	proc.add(100, uid, "bash", "S", filepath.Join(held, "src"))
	unreadable := []string{
		proc.addTailscaled(200, uid, "/"),
		proc.add(203, uid, "atuin", "Z", ""),
	}
	// An allowed comm whose cwd is readable but whose fds are not: what it
	// exposes is still recorded.
	allowedPartly := proc.addTailscaled(204, uid, partly)
	denyProcReads(t, unreadable, append(append([]string{}, unreadable...), allowedPartly))
	okComms := config.DefaultConfig().DevArtifacts.TempUninspectableOKComms

	roots, err := temporaryRootActivityFromProc(context.Background(), proc.dir, []string{scan}, "", okComms, nil)
	if err != nil {
		t.Fatalf("allowed comms and a zombie must leave the inventory complete: %v", err)
	}
	if temporaryRootActivityReason(roots, held) == "" {
		t.Fatalf("a readable holder's cwd must still be recorded: %#v", roots)
	}
	if temporaryRootActivityReason(roots, partly) == "" {
		t.Fatalf("an allowed comm's readable cwd must still be recorded: %#v", roots)
	}

	if _, err := temporaryRootActivityFromProc(context.Background(), proc.dir, []string{scan}, "", nil, nil); err == nil || !strings.Contains(err.Error(), "owned process cwd unavailable") {
		t.Fatalf("with no allowed comms an unreadable owned process must make the inventory incomplete, got %v", err)
	}

	other := proc.add(300, uid, "atuin", "S", "/")
	denyProcReads(t, []string{other}, nil)
	_, err = temporaryRootActivityFromProc(context.Background(), proc.dir, []string{scan}, "", okComms, nil)
	if err == nil || !strings.Contains(err.Error(), "pid 300 (atuin)") {
		t.Fatalf("an unreadable owned process outside the list must fail closed and name itself, got %v", err)
	}
}

func TestTemporaryProcActivityUnreadableFDsOutsideListFailClosed(t *testing.T) {
	scan := t.TempDir()
	proc := newFakeProcTree(t)
	process := proc.add(100, os.Geteuid(), "python3", "S", "/")
	denyProcReads(t, nil, []string{process})
	_, err := temporaryRootActivityFromProc(context.Background(), proc.dir, []string{scan}, "", config.DefaultConfig().DevArtifacts.TempUninspectableOKComms, nil)
	if err == nil || !strings.Contains(err.Error(), "open files unavailable") {
		t.Fatalf("unreadable open files of an owned process must fail closed, got %v", err)
	}
}

func ageTempRoot(t *testing.T, root string, age time.Duration) {
	t.Helper()
	when := time.Now().Add(-age)
	if err := filepath.Walk(root, func(path string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return os.Chtimes(path, when, when)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTempScanRootsOldestFirst(t *testing.T) {
	scan := t.TempDir()
	now := time.Now().Truncate(time.Second)
	for name, age := range map[string]time.Duration{"a-new": time.Hour, "m-mid": 48 * time.Hour, "z-old": 96 * time.Hour, "b-tie": 48 * time.Hour} {
		root := filepath.Join(scan, name)
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(root, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	roots, err := tempScanRootsOldestFirst(scan)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, root := range roots {
		got = append(got, root.name)
	}
	if want := "z-old b-tie m-mid a-new"; strings.Join(got, " ") != want {
		t.Fatalf("order %q, want %q (oldest first, then name)", strings.Join(got, " "), want)
	}
}

// With more stale roots than temp_scan_max_roots, a cycle reclaims the oldest
// up to the budget and the next cycle continues; names sort opposite to age
// here, so name order would pick the newest.
func TestNixTempRootsOldestFirstWithinRootBudget(t *testing.T) {
	scan := t.TempDir()
	names := []string{"nix-shell.aaaaaa", "nix-shell.bbbbbb", "nix-shell.cccccc", "nix-shell.dddddd", "nix-shell.eeeeee", "nix-shell.ffffff"}
	for i, name := range names {
		root := filepath.Join(scan, name)
		if err := os.MkdirAll(filepath.Join(root, "build"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "build", "out"), []byte("rebuildable"), 0o600); err != nil {
			t.Fatal(err)
		}
		// aaaaaa is the newest (2 days), ffffff the oldest (7 days).
		ageTempRoot(t, root, time.Duration(48+24*i)*time.Hour)
	}
	cfg := config.DefaultConfig().DevArtifacts
	cfg.TempScanPaths = []string{scan}
	cfg.TempScanMaxRoots = 3
	cfg.NixTempRootMinMB = 0
	p := newDevArtifactsPluginWithActive(nil)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	budget := newDevArtifactScanBudget(cfg)
	p.cleanNixTemporaryRoots(context.Background(), scan, nixTempRootMinBytes(cfg), 24*time.Hour, cfg, map[string]string{}, logger, budget)
	for i, name := range names {
		if gone := !pathExists(filepath.Join(scan, name)); gone != (i >= 3) {
			t.Errorf("%s removed=%v; the three oldest (dddddd..ffffff) must go first", name, gone)
		}
	}
	if !budget.exhausted() {
		t.Error("a path with more roots than the budget must report its truncation")
	}

	p.cleanNixTemporaryRoots(context.Background(), scan, nixTempRootMinBytes(cfg), 24*time.Hour, cfg, map[string]string{}, logger, newDevArtifactScanBudget(cfg))
	for _, name := range names {
		if pathExists(filepath.Join(scan, name)) {
			t.Errorf("the next cycle must continue with the remaining roots: %s kept", name)
		}
	}
}

func TestNixTempRootMinMBZeroReapsEmptyRoots(t *testing.T) {
	if got := nixTempRootMinBytes(config.DevArtifactsConfig{NixTempRootMinMB: -1}); got != 1024*1024 {
		t.Fatalf("a negative floor must mean the 1 MB default, got %d", got)
	}
	scan := t.TempDir()
	root := filepath.Join(scan, "nix-develop-4242-0")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	ageTempRoot(t, root, 72*time.Hour)
	p := newDevArtifactsPluginWithActive(nil)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p.cleanNixTemporaryRoots(context.Background(), scan, nixTempRootMinBytes(config.DevArtifactsConfig{NixTempRootMinMB: 1}), 24*time.Hour, config.DevArtifactsConfig{}, map[string]string{}, logger)
	if !pathExists(root) {
		t.Fatal("the 1 MB floor keeps an empty root")
	}
	p.cleanNixTemporaryRoots(context.Background(), scan, nixTempRootMinBytes(config.DevArtifactsConfig{NixTempRootMinMB: 0}), 24*time.Hour, config.DevArtifactsConfig{}, map[string]string{}, logger)
	if pathExists(root) {
		t.Fatal("nix_temp_root_min_mb 0 must reap an empty stale root")
	}
}

func TestNixTempRootNamesCoverShellAndDevelop(t *testing.T) {
	for _, name := range []string{"nix-shell.AbC123", "nix-shell.x9KQ2p", "nix-develop-12345-0", "nix-develop-1-42", "nix-12345-0", "nix-build-hello-2.12-3"} {
		if !isNixTemporaryRootName(name) {
			t.Errorf("%s must be a Nix temp root", name)
		}
	}
	for _, name := range []string{"claude-1000", "codex", "codex-sess1", ".tmpAbC123", "pi-session-xyz", "nix-shell.", "nix-develop-", "nix-develop-12345"} {
		if isNixTemporaryRootName(name) {
			t.Errorf("%s must not be a Nix temp root", name)
		}
	}
}

// End to end on one temp scan path at critical level: with the sting-shaped
// unreadable helpers present, stale Nix roots are reaped, a root held by a
// live cwd or a live open file is kept, and agent-session trees are never
// touched. An unreadable process outside the list still preserves the path.
func TestTempLaneReapsPastUninspectableHelpersAndKeepsHeldAndSessionRoots(t *testing.T) {
	run := func(t *testing.T, extraUnreadable string) (tmp string, sessions []string, control string) {
		tmp = t.TempDir()
		sessions, control = agentSessionTempFixture(t, tmp)
		// A released custody receipt does not free a session tree either.
		receiptRoot := filepath.Join(tmp, ".tmpAbC123")
		receipt, _ := json.Marshal(temporaryCustodyReceipt{Path: canonicalTempArtifactPath(receiptRoot), OwnerUID: os.Geteuid(), State: "released", Receipt: "fixture"})
		if err := os.WriteFile(filepath.Join(receiptRoot, disposableTempReceipt), receipt, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"nix-shell.dead01", "nix-develop-1-0", "nix-shell.cwd001", "nix-develop-2-0"} {
			if err := os.Mkdir(filepath.Join(tmp, name), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(tmp, "nix-shell.dead01", "env-vars"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tmp, "nix-develop-2-0", "lock"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"nix-shell.dead01", "nix-develop-1-0", "nix-shell.cwd001", "nix-develop-2-0", ".tmpAbC123"} {
			ageTempRoot(t, filepath.Join(tmp, name), 72*time.Hour)
		}

		uid := os.Geteuid()
		proc := newFakeProcTree(t)
		proc.add(10, uid, "bash", "S", filepath.Join(tmp, "nix-shell.cwd001"))
		proc.add(11, uid, "nix", "S", "/", filepath.Join(tmp, "nix-develop-2-0", "lock"))
		unreadable := []string{
			proc.addTailscaled(20, uid, "/"),
			proc.add(23, uid, "atuin", "Z", ""),
		}
		if extraUnreadable != "" {
			unreadable = append(unreadable, proc.add(30, uid, extraUnreadable, "S", "/"))
		}
		denyProcReads(t, unreadable, unreadable)

		cfg := tempGeneratedArtifactConfig(tmp)
		cfg.DevArtifacts.NodeModules = true
		cfg.DevArtifacts.NixTempRootMinMB = 0
		cfg.DevArtifacts.TempRootCleanup = true
		cfg.DevArtifacts.HarnessScratch = true
		cfg.DevArtifacts.HarnessScratchDirPatterns = []string{"claude-*", "codex*", ".tmp*", "pi-*"}
		cfg.DevArtifacts.HarnessScratchStaleAfter = "2h"
		okComms := cfg.DevArtifacts.TempUninspectableOKComms
		p := newDevArtifactsPluginWithActive(nil)
		p.tempActivity = func(ctx context.Context, paths []string, home string) (map[string]string, error) {
			return temporaryRootActivityFromProc(ctx, proc.dir, paths, home, okComms, nil)
		}
		p.Cleanup(context.Background(), LevelCritical, cfg, devArtifactTestLogger())
		return tmp, sessions, control
	}
	assertSessionsKept := func(t *testing.T, sessions []string) {
		t.Helper()
		for _, s := range sessions {
			for _, f := range []string{"notes.md", filepath.Join("node_modules", "pkg", "index.js")} {
				if !pathExists(filepath.Join(s, f)) {
					t.Errorf("agent-session file %s was deleted", filepath.Join(s, f))
				}
			}
		}
	}

	t.Run("allowed helpers", func(t *testing.T) {
		tmp, sessions, control := run(t, "")
		for _, name := range []string{"nix-shell.dead01", "nix-develop-1-0"} {
			if pathExists(filepath.Join(tmp, name)) {
				t.Errorf("stale %s must be reaped once the inventory is complete", name)
			}
		}
		if !pathExists(filepath.Join(tmp, "nix-shell.cwd001")) {
			t.Error("a root that is a live process cwd must be kept")
		}
		if !pathExists(filepath.Join(tmp, "nix-develop-2-0", "lock")) {
			t.Error("a root with a live open file must be kept")
		}
		assertSessionsKept(t, sessions)
		if pathExists(filepath.Join(control, "node_modules")) {
			t.Error("the plain temp tree's stale node_modules should still be removed")
		}
	})
	t.Run("unreadable process outside the list", func(t *testing.T) {
		tmp, sessions, control := run(t, "atuin")
		for _, name := range []string{"nix-shell.dead01", "nix-develop-1-0"} {
			if !pathExists(filepath.Join(tmp, name)) {
				t.Errorf("an incomplete inventory must preserve %s", name)
			}
		}
		if !pathExists(filepath.Join(control, "node_modules")) {
			t.Error("an incomplete inventory must preserve the whole temp path")
		}
		assertSessionsKept(t, sessions)
	})
}

// ---- Nix temp roots aged by content, rechecked before removal (TIN-8526) ----

// nixRootFixture makes a stale Nix temp root whose every entry is 72h old,
// with a 2 MB file at depth 3.
func nixRootFixture(t *testing.T, scan, name string) string {
	t.Helper()
	root := filepath.Join(scan, name)
	deep := filepath.Join(root, "pytest-of-u", "pytest-0", "case")
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "out.log"), make([]byte, 2*1024*1024), 0o600); err != nil {
		t.Fatal(err)
	}
	ageTempRoot(t, root, 72*time.Hour)
	return root
}

// A write deep in a root leaves the root's own mtime old. The newest entry
// keeps the root, in the plan and in Cleanup, while a sibling root whose
// content is all old goes.
func TestNixTempRootKeepsRecentContent(t *testing.T) {
	scan := t.TempDir()
	live := nixRootFixture(t, scan, "nix-shell.live01")
	dead := nixRootFixture(t, scan, "nix-shell.dead01")
	fresh := filepath.Join(live, "pytest-of-u", "pytest-0", "case", "fresh.log")
	if err := os.WriteFile(fresh, []byte("today"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-72 * time.Hour)
	for _, dir := range []string{live, filepath.Dir(fresh)} {
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}
	cfg := nixTempRootConfig(scan)
	p := newDevArtifactsPluginWithActive(nil)

	plan := p.PlanCleanup(context.Background(), LevelCritical, cfg, devArtifactTestLogger())
	kept := findDevArtifactTarget(t, plan.Targets, "nix-temp-root", live)
	if kept.Action != "protect" || !kept.Protected || !strings.Contains(kept.Reason, "recent content: "+fresh) {
		t.Fatalf("a root with a fresh file inside must be kept for recent content, got %#v", kept)
	}
	if gone := findDevArtifactTarget(t, plan.Targets, "nix-temp-root", dead); gone.Action != "delete" {
		t.Fatalf("a root whose content is all old must stay deletable, got %#v", gone)
	}

	p.Cleanup(context.Background(), LevelCritical, cfg, devArtifactTestLogger())
	if !pathExists(fresh) {
		t.Fatal("Cleanup removed a root holding a file written within the stale age")
	}
	if pathExists(dead) {
		t.Fatal("Cleanup kept a root whose content is all older than the stale age")
	}
}

// A walk cut by its entry bound, or an entry it cannot read, keeps the root.
func TestNixTempRootUnverifiableContentKeeps(t *testing.T) {
	scan := t.TempDir()
	big := nixRootFixture(t, scan, "nix-shell.big001")
	saved := nixTempRootContentWalkLimit
	nixTempRootContentWalkLimit = 3
	t.Cleanup(func() { nixTempRootContentWalkLimit = saved })
	p := newDevArtifactsPluginWithActive(nil)
	if why := p.nixTempRootContentKeepReason(context.Background(), big, 24*time.Hour); !strings.Contains(why, "content walk bound of 3 entries exceeded") {
		t.Fatalf("a walk over its bound must keep the root, got %q", why)
	}
	nixTempRootContentWalkLimit = saved
	if why := p.nixTempRootContentKeepReason(context.Background(), big, 24*time.Hour); why != "" {
		t.Fatalf("the same root under the bound must pass, got %q", why)
	}

	// A walk past its time bound keeps the root.
	savedTimeout := nixTempRootContentTimeout
	nixTempRootContentTimeout = time.Nanosecond
	t.Cleanup(func() { nixTempRootContentTimeout = savedTimeout })
	if why := p.nixTempRootContentKeepReason(context.Background(), big, 24*time.Hour); !strings.Contains(why, "content could not be verified: context deadline exceeded") {
		t.Fatalf("a walk past its time bound must keep the root, got %q", why)
	}
	nixTempRootContentTimeout = savedTimeout

	if os.Geteuid() == 0 {
		t.Skip("root reads a mode 000 directory")
	}
	locked := filepath.Join(big, "pytest-of-u")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	if why := p.nixTempRootContentKeepReason(context.Background(), big, 24*time.Hour); !strings.Contains(why, "content could not be verified") {
		t.Fatalf("an unreadable directory must keep the root, got %q", why)
	}
}

// The cycle's holder snapshot saw no holder; a process that took the root
// after it is seen by the inventory taken again before removal. The removal
// is logged at Info with its size and rule.
func TestNixTempRootRechecksHoldersBeforeRemoval(t *testing.T) {
	scan := t.TempDir()
	root := nixRootFixture(t, scan, "nix-shell.held01")
	free := nixRootFixture(t, scan, "nix-shell.free01")
	cfg := nixTempRootConfig(scan).DevArtifacts
	p := newDevArtifactsPluginWithActive(nil)
	p.tempActivity = func(context.Context, []string, string) (map[string]string, error) {
		return map[string]string{canonicalTempArtifactPath(root): "cwd/open file held by pid 4242"}, nil
	}
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	p.cleanNixTemporaryRoots(context.Background(), scan, 0, 24*time.Hour, cfg, map[string]string{}, logger)
	if !pathExists(root) {
		t.Fatal("a root held at removal time was removed on the cycle's stale snapshot")
	}
	if pathExists(free) {
		t.Fatal("an unheld stale root was kept")
	}
	want := `level=INFO msg="removed stale Nix temporary root" path=` + free + " bytes="
	if !strings.Contains(logs.String(), want) || !strings.Contains(logs.String(), "rule=nix_temp_roots") {
		t.Fatalf("no per-path Info line for the removal:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "path="+root) {
		t.Fatalf("a kept root must not get an Info line:\n%s", logs.String())
	}

	// An incomplete inventory at removal time keeps every root.
	p.tempActivity = func(context.Context, []string, string) (map[string]string, error) {
		return nil, fmt.Errorf("owned process cwd unavailable: pid 9")
	}
	other := nixRootFixture(t, scan, "nix-shell.other1")
	p.cleanNixTemporaryRoots(context.Background(), scan, 0, 24*time.Hour, cfg, map[string]string{}, logger)
	if !pathExists(other) {
		t.Fatal("an incomplete inventory at removal time must keep the root")
	}
}

// A repository the Git probe cannot question keeps the root unprobed: a bare
// repository three levels down, a .hg, a .jj, or more checkouts than
// homeLanesMaxCheckouts. Cleanup leaves the root.
func TestNixTempRootUncheckableRepositoryKeeps(t *testing.T) {
	mkdirs := func(t *testing.T, dirs ...string) {
		t.Helper()
		for _, dir := range dirs {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	cases := map[string]struct {
		build func(t *testing.T, root string)
		want  string
	}{
		"bare repository at depth 3": {func(t *testing.T, root string) {
			bare := filepath.Join(root, "x", "y", "store.git")
			mkdirs(t, filepath.Join(bare, "objects"), filepath.Join(bare, "refs"))
			if err := os.WriteFile(filepath.Join(bare, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "contains a bare Git repository at "},
		"hg": {func(t *testing.T, root string) { mkdirs(t, filepath.Join(root, "x", ".hg")) }, "contains .hg"},
		"jj": {func(t *testing.T, root string) { mkdirs(t, filepath.Join(root, "x", ".jj")) }, "contains .jj"},
		"too many checkouts": {func(t *testing.T, root string) {
			for i := 0; i <= homeLanesMaxCheckouts; i++ {
				mkdirs(t, filepath.Join(root, fmt.Sprintf("c%02d", i), ".git"))
			}
		}, fmt.Sprintf("more than %d Git checkouts inside", homeLanesMaxCheckouts)},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			scan := t.TempDir()
			root := nixRootFixture(t, scan, "nix-shell.repo01")
			tc.build(t, root)
			ageTempRoot(t, root, 72*time.Hour)
			p := newDevArtifactsPluginWithActive(nil)
			if why := p.nixTempRootContentKeepReason(context.Background(), root, 24*time.Hour); !strings.Contains(why, "content could not be verified: "+tc.want) {
				t.Fatalf("want a keep for %q, got %q", tc.want, why)
			}
			p.Cleanup(context.Background(), LevelCritical, nixTempRootConfig(scan), devArtifactTestLogger())
			if !pathExists(root) {
				t.Fatal("Cleanup removed a root holding a repository the Git probe cannot question")
			}
		})
	}
}

// The recheck before removal keeps a root that was swapped after listing,
// for a symlink or for another directory, a root a protect path covers by
// then, and a root whose own mtime became recent.
func TestNixTempRootRecheckIdentityProtectAndAge(t *testing.T) {
	cases := map[string]struct {
		change func(t *testing.T, root string, cfg *config.DevArtifactsConfig)
		want   string
	}{
		"swapped for a symlink": {func(t *testing.T, root string, _ *config.DevArtifactsConfig) {
			moved := filepath.Join(t.TempDir(), "moved")
			if err := os.Rename(root, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(moved, root); err != nil {
				t.Fatal(err)
			}
		}, "temporary root identity changed"},
		"swapped for another directory": {func(t *testing.T, root string, _ *config.DevArtifactsConfig) {
			if err := os.Rename(root, filepath.Join(t.TempDir(), "gone")); err != nil {
				t.Fatal(err)
			}
			nixRootFixture(t, filepath.Dir(root), filepath.Base(root))
		}, "temporary root identity changed"},
		"protected": {func(_ *testing.T, root string, cfg *config.DevArtifactsConfig) {
			cfg.ProtectPaths = []string{root}
		}, "dev_artifacts.protect_paths"},
		"root touched": {func(t *testing.T, root string, _ *config.DevArtifactsConfig) {
			now := time.Now()
			if err := os.Chtimes(root, now, now); err != nil {
				t.Fatal(err)
			}
		}, "Nix temporary root is newer than"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			scan := t.TempDir()
			root := nixRootFixture(t, scan, "nix-shell.rchk01")
			listed, err := os.Lstat(root)
			if err != nil {
				t.Fatal(err)
			}
			cfg := nixTempRootConfig(scan).DevArtifacts
			p := newDevArtifactsPluginWithActive(nil)
			if why := p.recheckNixTemporaryRoot(context.Background(), root, listed, 24*time.Hour, cfg, nil); why != "" {
				t.Fatalf("an unchanged stale root must pass the recheck, got %q", why)
			}
			tc.change(t, root, &cfg)
			if why := p.recheckNixTemporaryRoot(context.Background(), root, listed, 24*time.Hour, cfg, nil); !strings.Contains(why, tc.want) {
				t.Fatalf("want a keep for %q, got %q", tc.want, why)
			}
		})
	}
}
