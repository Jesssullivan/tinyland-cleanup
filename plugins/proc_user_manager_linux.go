//go:build linux

package plugins

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// proc_user_manager_linux.go proves which two unreadable processes are the
// systemd user manager of this uid and its (sd-pam) helper (TIN-7495).
//
// Why: the manager holds CAP_WAKE_ALARM, so the kernel refuses its cwd, root
// and descriptor links to every other process of the same user. The helper
// changed its uid and is not dumpable. Neither state ever ends, so an inventory
// that counts them as unreadable refuses for ever. Lab honey 2026-12-28.
//
// Nothing a process says about itself decides this. A process of the user can
// take any name, can turn itself unreadable, can be a child of the manager
// (every user service is) and can move itself into init.scope, whose
// cgroup.procs the user owns. The proof is the system manager's record of
// user@<uid>.service, which root's pid 1 keeps, compared with what the kernel
// says about the process.

const (
	// systemctlPath is where the question goes. PATH is never consulted.
	systemctlPath = "/usr/bin/systemctl"
	// userManagerAskTimeout bounds one question to the system manager.
	userManagerAskTimeout = 5 * time.Second
	// userManagerForkSlack is how long pid 1 may take between the fork of the
	// main process and its own record of the start.
	userManagerForkSlack = 10 * time.Second

	procUserManagerName = "systemd"
	procUserHelperName  = "(sd-pam)"
	// procUserHelperListed is how the lists also spell the helper. No process
	// of systemd has that name, so it never proves anything.
	procUserHelperListed = "sd-pam"
)

// errUserManagerUndecided marks a doubt that says nothing against the process:
// this host cannot make the comparison.
var errUserManagerUndecided = errors.New("not comparable on this host")

// userManagerRecord is what the system manager says about user@<uid>.service.
// The times are CLOCK_MONOTONIC microseconds. handoff is when the forked
// process was about to execute the manager.
type userManagerRecord struct {
	mainPID          int
	cgroup           string
	started, handoff uint64
}

// askUserManager is a variable for tests.
var askUserManager = askSystemManager

// askSystemManager asks pid 1 through systemctl on the system bus. The name
// org.freedesktop.systemd1 there belongs to root by bus policy. The program is
// an absolute path that only root can change, and it gets an environment of its
// own: no PATH, LD_*, DBUS_* or SYSTEMD_* variable of this process reaches it.
func askSystemManager(ctx context.Context, uid int) (userManagerRecord, error) {
	if err := procRootOwnedProgram(systemctlPath); err != nil {
		return userManagerRecord{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, userManagerAskTimeout)
	defer cancel()
	cmd := commandContext(ctx, systemctlPath, "--system", "--no-pager", "show",
		"--property=MainPID,NotifyAccess,UID,ActiveState,ControlGroup,ExecStart,ExecMainStartTimestampMonotonic,ExecMainHandoffTimestampMonotonic",
		fmt.Sprintf("user@%d.service", uid))
	cmd.Env = []string{"LC_ALL=C"}
	cmd.Dir = "/"
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return userManagerRecord{}, fmt.Errorf("the system manager did not answer: %w", ctx.Err())
	}
	if err != nil {
		return userManagerRecord{}, fmt.Errorf("the system manager did not answer: %w", err)
	}
	rec, program, err := parseUserManagerRecord(string(out), uid)
	if err != nil {
		return userManagerRecord{}, err
	}
	if err := procRootOwnedProgram(program); err != nil {
		return userManagerRecord{}, err
	}
	return rec, nil
}

// parseUserManagerRecord reads `systemctl show` output. Every property must be
// there exactly once, but for the handoff time, which systemd before 256 does
// not have; without it no helper is proven.
func parseUserManagerRecord(out string, uid int) (userManagerRecord, string, error) {
	var rec userManagerRecord
	props := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if _, twice := props[key]; !ok || twice {
			return rec, "", fmt.Errorf("the system manager's answer has an unexpected line %q", line)
		}
		props[key] = value
	}
	unit := fmt.Sprintf("user@%d.service", uid)
	if s := props["ActiveState"]; s != "active" && s != "reloading" {
		return rec, "", fmt.Errorf("the system manager says %s is %q", unit, s)
	}
	if props["UID"] != strconv.Itoa(uid) {
		return rec, "", fmt.Errorf("the system manager says %s runs as uid %q", unit, props["UID"])
	}
	// With any other value a process of the unit, which is every process of the
	// user's services, may tell the system manager another main pid.
	if a := props["NotifyAccess"]; a != "main" && a != "none" {
		return rec, "", fmt.Errorf("%s takes its main process from others (NotifyAccess %q)", unit, a)
	}
	pid, err := strconv.Atoi(props["MainPID"])
	if err != nil || pid <= 1 {
		return rec, "", fmt.Errorf("the system manager names no main process for %s", unit)
	}
	started, err := strconv.ParseUint(props["ExecMainStartTimestampMonotonic"], 10, 64)
	if err != nil || started == 0 {
		return rec, "", fmt.Errorf("the system manager gives no start time for %s", unit)
	}
	if v := props["ExecMainHandoffTimestampMonotonic"]; v != "" {
		if rec.handoff, err = strconv.ParseUint(v, 10, 64); err != nil {
			return rec, "", fmt.Errorf("the system manager gives handoff time %q for %s", v, unit)
		}
	}
	if !strings.HasPrefix(props["ControlGroup"], "/") {
		return rec, "", fmt.Errorf("the system manager names no control group for %s", unit)
	}
	program, ok := strings.CutPrefix(props["ExecStart"], "{ path=")
	program, _, sep := strings.Cut(program, " ; ")
	if !ok || !sep || filepath.Base(program) != procUserManagerName {
		return rec, "", fmt.Errorf("the system manager does not start systemd for %s", unit)
	}
	rec.mainPID, rec.started, rec.cgroup = pid, started, props["ControlGroup"]
	return rec, program, nil
}

// procRootOwnedProgram returns why someone other than root could have changed
// the program at path, or nil. No part of the path may be a link.
func procRootOwnedProgram(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("%s is no absolute path", path)
	}
	for p := path; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != 0 || info.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("%s can be changed by a user other than root", p)
		}
		if p == path && !info.Mode().IsRegular() || p != path && !info.IsDir() {
			return fmt.Errorf("%s is no regular file or folder", p)
		}
		if p == "/" {
			return nil
		}
	}
}

// procUserManager proves the two processes for one inventory. It asks the
// system manager only when a process with one of the two names cannot be read.
type procUserManager struct {
	ctx      context.Context
	procRoot string
	uid      int

	asked  bool
	record userManagerRecord
	err    error
	passed map[int]string // pid to its start time in clock ticks
	doubts map[int]error  // pid to why it is not proven
}

func newProcUserManager(ctx context.Context, procRoot string, uid int) *procUserManager {
	return &procUserManager{ctx: ctx, procRoot: procRoot, uid: uid, passed: map[int]string{}, doubts: map[int]error{}}
}

// passes reports whether the unreadable process in dir is the proven user
// manager or its helper. The caller must still ask settle after its scan.
func (m *procUserManager) passes(pid int, dir string) bool {
	switch comm, _ := procCommState(dir); comm {
	case procUserManagerName, procUserHelperName, procUserHelperListed:
	default:
		return false
	}
	if !m.asked {
		m.asked = true
		m.record, m.err = askUserManager(m.ctx, m.uid)
	}
	ticks, err := m.prove(pid)
	if err != nil {
		m.doubts[pid] = err
		return false
	}
	delete(m.doubts, pid)
	m.passed[pid] = ticks
	return true
}

// listed reports whether a name list passes the unreadable process in dir. An
// entry is a name that any process can take. So for the names of the manager
// and its helper an entry counts only where the proof cannot be made: the
// system manager gave no usable answer, or the times are not comparable. When
// its record says the process is neither of the two, the entry does not count.
func (m *procUserManager) listed(ok map[string]bool, comm string, pid int, dir string) bool {
	if !ok[comm] || m.passes(pid, dir) {
		return ok[comm]
	}
	doubt := m.doubts[pid]
	return doubt == nil || m.err != nil || errors.Is(doubt, errUserManagerUndecided)
}

// doubt explains a refusal of a process that has one of the names.
func (m *procUserManager) doubt(pid int) string {
	if why := m.doubts[pid]; why != nil {
		return "; not proven to be the user manager: " + why.Error()
	}
	return ""
}

// count is how many processes have passed.
func (m *procUserManager) count() int { return len(m.pids()) }

// pids lists the processes that have passed.
func (m *procUserManager) pids() []int {
	if m == nil {
		return nil
	}
	var out []int
	for pid := range m.passed {
		out = append(out, pid)
	}
	sort.Ints(out)
	return out
}

// settle repeats the question and the proof after a scan. It returns why the
// scan may have passed another process than the one it judged, or "".
func (m *procUserManager) settle() string {
	if len(m.passed) == 0 {
		return ""
	}
	before := m.record
	m.record, m.err = askUserManager(m.ctx, m.uid)
	if m.err == nil && m.record != before {
		m.err = errors.New("the system manager's record changed")
	}
	return m.unchanged()
}

// unchanged repeats the proof of each passed process with the record it has.
func (m *procUserManager) unchanged() string {
	for _, pid := range m.pids() {
		ticks, err := m.prove(pid)
		if err == nil && ticks != m.passed[pid] {
			err = errors.New("its start time changed")
		}
		if err != nil {
			return fmt.Sprintf("pid %d passed as the user manager and no longer does: %v", pid, err)
		}
	}
	return ""
}

// note says which processes passed and why, for the cycle's log line.
func (m *procUserManager) note() string {
	if len(m.passed) == 0 {
		return ""
	}
	parts := []string{}
	for _, pid := range m.pids() {
		if pid == m.record.mainPID {
			parts = append(parts, fmt.Sprintf("pid %d is the main process of user@%d.service in the system manager's record, start times agree before and after the scan", pid, m.uid))
		} else {
			parts = append(parts, fmt.Sprintf("pid %d is its (sd-pam) helper, forked before the manager ran, with no children", pid))
		}
	}
	return strings.Join(parts, "; ")
}

func (m *procUserManager) prove(pid int) (string, error) {
	switch {
	case m.err != nil:
		return "", m.err
	case pid == m.record.mainPID:
		return m.proveManager()
	}
	if comm, _ := procCommState(m.dir(pid)); comm == procUserManagerName {
		return "", fmt.Errorf("the main process of user@%d.service is pid %d", m.uid, m.record.mainPID)
	}
	return m.proveHelper(pid)
}

// proveManager: the main pid of the unit is a child of pid 1, runs as the user
// with all four uids, sits in the unit's init.scope and started when the system
// manager says it did. Pid 1 keeps the pid of a child it has not reaped, and a
// pid that was used again always has a later start.
func (m *procUserManager) proveManager() (string, error) {
	start, ticks, err := m.identity(m.record.mainPID, procUserManagerName, 1)
	if err != nil {
		return "", err
	}
	if start > m.record.started || m.record.started-start > uint64(userManagerForkSlack/time.Microsecond) {
		return "", procTimeDoubt("it started at %d us after boot, the system manager says %d", start, m.record.started)
	}
	return ticks, nil
}

// proveHelper: systemd forks (sd-pam) from the process that later becomes the
// manager, before that process executes the manager. So the helper is a child of
// the main pid that started no later than the handoff. A user service is also a
// child of the main pid and can take the name and the cgroup, but the manager
// starts it after the handoff. The helper starts nothing.
func (m *procUserManager) proveHelper(pid int) (string, error) {
	start, ticks, err := m.identity(pid, procUserHelperName, m.record.mainPID)
	if err != nil {
		return "", err
	}
	children, err := procHasChildren(m.dir(pid))
	if err != nil {
		return "", err
	}
	if children {
		return "", errors.New("it has children")
	}
	if _, err := m.proveManager(); err != nil {
		return "", fmt.Errorf("the main process, pid %d: %w", m.record.mainPID, err)
	}
	if m.record.handoff == 0 {
		return "", fmt.Errorf("the system manager gives no handoff time to compare its start with: %w", errUserManagerUndecided)
	}
	if start > m.record.handoff {
		return "", procTimeDoubt("it started at %d us after boot, after the manager took over at %d", start, m.record.handoff)
	}
	return ticks, nil
}

// procSuspended reports whether this host has slept since boot, which sets the
// kernel's start times and the system manager's apart. Tests replace it.
var procSuspended = func() bool {
	var boot, mono unix.Timespec
	if unix.ClockGettime(unix.CLOCK_BOOTTIME, &boot) != nil || unix.ClockGettime(unix.CLOCK_MONOTONIC, &mono) != nil {
		return false
	}
	return boot.Nano()-mono.Nano() > int64(time.Second)
}

// procTimeDoubt is a start time that does not fit the record. On a host that
// has slept that says nothing against the process.
func procTimeDoubt(format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	if procSuspended() {
		return fmt.Errorf("%w; this host has been suspended: %w", err, errUserManagerUndecided)
	}
	return err
}

func (m *procUserManager) dir(pid int) string {
	return filepath.Join(m.procRoot, strconv.Itoa(pid))
}

// identity checks what both processes share and returns the start time in
// microseconds after boot, rounded down to a clock tick, and in ticks.
//
// The kernel counts it on the clock that runs through a suspend, the system
// manager on the one that does not. A manager that started after a suspend
// therefore fails, which keeps everything.
func (m *procUserManager) identity(pid int, name string, parent int) (uint64, string, error) {
	d := m.dir(pid)
	st, ok := procReadStatus(d)
	if !ok {
		return 0, "", errors.New("its status is unreadable")
	}
	if st.name != name {
		return 0, "", fmt.Errorf("its name is %q, not %q", st.name, name)
	}
	if st.ppid != parent {
		return 0, "", fmt.Errorf("its parent is pid %d, not %d", st.ppid, parent)
	}
	if !st.allUIDs(m.uid) {
		return 0, "", fmt.Errorf("its uids are %v", st.uids)
	}
	raw, err := os.ReadFile(filepath.Join(d, "cgroup"))
	if err != nil {
		return 0, "", err
	}
	if string(raw) != "0::"+m.record.cgroup+"/init.scope\n" {
		return 0, "", fmt.Errorf("its control group is not %s/init.scope", m.record.cgroup)
	}
	ticks := procStartTicks(d)
	n, err := strconv.ParseUint(ticks, 10, 64)
	if err != nil {
		return 0, "", errors.New("its start time is unreadable")
	}
	return n * (1000000 / procClockTicks), ticks, nil
}

// procHasChildren reads the child lists of every thread of the process in dir.
func procHasChildren(dir string) (bool, error) {
	tasks, err := os.ReadDir(filepath.Join(dir, "task"))
	if err != nil {
		return false, err
	}
	if len(tasks) == 0 {
		return false, errors.New("it lists no threads")
	}
	for _, t := range tasks {
		raw, err := os.ReadFile(filepath.Join(dir, "task", t.Name(), "children"))
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(string(raw)) != "" {
			return true, nil
		}
	}
	return false, nil
}
