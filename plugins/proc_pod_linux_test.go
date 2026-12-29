//go:build linux

package plugins

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/Jesssullivan/tinyland-cleanup/config"
)

// podFixture is a /proc with a host mount table and one unreadable process of
// this user in a pod, and a tree of two folders on the host's only disk.
type podFixture struct {
	t          *testing.T
	proc, tree string
	dev, dir   string
}

const podCgroup = "0::/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod1.slice/cri-containerd-1.scope\n"

func newPodFixture(t *testing.T) *podFixture {
	t.Helper()
	f := &podFixture{t: t, proc: t.TempDir(), tree: resolvedOrSelf(t.TempDir())}
	for _, d := range []string{"a", "b"} {
		if err := os.Mkdir(filepath.Join(f.tree, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.dev = fixtureDevice(t, f.tree)
	host := "20 1 " + f.dev + " / / rw shared:1 - xfs /dev/disk rw\n21 20 0:24 / /proc rw - proc proc rw\n"
	f.write("self/mountinfo", host)
	f.write("1/mountinfo", host)
	f.dir = filepath.Join(f.proc, "4242")
	f.write("4242/cmdline", "/pause\x00")
	f.write("4242/stat", "4242 (pause) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 777 0 0\n")
	uid := os.Geteuid()
	f.write("4242/status", fmt.Sprintf("Name:\tpause\nPPid:\t9\nUid:\t%d\t%d\t%d\t%d\nNSpid:\t4242\t1\n", uid, uid, uid, uid))
	f.write("4242/cgroup", podCgroup)
	f.mounts()
	denyProcReads(t, []string{f.dir}, []string{f.dir})
	return f
}

// fixtureDevice is the device of path as a mount table spells it.
func fixtureDevice(t *testing.T, path string) string {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%d:%d", bbDevMajor(st.Dev), bbDevMinor(st.Dev))
}

func (f *podFixture) write(name, body string) {
	f.t.Helper()
	path := filepath.Join(f.proc, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

const podOverlay = "900 800 0:99 / / rw - overlay overlay rw,context=\"a,b\",lowerdir=/var/lib/pods/1:/var/lib/pods/2,upperdir=/var/lib/pods/u,workdir=/var/lib/pods/w\n"

// mounts gives the pod its own root, /proc and /tmp, and the extra lines.
func (f *podFixture) mounts(extra ...string) {
	f.write("4242/mountinfo", podOverlay+
		"901 900 0:100 / /proc rw - proc proc rw\n902 900 0:101 / /tmp rw - tmpfs tmpfs rw\n"+strings.Join(extra, ""))
}

func (f *podFixture) scan() *bbActivity {
	return bbScanProc(context.Background(), f.proc, -1, os.Geteuid(), bbActivityOptions{Within: []string{f.tree}, EnvVars: retentionEnvVars})
}

func TestUnreadablePodProcessBlocksOnlyWhatItMounts(t *testing.T) {
	disk := func(f *podFixture, root string) string {
		return "910 900 " + f.dev + " " + root + " /data rw - xfs /dev/disk rw\n"
	}
	for name, tc := range map[string]struct {
		change  func(f *podFixture)
		unknown bool // the process proves nothing, so the inventory is incomplete
		a, b    bool // the folder is blocked
	}{
		"own mounts only":      {change: func(*podFixture) {}},
		"another part of disk": {change: func(f *podFixture) { f.mounts(disk(f, "/var/lib/pods/volume")) }},
		"the tree":             {change: func(f *podFixture) { f.mounts(disk(f, f.tree)) }, a: true, b: true},
		"the whole disk":       {change: func(f *podFixture) { f.mounts(disk(f, "/")) }, a: true, b: true},
		"one folder":           {change: func(f *podFixture) { f.mounts(disk(f, f.tree+"/a")) }, a: true},
		"below one folder":     {change: func(f *podFixture) { f.mounts(disk(f, f.tree+"/a/x/y")) }, a: true},
		"a deleted folder":     {change: func(f *podFixture) { f.mounts(disk(f, f.tree+"/a//deleted")) }, a: true},
		"overlay layer in one folder": {change: func(f *podFixture) {
			f.mounts("911 900 0:98 / /o rw - overlay overlay rw,lowerdir=/var/lib/pods/1,upperdir=" + f.tree + "/b/u,workdir=" + f.tree + "/b/w\n")
		}, b: true},
		"relative overlay layer": {change: func(f *podFixture) {
			f.mounts("911 900 0:98 / /o rw - overlay overlay rw,lowerdir=l/ABC:l/DEF\n")
		}, unknown: true},
		"overlay without layers": {change: func(f *podFixture) { f.mounts("911 900 0:98 / /o rw - overlay overlay rw\n") }, unknown: true},
		"overlay layer on a host fuse mount": {change: func(f *podFixture) {
			f.write("self/mountinfo", "20 1 "+f.dev+" / / rw shared:1 - xfs /dev/disk rw\n21 20 0:24 / /proc rw - proc proc rw\n22 20 0:77 / /var/lib/pods rw - fuse.x x rw\n")
		}, unknown: true},
		"network file system":  {change: func(f *podFixture) { f.mounts("911 900 0:98 / /n rw - nfs4 host:/x rw\n") }, unknown: true},
		"fuse":                 {change: func(f *podFixture) { f.mounts("911 900 0:98 / /n rw - fuse.sshfs x rw\n") }, unknown: true},
		"loop device":          {change: func(f *podFixture) { f.mounts("911 900 7:1 / /n rw - ext4 /dev/loop1 rw\n") }, unknown: true},
		"the host's /proc":     {change: func(f *podFixture) { f.mounts("911 900 0:24 / /host/proc rw - proc proc rw\n") }, unknown: true},
		"the host's namespace": {change: func(f *podFixture) { f.mounts("20 1 " + f.dev + " /var/lib/pods /x rw - xfs /dev/disk rw\n") }, unknown: true},
		"no root mount":        {change: func(f *podFixture) { f.write("4242/mountinfo", "902 900 0:101 / /tmp rw - tmpfs tmpfs rw\n") }, unknown: true},
		"empty table":          {change: func(f *podFixture) { f.write("4242/mountinfo", "") }, unknown: true},
		"host pid namespace": {change: func(f *podFixture) {
			uid := os.Geteuid()
			f.write("4242/status", fmt.Sprintf("Name:\tpause\nPPid:\t9\nUid:\t%d\t%d\t%d\t%d\nNSpid:\t4242\n", uid, uid, uid, uid))
		}, unknown: true},
		"no table of pid 1": {change: func(f *podFixture) {
			if err := os.Remove(filepath.Join(f.proc, "1", "mountinfo")); err != nil {
				f.t.Fatal(err)
			}
		}, unknown: true},
		"a user's own cgroup named kubepods": {change: func(f *podFixture) {
			f.write("4242/cgroup", "0::/user.slice/user-1000.slice/user@1000.service/kubepods.slice/x.scope\n")
		}, unknown: true},
		"a cgroup v1 line": {change: func(f *podFixture) { f.write("4242/cgroup", podCgroup+"1:cpu:/\n") }, unknown: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPodFixture(t)
			tc.change(f)
			a := f.scan()
			if why := a.complete(); (why != "") != tc.unknown {
				t.Fatalf("complete() = %q, want unknown %t", why, tc.unknown)
			}
			if !tc.unknown {
				for folder, want := range map[string]bool{"a": tc.a, "b": tc.b} {
					if got := a.blockers(filepath.Join(f.tree, folder)); (len(got) > 0) != want {
						t.Errorf("%s: blockers %v, want blocked %t", folder, got, want)
					}
				}
				if got := a.blockers(f.tree); (len(got) > 0) != (tc.a || tc.b) {
					t.Errorf("the tree itself: blockers %v", got)
				}
			}
			// The temp lane has no per-folder answer here: anything the pod
			// could use keeps every root.
			_, err := temporaryRootActivityFromProc(context.Background(), f.proc, []string{f.tree}, "/home/x", nil, nil)
			if want := tc.unknown || tc.a || tc.b; (err != nil) != want {
				t.Errorf("temp lane error %v, want one %t", err, want)
			}
		})
	}
}

// An unreadable process of this user on the host still keeps everything, with
// a readable pod process beside it or not.
func TestUnreadableHostProcessStillBlocks(t *testing.T) {
	f := newPodFixture(t)
	d := retFakeProc(t, f.proc, "5151", "")
	f.write("5151/cgroup", "0::/user.slice/user-1000.slice/session-3.scope\n")
	f.write("5151/mountinfo", "20 1 "+f.dev+" / / rw - xfs /dev/disk rw\n")
	denyProcReads(t, []string{d}, []string{d})
	if why := f.scan().complete(); !strings.Contains(why, "pid 5151 (bash) fd unreadable") || strings.Contains(why, "4242") {
		t.Fatalf("complete() = %q", why)
	}
}

// retention lets a proven SSH session process pass, and reads the one thing it
// could have under a root: a forwarded agent socket.
func TestSessionPassesRetentionOnlyWithTheSocketTable(t *testing.T) {
	uid, tree, root := sshdFixtureUID(), newFakeProcTree(t), t.TempDir()
	session := addSSHDChain(tree, 3001, uid)
	denyProcReads(t, []string{session}, []string{session})
	opts := (&RetentionPlugin{}).activityOptions(config.DefaultConfig(), []string{root})
	scan := func() *bbActivity { return bbScanProc(context.Background(), tree.dir, -1, uid, opts) }
	if why := scan().complete(); !strings.Contains(why, "unix socket table unreadable") {
		t.Fatalf("no socket table: complete() = %q", why)
	}
	if err := os.MkdirAll(filepath.Join(tree.dir, "net"), 0o755); err != nil {
		t.Fatal(err)
	}
	table := "Num RefCount Protocol Flags Type St Inode Path\n0: 00000002 00000000 00010000 0001 01 9 " + root + "/ssh-x/agent.1\n"
	if err := os.WriteFile(filepath.Join(tree.dir, "net", "unix"), []byte(table), 0o644); err != nil {
		t.Fatal(err)
	}
	a := scan()
	if why := a.complete(); why != "" {
		t.Fatalf("incomplete: %s", why)
	}
	if len(a.blockers(root+"/ssh-x")) == 0 || len(a.blockers(root+"/nix-shell.a")) != 0 || len(a.skipped) != 1 {
		t.Fatalf("held %v, skipped %v", a.held, a.skipped)
	}
}

// The kernel lists the fd directory of such a process and refuses the links.
// That is not a process with nothing open.
func TestRefusedFdLinkIsAnUnreadableProcess(t *testing.T) {
	proc := newFakeProcTree(t).dir
	d := retFakeProc(t, proc, "61", "")
	if err := os.Symlink("/srv/x", filepath.Join(d, "fd", "3")); err != nil {
		t.Fatal(err)
	}
	readlink := tempProcReadlink
	t.Cleanup(func() { tempProcReadlink = readlink })
	tempProcReadlink = func(path string) (string, error) {
		if strings.HasPrefix(path, filepath.Join(d, "fd")) {
			return "", &fs.PathError{Op: "readlink", Path: path, Err: fs.ErrPermission}
		}
		return readlink(path)
	}
	if why := bbScanProc(context.Background(), proc, -1, os.Geteuid(), bbActivityOptions{}).complete(); !strings.Contains(why, "pid 61 (bash) fd unreadable") {
		t.Fatalf("complete() = %q", why)
	}
}

// A process can hide its cwd alone, by changing its credentials after the open.
func TestRefusedCwdIsAnUnreadableProcess(t *testing.T) {
	proc := newFakeProcTree(t).dir
	d := retFakeProc(t, proc, "62", "")
	denyProcReads(t, []string{d}, nil)
	if why := bbScanProc(context.Background(), proc, -1, os.Geteuid(), bbActivityOptions{}).complete(); !strings.Contains(why, "pid 62 (bash) fd unreadable") {
		t.Fatalf("complete() = %q", why)
	}
}

func TestPodProofNeedsRootsToCompare(t *testing.T) {
	f := newPodFixture(t)
	a := bbScanProc(context.Background(), f.proc, -1, os.Geteuid(), bbActivityOptions{})
	if a.complete() == "" {
		t.Fatal("a pod process was cleared with no roots to compare its mounts with")
	}
}

// denyOnce refuses the first fd listing of pid and then calls after.
func denyOnce(t *testing.T, dir string, after func()) {
	t.Helper()
	readDir, done := tempProcReadDir, false
	t.Cleanup(func() { tempProcReadDir = readDir })
	tempProcReadDir = func(path string) ([]os.DirEntry, error) {
		if !done && path == filepath.Join(dir, "fd") {
			done = true
			after()
			return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrPermission}
		}
		return readDir(path)
	}
}

func TestProcessThatExitsAfterARefusalDoesNotBlock(t *testing.T) {
	proc := newFakeProcTree(t).dir
	d := retFakeProc(t, proc, "61", "")
	var seen []int
	unread, err := procRounds(context.Background(), proc, func(pid int, _ string) string {
		seen = append(seen, pid)
		if pid != 61 {
			return ""
		}
		// It refuses the read, then exits, and leaves a child behind.
		if err := os.RemoveAll(d); err != nil {
			t.Fatal(err)
		}
		retFakeProc(t, proc, "62", "")
		return "unread"
	})
	if err != nil || len(unread) != 0 {
		t.Fatalf("a process that is gone still blocks: %v, %v", unread, err)
	}
	if !slices.Equal(seen, []int{61, 62}) {
		t.Fatalf("inspected %v, want the process and then its child", seen)
	}
}

func TestProcessThatTurnsReadableIsRead(t *testing.T) {
	proc, tree := newFakeProcTree(t).dir, t.TempDir()
	d := retFakeProc(t, proc, "61", "TMPDIR="+tree+"/a\x00")
	denyOnce(t, d, func() {})
	a := bbScanProc(context.Background(), proc, -1, os.Geteuid(), bbActivityOptions{Within: []string{tree}, EnvVars: retentionEnvVars})
	if why := a.complete(); why != "" {
		t.Fatalf("incomplete: %s", why)
	}
	if len(a.blockers(filepath.Join(tree, "a"))) == 0 || len(a.procs) != 1 {
		t.Fatalf("held %v, %d processes listed", a.held, len(a.procs))
	}
}

func TestProcRoundsReportsTheParentContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	proc := newFakeProcTree(t).dir
	retFakeProc(t, proc, "61", "")
	_, err := procRounds(ctx, proc, func(int, string) string { cancel(); return "unread" })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

// A failed listing falls back to /proc and the socket table, for a lane that
// allows it and only when the table can be read.
func TestFailedLsofFallsBackToTheSocketTable(t *testing.T) {
	tree := t.TempDir()
	lsof := filepath.Join(t.TempDir(), "lsof")
	if err := os.WriteFile(lsof, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	proc := newFakeProcTree(t).dir
	opts := bbActivityOptions{Lsof: lsof, UseLsof: true, LsofOptional: true, Within: []string{tree}}
	scan := func() *bbActivity { return bbScanProc(context.Background(), proc, -1, os.Geteuid(), opts) }
	if why := scan().complete(); !strings.Contains(why, "unix socket table unreadable") {
		t.Fatalf("no socket table: complete() = %q", why)
	}
	if err := os.MkdirAll(filepath.Join(proc, "net"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A connected socket: its flags have no listening bit.
	table := "Num RefCount Protocol Flags Type St Inode Path\n0: 00000003 00000000 00000000 0001 03 " + strconv.Itoa(9) + " " + tree + "/a/s\n"
	if err := os.WriteFile(filepath.Join(proc, "net", "unix"), []byte(table), 0o644); err != nil {
		t.Fatal(err)
	}
	a := scan()
	if why := a.complete(); why != "" {
		t.Fatalf("incomplete: %s", why)
	}
	if len(a.blockers(tree+"/a")) == 0 || len(a.blockers(tree+"/b")) != 0 {
		t.Fatalf("held = %v", a.held)
	}
	opts.LsofOptional = false
	if scan().complete() == "" {
		t.Fatal("a lane that needs the listing lost it without a word")
	}
}

// An empty folder shows no cwd or open file of the shell that has it as
// TMPDIR. The environment names it, or the folder's own name has the pid.
func TestTempLaneReadsTheEnvironmentAndTheDevelopPid(t *testing.T) {
	f, tree := newFakeProcTree(t), resolvedOrSelf(t.TempDir())
	proc := f.dir
	for _, d := range []string{"nix-develop-71-1", "nix-develop-72-1", "nix-develop-73-1", "nix-shell.a", "nix-shell.b"} {
		if err := os.Mkdir(filepath.Join(tree, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f.add(71, os.Geteuid(), "bash", "S", "/")
	d := f.add(80, os.Geteuid(), "bash", "S", "/")
	environ := []byte("TMPDIR=" + tree + "/nix-shell.a\x00NIX_ATTRS_SH_FILE=" + tree + "/nix-develop-72-1/.attrs.sh\x00OTHER=" + tree + "/nix-shell.b\x00")
	if err := os.WriteFile(filepath.Join(d, "environ"), environ, 0o600); err != nil {
		t.Fatal(err)
	}
	held, err := temporaryRootActivityFromProc(context.Background(), proc, []string{tree}, "/home/x", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"nix-develop-71-1": true, "nix-develop-72-1": true, "nix-develop-73-1": false, "nix-shell.a": true, "nix-shell.b": false} {
		if _, got := held[filepath.Join(tree, name)]; got != want {
			t.Errorf("%s held %t, want %t", name, got, want)
		}
	}
	// An environment that cannot be read is not an empty one.
	if err := os.Remove(filepath.Join(d, "environ")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(d, "environ"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := temporaryRootActivityFromProc(context.Background(), proc, []string{tree}, "/home/x", nil, nil); err == nil || !strings.Contains(err.Error(), "environment unavailable: pid 80") {
		t.Fatalf("err = %v", err)
	}
}

// The proof is about one process. A pid that changed hands while its table was
// read proves nothing.
func TestPodProofNeedsTheSameProcessAtTheEnd(t *testing.T) {
	for name, change := range map[string]func(f *podFixture){
		"another start time": func(f *podFixture) {
			f.write("4242/stat", "4242 (pause) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 778 0 0\n")
		},
		"another cgroup": func(f *podFixture) { f.write("4242/cgroup", "0::/user.slice/x.scope\n") },
		"no change":      func(*podFixture) {},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPodFixture(t)
			table := filepath.Join(f.dir, "mountinfo")
			body, err := os.ReadFile(table)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(table); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(table, 0o600); err != nil {
				t.Skip("no fifo here: ", err)
			}
			done := make(chan struct{})
			go func() { // the read of the table waits for this
				defer close(done)
				w, err := os.OpenFile(table, os.O_WRONLY, 0)
				if err != nil {
					return
				}
				change(f)
				_, _ = w.Write(body)
				w.Close()
			}()
			_, err = procPodReach(f.proc, f.dir, []string{f.tree})
			<-done
			if (err != nil) != (name != "no change") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}
