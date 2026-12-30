//go:build linux

package plugins

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// container adds a readable process of uid in another mount namespace, whose
// kernel links show paths of that namespace.
func (f *podFixture) container(uid int, cwd, environ string, mounts ...string) string {
	f.t.Helper()
	tree := &fakeProcTree{t: f.t, dir: f.proc}
	d := tree.add(6161, uid, "nginx", "S", cwd)
	f.write("6161/cmdline", "nginx\x00")
	f.write("6161/environ", environ)
	f.write("6161/mountinfo", strings.Join(mounts, ""))
	return d
}

// again mounts the scanned tree a second time on this host, at /mnt/again.
func (f *podFixture) again(more ...string) {
	f.write("self/mountinfo", f.disk("20", "/", "/")+"21 20 0:24 / /proc rw - proc proc rw\n"+
		f.disk("22", f.tree, "/mnt/again")+strings.Join(more, ""))
}

func (f *podFixture) disk(id, root, at string) string {
	return id + " 700 " + f.dev + " " + root + " " + at + " rw - xfs /dev/disk rw\n"
}

// A container's cwd, root and TMPDIR are paths of its own namespace. The folder
// behind them is in use all the same.
func TestContainerHoldsTheFolderBehindItsMount(t *testing.T) {
	uid := os.Geteuid()
	plain := "700 1 0:70 / / rw - tmpfs tmpfs rw\n"
	for name, tc := range map[string]struct {
		add  func(f *podFixture)
		a, b bool
	}{
		"rooted in a folder":                 {add: func(f *podFixture) { f.container(uid, "/", "", f.disk("700", f.tree+"/a/root", "/")) }, a: true},
		"rooted in a deleted folder":         {add: func(f *podFixture) { f.container(uid, "/ (deleted)", "", f.disk("700", f.tree+"/a//deleted", "/")) }, a: true},
		"a folder at /data, no file open":    {add: func(f *podFixture) { f.container(uid, "/", "", plain, f.disk("701", f.tree+"/a", "/data")) }, a: true},
		"another user, a folder at /data":    {add: func(f *podFixture) { f.container(uid+1, "/", "", plain, f.disk("701", f.tree+"/a", "/data")) }, a: true},
		"the tree at /data, cwd in a folder": {add: func(f *podFixture) { f.container(uid, "/data/b", "", plain, f.disk("701", f.tree, "/data")) }, b: true},
		"the tree at /data, TMPDIR in one": {add: func(f *podFixture) {
			f.container(uid, "/", "TMPDIR=/data/b\x00", plain, f.disk("701", f.tree, "/data"))
		}, b: true},
		"the tree at /data, a file open": {add: func(f *podFixture) {
			d := f.container(uid, "/", "", plain, f.disk("701", f.tree, "/data"))
			if err := os.Symlink("/data/a/x", filepath.Join(d, "fd", "3")); err != nil {
				f.t.Fatal(err)
			}
		}, a: true},
		"the tree at /data, nothing used": {add: func(f *podFixture) { f.container(uid, "/", "", plain, f.disk("701", f.tree, "/data")) }},
		"an overlay with its upper there": {add: func(f *podFixture) {
			f.container(uid, "/", "", "700 1 0:71 / / rw - overlay overlay rw,lowerdir=l/A:l/B,upperdir="+f.tree+"/b/u,workdir="+f.tree+"/b/w\n")
		}, b: true},
		"a bind mount on the host": {add: func(f *podFixture) {
			f.write("self/mountinfo", "20 1 "+f.dev+" / / rw - xfs /dev/disk rw\n21 20 0:24 / /proc rw - proc proc rw\n"+f.disk("22", f.tree+"/a", "/mnt/x"))
		}, a: true},
		"the tree again on this host, cwd in a folder": {add: func(f *podFixture) {
			f.again()
			f.container(uid, "/mnt/again/b", "", f.disk("20", "/", "/"))
		}, b: true},
		"the tree again on this host, a deleted cwd": {add: func(f *podFixture) {
			f.again()
			f.container(uid, "/mnt/again/b (deleted)", "", f.disk("20", "/", "/"))
		}, b: true},
		"the tree again on this host, TMPDIR in one": {add: func(f *podFixture) {
			f.again()
			f.container(uid, "/", "TMPDIR=/mnt/again/b\x00", f.disk("20", "/", "/"))
		}, b: true},
		"the tree again on this host, a file open": {add: func(f *podFixture) {
			f.again()
			d := f.container(uid, "/", "", f.disk("20", "/", "/"))
			if err := os.Symlink("/mnt/again/a/x", filepath.Join(d, "fd", "3")); err != nil {
				f.t.Fatal(err)
			}
		}, a: true},
		"the disk again on this host, cwd in a folder": {add: func(f *podFixture) {
			f.again(f.disk("23", "/", "/mnt/disk"))
			f.container(uid, "/mnt/disk"+f.tree+"/a", "", f.disk("20", "/", "/"))
		}, a: true},
		"another disk below the second mount": {add: func(f *podFixture) {
			f.again("24 22 0:88 / /mnt/again/b rw - tmpfs tmpfs rw\n")
			f.container(uid, "/mnt/again/b", "", f.disk("20", "/", "/"))
		}},
		"the tree again on this host, nothing used": {add: func(f *podFixture) {
			f.again()
			f.container(uid, "/mnt/again", "", f.disk("20", "/", "/"))
		}},
		"a process of this namespace": {add: func(f *podFixture) { f.container(uid, f.tree+"/a", "", f.disk("20", "/", "/")) }, a: true},
		"a TMPDIR through a link": {add: func(f *podFixture) {
			link := filepath.Join(f.t.TempDir(), "agents")
			if err := os.Symlink(f.tree, link); err != nil {
				f.t.Fatal(err)
			}
			f.container(uid, "/", "TMPDIR="+link+"/b\x00", f.disk("20", "/", "/"))
		}, b: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPodFixture(t)
			if err := os.RemoveAll(f.dir); err != nil {
				t.Fatal(err)
			}
			tc.add(f)
			a := f.scan()
			if why := a.complete(); why != "" {
				t.Fatalf("incomplete: %s", why)
			}
			held, err := temporaryRootActivityFromProc(context.Background(), f.proc, []string{f.tree}, "/home/x", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			for folder, want := range map[string]bool{"a": tc.a, "b": tc.b} {
				path := filepath.Join(f.tree, folder)
				if got := a.blockers(path); (len(got) > 0) != want {
					t.Errorf("%s: blockers %v, want blocked %t", folder, got, want)
				}
				if why := held[path]; (why != "") != want {
					t.Errorf("%s: temp lane reason %q, want held %t", folder, why, want)
				}
			}
		})
	}
}

// The same for what names a path without a process: a bound socket, and a Bazel
// server's --output_base. And for the cwd the GC-root lane reads.
func TestASecondMountOnThisHostIsTranslatedEverywhere(t *testing.T) {
	f := newPodFixture(t)
	if err := os.RemoveAll(f.dir); err != nil {
		t.Fatal(err)
	}
	f.again()
	f.container(os.Geteuid(), "/mnt/again/a", "", f.disk("20", "/", "/"))
	a := f.scan()
	bbIndexBoundSockets(a, "Num RefCount Protocol Flags Type St Inode Path\n0: 2 0 10000 1 1 99 /mnt/again/b/s.sock\n", []string{f.tree})
	if got := a.blockers(filepath.Join(f.tree, "b")); len(got) == 0 {
		t.Error("the folder of a bound socket is not held")
	}
	b := f.scan()
	indexSocketListenerTable(b, "Num RefCount Protocol Flags Type St Inode Path\n0: 2 0 10000 1 1 99 /mnt/again/b/s.sock\n", []string{f.tree})
	if got := b.blockers(filepath.Join(f.tree, "b")); len(got) == 0 {
		t.Error("retention: the folder of a listening socket is not held")
	}

	f.write("6161/cmdline", "bazel(b)\x00--output_base=/mnt/again/b\x00")
	if got := f.scan().blockers(filepath.Join(f.tree, "b")); len(got) == 0 {
		t.Error("the folder of a server's --output_base is not held")
	}

	previous := tempProcRoot
	tempProcRoot = f.proc
	t.Cleanup(func() { tempProcRoot = previous })
	cwds, err := nixLiveCwds(context.Background(), nil, []string{f.tree})
	if err != nil || !slices.Contains(cwds, filepath.Join(f.tree, "a")) {
		t.Errorf("GC-root lane: %v %v", cwds, err)
	}
}

// The mount table of a process of this user that cannot be read is not a
// process with no mounts.
func TestUnreadableMountTableIsIncomplete(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	f := newPodFixture(t)
	if err := os.RemoveAll(f.dir); err != nil {
		t.Fatal(err)
	}
	d := f.container(os.Geteuid(), "/", "", "700 1 0:70 / / rw - tmpfs tmpfs rw\n")
	if err := os.Chmod(filepath.Join(d, "mountinfo"), 0); err != nil {
		t.Fatal(err)
	}
	if why := f.scan().complete(); !strings.Contains(why, "pid 6161 mount table unreadable") {
		t.Fatalf("complete() = %q", why)
	}
	if _, err := temporaryRootActivityFromProc(context.Background(), f.proc, []string{f.tree}, "/home/x", nil, nil); err == nil {
		t.Fatal("the temp lane passed it")
	}
	previous := tempProcRoot
	tempProcRoot = f.proc
	t.Cleanup(func() { tempProcRoot = previous })
	if _, err := nixLiveCwds(context.Background(), nil, []string{f.tree}); err == nil || !strings.Contains(err.Error(), "cannot read the mount table of pid 6161") {
		t.Fatalf("GC-root lane: %v", err)
	}
}

// The same with the kernel's own /proc: a process with a folder mounted
// elsewhere and nothing that names it here.
func TestRealMountNamespaceHoldsItsFolder(t *testing.T) {
	unshare, err := exec.LookPath("unshare")
	if err != nil {
		t.Skip("no unshare")
	}
	tree := resolvedOrSelf(t.TempDir())
	for _, d := range []string{"used/data", "idle"} {
		if err := os.MkdirAll(filepath.Join(tree, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(unshare, "-Urm", "sh", "-c", `mount --bind used /mnt && cd /mnt/data && exec 3<. && echo ready && read x`)
	cmd.Dir = tree
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Skip("cannot start unshare: ", err)
	}
	defer func() { in.Close(); _ = cmd.Wait() }()
	if line, _ := bufio.NewReader(out).ReadString('\n'); line != "ready\n" {
		t.Skip("no user namespaces here")
	}
	if cwd, _ := os.Readlink(fmt.Sprintf("/proc/%d/cwd", cmd.Process.Pid)); strings.HasPrefix(cwd, tree) {
		t.Fatalf("the kernel names the folder: %s", cwd)
	}
	a := bbScanProc(context.Background(), "/proc", os.Getpid(), os.Getuid(), bbActivityOptions{Within: []string{tree}})
	if got := a.blockers(filepath.Join(tree, "used")); len(got) == 0 {
		t.Error("a folder in use through a mount has no holder")
	}
	if got := a.blockers(filepath.Join(tree, "idle")); len(got) != 0 {
		t.Errorf("idle folder held: %v", got)
	}
}

// A process that starts after the inventory, and before the removal, keeps its
// folder. One that cannot be read keeps everything until the next inventory.
func TestProcessThatStartsDuringThePassKeepsItsFolder(t *testing.T) {
	for _, pressure := range []bool{false, true} {
		for _, hidden := range []bool{false, true} {
			t.Run(fmt.Sprintf("pressure %t hidden %t", pressure, hidden), func(t *testing.T) {
				f := newPressureFixture(t)
				f.cfg.Retention.TmpAgents.Pressure.Enabled = pressure
				f.cfg.Retention.TmpAgents.Delete = !pressure
				used, idle := f.entry("nix-shell.used", 40), f.entry("nix-shell.idle", 30)
				proc := newFakeProcTree(t)
				scans, last := 0, 2 // the plan, and the inventory at removal time
				if pressure {
					last = 1
				}
				f.plugin.activity = func(ctx context.Context, opts bbActivityOptions) *bbActivity {
					opts.SSHDSessionSockets = false
					a := bbScanProc(ctx, proc.dir, -1, os.Geteuid(), opts)
					if scans++; scans == last {
						d := proc.add(99, os.Geteuid(), "bash", "S", used)
						if err := os.WriteFile(filepath.Join(d, "environ"), nil, 0o600); err != nil {
							t.Fatal(err)
						}
						if hidden {
							denyProcReads(t, []string{d}, []string{d})
						}
					}
					return a
				}
				f.used = 99 * pfGiB
				if pressure {
					f.run()
				} else {
					f.cleanup()
				}
				if _, err := os.Lstat(used); err != nil {
					t.Error("the folder of a process that started during the pass is gone")
				}
				if _, err := os.Lstat(idle); (err == nil) != hidden {
					t.Errorf("idle folder kept %t, want %t", err == nil, hidden)
				}
			})
		}
	}
}

// An idle interactive nix develop shell exports its TMPDIR after it starts, so
// only its command line and its start time tell which folders may be it.
func TestTempLaneKeepsTheFolderOfAnIdleInteractiveShell(t *testing.T) {
	proc, tree := newFakeProcTree(t), resolvedOrSelf(t.TempDir())
	folder := filepath.Join(tree, "nix-shell.Ab12")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	d := proc.add(81, os.Geteuid(), "bash", "S", "/")
	for name, body := range map[string]string{"environ": "", "cmdline": "bash\x00--rcfile\x00" + tree + "/nix-shell.Xy9\x00"} {
		if err := os.WriteFile(filepath.Join(d, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	scan := func() map[string]string {
		held, err := temporaryRootActivityFromProc(context.Background(), proc.dir, []string{tree}, "/home/x", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return held
	}
	if why := scan()[folder]; !strings.Contains(why, "interactive nix develop shell pid 81") {
		t.Fatalf("reason %q", why)
	}
	if err := os.WriteFile(filepath.Join(d, "cmdline"), []byte("bash\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	if why := scan()[folder]; why != "" {
		t.Fatalf("held with no such shell: %q", why)
	}
}
