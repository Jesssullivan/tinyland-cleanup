//go:build linux

package plugins

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// managerFixture is a /proc with the user manager (pid 2804) and its helper
// (pid 2870), both unreadable, and the system manager's record of them. The
// numbers are honey's, read on December 28, 2026.
type managerFixture struct {
	t      *testing.T
	tree   *fakeProcTree
	uid    int
	record userManagerRecord
	err    error
	asked  int
	onAsk  func(n int) // runs before the nth answer
	denied []string
}

const managerScope = "/init.scope"

// The other tests of this package have /proc trees of their own. They must not
// be judged by the record of the host they run on.
func init() {
	askUserManager = func(context.Context, int) (userManagerRecord, error) {
		return userManagerRecord{}, errors.New("tests ask no system manager")
	}
	procSuspended = func() bool { return false }
}

// managerNames are the names lab's lists carry for the two processes.
var managerNames = []string{"tailscaled", procUserManagerName, procUserHelperName, procUserHelperListed}

func newManagerFixture(t *testing.T) *managerFixture {
	t.Helper()
	procRoundDelayForTest(t)
	f := &managerFixture{t: t, tree: newFakeProcTree(t), uid: os.Geteuid()}
	f.record = userManagerRecord{
		mainPID: 2804, started: 24965106, handoff: 25010977,
		cgroup: fmt.Sprintf("/user.slice/user-%d.slice/user@%d.service", f.uid, f.uid),
	}
	f.write("net/unix", "Num RefCount Protocol Flags Type St Inode Path\n")
	f.hidden(2804, 1, "systemd", managerScope, 2496)
	f.hidden(2870, 2804, "(sd-pam)", managerScope, 2501)
	previous := askUserManager
	t.Cleanup(func() { askUserManager = previous })
	askUserManager = func(_ context.Context, uid int) (userManagerRecord, error) {
		f.asked++
		if f.onAsk != nil {
			f.onAsk(f.asked)
		}
		if uid != f.uid {
			t.Errorf("asked about uid %d, want %d", uid, f.uid)
		}
		return f.record, f.err
	}
	return f
}

func procRoundDelayForTest(t *testing.T) {
	previous := procRoundDelay
	procRoundDelay = time.Millisecond
	t.Cleanup(func() { procRoundDelay = previous })
}

func (f *managerFixture) write(name, body string) {
	f.t.Helper()
	path := filepath.Join(f.tree.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// hidden adds a process of this user whose cwd and descriptors are refused, in
// the unit's sub-group scope, started ticks after boot.
func (f *managerFixture) hidden(pid, ppid int, comm, scope string, ticks int) {
	f.t.Helper()
	d := addStatusProc(f.tree, pid, ppid, comm, f.uid)
	id := strconv.Itoa(pid)
	f.write(id+"/cgroup", "0::"+f.record.cgroup+scope+"\n")
	f.write(id+"/task/"+id+"/children", "")
	f.start(pid, comm, ticks)
	f.denied = append(f.denied, d)
	denyProcReads(f.t, f.denied, f.denied)
}

func (f *managerFixture) start(pid int, comm string, ticks int) {
	f.write(strconv.Itoa(pid)+"/stat", fmt.Sprintf("%d (%s) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 %d 0 0\n", pid, comm, ticks))
}

func (f *managerFixture) scan(ctx context.Context, opts bbActivityOptions) *bbActivity {
	return bbScanProc(ctx, f.tree.dir, -1, f.uid, opts)
}

func TestUserManagerAndHelperPassOnTheSystemManagersWord(t *testing.T) {
	f := newManagerFixture(t)
	scope := NewRunScope("bazel_bases", time.Time{}, 0, 0)
	a := f.scan(WithRunScope(context.Background(), scope), bbActivityOptions{})
	if why := a.complete(); why != "" {
		t.Fatalf("the proven manager refused: %s", why)
	}
	if got := a.manager.pids(); !slices.Equal(got, []int{2804, 2870}) {
		t.Fatalf("passed %v", got)
	}
	if f.asked != 2 {
		t.Fatalf("asked the system manager %d times, want before and after the scan", f.asked)
	}
	refusals, note := scope.Inventory()
	if len(refusals) != 0 || !strings.Contains(note, "pid 2804 is the main process of user@") || !strings.Contains(note, "pid 2870 is its (sd-pam) helper") {
		t.Fatalf("notes: %v %q", refusals, note)
	}
}

func TestUserManagerIsNotAskedForWhenNothingLooksLikeIt(t *testing.T) {
	f := newManagerFixture(t)
	for _, pid := range []string{"2804", "2870"} {
		if err := os.RemoveAll(filepath.Join(f.tree.dir, pid)); err != nil {
			t.Fatal(err)
		}
	}
	f.hidden(5000, 1, "sleep", managerScope, 9000)
	why := f.scan(context.Background(), bbActivityOptions{}).complete()
	if f.asked != 0 || !strings.Contains(why, "pid 5000 (sleep) in unit init.scope fd unreadable") {
		t.Fatalf("asked %d, refusal %q", f.asked, why)
	}
}

// Each case is a way another process could be taken for one of the two, or a
// question without a clear answer. All refuse and name the pid.
func TestUserManagerLiesRefuse(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(f *managerFixture)
		want   []string
		clean  []int // pids no reason may name
	}{
		"a second unreadable process in init.scope": {
			func(f *managerFixture) { f.hidden(5000, 2804, "sleep", managerScope, 9000) },
			[]string{"pid 5000 (sleep) in unit init.scope fd unreadable"}, []int{2804, 2870}},
		"a second unreadable process outside it": {
			func(f *managerFixture) { f.hidden(5000, 2804, "sleep", "/app.slice/x.service", 9000) },
			[]string{"pid 5000 (sleep) in unit x.service fd unreadable"}, []int{2804, 2870}},
		"a process that calls itself systemd": {
			func(f *managerFixture) { f.hidden(5000, 1, "systemd", managerScope, 9000) },
			[]string{"pid 5000 (systemd)", "the main process of user@", "is pid 2804"}, []int{2870}},
		"a user service that calls itself (sd-pam)": {
			func(f *managerFixture) { f.hidden(5000, 2804, "(sd-pam)", managerScope, 2564) },
			[]string{"pid 5000 ((sd-pam))", "after the manager took over"}, nil},
		"a grandchild that calls itself (sd-pam)": {
			func(f *managerFixture) { f.hidden(5000, 3336, "(sd-pam)", managerScope, 2501) },
			[]string{"pid 5000 ((sd-pam))", "its parent is pid 3336, not 2804"}, nil},
		"a helper with children": {
			func(f *managerFixture) { f.write("2870/task/2870/children", "6000 ") },
			[]string{"pid 2870 ((sd-pam))", "it has children"}, nil},
		"a helper whose children are unreadable": {
			func(f *managerFixture) {
				if err := os.RemoveAll(filepath.Join(f.tree.dir, "2870", "task")); err != nil {
					f.t.Fatal(err)
				}
			}, []string{"pid 2870 ((sd-pam))"}, nil},
		"a helper in another control group": {
			func(f *managerFixture) { f.write("2870/cgroup", "0::"+f.record.cgroup+"/app.slice/x.service\n") },
			[]string{"pid 2870 ((sd-pam))", "control group"}, nil},
		"no handoff time": {
			func(f *managerFixture) { f.record.handoff = 0 },
			[]string{"pid 2870 ((sd-pam))", "no handoff time"}, nil},
		"the main pid was used again": {
			func(f *managerFixture) { f.start(2804, "systemd", 2600) },
			[]string{"pid 2804 (systemd)", "the system manager says 24965106"}, nil},
		"the main pid is far older than the record": {
			func(f *managerFixture) { f.start(2804, "systemd", 100) },
			[]string{"pid 2804 (systemd)", "the system manager says 24965106"}, nil},
		"the main process is no child of pid 1": {
			func(f *managerFixture) {
				addStatusProc(f.tree, 2804, 77, "systemd", f.uid)
				f.start(2804, "systemd", 2496)
			}, []string{"pid 2804 (systemd)", "its parent is pid 77, not 1"}, nil},
		"the main process has another uid left": {
			func(f *managerFixture) {
				addStatusProc(f.tree, 2804, 1, "systemd", f.uid, f.uid, f.uid+1, f.uid)
				f.start(2804, "systemd", 2496)
			}, []string{"pid 2804 (systemd)", "its uids are"}, nil},
		"the main process left init.scope": {
			func(f *managerFixture) { f.write("2804/cgroup", "0::"+f.record.cgroup+"/app.slice/x.service\n") },
			[]string{"pid 2804 (systemd)", "control group"}, nil},
		"the system manager does not answer": {
			func(f *managerFixture) { f.err = errors.New("no answer in time") },
			[]string{"pid 2804 (systemd)", "no answer in time"}, nil},
		"it does not answer again after the scan": {
			func(f *managerFixture) {
				f.onAsk = func(n int) {
					if n == 2 {
						f.err = errors.New("no answer in time")
					}
				}
			}, []string{"pid 2804 passed as the user manager and no longer does", "no answer in time"}, nil},
		"the main pid changes during the scan": {
			func(f *managerFixture) {
				f.onAsk = func(n int) {
					if n == 2 {
						f.record.mainPID = 2805
					}
				}
			}, []string{"the system manager's record changed"}, nil},
		"the pid is another process after the scan": {
			func(f *managerFixture) {
				f.onAsk = func(n int) {
					if n == 2 {
						f.start(2804, "systemd", 2495)
					}
				}
			}, []string{"its start time changed"}, nil},
		"no socket table": {
			func(f *managerFixture) {
				if err := os.Remove(filepath.Join(f.tree.dir, "net", "unix")); err != nil {
					f.t.Fatal(err)
				}
			}, []string{"unix socket table unreadable"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newManagerFixture(t)
			tc.change(f)
			scope := NewRunScope("bazel_bases", time.Time{}, 0, 0)
			a := f.scan(WithRunScope(context.Background(), scope), bbActivityOptions{})
			why := a.complete()
			for _, want := range tc.want {
				if !strings.Contains(why, want) {
					t.Errorf("refusal %q lacks %q", why, want)
				}
			}
			for _, pid := range tc.clean {
				if strings.Contains(why, fmt.Sprintf("pid %d ", pid)) && !strings.Contains(why, fmt.Sprintf("is pid %d", pid)) {
					t.Errorf("refusal %q names the proven pid %d", why, pid)
				}
			}
			if refusals, _ := scope.Inventory(); !slices.Equal(refusals, []string{why}) {
				t.Errorf("noted %q, want the refusal", refusals)
			}

			// The temp lane has a scanner of its own and must agree.
			g := newManagerFixture(t)
			tc.change(g)
			if _, err := temporaryRootActivityFromProc(context.Background(), g.tree.dir, []string{t.TempDir()}, t.TempDir(), nil, nil); err == nil {
				t.Error("the temp lane cleared it")
			}
		})
	}
}

// A list entry is a name any process can take. While the system manager's record
// answers, an entry for the manager or its helper passes no other process.
func TestNameListsPassNoFalseUserManager(t *testing.T) {
	for name, tc := range map[string]struct {
		pid, ppid int
		comm      string
		ticks     int
		change    func(f *managerFixture)
		passes    bool
	}{
		"a service named systemd":                  {5000, 2804, "systemd", 9000, nil, false},
		"a service named (sd-pam)":                 {5000, 2804, "(sd-pam)", 9000, nil, false},
		"a service named sd-pam":                   {5000, 2804, "sd-pam", 9000, nil, false},
		"an orphan of pid 1 named (sd-pam)":        {5000, 1, "(sd-pam)", 2501, nil, false},
		"another listed name":                      {5000, 2804, "tailscaled", 9000, nil, true},
		"no answer":                                {5000, 2804, "(sd-pam)", 9000, func(f *managerFixture) { f.err = errors.New("none") }, true},
		"no handoff time":                          {5000, 2804, "(sd-pam)", 9000, func(f *managerFixture) { f.record.handoff = 0 }, true},
		"a host that slept":                        {5000, 2804, "(sd-pam)", 9000, func(*managerFixture) { procSuspended = func() bool { return true } }, true},
		"a host that slept, a child of another":    {5000, 3336, "(sd-pam)", 9000, func(*managerFixture) { procSuspended = func() bool { return true } }, false},
		"a host that slept, a second main process": {5000, 1, "systemd", 9000, func(*managerFixture) { procSuspended = func() bool { return true } }, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newManagerFixture(t)
			t.Cleanup(func() { procSuspended = func() bool { return false } })
			f.hidden(tc.pid, tc.ppid, tc.comm, managerScope, tc.ticks)
			if tc.change != nil {
				tc.change(f)
			}
			why := f.scan(context.Background(), bbActivityOptions{OKComms: managerNames}).complete()
			_, err := temporaryRootActivityFromProc(context.Background(), f.tree.dir, []string{t.TempDir()}, t.TempDir(), managerNames, nil)
			if tc.passes {
				if why != "" || err != nil {
					t.Fatalf("refused: %q, temp lane %v", why, err)
				}
				return
			}
			want := fmt.Sprintf("pid %d (%s)", tc.pid, tc.comm)
			if !strings.Contains(why, ": "+want) || !strings.Contains(why, "not proven") {
				t.Errorf("refusal %q", why)
			}
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("temp lane: %v", err)
			}
		})
	}
}

// What the manager holds for a .socket unit shows in the kernel's table only.
func TestUserManagersBoundSocketHoldsItsTree(t *testing.T) {
	f := newManagerFixture(t)
	root := resolvedOrSelf(t.TempDir())
	for _, d := range []string{"used", "idle"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.write("net/unix", "Num RefCount Protocol Flags Type St Inode Path\n0: 2 0 10000 1 1 99 "+root+"/used/s.sock\n")
	a := f.scan(context.Background(), bbActivityOptions{Within: []string{root}})
	if why := a.complete(); why != "" {
		t.Fatal(why)
	}
	if len(a.blockers(filepath.Join(root, "used"))) == 0 || len(a.blockers(filepath.Join(root, "idle"))) != 0 {
		t.Fatalf("held: %v", a.held)
	}
	roots, err := temporaryRootActivityFromProc(context.Background(), f.tree.dir, []string{root}, t.TempDir(), nil, nil)
	if err != nil || roots[filepath.Join(root, "used")] == "" || roots[filepath.Join(root, "idle")] != "" {
		t.Fatalf("temp lane: %v %v", roots, err)
	}
}

func TestUserManagerPassesTheNixCwdRead(t *testing.T) {
	f := newManagerFixture(t)
	previous := tempProcRoot
	tempProcRoot = f.tree.dir
	t.Cleanup(func() { tempProcRoot = previous })
	if _, err := nixLiveCwds(nil); err != nil {
		t.Fatal(err)
	}
	f.hidden(5000, 2804, "(sd-pam)", managerScope, 9000)
	if _, err := nixLiveCwds(nil); err == nil || !strings.Contains(err.Error(), "5000") {
		t.Fatalf("a renamed service passed: %v", err)
	}
}

// A look at the processes that arrived repeats the start-time comparison.
func TestUserManagerIsCheckedAgainBeforeARemoval(t *testing.T) {
	f := newManagerFixture(t)
	a := f.scan(context.Background(), bbActivityOptions{})
	if why := a.arrived(context.Background(), "/none"); why != "" {
		t.Fatal(why)
	}
	f.start(2804, "systemd", 2495)
	if why := a.arrived(context.Background(), "/none"); !strings.Contains(why, "its start time changed") {
		t.Fatalf("arrived = %q", why)
	}
}

func TestBazelBasesReapsPastTheProvenUserManagerOnly(t *testing.T) {
	for _, second := range []bool{false, true} {
		f := newManagerFixture(t)
		if second {
			f.hidden(5000, 2804, "sleep", managerScope, 9000)
		}
		b := newBBFixture(t)
		useFixtureProc(b, f.tree, f.uid)
		base := filepath.Join(b.root, "a", "out")
		bbMakeBase(t, base, 4096, 30*time.Hour)
		// The dry run says what the cycle after it does.
		plan := b.plugin.PlanCleanup(context.Background(), LevelWarning, b.cfg, bbDiscardLogger())
		if len(plan.Targets) != 1 || (plan.Targets[0].Action == "keep") != second || strings.Contains(strings.Join(plan.Warnings, " "), "pid 5000 (sleep)") != second {
			t.Fatalf("second=%t: plan %+v, warnings %v", second, plan.Targets, plan.Warnings)
		}
		cycle := b.run()
		if bbExists(base) != second {
			t.Fatalf("second=%t: base exists %t, refusal %q", second, bbExists(base), cycle.Refusal)
		}
		if second && !strings.Contains(cycle.Refusal, "pid 5000 (sleep)") {
			t.Fatalf("refusal %q", cycle.Refusal)
		}
		if !second && !strings.Contains(cycle.Rows[0].Reason, "nothing open in any process read, lock free, unread user manager pids [2804 2870]") {
			t.Fatalf("reason %q", cycle.Rows[0].Reason)
		}
	}
}

func TestParseUserManagerRecord(t *testing.T) {
	const good = `MainPID=2804
NotifyAccess=main
UID=1000
ActiveState=active
ControlGroup=/user.slice/user-1000.slice/user@1000.service
ExecStart={ path=/usr/lib/systemd/systemd ; argv[]=/usr/lib/systemd/systemd --user ; ignore_errors=no ; pid=0 }
ExecMainStartTimestampMonotonic=24965106
ExecMainHandoffTimestampMonotonic=25010977
`
	rec, program, err := parseUserManagerRecord(good, 1000)
	if err != nil || program != "/usr/lib/systemd/systemd" || rec.mainPID != 2804 || rec.started != 24965106 || rec.handoff != 25010977 {
		t.Fatalf("%+v %q %v", rec, program, err)
	}
	if _, _, err := parseUserManagerRecord(strings.Replace(good, "=active", "=reloading", 1), 1000); err != nil {
		t.Errorf("a reload refused: %v", err)
	}
	for _, change := range [][2]string{
		{"MainPID=2804", "MainPID=0"}, {"MainPID=2804", "MainPID=1"}, {"MainPID=2804\n", ""}, {"MainPID=2804", "MainPID=2804\nMainPID=5"},
		{"NotifyAccess=main", "NotifyAccess=all"}, {"NotifyAccess=main", "NotifyAccess=exec"}, {"NotifyAccess=main\n", ""},
		{"UID=1000", "UID=1001"}, {"=active", "=deactivating"}, {"=active", "=inactive"},
		{"Monotonic=24965106", "Monotonic=0"}, {"=25010977", "=soon"},
		{"path=/usr/lib/systemd/systemd ;", "path=/home/jess/other ;"}, {"ControlGroup=/user", "ControlGroup=user"},
	} {
		if _, _, err := parseUserManagerRecord(strings.Replace(good, change[0], change[1], 1), 1000); err == nil {
			t.Errorf("accepted %q for %q", change[1], change[0])
		}
	}
	if _, _, err := parseUserManagerRecord("", 1000); err == nil {
		t.Error("accepted an empty answer")
	}
}

func TestOnlyRootOwnedProgramsAnswer(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root owns what this test makes")
	}
	dir := t.TempDir()
	own := filepath.Join(dir, "systemctl")
	if err := os.WriteFile(own, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink("/usr/bin/env", link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{own, link, "systemctl", "/usr/../usr/bin/env", filepath.Join(dir, "none")} {
		if err := procRootOwnedProgram(path); err == nil {
			t.Errorf("accepted %s", path)
		}
	}
}

// liveUserManager is this host's own record, or a skip where there is none (a
// build sandbox, a container, a host without a session of this user).
func liveUserManager(t *testing.T) userManagerRecord {
	t.Helper()
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		t.Skip("no systemd here")
	}
	rec, err := askSystemManager(context.Background(), os.Getuid())
	if err != nil {
		t.Skipf("no user manager to read: %v", err)
	}
	return rec
}

// A caller's PATH and bus variables must not reach the question.
func TestSystemManagerQuestionIgnoresTheEnvironment(t *testing.T) {
	want := liveUserManager(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte("#!/bin/sh\necho MainPID=4\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+dir+"/bus")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+dir+"/bus")
	t.Setenv("XDG_RUNTIME_DIR", dir)
	got, err := askSystemManager(context.Background(), os.Getuid())
	if err != nil || got != want {
		t.Fatalf("%+v %v, want %+v", got, err, want)
	}
}

// The live test: this host's real manager and helper pass, and a sleeping
// process of this test with an unreadable descriptor table refuses beside them,
// under its own name and under both names the proof looks for, which the scan's
// name list has as well. With
// TINYLAND_CLEANUP_LIVE_INIT_SCOPE=1 the sleeping process, which this test
// started, is also moved into the manager's real init.scope first.
func TestLiveSecondUnreadableProcessRefuses(t *testing.T) {
	rec := liveUserManager(t)
	previous := askUserManager
	askUserManager = askSystemManager
	t.Cleanup(func() { askUserManager = previous })
	for _, name := range []string{"sleeper", procUserManagerName, procUserHelperName, procUserHelperListed} {
		cmd := startBBHelper(t, "hidden", name)
		pid := cmd.Process.Pid
		if _, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid)); !errors.Is(err, os.ErrPermission) {
			t.Skipf("this user can read the hidden process: %v", err)
		}
		scope := "its own scope"
		if os.Getenv("TINYLAND_CLEANUP_LIVE_INIT_SCOPE") == "1" {
			procs := "/sys/fs/cgroup" + rec.cgroup + "/init.scope/cgroup.procs"
			if err := os.WriteFile(procs, []byte(strconv.Itoa(pid)), 0); err != nil {
				t.Fatalf("moving this test's own process: %v", err)
			}
			scope = "init.scope"
			if unit, _ := procUserUnit(fmt.Sprintf("/proc/%d", pid), os.Getuid()); unit != "init.scope" {
				t.Fatalf("the process is in %q", unit)
			}
		}
		a := bbScanProc(context.Background(), "/proc", os.Getpid(), os.Getuid(), bbActivityOptions{SkipSSHDSessions: true, OKComms: managerNames, Within: []string{t.TempDir()}})
		if a.complete() == "" {
			t.Fatalf("%s in %s: the inventory is complete", name, scope)
		}
		found := false
		for _, why := range a.incomplete {
			t.Logf("%s in %s: %s", name, scope, why)
			found = found || strings.HasPrefix(why, fmt.Sprintf("pid %d (%s)", pid, name))
			if strings.HasPrefix(why, fmt.Sprintf("pid %d ", rec.mainPID)) || strings.Contains(why, "no longer does") {
				t.Errorf("the real manager did not pass: %s", why)
			}
		}
		if !found {
			t.Errorf("no reason names pid %d (%s)", pid, name)
		}
		if got := a.manager.pids(); len(got) != 2 || !slices.Contains(got, rec.mainPID) || slices.Contains(got, pid) {
			t.Errorf("passed %v, want the manager %d and its helper", got, rec.mainPID)
		}
		stopBBHelper(cmd)
	}
}
