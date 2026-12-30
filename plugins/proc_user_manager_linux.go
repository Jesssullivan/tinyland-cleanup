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
//
// The same holds for the names of SSH session processes on lab's lists. For
// tailscaled the kernel's chain of parents up to the main process of
// tailscaled.service proves it, and its command line that it runs a shell or a
// command. For sshd-session and sshd see procIsSSHDSessionChild.

const (
	// systemctlPath is where the question goes. PATH is never consulted.
	systemctlPath = "/usr/bin/systemctl"
	// userManagerAskTries is how often a question without an answer is asked. A
	// call takes up to 0.2 s on sting at load 150, so one that runs out of time
	// is an accident and two are a refusal.
	userManagerAskTries = 2
	// procClockFit is how far the clock that counts a suspend may be ahead of the
	// one that does not on a host that never slept, and procClockTries is how
	// often the two are compared. A read takes under 2 us on lab's hosts, so only
	// a preempted try is over the limit.
	procClockFit   = int64(time.Millisecond)
	procClockTries = 10
	// procTailscaledDepth bounds the walk to the main process of
	// tailscaled.service. Tailscale 1.94 and 1.102 start the SSH process from
	// it, 1.104 from a root process between the two.
	procTailscaledDepth = 4
	// userManagerForkSlack is how long pid 1 may take between the fork of the
	// main process and its own record of the start.
	userManagerForkSlack = 10 * time.Second
)

// userManagerAskTimeout bounds one try. Tests shorten it.
var userManagerAskTimeout = 5 * time.Second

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
// an absolute path that only root can change.
func askSystemManager(ctx context.Context, uid int) (userManagerRecord, error) {
	if err := procRootOwnedProgram(systemctlPath); err != nil {
		return userManagerRecord{}, err
	}
	out, err := systemManagerAnswer(ctx, fmt.Sprintf("user@%d.service", uid),
		"MainPID,NotifyAccess,UID,ActiveState,ControlGroup,ExecStart,ExecMainStartTimestampMonotonic,ExecMainHandoffTimestampMonotonic")
	if err != nil {
		return userManagerRecord{}, err
	}
	rec, program, err := parseUserManagerRecord(out, uid)
	if err != nil {
		return userManagerRecord{}, err
	}
	if err := procRootOwnedProgram(program); err != nil {
		return userManagerRecord{}, err
	}
	return rec, nil
}

// askTailscaledPID asks the system manager for the main process of
// tailscaled.service. It is a variable for tests.
var askTailscaledPID = askTailscaled

func askTailscaled(ctx context.Context) (int, error) {
	if err := procRootOwnedProgram(systemctlPath); err != nil {
		return 0, err
	}
	out, err := systemManagerAnswer(ctx, "tailscaled.service", "MainPID")
	if err != nil {
		return 0, err
	}
	value, ok := strings.CutPrefix(strings.TrimSpace(out), "MainPID=")
	pid, err := strconv.Atoi(value)
	if !ok || err != nil || pid <= 1 {
		return 0, errors.New("the system manager names no main process for tailscaled.service")
	}
	return pid, nil
}

// systemManagerAnswer asks again when a try gets no answer. An answer that is
// not accepted is not asked for again.
func systemManagerAnswer(ctx context.Context, unit, properties string) (string, error) {
	for try := 1; ; try++ {
		tryCtx, cancel := context.WithTimeout(ctx, userManagerAskTimeout)
		out, err := runSystemctl(tryCtx, unit, properties)
		if tryCtx.Err() != nil {
			err = tryCtx.Err()
		}
		cancel()
		if err == nil {
			return string(out), nil
		}
		if try == userManagerAskTries || ctx.Err() != nil {
			return "", fmt.Errorf("the system manager did not answer (tries: %d): %w", try, err)
		}
	}
}

// runSystemctl runs one question. It gets an environment of its own: no PATH,
// LD_*, DBUS_* or SYSTEMD_* variable of this process reaches it. Tests replace
// it.
var runSystemctl = func(ctx context.Context, unit, properties string) ([]byte, error) {
	cmd := commandContext(ctx, systemctlPath, "--system", "--no-pager", "show", "--property="+properties, unit)
	cmd.Env = []string{"LC_ALL=C"}
	cmd.Dir = "/"
	cmd.WaitDelay = time.Second
	return cmd.Output()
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

// procLstat reads the owner and mode of one part of a program's path. Tests
// replace it, because only root can make a file that root owns.
var procLstat = os.Lstat

// procRootOwnedProgram returns why someone other than root could have changed
// the program at path, or nil. No part of the path may be a link.
func procRootOwnedProgram(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("%s is no absolute path", path)
	}
	for p := path; ; p = filepath.Dir(p) {
		info, err := procLstat(p)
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

// procUserManager proves the two processes, and tailscaled's SSH processes, for
// one inventory. It asks the system manager only when a process with one of the
// names cannot be read. No name list passes such a process by itself
// (procOKComms, lists), so without the proof the inventory is incomplete.
type procUserManager struct {
	ctx      context.Context
	procRoot string
	uid      int

	asked  bool
	record userManagerRecord
	err    error
	passed map[int]procPassed
	doubts map[int]string // pid to why it is not proven

	// The same for tailscaled: whether it was asked for and its main pid.
	tailscaledAsked bool
	tailscaledPID   int
	tailscaledErr   error
	// sessions are the listed SSH session processes that passed.
	sessions map[int]procPassed
}

// procPassed is what a process passed as.
type procPassed struct {
	name  string
	ticks string // its start time in clock ticks
}

func newProcUserManager(ctx context.Context, procRoot string, uid int) *procUserManager {
	return &procUserManager{ctx: ctx, procRoot: procRoot, uid: uid, passed: map[int]procPassed{}, doubts: map[int]string{}, sessions: map[int]procPassed{}}
}

// procManagerDoubt begins the reason why a process with one of the manager's
// names is not proven.
const procManagerDoubt = "not proven to be the user manager: "

// passes reports whether the unreadable process pid is the proven user manager
// or its helper. comm is the one name the caller read and decides on. A process
// that has another name by the time of the proof does not pass, and the next
// round reads it again. The caller must still ask settle after its scan.
func (m *procUserManager) passes(pid int, comm string) bool {
	if !procUserManagerNames[comm] {
		return false
	}
	if !m.asked {
		m.asked = true
		m.ask()
	}
	ticks, err := m.prove(pid, comm)
	if err != nil {
		m.doubts[pid] = procManagerDoubt + err.Error()
		return false
	}
	m.passed[pid] = procPassed{comm, ticks}
	return true
}

// ask reads the system manager's record. Its times and the kernel's are
// comparable only on a host that never slept, so a suspend, also one since the
// last question, leaves no record to prove anything with.
func (m *procUserManager) ask() {
	m.record = userManagerRecord{}
	if m.err = procClocksAgree(); m.err == nil {
		m.record, m.err = askUserManager(m.ctx, m.uid)
	}
}

// lists reports whether the name list okComms passes the unreadable process pid,
// whose name the caller read as comm. Any process can take a listed name, so the
// names of SSH session processes pass on their proof only. tailscaled must also
// run a shell or a command, because it can serve files itself. The caller must
// still ask settle after its scan.
func (m *procUserManager) lists(okComms map[string]bool, pid int, comm string) bool {
	delete(m.doubts, pid)
	if !okComms[comm] || comm != procTailscaledName && !procSSHDComms[comm] {
		return okComms[comm]
	}
	if comm == procTailscaledName && !m.tailscaledAsked {
		m.tailscaledAsked = true
		m.tailscaledPID, m.tailscaledErr = askTailscaledPID(m.ctx)
	}
	ticks, err := m.proveSession(pid, comm)
	if err != nil {
		m.doubts[pid] = "not proven to be " + procSessionKind(comm) + ": " + err.Error()
		return false
	}
	// Once is enough: a process keeps its command line until it runs another
	// program, and tailscaled's runs only login and su, which have other names.
	// settle does not repeat it, because a session that ends has none.
	if comm == procTailscaledName {
		if why := procTailscaledJobDoubt(m.dir(pid)); why != "" {
			m.doubts[pid] = why
			return false
		}
	}
	m.sessions[pid] = procPassed{comm, ticks}
	return true
}

// sshdSession reports whether pid is a proven session process of sshd, for a
// lane that lets one pass without a list entry (bbActivityOptions).
func (m *procUserManager) sshdSession(pid int, comm string) bool {
	if !procSSHDComms[comm] {
		return false
	}
	if why := procSSHDSessionDoubt(m.procRoot, pid, m.uid); why != "" {
		m.doubts[pid] = "not proven to be " + procSessionKind(comm) + ": " + why
		return false
	}
	return true
}

// procSessionKind says what a process named comm passes as.
func procSessionKind(comm string) string {
	if comm == procTailscaledName {
		return "a process of tailscaled.service"
	}
	return "the session process of an sshd login"
}

// proveSession proves pid as the SSH session process its name says it is and
// returns its start time.
func (m *procUserManager) proveSession(pid int, comm string) (string, error) {
	if comm == procTailscaledName {
		return m.proveTailscaled(pid)
	}
	if why := procSSHDSessionDoubt(m.procRoot, pid, m.uid); why != "" {
		return "", errors.New(why)
	}
	ticks := procStartTicks(m.dir(pid))
	if ticks == "" {
		return "", errors.New("its start time is unreadable")
	}
	return ticks, nil
}

// procTailscaledJobDoubt returns why the tailscaled process in dir may hold
// files of a tree, or "" when its command line shows a shell or a command. That
// one waits for its child, which is read like any other process.
//
// tailscaled runs a session as `tailscaled be-child ssh`, with --shell, --cmd=
// or --sftp. For --sftp it starts login or su on most hosts, but with SELinux
// enforcing, with the node attribute ssh-behavior-v1 or without a usable su it
// serves SFTP itself (ssh/tailssh/incubator.go, the same in 1.94, 1.98, 1.102,
// 1.104 and 1.106). Such a process also has a --cmd=, so --sftp decides. The
// reasons quote nothing: a command can hold a secret.
//
// The root parent writes the command line and the user can neither trace the
// process nor write its memory. An unknown job (1.104 added ssh-monitor and
// ssh-fwd) and a flag the parser would not reach refuse. Other flags of
// `be-child ssh` describe the user and the terminal.
func procTailscaledJobDoubt(dir string) string {
	raw, err := procCmdline(dir)
	args := decodeNixLinuxProcessArgv(raw)
	if err != nil || len(args) == 0 {
		return "its command line is unreadable, so it may serve files itself"
	}
	const unknown = "its command line shows no shell or command session, so it may hold files itself"
	if len(args) < 3 || args[1] != "be-child" || args[2] != "ssh" {
		return unknown
	}
	runs := false
	for _, arg := range args[3:] {
		name, value, given := strings.Cut(arg, "=")
		if !strings.HasPrefix(name, "-") || strings.Trim(name, "-") == "" {
			return unknown
		}
		on, err := true, error(nil)
		if given {
			on, err = strconv.ParseBool(value)
		}
		switch strings.TrimPrefix(strings.TrimPrefix(name, "-"), "-") {
		case "sftp":
			if on || err != nil {
				return "it serves files to an SFTP client (sftp, scp) itself, so what it has open is not known"
			}
		case "shell":
			runs = runs || on
		case "cmd":
			runs = runs || value != ""
		}
	}
	if !runs {
		return unknown
	}
	return ""
}

// doubt explains a refusal of a process that has one of the names.
func (m *procUserManager) doubt(pid int) string {
	if why := m.doubts[pid]; why != "" {
		return "; " + why
	}
	return ""
}

// rank orders the reasons of a refusal: the user manager's main process, then
// each other process judged as the manager or its helper, then the rest.
func (m *procUserManager) rank(pid int) int {
	_, passed := m.passed[pid]
	switch {
	case !passed && !strings.HasPrefix(m.doubts[pid], procManagerDoubt):
		return 2
	case pid != m.record.mainPID:
		return 1
	}
	return 0
}

// unproven lists the processes that were not proven to be the manager or its
// helper so far, for a scan that ends before procRounds has a result.
func (m *procUserManager) unproven() []procUnread {
	var out []procUnread
	for _, pid := range sortedPIDs(m.doubts) {
		if why := m.doubts[pid]; strings.HasPrefix(why, procManagerDoubt) {
			out = append(out, procUnread{pid, fmt.Sprintf("pid %d %s", pid, why)})
		}
	}
	return out
}

// count is how many processes have passed on a proof.
func (m *procUserManager) count() int { return len(m.passed) + len(m.sessions) }

// pids lists the user manager and its helper, once they have passed.
func (m *procUserManager) pids() []int {
	if m == nil {
		return nil
	}
	return sortedPIDs(m.passed)
}

// sessionPIDs lists the listed SSH session processes that passed.
func (m *procUserManager) sessionPIDs() []int {
	if m == nil {
		return nil
	}
	return sortedPIDs(m.sessions)
}

func sortedPIDs[V any](set map[int]V) []int {
	var out []int
	for pid := range set {
		out = append(out, pid)
	}
	sort.Ints(out)
	return out
}

// settle repeats the question and the proof after a scan. It returns the
// processes that may be another than the one the scan judged.
func (m *procUserManager) settle() []procUnread {
	if len(m.passed) > 0 {
		before := m.record
		m.ask()
		if m.err == nil && m.record != before {
			m.err = errors.New("the system manager's record changed")
		}
	}
	if m.tailscaledAsked && len(m.sessions) > 0 {
		before := m.tailscaledPID
		m.tailscaledPID, m.tailscaledErr = askTailscaledPID(m.ctx)
		if m.tailscaledErr == nil && m.tailscaledPID != before {
			m.tailscaledErr = errors.New("the main process of tailscaled.service changed")
		}
	}
	return m.unchanged()
}

// unchanged repeats the proof of each passed process with the record it has.
//
// The manager has one helper. A start time is a clock tick, 10 ms, so a service
// that was forked in the tick of the handoff can pass beside it. Then neither is
// known to be the helper and both refuse.
func (m *procUserManager) unchanged() []procUnread {
	helper := 0
	for _, pid := range m.pids() {
		if m.passed[pid].name != procUserHelperName {
			continue
		}
		if helper != 0 {
			return []procUnread{{helper, fmt.Sprintf("pid %d and pid %d both fit the user manager's one (sd-pam) helper", helper, pid)}}
		}
		helper = pid
	}
	for _, pid := range m.pids() {
		was := m.passed[pid]
		ticks, err := m.prove(pid, was.name)
		if err == nil && ticks != was.ticks {
			err = errors.New("its start time changed")
		}
		if err != nil {
			return []procUnread{{pid, fmt.Sprintf("pid %d passed as the user manager and no longer does: %v", pid, err)}}
		}
	}
	for _, pid := range sortedPIDs(m.sessions) {
		if _, err := os.Stat(m.dir(pid)); procGone(err) {
			continue // the SSH session ended
		}
		was := m.sessions[pid]
		ticks, err := m.proveSession(pid, was.name)
		if err == nil && ticks != was.ticks {
			err = errors.New("its start time changed")
		}
		if err != nil {
			return []procUnread{{pid, fmt.Sprintf("pid %d passed as %s and no longer does: %v", pid, procSessionKind(was.name), err)}}
		}
	}
	return nil
}

// note says which processes passed and why, for the cycle's log line.
func (m *procUserManager) note() string {
	parts := []string{}
	for _, pid := range m.pids() {
		if pid == m.record.mainPID {
			parts = append(parts, fmt.Sprintf("pid %d is the main process of user@%d.service in the system manager's record, start times agree before and after the scan", pid, m.uid))
		} else {
			parts = append(parts, fmt.Sprintf("pid %d is its (sd-pam) helper, forked before the manager ran, with no children", pid))
		}
	}
	for _, pid := range m.sessionPIDs() {
		if m.sessions[pid].name == procTailscaledName {
			parts = append(parts, fmt.Sprintf("pid %d was started by root processes of tailscaled.service, main process pid %d, for a shell or a command", pid, m.tailscaledPID))
		} else {
			parts = append(parts, fmt.Sprintf("pid %d was started by root processes of sshd", pid))
		}
	}
	return strings.Join(parts, "; ")
}

// proveTailscaled: every parent of pid, up to the main process of
// tailscaled.service, is named tailscaled and runs with all four uids 0. A
// parent is the process that forked, or for an orphan pid 1 or a subreaper of
// the user, so no process of the user can choose a root one. What an SSH session
// starts has the session's own process as its parent. It returns the start time
// of pid in ticks.
func (m *procUserManager) proveTailscaled(pid int) (string, error) {
	if m.tailscaledErr != nil {
		return "", m.tailscaledErr
	}
	st, ok := procReadStatus(m.dir(pid))
	if !ok {
		return "", errors.New("its status is unreadable")
	}
	if st.name != procTailscaledName {
		return "", fmt.Errorf("its name is %q, not %q", st.name, procTailscaledName)
	}
	if !st.allUIDs(m.uid) {
		return "", fmt.Errorf("its uids are %v", st.uids)
	}
	ticks := procStartTicks(m.dir(pid))
	if ticks == "" {
		return "", errors.New("its start time is unreadable")
	}
	for depth := 0; depth < procTailscaledDepth; depth++ {
		parent := st.ppid
		if parent <= 1 {
			break
		}
		if st, ok = procReadStatus(m.dir(parent)); !ok {
			return "", fmt.Errorf("the status of its parent, pid %d, is unreadable", parent)
		}
		if st.name != procTailscaledName || !st.allUIDs(0) {
			return "", fmt.Errorf("its parent, pid %d (%s), has uids %v and is no root process named tailscaled", parent, st.name, st.uids)
		}
		if parent == m.tailscaledPID {
			if st.ppid != 1 {
				return "", fmt.Errorf("the main process of tailscaled.service, pid %d, is no child of pid 1", parent)
			}
			return ticks, nil
		}
	}
	return "", fmt.Errorf("the main process of tailscaled.service, pid %d, is none of its parents", m.tailscaledPID)
}

// prove proves pid as what its name says it is and returns its start time.
func (m *procUserManager) prove(pid int, name string) (string, error) {
	switch {
	case m.err != nil:
		return "", m.err
	case name == procUserHelperName:
		return m.proveHelper(pid)
	case name != procUserManagerName:
		return "", fmt.Errorf("systemd names no process %s", name)
	case pid != m.record.mainPID:
		return "", fmt.Errorf("the main process of user@%d.service is pid %d", m.uid, m.record.mainPID)
	}
	return m.proveManager()
}

// proveManager: the main pid of the unit is a child of pid 1, runs as the user
// with all four uids, sits in the unit's init.scope and started when the system
// manager says it did. Pid 1 keeps the pid of a child it has not reaped, and a
// pid that was used again always has a later start.
//
// systemd since 256 records the start just before it forks, so the kernel's time
// can be a clock tick later. The process hands off after the fork, so the handoff
// time bounds it. An older systemd records the start after the fork.
//
// The kernel counts on the clock that runs through a suspend, the system manager
// on the one that does not. ask compares the two first.
func (m *procUserManager) proveManager() (string, error) {
	start, ticks, err := m.identity(m.record.mainPID, procUserManagerName, 1)
	if err != nil {
		return "", err
	}
	if start > max(m.record.started, m.record.handoff) || start+uint64(userManagerForkSlack/time.Microsecond) < m.record.started {
		return "", fmt.Errorf("it started at %d us after boot, the system manager says %d", start, m.record.started)
	}
	return ticks, nil
}

// proveHelper: systemd forks (sd-pam) from the process that later becomes the
// manager, before that process executes the manager. So the helper is a child of
// the main pid that started no later than the handoff. A user service is also a
// child of the main pid and can take the name and the cgroup, but the manager
// starts it after the handoff. The helper starts nothing. Its start is not
// rounded up to the end of its tick: honey's and bumble's real helpers would then
// fail. unchanged refuses when two fit.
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
		return "", errors.New("the system manager gives no handoff time to compare its start with (systemd before 256)")
	}
	if start > m.record.handoff {
		return "", fmt.Errorf("it started at %d us after boot, after the manager took over at %d", start, m.record.handoff)
	}
	return ticks, nil
}

// procReadClock reads one clock in nanoseconds. Tests replace it.
var procReadClock = func(id int32) (int64, error) {
	var ts unix.Timespec
	err := unix.ClockGettime(id, &ts)
	return ts.Nano(), err
}

// procClocksAgree returns why the kernel's start times and the system manager's
// cannot be compared, or nil. The two clocks run alike until the host sleeps;
// from then on CLOCK_BOOTTIME is ahead by the time asleep. It is read between two
// reads of CLOCK_MONOTONIC: the first bounds the difference from above and the
// second from below, however long this process waits in between.
func procClocksAgree() error {
	for try := 0; try < procClockTries; try++ {
		var at [3]int64
		for i, id := range []int32{unix.CLOCK_MONOTONIC, unix.CLOCK_BOOTTIME, unix.CLOCK_MONOTONIC} {
			var err error
			if at[i], err = procReadClock(id); err != nil {
				return fmt.Errorf("it is not known whether this host has been suspended: %w", err)
			}
		}
		if ahead := at[1] - at[0]; ahead >= 0 && ahead <= procClockFit {
			return nil
		}
		if least := at[1] - at[2]; least > procClockFit {
			return fmt.Errorf("this host has been suspended for at least %s since boot, so its two clocks differ", time.Duration(least))
		}
	}
	return errors.New("it is not known whether this host has been suspended: its two clocks were never read close enough together")
}

func (m *procUserManager) dir(pid int) string {
	return filepath.Join(m.procRoot, strconv.Itoa(pid))
}

// identity checks what both processes share and returns the start time in
// microseconds after boot, rounded down to a clock tick, and in ticks.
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
