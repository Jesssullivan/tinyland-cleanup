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
			reads := 0
			changeStatNames(t, "/5000/stat", func() string {
				if reads++; reads == 2 {
					// It has started its program. The proven two stay unreadable.
					tempProcReadlink, tempProcReadDir = readlink, readDir
					denyProcReads(t, f.denied[:2], f.denied[:2])
				}
				return "systemd"
			})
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
