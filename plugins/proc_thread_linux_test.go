//go:build linux

package plugins

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// deadLeaderEnv makes this test binary a process whose first thread has ended:
// it works in the folder the variable names, with a file open there.
const deadLeaderEnv = "TINYLAND_CLEANUP_TEST_DEAD_LEADER"

// init functions run on the first thread, so it is the one that ends here.
func init() {
	dir := os.Getenv(deadLeaderEnv)
	if dir == "" {
		return
	}
	if err := os.Chdir(dir); err != nil {
		os.Exit(2)
	}
	held, err := os.Create(filepath.Join(dir, "held"))
	if err != nil {
		os.Exit(3)
	}
	go func() {
		for i := 0; i < 1000; i++ {
			if _, state := procCommState("/proc/self"); state == "Z" {
				os.Stdout.WriteString("ready\n")
				time.Sleep(10 * time.Minute)
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		held.Close()
		os.Exit(0)
	}()
	syscall.Syscall(syscall.SYS_EXIT, 0, 0, 0)
}

// procView is a /proc that shows this host's real process pid only.
func procView(t *testing.T, pid int) string {
	t.Helper()
	dir := t.TempDir()
	for link, target := range map[string]string{"self": "self", "net": "net", strconv.Itoa(pid): strconv.Itoa(pid)} {
		if err := os.Symlink("/proc/"+target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// The live test: a real program whose first thread has ended while another
// works in an old output base with a file open there. The kernel shows it as a
// zombie. Every lane refuses for as long as it runs, and the base goes once it
// is a true zombie, which is the same process before its parent asks for it.
func TestLiveProgramWhoseFirstThreadEnded(t *testing.T) {
	procRoundDelayForTest(t)
	b := newBBFixture(t)
	base := filepath.Join(b.root, "a", "out")
	bbMakeBase(t, base, 4096, 30*time.Hour)
	cmd := &exec.Cmd{Path: os.Args[0], Args: []string{"claude"}, Env: append(os.Environ(), deadLeaderEnv+"="+base)}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("the program did not become ready: %q %v", line, err)
	}
	bbAge(t, base, 30*time.Hour)
	pid := cmd.Process.Pid
	view := procView(t, pid)
	b.plugin.env.activity = func(ctx context.Context, opts bbActivityOptions) *bbActivity {
		return bbScanProc(ctx, view, os.Getpid(), os.Getuid(), opts)
	}
	previous := tempProcRoot
	tempProcRoot = view
	t.Cleanup(func() { tempProcRoot = previous })
	lanes := map[string]func() string{
		"bazel_bases": func() string {
			return bbScanProc(context.Background(), view, os.Getpid(), os.Getuid(), bbActivityOptions{}).complete()
		},
		"retention": func() string {
			return bbScanProc(context.Background(), view, os.Getpid(), os.Getuid(), bbActivityOptions{EnvVars: retentionEnvVars, SSHDSessionSockets: true, Within: []string{b.root}}).complete()
		},
		"dev_artifacts temp": func() string {
			_, err := temporaryRootActivityFromProc(context.Background(), view, []string{b.root}, "/home/x", nil, nil)
			return errText(err)
		},
		"nix GC roots": func() string {
			_, err := nixLiveCwds(context.Background(), nil, nil)
			return errText(err)
		},
	}
	who := regexp.MustCompile(fmt.Sprintf(`pid %d \(.*its first thread has ended and thread \d+ still runs`, pid))
	for lane, refuses := range lanes {
		why := refuses()
		t.Logf("%s: %s", lane, why)
		if !who.MatchString(why) {
			t.Errorf("%s: refusal %q does not name the process and the reason", lane, why)
		}
	}
	if cycle := b.run(); !bbExists(base) || !who.MatchString(cycle.Refusal) {
		t.Fatalf("base exists %t, refusal %q", bbExists(base), cycle.Refusal)
	}
	// Its command line is that of the thread that runs.
	if argv, err := nixProcessArgv(pid); err != nil || !slices.Equal(argv, []string{"claude"}) {
		t.Errorf("argv %q %v", argv, err)
	}
	if starts, err := nixSessionStartTimes([]string{"claude"}); err != nil || len(starts) != 1 {
		t.Errorf("sessions %v %v", starts, err)
	}
	if _, err := nixProcessPSArgs(context.Background(), pid); !errors.Is(err, errNixPSArgsUnavailable) {
		t.Errorf("ps: %v", err)
	}
	if !bazelProcessPIDIsActive(pid) {
		t.Error("the Bazel plugin takes it for dead")
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join("/proc", strconv.Itoa(pid))
	for i := 0; ; i++ {
		if st, err := procReadThreadStat(dir); err == nil && st.ended() && st.threads == 1 {
			break
		}
		if i == 1000 {
			t.Fatal("the killed program is no true zombie")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for lane, refuses := range lanes {
		if why := refuses(); why != "" {
			t.Errorf("%s: a true zombie refuses: %s", lane, why)
		}
	}
	if _, err := nixProcessPSArgs(context.Background(), pid); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ps of a true zombie: %v", err)
	}
	if bazelProcessPIDIsActive(pid) {
		t.Error("the Bazel plugin takes a true zombie for a live process")
	}
	if cycle := b.run(); bbExists(base) || cycle.Refusal != "" {
		t.Fatalf("base exists %t, refusal %q", bbExists(base), cycle.Refusal)
	}
}

// ended makes pid 6000 a process whose first thread has ended, with these other
// threads by state and this count of threads in its stat file.
func (f *managerFixture) ended(count int, threads map[int]string) string {
	f.t.Helper()
	d := addStatusProc(f.tree, 6000, 2804, "python3", f.uid)
	f.write("6000/environ", "")
	f.thread("6000", "Z", count)
	f.thread("6000/task/6000", "Z", count)
	for tid, state := range threads {
		f.thread(fmt.Sprintf("6000/task/%d", tid), state, count)
	}
	return d
}

func (f *managerFixture) thread(name, state string, count int) {
	f.write(name+"/stat", fmt.Sprintf("6000 (python3) %s 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 %d 0 9000 0 0\n", state, count))
}

// Every lane, with the process as its own user sees it (no cwd, descriptors
// refused) and as root does (no cwd, no descriptors, no environment).
func TestZombieIsSettledOnlyWithNoThreadLeft(t *testing.T) {
	const alive = "its first thread has ended and thread 6001 still runs"
	const changed = "its first thread has ended and its other threads changed while they were read"
	// onTask runs act before the nth listing of the threads.
	onTask := func(f *managerFixture, act func(n int) error) {
		readDir, n := tempProcReadDir, 0
		f.t.Cleanup(func() { tempProcReadDir = readDir })
		tempProcReadDir = func(path string) ([]os.DirEntry, error) {
			if filepath.Base(path) == "task" && filepath.Base(filepath.Dir(path)) == "6000" {
				n++
				if err := act(n); err != nil {
					return nil, err
				}
			}
			return readDir(path)
		}
	}
	onStat := func(f *managerFixture, suffix string, act func() error) {
		readFile := procStatFile
		f.t.Cleanup(func() { procStatFile = readFile })
		procStatFile = func(path string) ([]byte, error) {
			if strings.HasSuffix(path, suffix) {
				if err := act(); err != nil {
					return nil, err
				}
			}
			return readFile(path)
		}
	}
	remove := func(f *managerFixture, name string) {
		if err := os.RemoveAll(filepath.Join(f.tree.dir, name)); err != nil {
			f.t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		set  func(f *managerFixture)
		want string // "" passes
	}{
		"a true zombie":           {func(f *managerFixture) { f.ended(1, nil) }, ""},
		"a process that is gone":  {func(f *managerFixture) { f.ended(1, nil); remove(f, "6000/task") }, ""},
		"every thread has ended":  {func(f *managerFixture) { f.ended(3, map[int]string{6001: "Z", 6002: "X"}) }, ""},
		"another thread sleeps":   {func(f *managerFixture) { f.ended(2, map[int]string{6001: "S"}) }, alive},
		"another thread runs":     {func(f *managerFixture) { f.ended(2, map[int]string{6001: "R"}) }, alive},
		"one of several is alive": {func(f *managerFixture) { f.ended(4, map[int]string{6001: "D", 6002: "Z", 6003: "Z"}) }, alive},
		"the task folder is refused": {func(f *managerFixture) {
			f.ended(2, map[int]string{6001: "S"})
			onTask(f, func(int) error { return &fs.PathError{Op: "open", Path: "task", Err: fs.ErrPermission} })
		}, "its first thread has ended and its threads cannot be listed: open task: permission denied"},
		"the state of a thread is refused": {func(f *managerFixture) {
			f.ended(2, map[int]string{6001: "S"})
			onStat(f, "6000/task/6001/stat", func() error { return fs.ErrPermission })
		}, "its first thread has ended and the state of thread 6001 cannot be read: permission denied"},
		"a thread with a stat file that says nothing": {func(f *managerFixture) {
			f.ended(2, map[int]string{6001: "S"})
			f.write("6000/task/6001/stat", "")
		}, "the state of thread 6001 cannot be read"},
		"the last thread ends during the read": {func(f *managerFixture) {
			f.ended(2, map[int]string{6001: "S"})
			onStat(f, "6000/task/6001/stat", func() error {
				remove(f, "6000/task/6001")
				f.thread("6000", "Z", 1)
				return nil
			})
		}, ""},
		"a thread starts another and ends during the read": {func(f *managerFixture) {
			f.ended(2, map[int]string{6005: "S"})
			onStat(f, "6000/task/6005/stat", func() error {
				remove(f, "6000/task/6005")
				f.thread("6000/task/6001", "S", 2)
				return nil
			})
		}, alive},
		"the kernel cuts the listing short": {func(f *managerFixture) { f.ended(2, nil) }, changed},
		"the kernel cuts one listing short": {func(f *managerFixture) {
			f.ended(2, nil)
			onTask(f, func(n int) error {
				if n == 2 {
					f.thread("6000/task/6001", "S", 2)
				}
				return nil
			})
		}, alive},
	} {
		for view, refused := range map[string]bool{"its user": true, "root": false} {
			t.Run(name+", seen by "+view, func(t *testing.T) {
				for lane, refuses := range managerLanes() {
					t.Run(lane, func(t *testing.T) {
						f := newManagerFixture(t)
						tc.set(f)
						if refused {
							denyProcReads(t, nil, []string{filepath.Join(f.tree.dir, "6000")})
						}
						why := refuses(context.Background(), f)
						if (why == "") != (tc.want == "") || !strings.Contains(why, tc.want) {
							t.Fatalf("refusal %q, want %q", why, tc.want)
						}
						if tc.want != "" && !strings.Contains(why, "pid 6000 (python3)") {
							t.Fatalf("refusal %q does not name the process", why)
						}
					})
				}
			})
		}
	}
}

// The first thread can end after its cwd was read. Its descriptors are then gone
// one by one, as closed files are, and what was read is a part.
func TestFirstThreadThatEndsDuringTheReadRefuses(t *testing.T) {
	for lane, refuses := range managerLanes() {
		if lane == "nix GC roots" {
			continue // reads one link
		}
		for _, still := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, another thread runs %t", lane, still), func(t *testing.T) {
				f := newManagerFixture(t)
				d := f.ended(1, nil)
				f.thread("6000", "S", 1)
				if err := os.Symlink("/", filepath.Join(d, "cwd")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("/srv/x", filepath.Join(d, "fd", "3")); err != nil {
					t.Fatal(err)
				}
				readlink := tempProcReadlink
				t.Cleanup(func() { tempProcReadlink = readlink })
				tempProcReadlink = func(path string) (string, error) {
					if path != filepath.Join(d, "fd", "3") {
						return readlink(path)
					}
					f.thread("6000", "Z", 1)
					if still {
						f.thread("6000", "Z", 2)
						f.thread("6000/task/6001", "S", 2)
					}
					return "", fs.ErrNotExist
				}
				if why := refuses(context.Background(), f); (why != "") != still || still && !strings.Contains(why, "pid 6000") {
					t.Fatalf("refusal %q", why)
				}
			})
		}
	}
}

// It can also end after its descriptors were read, before its environment and its
// mappings are. The scan asks once more when it is done with the process.
func TestFirstThreadThatEndsAfterItsFilesWereReadRefuses(t *testing.T) {
	for lane, refuses := range managerLanes() {
		if lane == "nix GC roots" || lane == "dev_artifacts temp" {
			continue // they read no mappings
		}
		t.Run(lane, func(t *testing.T) {
			// scan ends the first thread after the read of its state with this
			// number, 0 for never, and returns how often the state was read.
			scan := func(end int) (reads int, why string) {
				f := newManagerFixture(t)
				d := f.ended(1, nil)
				f.thread("6000", "S", 1)
				if err := os.Symlink("/srv/x", filepath.Join(d, "cwd")); err != nil {
					t.Fatal(err)
				}
				readFile := procStatFile
				defer func() { procStatFile = readFile }()
				procStatFile = func(path string) ([]byte, error) {
					raw, err := readFile(path)
					if path == filepath.Join(d, "stat") {
						if reads++; reads == end {
							f.thread("6000", "Z", 2)
							f.thread("6000/task/6001", "S", 2)
						}
					}
					return raw, err
				}
				why = refuses(context.Background(), f)
				return reads, why
			}
			reads, why := scan(0)
			if reads < 2 || why != "" {
				t.Fatalf("state read %d times, refusal %q", reads, why)
			}
			if _, why = scan(reads - 1); !strings.Contains(why, "pid 6000") {
				t.Fatalf("refusal %q", why)
			}
		})
	}
}

// A container's first thread leaves its mount namespace when it ends. The
// folder that another thread of it has mounted stays held, for any user.
func TestContainerIsReadThroughAThreadThatRuns(t *testing.T) {
	f := newPodFixture(t)
	if err := os.RemoveAll(f.dir); err != nil {
		t.Fatal(err)
	}
	f.container(os.Geteuid()+1, "", "", "")
	stat := "(nginx) %s 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 2 0 9000 0 0\n"
	f.write("6161/stat", "6161 "+fmt.Sprintf(stat, "Z"))
	f.write("6161/task/6161/stat", "6161 "+fmt.Sprintf(stat, "Z"))
	f.write("6161/task/6162/stat", "6162 "+fmt.Sprintf(stat, "S"))
	f.write("6161/task/6162/mountinfo", "700 1 0:70 / / rw - tmpfs tmpfs rw\n"+f.disk("701", f.tree+"/a", "/data"))
	a := f.scan()
	held, err := temporaryRootActivityFromProc(context.Background(), f.proc, []string{f.tree}, "/home/x", nil, nil)
	if why := a.complete(); why != "" || err != nil {
		t.Fatalf("incomplete: %s, %v", why, err)
	}
	path := filepath.Join(f.tree, "a")
	if len(a.blockers(path)) == 0 || held[path] == "" {
		t.Fatalf("blockers %v, temp lane %v", a.blockers(path), held)
	}
}

// The refusal of a lane shows the first few reasons, some lanes only one. The
// failed proof of the manager or its helper comes first in each of them, before
// processes with lower pids.
func TestManagersRefusalComesFirst(t *testing.T) {
	first := regexp.MustCompile(`pid \d+`)
	second := func(act func(f *managerFixture)) func(f *managerFixture) {
		return func(f *managerFixture) {
			f.onAsk = func(n int) {
				if n == 2 {
					act(f)
				}
			}
		}
	}
	for name, tc := range map[string]struct {
		change    func(f *managerFixture)
		want, why string
	}{
		"no answer":           {func(f *managerFixture) { f.err = errors.New("no answer in time") }, "pid 2804", "no answer in time"},
		"the manager":         {func(f *managerFixture) { f.start(2804, "systemd", 2600) }, "pid 2804", "not proven to be the user manager"},
		"the helper":          {func(f *managerFixture) { f.write("2870/task/2870/children", "6000 ") }, "pid 2870", "it has children"},
		"no answer after it":  {second(func(f *managerFixture) { f.err = errors.New("no answer in time") }), "pid 2804", "no longer does"},
		"the helper after it": {second(func(f *managerFixture) { f.start(2870, "(sd-pam)", 2502) }), "pid 2870", "no longer does"},
		"a second helper":     {func(f *managerFixture) { f.hidden(400, 2804, "(sd-pam)", managerScope, 2501) }, "pid 400", "both fit the user manager's one (sd-pam) helper"},
		"beside a false manager": {func(f *managerFixture) {
			f.start(2804, "systemd", 2600)
			f.hidden(400, 1, "systemd", managerScope, 9000)
		}, "pid 2804", "not proven to be the user manager"},
	} {
		t.Run(name, func(t *testing.T) {
			for lane, refuses := range managerLanes() {
				t.Run(lane, func(t *testing.T) {
					f := newManagerFixture(t)
					for _, pid := range []int{100, 200, 300} {
						f.hidden(pid, 2804, "sleeper", "/app.slice/x.service", 9000)
					}
					// It refuses with a proof of its own, which is not the manager's.
					f.hidden(150, 2804, "tailscaled", "/app.slice/x.service", 9000)
					tc.change(f)
					scope := NewRunScope("lane", time.Time{}, 0, 0)
					why := refuses(WithRunScope(context.Background(), scope), f)
					if first.FindString(why) != tc.want || !strings.Contains(strings.SplitN(why, "pid 100", 2)[0], tc.why) {
						t.Errorf("refusal %q, want %s with %q first", why, tc.want, tc.why)
					}
				})
			}
		})
	}
}

// A scan that runs out of time while it asks about the manager has no result.
// Its refusal says that the manager was not proven, and then why it ended.
func TestManagersRefusalComesFirstWhenTheScanEnds(t *testing.T) {
	for lane, refuses := range managerLanes() {
		t.Run(lane, func(t *testing.T) {
			f := newManagerFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.err = errors.New("no answer in time")
			f.onAsk = func(int) { cancel() }
			why := refuses(ctx, f)
			at, end := strings.Index(why, "pid 2804 not proven to be the user manager: no answer in time"), max(strings.Index(why, "interrupted"), strings.Index(why, "canceled"))
			if at < 0 || end < at {
				t.Fatalf("refusal %q", why)
			}
		})
	}
}

// The look at arrived processes right before a removal orders its reasons too.
func TestManagersRefusalComesFirstBeforeARemoval(t *testing.T) {
	f := newManagerFixture(t)
	a := f.scan(context.Background(), bbActivityOptions{})
	if why := a.complete(); why != "" {
		t.Fatal(why)
	}
	for _, pid := range []int{100, 200, 300} {
		f.hidden(pid, 2804, "sleeper", "/app.slice/x.service", 9000)
	}
	f.start(2804, "systemd", 2495)
	if why := a.arrived(context.Background(), "/none"); !strings.HasPrefix(why, "activity inventory incomplete: pid 2804 passed as the user manager and no longer does") {
		t.Fatalf("arrived = %q", why)
	}
}
