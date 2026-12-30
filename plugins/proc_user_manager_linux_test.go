//go:build linux

package plugins

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Jesssullivan/tinyland-cleanup/config"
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
	askTailscaledPID = func(context.Context) (int, error) { return fixtureTailscaledPID, nil }
	procReadClock = func(int32) (int64, error) { return 0, nil }
}

// hostClock is the real clock, which init replaces.
var hostClock = procReadClock

// setClock makes this host's clocks read as given until the test ends.
func setClock(t *testing.T, read func(id int32) (int64, error)) {
	previous := procReadClock
	t.Cleanup(func() { procReadClock = previous })
	procReadClock = read
}

// sleptFor is a clock of a host that was suspended for d.
func sleptFor(d time.Duration) func(int32) (int64, error) {
	return func(id int32) (int64, error) {
		if id == unix.CLOCK_BOOTTIME {
			return int64(d), nil
		}
		return 0, nil
	}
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
	if comm == procTailscaledName {
		f.write(id+"/cmdline", tailscaledShell)
	}
	f.start(pid, comm, ticks)
	f.denied = append(f.denied, d)
	denyProcReads(f.t, f.denied, f.denied)
}

func (f *managerFixture) start(pid int, comm string, ticks int) {
	f.write(strconv.Itoa(pid)+"/stat", fmt.Sprintf("%d (%s) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 %d 0 0\n", pid, comm, ticks))
}

// onDisk adds this host's one disk, which has root on it, to the mount table and
// shows root again at each of points.
func (f *managerFixture) onDisk(root string, points ...string) {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.tree.dir, "self", "mountinfo"))
	if err != nil {
		f.t.Fatal(err)
	}
	disk := &podFixture{dev: fixtureDevice(f.t, root)}
	table := string(raw) + disk.disk("20", "/", "/")
	for i, point := range points {
		table += disk.disk(strconv.Itoa(30+i), root, point)
	}
	f.write("self/mountinfo", table)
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
		"a helper with a child of its second thread": {
			func(f *managerFixture) { f.write("2870/task/2871/children", "6000 ") },
			[]string{"pid 2870 ((sd-pam))", "it has children"}, nil},
		"a helper whose main process is gone": {
			func(f *managerFixture) {
				if err := os.RemoveAll(filepath.Join(f.tree.dir, "2804")); err != nil {
					f.t.Fatal(err)
				}
			}, []string{"pid 2870 ((sd-pam))", "the main process, pid 2804: its status is unreadable"}, nil},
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
		"a service forked in the tick of the handoff": {
			func(f *managerFixture) { f.hidden(5000, 2804, "(sd-pam)", managerScope, 2501) },
			[]string{"pid 2870 and pid 5000 both fit the user manager's one (sd-pam) helper"}, nil},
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
		"the main process has another name by the proof": {
			func(f *managerFixture) {
				addStatusProc(f.tree, 2804, 1, "sleeper", f.uid)
				f.start(2804, "systemd", 2496)
			}, []string{"pid 2804 (systemd)", `its name is "sleeper", not "systemd"`}, nil},
		"the helper has another name by the proof": {
			func(f *managerFixture) {
				addStatusProc(f.tree, 2870, 2804, "sleeper", f.uid)
				f.start(2870, "(sd-pam)", 2501)
			}, []string{"pid 2870 ((sd-pam))", `its name is "sleeper", not "(sd-pam)"`}, nil},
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

// managerLanes are the lanes whose default name list has one of the manager's
// names, each with its own scan options and that list. They return why the lane
// refuses, or "".
func managerLanes() map[string]func(ctx context.Context, f *managerFixture) string {
	cfg := config.DefaultConfig()
	scan := func(opts bbActivityOptions) func(context.Context, *managerFixture) string {
		return func(ctx context.Context, f *managerFixture) string { return f.scan(ctx, opts).complete() }
	}
	return map[string]func(context.Context, *managerFixture) string{
		"bazel_bases":               scan(bbActivityOptions{OKComms: cfg.BazelBases.UninspectableOKComms, SkipSSHDSessions: true}),
		"bazel repository contents": scan(bbActivityOptions{OKComms: bazelRepoContentsActivityOptions(cfg, nil).OKComms, SkipSSHDSessions: true}),
		// Its default list is empty. Sting's has the two helper names.
		"nix pin expiry": scan(bbActivityOptions{OKComms: managerNames, SkipSSHDSessions: true}),
		"retention":      scan((&RetentionPlugin{goos: PlatformLinux}).activityOptions(cfg, nil)),
		"home_lanes":     scan(bbActivityOptions{OKComms: cfg.HomeLanes.UninspectableOKComms}),
		"shm_scratch":    scan(bbActivityOptions{OKComms: cfg.ShmScratch.UninspectableOKComms}),
		"dev_artifacts temp": func(ctx context.Context, f *managerFixture) string {
			_, err := temporaryRootActivityFromProc(ctx, f.tree.dir, []string{f.t.TempDir()}, f.t.TempDir(), cfg.DevArtifacts.TempUninspectableOKComms, nil)
			return errText(err)
		},
		"nix GC roots": func(ctx context.Context, f *managerFixture) string {
			previous := tempProcRoot
			tempProcRoot = f.tree.dir
			defer func() { tempProcRoot = previous }()
			_, err := nixLiveCwds(ctx, cfg.DevArtifacts.TempUninspectableOKComms, nil)
			return errText(err)
		},
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// A list entry is a name any process can take, so it passes none of the
// manager's names in any lane, also where the proof cannot be made. Each refusal
// names the pid and the reason, in the lane's result and for the cycle's report.
func TestNameListsNeverPassTheManagersNames(t *testing.T) {
	slept := func(f *managerFixture) { setClock(f.t, sleptFor(15*time.Minute)) }
	const suspended = "pid 2804 (systemd)|not proven to be the user manager|suspended for at least 15m0s"
	silent := func(f *managerFixture) { f.err = errors.New("no answer in time") }
	old := func(f *managerFixture) { f.record.handoff = 0 }
	late := func(f *managerFixture) {
		slept(f)
		f.start(2804, "systemd", 902496)
		f.start(2870, "(sd-pam)", 902501)
	}
	// below adds root processes to be the parents of pid 5000: pid 1, and each
	// other as a child of the one before.
	below := func(pids ...int) func(f *managerFixture) {
		return func(f *managerFixture) {
			addStatusProc(f.tree, 1, 0, "systemd", 0)
			parent := 1
			for _, pid := range pids {
				addStatusProc(f.tree, pid, parent, "tailscaled", 0)
				parent = pid
			}
		}
	}
	errSecond := errors.New("no second answer")
	tailscaledSays := func(pid int, err error) func(f *managerFixture) {
		return func(f *managerFixture) {
			below(fixtureTailscaledPID)(f)
			previous, n := askTailscaledPID, 0
			f.t.Cleanup(func() { askTailscaledPID = previous })
			askTailscaledPID = func(context.Context) (int, error) {
				if n++; n == 1 && (err == nil || err == errSecond) {
					return fixtureTailscaledPID, nil
				}
				return pid, err
			}
		}
	}
	// A setuid program keeps the real uid of the user who started it. The kernel
	// refuses its links, as it does for each other process here.
	uids := func(comm string, uids ...int) func(f *managerFixture) {
		return func(f *managerFixture) {
			f.hidden(5000, 3336, comm, "/app.slice/x.service", 9000)
			addStatusProc(f.tree, 5000, 3336, comm, uids...)
		}
	}
	mounted := func(options string) func(f *managerFixture) {
		return func(f *managerFixture) { f.tree.mountedAs(options) }
	}
	me, other := os.Geteuid(), os.Geteuid()+7
	// session makes pid 5000 a child of tailscaled with another name or other uids
	// in its status file than the stat file gives it.
	session := func(comm string, uids ...int) func(f *managerFixture) {
		return func(f *managerFixture) {
			below(fixtureTailscaledPID)(f)
			addStatusProc(f.tree, 5000, fixtureTailscaledPID, comm, uids...)
			f.start(5000, "tailscaled", 9000)
		}
	}
	for name, tc := range map[string]struct {
		comm   string // of pid 5000, "" for no such process
		ppid   int
		ticks  int
		change func(f *managerFixture)
		want   string // "" passes
	}{
		"the real two":                        {"", 0, 0, nil, ""},
		"the real two, slept after the login": {"", 0, 0, slept, suspended},
		"the clocks cannot be read": {"", 0, 0, func(f *managerFixture) {
			setClock(f.t, func(int32) (int64, error) { return 0, errors.New("no clock") })
		}, "pid 2804 (systemd)|not known whether this host has been suspended|no clock"},
		"a service named systemd":                   {"systemd", 2804, 9000, nil, "pid 5000 (systemd)|not proven|is pid 2804"},
		"a service named (sd-pam)":                  {"(sd-pam)", 2804, 9000, nil, "pid 5000 ((sd-pam))|not proven|after the manager took over"},
		"a service named sd-pam":                    {"sd-pam", 2804, 9000, nil, "pid 5000 (sd-pam)|not proven|names no process sd-pam"},
		"an orphan of pid 1 named (sd-pam)":         {"(sd-pam)", 1, 2501, nil, "pid 5000 ((sd-pam))|its parent is pid 1"},
		"slept, a service named (sd-pam)":           {"(sd-pam)", 2804, 9000, slept, suspended},
		"slept, a service named systemd":            {"systemd", 2804, 9000, slept, suspended},
		"slept before the login":                    {"", 0, 0, late, suspended},
		"no answer":                                 {"", 0, 0, silent, "pid 2804 (systemd)|no answer in time"},
		"no answer, a service named (sd-pam)":       {"(sd-pam)", 2804, 9000, silent, "pid 2804 (systemd)|no answer in time"},
		"no handoff time":                           {"", 0, 0, old, "pid 2870 ((sd-pam))|systemd before 256"},
		"no handoff time, a service named (sd-pam)": {"(sd-pam)", 2804, 9000, old, "pid 2870 ((sd-pam))|systemd before 256"},
		"a second helper in the same tick":          {"(sd-pam)", 2804, 2501, nil, "pid 2870 and pid 5000 both fit"},

		// The shapes on honey and bumble, and on mbp-13.
		"tailscaled's SSH process":                       {"tailscaled", fixtureTailscaledPID, 9000, below(fixtureTailscaledPID), ""},
		"tailscaled's SSH process below its ssh-monitor": {"tailscaled", 2400, 9000, below(fixtureTailscaledPID, 2400), ""},
		"a service named tailscaled":                     {"tailscaled", 2804, 9000, below(fixtureTailscaledPID), "pid 5000 (tailscaled)|not proven to be a process of tailscaled.service|its parent, pid 2804 (systemd)"},
		"an orphan named tailscaled":                     {"tailscaled", 1, 9000, below(fixtureTailscaledPID), "pid 5000 (tailscaled)|pid 2319, is none of its parents"},
		"a root tailscaled that is not the service":      {"tailscaled", 7000, 9000, below(7000), "pid 5000 (tailscaled)|pid 2319, is none of its parents"},
		"a parent with one uid of the user": {"tailscaled", 2400, 9000, func(f *managerFixture) {
			below(fixtureTailscaledPID, 2400)(f)
			addStatusProc(f.tree, 2400, fixtureTailscaledPID, "tailscaled", me, 0, 0, 0)
			f.write("2400/environ", "")
			if err := os.Symlink("/", filepath.Join(f.tree.dir, "2400", "cwd")); err != nil {
				f.t.Fatal(err)
			}
		}, "pid 5000 (tailscaled)|its parent, pid 2400 (tailscaled), has uids"},
		"a root parent of another name": {"tailscaled", 2400, 9000, func(f *managerFixture) {
			below(fixtureTailscaledPID)(f)
			addStatusProc(f.tree, 2400, fixtureTailscaledPID, "sudo", 0)
		}, "pid 5000 (tailscaled)|its parent, pid 2400 (sudo), has uids"},
		"a tailscaled that is no child of pid 1": {"tailscaled", fixtureTailscaledPID, 9000, func(f *managerFixture) {
			below(fixtureTailscaledPID)(f)
			addStatusProc(f.tree, fixtureTailscaledPID, 2400, "tailscaled", 0)
		}, "pid 5000 (tailscaled)|pid 2319, is no child of pid 1"},
		"tailscaled's process with a uid of root left":  {"tailscaled", fixtureTailscaledPID, 9000, session("tailscaled", me, me, 0, me), "pid 5000 (tailscaled)|its uids are"},
		"tailscaled's process has another name by then": {"tailscaled", fixtureTailscaledPID, 9000, session("sleeper", me), "pid 5000 (tailscaled)|its name is \"sleeper\""},
		"tailscaled's process is another one after the scan": {"tailscaled", fixtureTailscaledPID, 9000, func(f *managerFixture) {
			below(fixtureTailscaledPID)(f)
			previous, n := askTailscaledPID, 0
			f.t.Cleanup(func() { askTailscaledPID = previous })
			askTailscaledPID = func(context.Context) (int, error) {
				if n++; n == 2 {
					f.start(5000, "tailscaled", 9001)
				}
				return fixtureTailscaledPID, nil
			}
		}, "pid 5000 passed as a process of tailscaled.service|its start time changed"},
		"no answer for tailscaled":            {"tailscaled", fixtureTailscaledPID, 9000, tailscaledSays(0, errors.New("no unit")), "pid 5000 (tailscaled)|no unit"},
		"tailscaled restarts during the scan": {"tailscaled", fixtureTailscaledPID, 9000, tailscaledSays(2320, nil), "pid 5000 passed as a process of tailscaled.service|tailscaled.service changed"},
		"no second answer for tailscaled":     {"tailscaled", fixtureTailscaledPID, 9000, tailscaledSays(0, errSecond), "pid 5000 passed as a process of tailscaled.service|no second answer"},

		"a setuid program of this user":        {"", 0, 0, uids("passwd", me, 0, 0, 0), "pid 5000 (passwd)"},
		"a process with this user's saved uid": {"", 0, 0, uids("sudo", 0, 0, me, 0), "pid 5000 (sudo)"},
		"a process that acts as this user":     {"", 0, 0, uids("server", 0, me, 0, me), "pid 5000 (server)"},
		"a process of another user":            {"", 0, 0, uids("passwd", other, 0, 0, 0), ""},
		"a process with no owner": {"", 0, 0, func(f *managerFixture) {
			f.hidden(5000, 3336, "passwd", "/app.slice/x.service", 9000)
			f.write("5000/status", "Name:\tpasswd\n")
		}, "pid 5000|its status names no owner"},
		// A folder opens and refuses the read, for root as well.
		"a process whose status cannot be read": {"", 0, 0, func(f *managerFixture) {
			f.hidden(5000, 3336, "passwd", "/app.slice/x.service", 9000)
			status := filepath.Join(f.tree.dir, "5000", "status")
			if err := os.Remove(status); err != nil {
				f.t.Fatal(err)
			}
			if err := os.Mkdir(status, 0o755); err != nil {
				f.t.Fatal(err)
			}
		}, "pid 5000|is a directory"},

		"hidepid=off":        {"", 0, 0, mounted("rw,gid=5,hidepid=off"), ""},
		"hidepid=noaccess":   {"", 0, 0, mounted("rw,hidepid=noaccess"), "hides processes (hidepid=noaccess)"},
		"hidepid=invisible":  {"", 0, 0, mounted("rw,gid=5,hidepid=invisible"), "hides processes (hidepid=invisible)"},
		"hidepid=ptraceable": {"", 0, 0, mounted("rw,hidepid=ptraceable"), "hides processes (hidepid=ptraceable)"},
		"hidepid=2":          {"", 0, 0, mounted("rw,hidepid=2"), "hides processes (hidepid=2)"},
		"no table of the mounts": {"", 0, 0, func(f *managerFixture) {
			if err := os.Remove(filepath.Join(f.tree.dir, "self", "mountinfo")); err != nil {
				f.t.Fatal(err)
			}
		}, "not known whether"},
	} {
		t.Run(name, func(t *testing.T) {
			for lane, refuses := range managerLanes() {
				t.Run(lane, func(t *testing.T) {
					f := newManagerFixture(t)
					if tc.comm != "" {
						f.hidden(5000, tc.ppid, tc.comm, managerScope, tc.ticks)
					}
					if tc.change != nil {
						tc.change(f)
					}
					scope := NewRunScope("lane", time.Time{}, 0, 0)
					why := refuses(WithRunScope(context.Background(), scope), f)
					noted, note := scope.Inventory()
					if tc.want == "" {
						if why != "" || !strings.Contains(note, "pid 2804 is the main process") || !strings.Contains(note, "pid 2870 is its (sd-pam) helper") {
							t.Fatalf("refused: %q, note %q", why, note)
						}
						return
					}
					if why == "" {
						t.Fatal("the lane passed it")
					}
					for _, want := range strings.Split(tc.want, "|") {
						if !strings.Contains(why, want) {
							t.Errorf("refusal %q lacks %q", why, want)
						}
					}
					// activeTempArtifactRoots notes the temp lane's refusal.
					if lane != "dev_artifacts temp" && !slices.Equal(noted, []string{why}) {
						t.Errorf("noted %q, want the refusal", noted)
					}
				})
			}
		})
	}
}

// The lane decides on the one name it reads. Here the stat file gives another
// name at every read, as when a process changes its name during the check.
func TestANameThatChangesBetweenReadsRefuses(t *testing.T) {
	for _, names := range [][]string{
		{"(sd-pam)", "sleeper"}, {"sleeper", "(sd-pam)"}, {"systemd", "sleeper"}, {"sleeper", "systemd"},
		{"sd-pam", "sleeper"}, {"(sd-pam)", "systemd"},
	} {
		for _, status := range names {
			for lane, refuses := range managerLanes() {
				t.Run(strings.Join(names, " to ")+", status "+status+", "+lane, func(t *testing.T) {
					f := newManagerFixture(t)
					f.hidden(5000, 2804, status, managerScope, 9000)
					reads := 0
					changeStatNames(t, "/5000/stat", func() string {
						reads++
						return names[(reads-1)%len(names)]
					})
					why := refuses(context.Background(), f)
					if !strings.Contains(why, "pid 5000 (") {
						t.Fatalf("refusal %q", why)
					}
					if reads < procReadRounds {
						t.Fatalf("the name was read %d times, want once a round", reads)
					}
				})
			}
		}
	}
}

// changeStatNames makes every read of the stat file at suffix show next().
func changeStatNames(t *testing.T, suffix string, next func() string) {
	previous := procStatFile
	t.Cleanup(func() { procStatFile = previous })
	procStatFile = func(path string) ([]byte, error) {
		raw, err := previous(path)
		if err != nil || !strings.HasSuffix(path, suffix) {
			return raw, err
		}
		s := string(raw)
		return []byte(s[:strings.Index(s, "(")+1] + next() + s[strings.LastIndex(s, ")"):]), nil
	}
}

// A child the manager has just forked is called systemd until it starts its
// program. It is read again, and it no longer counts once it can be read.
func TestAForkedChildOfTheManagerIsReadAgain(t *testing.T) {
	for lane, refuses := range managerLanes() {
		t.Run(lane, func(t *testing.T) {
			f := newManagerFixture(t)
			readlink, readDir := tempProcReadlink, tempProcReadDir
			f.hidden(5000, 2804, "systemd", "/app.slice/x.service", 9000)
			child := filepath.Join(f.tree.dir, "5000")
			if err := os.Symlink("/", filepath.Join(child, "cwd")); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"environ", "maps"} {
				f.write("5000/"+name, "")
			}
			reads, refused := 0, tempProcReadlink
			tempProcReadlink = func(path string) (string, error) {
				if path == filepath.Join(child, "cwd") {
					if reads++; reads == 2 {
						// It has started its program. The proven two stay unreadable.
						tempProcReadlink, tempProcReadDir = readlink, readDir
						denyProcReads(t, f.denied[:2], f.denied[:2])
						return tempProcReadlink(path)
					}
				}
				return refused(path)
			}
			if why := refuses(context.Background(), f); why != "" || reads != 2 {
				t.Fatalf("refused after %d reads: %q", reads, why)
			}
		})
	}
}

// systemd since 256 records the start before it forks. Honey's record is 4.9 ms
// before the end of its clock tick, so a slower fork shows the next one.
func TestUserManagerMayStartATickAfterTheRecord(t *testing.T) {
	f := newManagerFixture(t)
	f.start(2804, "systemd", 2497)
	if why := f.scan(context.Background(), bbActivityOptions{}).complete(); why != "" {
		t.Fatal(why)
	}
	f.record.handoff = 0 // the record of an older systemd is made after the fork
	if why := f.scan(context.Background(), bbActivityOptions{}).complete(); !strings.Contains(why, "it started at 24970000 us after boot") {
		t.Fatalf("refusal %q", why)
	}
}

// One slow or failed call gets a second try. Two refuse, and an answer that is
// not accepted is not asked for again.
func TestSystemManagerIsAskedTwiceAtMost(t *testing.T) {
	run, limit := runSystemctl, userManagerAskTimeout
	t.Cleanup(func() { runSystemctl, userManagerAskTimeout = run, limit })
	userManagerAskTimeout = 20 * time.Millisecond
	const unit = "user@1000.service"
	slow := func(ctx context.Context) ([]byte, error) {
		<-ctx.Done()
		return []byte("MainPID=4\n"), nil // too late to count
	}
	fails := func(context.Context) ([]byte, error) { return nil, errors.New("exit status 1") }
	answers := func(context.Context) ([]byte, error) { return []byte("MainPID=4\n"), nil }
	for name, tc := range map[string]struct {
		tries []func(context.Context) ([]byte, error)
		want  string // of the error
	}{
		"at once":           {[]func(context.Context) ([]byte, error){answers}, ""},
		"slow, then":        {[]func(context.Context) ([]byte, error){slow, answers}, ""},
		"fails, then":       {[]func(context.Context) ([]byte, error){fails, answers}, ""},
		"slow twice":        {[]func(context.Context) ([]byte, error){slow, slow, answers}, "(tries: 2): context deadline exceeded"},
		"slow, then failed": {[]func(context.Context) ([]byte, error){slow, fails, answers}, "(tries: 2): exit status 1"},
	} {
		t.Run(name, func(t *testing.T) {
			n := 0
			runSystemctl = func(ctx context.Context, _, _ string) ([]byte, error) {
				n++
				return tc.tries[n-1](ctx)
			}
			out, err := systemManagerAnswer(context.Background(), unit, "MainPID")
			if tc.want == "" && (err != nil || out != "MainPID=4\n" || n != len(tc.tries)) {
				t.Fatalf("%q %v after %d tries", out, err, n)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || n != 2 || out != "") {
				t.Fatalf("%q %v after %d tries, want %q", out, err, n, tc.want)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	n := 0
	runSystemctl = func(context.Context, string, string) ([]byte, error) { n++; cancel(); return nil, errors.New("killed") }
	if _, err := systemManagerAnswer(ctx, unit, "MainPID"); err == nil || n != 1 {
		t.Fatalf("a cancelled run asked %d times: %v", n, err)
	}
}

// The clock that counts a suspend is ahead for good once the host has slept. A
// process that waits between the reads sees a difference too, so only a close
// read decides that there was no suspend, and only the read after it that there
// was one.
func TestProcClocksAgree(t *testing.T) {
	const us, ms = int64(time.Microsecond), int64(time.Millisecond)
	close, wait := [3]int64{0, us, 2 * us}, [3]int64{0, 5 * ms, 5*ms + us}
	for name, tc := range map[string]struct {
		tries [][3]int64 // the last one repeats
		want  string
		asks  int
	}{
		"never slept":                 {[][3]int64{close}, "", 1},
		"at the limit":                {[][3]int64{{0, ms, ms}}, "", 1},
		"preempted, then close":       {[][3]int64{wait, wait, close}, "", 3},
		"preempted at every try":      {[][3]int64{wait}, "never read close enough", procClockTries},
		"slept":                       {[][3]int64{{0, 60000 * ms, us}}, "suspended for at least 59.999999s", 1},
		"slept for a moment":          {[][3]int64{{0, ms + 2*us, us}}, "suspended for at least 1.001ms", 1},
		"slept, preempted at reading": {[][3]int64{{0, 9 * ms, 5 * ms}}, "suspended for at least 4ms", 1},
		"the clock went backwards":    {[][3]int64{{5, 0, 5}}, "never read close enough", procClockTries},
	} {
		t.Run(name, func(t *testing.T) {
			reads := 0
			setClock(t, func(id int32) (int64, error) {
				if want := []int32{unix.CLOCK_MONOTONIC, unix.CLOCK_BOOTTIME, unix.CLOCK_MONOTONIC}[reads%3]; id != want {
					t.Errorf("read %d is of clock %d, want %d", reads, id, want)
				}
				reads++
				return tc.tries[min((reads-1)/3, len(tc.tries)-1)][(reads-1)%3], nil
			})
			if got := errText(procClocksAgree()); (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
				t.Errorf("%q, want %q", got, tc.want)
			}
			if reads != 3*tc.asks {
				t.Errorf("%d reads, want %d", reads, 3*tc.asks)
			}
		})
	}
	for bad := 0; bad < 3; bad++ {
		reads := 0
		setClock(t, func(int32) (int64, error) {
			if reads++; reads == bad+1 {
				return 0, errors.New("no clock")
			}
			return 0, nil
		})
		if err := procClocksAgree(); err == nil {
			t.Errorf("an error at read %d passed", bad)
		}
	}
}

// A suspend after the first question leaves the second without an answer.
func TestASuspendDuringTheScanRefuses(t *testing.T) {
	for lane, refuses := range managerLanes() {
		t.Run(lane, func(t *testing.T) {
			f := newManagerFixture(t)
			f.onAsk = func(n int) { setClock(t, sleptFor(time.Minute)) }
			if why := refuses(context.Background(), f); !strings.Contains(why, "suspended for at least 1m0s") {
				t.Fatalf("refusal %q", why)
			}
		})
	}
}

// An SSH session may end during a scan. Its process then holds nothing.
func TestTailscaledsSSHProcessMayEndDuringTheScan(t *testing.T) {
	f := newManagerFixture(t)
	f.denied = append(f.denied, f.tree.addTailscaled(5000, f.uid, ""))
	denyProcReads(t, f.denied, f.denied)
	f.onAsk = func(n int) {
		if n == 2 {
			if err := os.RemoveAll(filepath.Join(f.tree.dir, "5000")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if why := f.scan(context.Background(), bbActivityOptions{OKComms: managerNames}).complete(); why != "" || f.asked != 2 {
		t.Fatalf("asked %d, refusal %q", f.asked, why)
	}
	// Without a list entry the name says nothing, proven or not.
	f = newManagerFixture(t)
	f.denied = append(f.denied, f.tree.addTailscaled(5000, f.uid, ""))
	denyProcReads(t, f.denied, f.denied)
	if why := f.scan(context.Background(), bbActivityOptions{}).complete(); !strings.Contains(why, "pid 5000 (tailscaled)") {
		t.Fatalf("refusal %q", why)
	}
}

// The start times of the sessions follow the same rules of whose a process is.
func TestSessionStartTimesReadEveryUID(t *testing.T) {
	f := newManagerFixture(t)
	previous := tempProcRoot
	tempProcRoot = f.tree.dir
	t.Cleanup(func() { tempProcRoot = previous })
	f.write("5000/cmdline", "claude\x00")
	for _, tc := range []struct {
		uids []int
		want int
	}{{[]int{f.uid, 0, 0, 0}, 1}, {[]int{0, 0, f.uid, 0}, 1}, {[]int{f.uid + 7, 0, 0, 0}, 0}} {
		addStatusProc(f.tree, 5000, 1, "claude", tc.uids...)
		f.start(5000, "claude", 9000)
		if got, err := nixSessionStartTimes([]string{"claude"}); err != nil || len(got) != tc.want {
			t.Errorf("uids %v: %v %v, want %d sessions", tc.uids, got, err, tc.want)
		}
	}
	f.write("5000/status", "Name:\tclaude\n")
	if _, err := nixSessionStartTimes([]string{"claude"}); err == nil {
		t.Error("a process with no owner passed")
	}
	f.tree.mountedAs("rw,hidepid=invisible")
	if _, err := nixSessionStartTimes([]string{"claude"}); err == nil || !strings.Contains(err.Error(), "hides processes") {
		t.Errorf("a /proc that hides processes passed: %v", err)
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
	// The same through a second mount of the root on this host.
	f.onDisk(root, "/mnt/again")
	f.write("net/unix", "Num RefCount Protocol Flags Type St Inode Path\n0: 2 0 10000 1 1 99 /mnt/again/used/s.sock\n")
	if a = f.scan(context.Background(), bbActivityOptions{Within: []string{root}}); a.complete() != "" || len(a.blockers(filepath.Join(root, "used"))) == 0 {
		t.Fatalf("second mount: refusal %q, held %v", a.complete(), a.held)
	}
	roots, err = temporaryRootActivityFromProc(context.Background(), f.tree.dir, []string{root}, t.TempDir(), nil, nil)
	if err != nil || roots[filepath.Join(root, "used")] == "" || roots[filepath.Join(root, "idle")] != "" {
		t.Fatalf("temp lane, second mount: %v %v", roots, err)
	}
}

func TestUserManagerPassesTheNixCwdRead(t *testing.T) {
	f := newManagerFixture(t)
	previous := tempProcRoot
	tempProcRoot = f.tree.dir
	t.Cleanup(func() { tempProcRoot = previous })
	if _, err := nixLiveCwds(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
	f.hidden(5000, 2804, "(sd-pam)", managerScope, 9000)
	if _, err := nixLiveCwds(context.Background(), nil, nil); err == nil || !strings.Contains(err.Error(), "5000") {
		t.Fatalf("a renamed service passed: %v", err)
	}
}

// The GC-root lane asks once for each root. A pass that could not read a process
// keeps every agent tree, also when that process is gone by the next root.
func TestAFailedNixCwdReadLastsForThePass(t *testing.T) {
	f := newManagerFixture(t)
	previous := tempProcRoot
	tempProcRoot = f.tree.dir
	t.Cleanup(func() { tempProcRoot = previous })
	f.hidden(5000, 2804, "sleeper", managerScope, 9000)
	pass := func() nixGCRootReaper {
		return (&NixPlugin{}).gcRootReaper(context.Background(), config.DefaultConfig())
	}
	reaper := pass()
	for look := 1; look <= 2; look++ {
		if _, err := reaper.liveCwds(); err == nil || !strings.Contains(err.Error(), "pid 5000 (sleeper)") {
			t.Fatalf("look %d: %v", look, err)
		}
		if err := os.RemoveAll(filepath.Join(f.tree.dir, "5000")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pass().liveCwds(); err != nil {
		t.Fatalf("the next pass: %v", err)
	}
}

// What tailscaled's process of a session may have bound shows in the kernel's
// table only, also where no user manager runs.
func TestTailscaledsBoundSocketHoldsItsTree(t *testing.T) {
	f := newManagerFixture(t)
	for _, pid := range []string{"2804", "2870"} {
		if err := os.RemoveAll(filepath.Join(f.tree.dir, pid)); err != nil {
			t.Fatal(err)
		}
	}
	f.denied = append(f.denied, f.tree.addTailscaled(5000, f.uid, ""))
	denyProcReads(t, f.denied, f.denied)
	root := resolvedOrSelf(t.TempDir())
	used := filepath.Join(root, "used")
	if err := os.Mkdir(used, 0o755); err != nil {
		t.Fatal(err)
	}
	f.write("net/unix", "Num RefCount Protocol Flags Type St Inode Path\n0: 2 0 10000 1 1 99 "+used+"/s.sock\n")
	a := f.scan(context.Background(), bbActivityOptions{Within: []string{root}, OKComms: managerNames})
	if a.complete() != "" || len(a.blockers(used)) == 0 {
		t.Fatalf("refusal %q, held %v", a.complete(), a.held)
	}
	roots, err := temporaryRootActivityFromProc(context.Background(), f.tree.dir, []string{root}, t.TempDir(), managerNames, nil)
	if err != nil || roots[used] == "" {
		t.Fatalf("temp lane: %v %v", roots, err)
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

// A user who logs in after the inventory brings a manager the inventory did not
// see. It gets the whole proof: the question before and after, and the sockets.
func TestUserManagerThatArrivesBeforeARemovalIsProven(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(f *managerFixture)
		want   string
		asked  int
	}{
		"proven": {func(*managerFixture) {}, "", 2},
		"the record changes during the look": {func(f *managerFixture) {
			f.onAsk = func(n int) {
				if n == 2 {
					f.record.handoff++
				}
			}
		}, "the system manager's record changed", 2},
		"no socket table": {func(f *managerFixture) {
			if err := os.Remove(filepath.Join(f.tree.dir, "net", "unix")); err != nil {
				f.t.Fatal(err)
			}
		}, "unix socket table unreadable", 2},
	} {
		t.Run(name, func(t *testing.T) {
			f := newManagerFixture(t)
			away := t.TempDir()
			for _, pid := range []string{"2804", "2870"} {
				if err := os.Rename(filepath.Join(f.tree.dir, pid), filepath.Join(away, pid)); err != nil {
					t.Fatal(err)
				}
			}
			a := f.scan(context.Background(), bbActivityOptions{})
			if why := a.complete(); why != "" || f.asked != 0 {
				t.Fatalf("asked %d, refusal %q", f.asked, why)
			}
			for _, pid := range []string{"2804", "2870"} {
				if err := os.Rename(filepath.Join(away, pid), filepath.Join(f.tree.dir, pid)); err != nil {
					t.Fatal(err)
				}
			}
			tc.change(f)
			why := a.arrived(context.Background(), "/none")
			if (why == "") != (tc.want == "") || !strings.Contains(why, tc.want) || f.asked != tc.asked {
				t.Fatalf("asked %d, arrived = %q, want %q", f.asked, why, tc.want)
			}
		})
	}
}

// The proof says who the manager is. What its mount namespace shows of the
// trees is a second question, and no answer to it refuses.
func TestProvenManagersMountTableMustBeReadable(t *testing.T) {
	f := newManagerFixture(t)
	root := resolvedOrSelf(t.TempDir())
	f.onDisk(root)
	opts := bbActivityOptions{Within: []string{root}}
	if why := f.scan(context.Background(), opts).complete(); why != "" {
		t.Fatal(why)
	}
	// A folder opens and refuses the read, for root as well.
	if err := os.Mkdir(filepath.Join(f.tree.dir, "2804", "mountinfo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if why := f.scan(context.Background(), opts).complete(); !strings.Contains(why, "pid 2804 mount table unreadable") {
		t.Fatalf("refusal %q", why)
	}
	if _, err := temporaryRootActivityFromProc(context.Background(), f.tree.dir, []string{root}, t.TempDir(), nil, nil); err == nil || !strings.Contains(err.Error(), "pid 2804") {
		t.Fatalf("temp lane: %v", err)
	}
}

func TestBazelBasesReapsPastTheProvenUserManagerOnly(t *testing.T) {
	// The last round is a host that slept, with a false helper that honey's list
	// names.
	for round, second := range []bool{false, true, true} {
		f := newManagerFixture(t)
		name := "sleep"
		if round == 2 {
			name = "(sd-pam)"
			setClock(t, sleptFor(time.Second))
		}
		if second {
			f.hidden(5000, 2804, name, managerScope, 9000)
		}
		b := newBBFixture(t)
		useFixtureProc(b, f.tree, f.uid)
		base := filepath.Join(b.root, "a", "out")
		bbMakeBase(t, base, 4096, 30*time.Hour)
		// The dry run says what the cycle after it does.
		plan := b.plugin.PlanCleanup(context.Background(), LevelWarning, b.cfg, bbDiscardLogger())
		if len(plan.Targets) != 1 || (plan.Targets[0].Action == "keep") != second || strings.Contains(strings.Join(plan.Warnings, " "), "pid 5000 ("+name+")") != second {
			t.Fatalf("second=%t: plan %+v, warnings %v", second, plan.Targets, plan.Warnings)
		}
		// A refused cycle counts nothing as eligible, in no mode.
		size := plan.Targets[0].Bytes
		counts := [2]int{1, 0}
		if second {
			size, counts = 0, [2]int{0, 1}
		}
		if plan.EstimatedBytesFreed != size || plan.Metadata["eligible"] != strconv.Itoa(counts[0]) {
			t.Fatalf("second=%t: dry run counts %d bytes, %s eligible", second, plan.EstimatedBytesFreed, plan.Metadata["eligible"])
		}
		b.cfg.BazelBases.Mode = config.BazelBasesModeReport
		if got := b.plugin.Cleanup(context.Background(), LevelWarning, b.cfg, bbDiscardLogger()); got.Error != nil || got.EstimatedBytesFreed != size {
			t.Fatalf("second=%t: report counts %d bytes, want %d (%v)", second, got.EstimatedBytesFreed, size, got.Error)
		}
		b.cfg.BazelBases.Mode = config.BazelBasesModeApply
		cycle := b.run()
		if cycle.Eligible != counts[0] || cycle.EligibleBytes != size || cycle.KeptOther != counts[1] {
			t.Fatalf("second=%t: %d eligible with %d bytes, %d kept", second, cycle.Eligible, cycle.EligibleBytes, cycle.KeptOther)
		}
		if bbExists(base) != second {
			t.Fatalf("second=%t: base exists %t, refusal %q", second, bbExists(base), cycle.Refusal)
		}
		if second && !strings.Contains(cycle.Refusal, "pid 5000 ("+name+")") {
			t.Fatalf("refusal %q", cycle.Refusal)
		}
		if !second && !strings.Contains(cycle.Rows[0].Reason, "nothing open in any process read, lock free, unread user manager pids [2804 2870]") {
			t.Fatalf("reason %q", cycle.Rows[0].Reason)
		}
	}
}

// goodUserManagerAnswer is what systemctl prints on honey.
const goodUserManagerAnswer = `MainPID=2804
NotifyAccess=main
UID=1000
ActiveState=active
ControlGroup=/user.slice/user-1000.slice/user@1000.service
ExecStart={ path=/usr/lib/systemd/systemd ; argv[]=/usr/lib/systemd/systemd --user ; ignore_errors=no ; pid=0 }
ExecMainStartTimestampMonotonic=24965106
ExecMainHandoffTimestampMonotonic=25010977
`

func TestParseUserManagerRecord(t *testing.T) {
	const good = goodUserManagerAnswer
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

// fakePart is one part of a program's path as procLstat shows it.
type fakePart struct {
	os.FileInfo
	uid  uint32
	mode os.FileMode
}

func (p fakePart) Mode() os.FileMode { return p.mode }
func (p fakePart) IsDir() bool       { return p.mode.IsDir() }
func (p fakePart) Sys() any          { return &syscall.Stat_t{Uid: p.uid} }

// setProgramParts makes every path one that only root can change, but for bad.
func setProgramParts(t *testing.T, programs []string, bad map[string]fakePart) {
	previous := procLstat
	t.Cleanup(func() { procLstat = previous })
	procLstat = func(path string) (os.FileInfo, error) {
		if part, ok := bad[path]; ok {
			return part, nil
		}
		if slices.Contains(programs, path) {
			return fakePart{mode: 0o755}, nil
		}
		return fakePart{mode: os.ModeDir | 0o755}, nil
	}
}

// Who can write the program, or a folder on the way to it, can answer for the
// system manager.
func TestOnlyRootMayChangeTheProgramOrItsFolders(t *testing.T) {
	const program = "/usr/lib/systemd/systemd"
	for name, tc := range map[string]struct {
		path string // "" accepts
		part fakePart
	}{
		"root's own":                   {},
		"a program of the user":        {program, fakePart{uid: 1000, mode: 0o755}},
		"a program its group writes":   {program, fakePart{mode: 0o775}},
		"a program others write":       {program, fakePart{mode: 0o757}},
		"a link":                       {program, fakePart{mode: os.ModeSymlink | 0o755}},
		"a folder for a program":       {program, fakePart{mode: os.ModeDir | 0o755}},
		"the folder is the user's":     {"/usr/lib/systemd", fakePart{uid: 1000, mode: os.ModeDir | 0o755}},
		"a group writes the folder":    {"/usr/lib/systemd", fakePart{mode: os.ModeDir | 0o775}},
		"others write a parent folder": {"/usr", fakePart{mode: os.ModeDir | os.ModeSticky | 0o777}},
		"a parent folder is a link":    {"/usr/lib", fakePart{mode: os.ModeSymlink | 0o755}},
		"others write the top folder":  {"/", fakePart{mode: os.ModeDir | 0o777}},
	} {
		t.Run(name, func(t *testing.T) {
			setProgramParts(t, []string{program}, map[string]fakePart{tc.path: tc.part})
			err := procRootOwnedProgram(program)
			if (err == nil) != (tc.path == "") || err != nil && !strings.HasPrefix(err.Error(), tc.path+" ") {
				t.Fatalf("%v, want one that names %q", err, tc.path)
			}
		})
	}
}

// Both questions go to a systemctl that only root can change, and the manager
// that the answer names is held to the same rule.
func TestEachQuestionChecksItsPrograms(t *testing.T) {
	const manager = "/usr/lib/systemd/systemd"
	run := runSystemctl
	t.Cleanup(func() { runSystemctl = run })
	asked := 0
	runSystemctl = func(_ context.Context, unit, _ string) ([]byte, error) {
		asked++
		if unit == "tailscaled.service" {
			return []byte("MainPID=2319\n"), nil
		}
		return []byte(goodUserManagerAnswer), nil
	}
	for bad, want := range map[string]struct {
		asked               int
		manager, tailscaled bool // is answered
	}{"": {2, true, true}, systemctlPath: {0, false, false}, manager: {2, false, true}} {
		asked = 0
		setProgramParts(t, []string{systemctlPath, manager}, map[string]fakePart{bad: {mode: 0o777}})
		rec, err := askSystemManager(context.Background(), 1000)
		if (err == nil) != want.manager || (rec.mainPID == 2804) != want.manager {
			t.Errorf("%q can be changed: the manager is %+v %v", bad, rec, err)
		}
		pid, err := askTailscaled(context.Background())
		if (err == nil) != want.tailscaled || (pid == 2319) != want.tailscaled {
			t.Errorf("%q can be changed: tailscaled is %d %v", bad, pid, err)
		}
		if asked != want.asked {
			t.Errorf("%q can be changed: asked %d times, want %d", bad, asked, want.asked)
		}
	}
	setProgramParts(t, []string{systemctlPath}, nil)
	for _, answer := range []string{"", "MainPID=0\n", "MainPID=1\n", "MainPID=x\n", "2319\n", "MainPID=2319\nMainPID=5\n"} {
		runSystemctl = func(context.Context, string, string) ([]byte, error) { return []byte(answer), nil }
		if pid, err := askTailscaled(context.Background()); err == nil {
			t.Errorf("answer %q: main process %d", answer, pid)
		}
	}
}

// startPrivileged starts a program of this host that takes other rights than its
// caller when it starts, with its working directory in dir. The program cannot
// go on: its output is a full pipe and its input never comes. It returns the
// process, or nil where the kernel does not refuse its links.
func startPrivileged(t *testing.T, program, dir string) *exec.Cmd {
	t.Helper()
	in, inEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outEnd, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// One page of room would let a short usage text through. Every call of
	// out.Fd makes the pipe block again.
	fd := int(out.Fd())
	if err := unix.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{4096, 1} {
		for err = nil; err == nil; {
			_, err = unix.Write(fd, make([]byte, size))
		}
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(program)
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = dir, in, out, out
	t.Cleanup(func() {
		for _, f := range []*os.File{in, inEnd, outEnd, out} {
			f.Close()
		}
	})
	if err := cmd.Start(); err != nil {
		return nil
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	proc := fmt.Sprintf("/proc/%d", cmd.Process.Pid)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		_, state := procCommState(proc)
		if state == "Z" || state == "" {
			return nil
		}
		if _, err := os.Readlink(proc + "/cwd"); state == "S" && errors.Is(err, os.ErrPermission) {
			return cmd
		}
	}
	return nil
}

// privilegedPrograms are the programs of this host that get rights from their
// file: by capabilities, which leave all four uids alone, or by the setuid bit.
// Without arguments each of these only prints how to use it.
func privilegedPrograms() (capable, setuid []string) {
	for _, name := range []string{"newuidmap", "newgidmap", "mtr-packet", "arping", "clockdiff", "fusermount3", "fusermount", "umount"} {
		for _, dir := range []string{"/usr/bin", "/usr/sbin"} {
			path := filepath.Join(dir, name)
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			if n, err := unix.Lgetxattr(path, "security.capability", nil); err == nil && n > 0 {
				capable = append(capable, path)
			}
			if st, ok := info.Sys().(*syscall.Stat_t); ok && info.Mode()&os.ModeSetuid != 0 && st.Uid == 0 {
				setuid = append(setuid, path)
			}
		}
	}
	return capable, setuid
}

// The kernel refuses the links of a program with file capabilities, as it does
// for a setuid one, but its uids are all this user's. Each lane looks at a real
// one through a /proc that shows it beside the proven manager.
func TestLiveProgramWithRightsFromItsFileRefuses(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads every process")
	}
	capable, setuid := privilegedPrograms()
	for kind, programs := range map[string][]string{"file capabilities": capable, "setuid": setuid} {
		t.Run(kind, func(t *testing.T) {
			dir := resolvedOrSelf(t.TempDir())
			var cmd *exec.Cmd
			for _, program := range programs {
				if cmd = startPrivileged(t, program, dir); cmd != nil {
					break
				}
			}
			if cmd == nil {
				t.Skipf("none of %d programs waits here with refused links", len(programs))
			}
			pid := cmd.Process.Pid
			st, _ := procReadStatus(fmt.Sprintf("/proc/%d", pid))
			t.Logf("%s, pid %d, uids %v", cmd.Path, pid, st.uids)
			if kind == "file capabilities" && !st.allUIDs(os.Getuid()) {
				t.Fatalf("%s has uids %v", cmd.Path, st.uids)
			}
			show := func(f *managerFixture) {
				if err := os.Symlink(fmt.Sprintf("/proc/%d", pid), filepath.Join(f.tree.dir, strconv.Itoa(pid))); err != nil {
					t.Fatal(err)
				}
			}
			for lane, refuses := range managerLanes() {
				t.Run(lane, func(t *testing.T) {
					f := newManagerFixture(t)
					show(f)
					if why := refuses(context.Background(), f); !strings.Contains(why, fmt.Sprintf("pid %d (%s)", pid, st.name)) {
						t.Fatalf("refusal %q", why)
					}
				})
			}
			t.Run("session start times", func(t *testing.T) {
				f := newManagerFixture(t)
				show(f)
				previous := tempProcRoot
				tempProcRoot = f.tree.dir
				t.Cleanup(func() { tempProcRoot = previous })
				if got, err := nixSessionStartTimes([]string{st.name}); err != nil || len(got) != 1 {
					t.Fatalf("%v %v, want the one process", got, err)
				}
			})
			t.Run("a base it works in", func(t *testing.T) {
				f, b := newManagerFixture(t), newBBFixture(t)
				show(f)
				useFixtureProc(b, f.tree, f.uid)
				base := filepath.Join(b.root, "a", "out")
				bbMakeBase(t, base, 4096, 30*time.Hour)
				if cycle := b.run(); !bbExists(base) || !strings.Contains(cycle.Refusal, fmt.Sprintf("pid %d (%s)", pid, st.name)) {
					t.Fatalf("base kept %t, refusal %q", bbExists(base), cycle.Refusal)
				}
			})
		})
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
// under its own name and under each name the proofs look for, which the scan's
// name list has as well. With
// TINYLAND_CLEANUP_LIVE_INIT_SCOPE=1 the sleeping process, which this test
// started, is also moved into the manager's real init.scope first.
func TestLiveSecondUnreadableProcessRefuses(t *testing.T) {
	rec := liveUserManager(t)
	previous := askUserManager
	askUserManager = askSystemManager
	previousTailscaled := askTailscaledPID
	askTailscaledPID = askTailscaled
	t.Cleanup(func() { askUserManager, askTailscaledPID = previous, previousTailscaled })
	setClock(t, hostClock)
	if err := procClocksAgree(); err != nil {
		t.Skip(err)
	}
	for _, name := range []string{"sleeper", procUserManagerName, procUserHelperName, procUserHelperListed, procTailscaledName} {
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
