package plugins

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// The names of the systemd user manager and its helper. Lists also spell the
// helper sd-pam, which no process of systemd is called.
const (
	procUserManagerName  = "systemd"
	procUserHelperName   = "(sd-pam)"
	procUserHelperListed = "sd-pam"
)

// procUserManagerNames are the names that pass a process on proof only.
var procUserManagerNames = map[string]bool{procUserManagerName: true, procUserHelperName: true, procUserHelperListed: true}

// procTailscaledName is the name of tailscaled's SSH process of a session. A
// list entry with it counts only for a process tailscaled started for a shell or
// a command (procUserManager.lists).
const procTailscaledName = "tailscaled"

// procStatFile reads a stat file. Tests replace it to change a name between two
// reads.
var procStatFile = os.ReadFile

// procCommState reads the command name and state letter from <dir>/stat
// (dir is /proc/<pid> or a fixture). The command name is the text between
// the first "(" and the last ")", so "(sd-pam)" reads as "(sd-pam)". An
// unreadable or malformed stat returns empty strings, which no
// uninspectable-ok list matches.
func procCommState(dir string) (comm, state string) {
	raw, err := procStatFile(filepath.Join(dir, "stat"))
	if err != nil {
		return "", ""
	}
	s := string(raw)
	open, close := strings.Index(s, "("), strings.LastIndex(s, ")")
	if open < 0 || close < open {
		return "", ""
	}
	if rest := strings.Fields(s[close+1:]); len(rest) > 0 {
		state = rest[0]
	}
	return s[open+1 : close], state
}

// procThreadStat is what <dir>/stat says about one thread. The stat file of a
// process is that of its first thread, but for the number of threads.
type procThreadStat struct {
	state   string
	exiting bool // the thread has begun to end and may hold nothing any more
	threads int  // threads of the process that are not yet removed, 0 if not given
}

func (s procThreadStat) ended() bool { return s.state == "Z" || strings.EqualFold(s.state, "X") }

func procReadThreadStat(dir string) (procThreadStat, error) {
	raw, err := procStatFile(filepath.Join(dir, "stat"))
	if err != nil {
		return procThreadStat{}, err
	}
	fields := strings.Fields(string(raw)[strings.LastIndexByte(string(raw), ')')+1:])
	if !strings.Contains(string(raw), ")") || len(fields) == 0 {
		return procThreadStat{}, errors.New("its stat file has no state")
	}
	st := procThreadStat{state: fields[0]}
	if len(fields) > 6 { // field 9, flags; PF_EXITING is 4
		flags, _ := strconv.ParseUint(fields[6], 10, 64)
		st.exiting = flags&4 != 0
	}
	if len(fields) > 17 { // field 20, num_threads
		st.threads, _ = strconv.Atoi(fields[17])
	}
	return st, nil
}

// procLiveThreadTries is how often the threads of a process are listed again
// when one ended during the read.
const procLiveThreadTries = 3

// procLiveThread looks for what a process whose first thread has ended still
// has. The kernel shows such a process as a zombie (state Z), with no cwd, no
// descriptors to read and an empty command line, for as long as any other thread
// runs, and that thread holds everything the process held.
//
// why is "" when the first thread in dir (/proc/<pid>) still runs, when the
// process is gone and when all its threads have ended: a true zombie holds
// nothing. Otherwise why says what keeps the process from being settled, and
// thread is the folder of a thread that runs, when one is known.
func procLiveThread(dir string) (thread, why string) {
	first, err := procReadThreadStat(dir)
	if procGone(err) {
		return "", ""
	}
	if err != nil {
		return "", "its state cannot be read: " + err.Error()
	}
	if !first.ended() && !first.exiting {
		return "", ""
	}
	for try := 0; try < procLiveThreadTries; try++ {
		tasks, err := tempProcReadDir(filepath.Join(dir, "task"))
		if procGone(err) {
			return "", ""
		}
		if err != nil {
			return "", "its first thread has ended and its threads cannot be listed: " + err.Error()
		}
		left := false // a thread ended between the listing and its read
		for _, task := range tasks {
			if task.Name() == filepath.Base(dir) {
				continue
			}
			one := filepath.Join(dir, "task", task.Name())
			st, err := procReadThreadStat(one)
			switch {
			case procGone(err):
				left = true
			case err != nil:
				return "", fmt.Sprintf("its first thread has ended and the state of thread %s cannot be read: %v", task.Name(), err)
			case !st.ended():
				return one, fmt.Sprintf("its first thread has ended and thread %s still runs", task.Name())
			}
		}
		// The kernel can cut a listing short when a thread ends meanwhile, so
		// the count is compared too.
		now, err := procReadThreadStat(dir)
		if procGone(err) {
			return "", ""
		}
		if err == nil && !left && now.threads <= len(tasks) {
			return "", ""
		}
	}
	return "", "its first thread has ended and its other threads changed while they were read"
}

// procOKComms indexes an uninspectable-ok comm list for lookup. The names of the
// user manager and its helper are left out, whatever the list says: any process
// can take them, so only procUserManager passes such a process (TIN-7495).
func procOKComms(comms []string) map[string]bool {
	set := procCommSet(comms)
	for name := range procUserManagerNames {
		delete(set, name)
	}
	return set
}

// procCommSet indexes a list of names for lookup.
func procCommSet(comms []string) map[string]bool {
	set := make(map[string]bool, len(comms))
	for _, c := range comms {
		if c != "" {
			set[c] = true
		}
	}
	return set
}

// procStatus is what /proc/<pid>/status says about a process's identity.
// Any process may read it for any other, dumpable or not.
type procStatus struct {
	name string
	ppid int
	uids []int
}

// allUIDs reports whether the real, effective, saved and file system uids all
// equal uid. A setuid program that has not yet called setuid fails it.
func (s procStatus) allUIDs(uid int) bool {
	if len(s.uids) != 4 {
		return false
	}
	for _, u := range s.uids {
		if u != uid {
			return false
		}
	}
	return true
}

// procOurs reports whether the process in dir is one of uid by its real,
// effective or saved uid. A setuid program that this user started keeps the real
// one, and the owner of /proc/<pid> is the effective one only. passwd with its
// cwd in a tree was no process of ours for that reason (TIN-7495). A process that
// is gone is not ours. An error means its owner is not known.
func procOurs(dir string, uid int) (bool, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "status"))
	if procGone(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		value, ok := strings.CutPrefix(line, "Uid:")
		if !ok {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) < 3 {
			break
		}
		ours := false
		for _, field := range fields[:3] {
			n, err := strconv.Atoi(field)
			if err != nil {
				return false, fmt.Errorf("its status has uid %q", field)
			}
			ours = ours || n == uid
		}
		return ours, nil
	}
	return false, errors.New("its status names no owner")
}

// procGone reports an error the kernel gives for a process that has exited.
func procGone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// procReadStatus reads <dir>/status. The kernel escapes newlines in Name, so a
// renamed process cannot forge the lines after it. False means unknown.
func procReadStatus(dir string) (procStatus, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, "status"))
	if err != nil {
		return procStatus{}, false
	}
	var st procStatus
	hasPPid := false
	for _, line := range strings.Split(string(raw), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch key {
		case "Name":
			st.name = value
		case "PPid":
			st.ppid, err = strconv.Atoi(value)
			if err != nil {
				return procStatus{}, false
			}
			hasPPid = true
		case "Uid":
			for _, field := range strings.Fields(value) {
				uid, err := strconv.Atoi(field)
				if err != nil {
					return procStatus{}, false
				}
				st.uids = append(st.uids, uid)
			}
		}
	}
	return st, hasPPid && st.name != ""
}

// procSSHDComms are the command names OpenSSH processes carry: sshd-session
// since OpenSSH 9.8, sshd for the listener and for older session processes.
var procSSHDComms = map[string]bool{"sshd-session": true, "sshd": true}

// procSSHDChainLimit bounds the walk from a session's monitor to pid 1. The
// real chain is the monitor, the listener and pid 1, or the monitor and pid 1
// once sshd has restarted under a live session or socket activation started it.
const procSSHDChainLimit = 8

// procIsSSHDSessionChild reports whether pid is the post-auth session process
// OpenSSH runs under uid. That process turns itself non-dumpable, so the
// kernel refuses uid its cwd, root, fd and maps, and only root can see what it
// holds. It is sshd's code and runs no build. It holds its session's sockets
// and pty, which on OpenSSH 9.9 can include a forwarded agent socket under
// /tmp, so a lane whose roots can hold such a thing must not use this answer
// without its own read.
//
// A name and a dumpable flag prove nothing: any process can write its own comm
// and call prctl(PR_SET_DUMPABLE, 0). The proof is the parent chain, read from
// /proc/<pid>/status, which every process can read for every other:
//
//   - pid is named for sshd, and all four of its uids are uid;
//   - its parent is the privileged monitor: named for sshd, and all four of
//     its uids are 0. OpenSSH forks the session process from that monitor and
//     every other user process of the session from the session process, so a
//     shell, or anything a shell starts, has a user-owned parent;
//   - every ancestor from there to pid 1 is named for sshd with all uids 0.
//
// sshd serves SFTP in its own process when the subsystem or the forced command
// of a key is internal-sftp. That server is forked from the session process
// (OpenSSH 9.9 session.c, do_exec_no_pty), so its parent is a process of the
// user and it does not pass. Neither does the external sftp-server. That holds
// from OpenSSH 7.5, which always separates privileges after the login.
//
// A process cannot choose its parent. An orphan goes to pid 1 or a subreaper,
// never to a monitor. Forging the chain takes root: a symlink named
// sshd-session to sudo or su, kept running after its own parent exits. Root
// can remove the base directly, so this check does not defend against it.
func procIsSSHDSessionChild(procRoot string, pid, uid int) bool {
	return procSSHDSessionDoubt(procRoot, pid, uid) == ""
}

// procSSHDSessionDoubt returns why procIsSSHDSessionChild is false, or "".
func procSSHDSessionDoubt(procRoot string, pid, uid int) string {
	read := func(p int) (procStatus, bool) {
		return procReadStatus(filepath.Join(procRoot, strconv.Itoa(p)))
	}
	session, ok := read(pid)
	switch {
	case !ok:
		return "its status is unreadable"
	case !procSSHDComms[session.name]:
		return fmt.Sprintf("its name is %q", session.name)
	case !session.allUIDs(uid):
		return fmt.Sprintf("its uids are %v", session.uids)
	case session.ppid <= 1:
		return "its parent has ended"
	}
	ancestor := session.ppid
	for hop := 0; hop < procSSHDChainLimit; hop++ {
		st, ok := read(ancestor)
		switch {
		case !ok:
			return fmt.Sprintf("the status of pid %d above it is unreadable", ancestor)
		case hop == 0 && procSSHDComms[st.name] && st.allUIDs(uid):
			return fmt.Sprintf("its parent, pid %d (%s), is itself a process of the session, as for the SFTP server that sshd runs in its own process", ancestor, st.name)
		case !st.allUIDs(0):
			return fmt.Sprintf("pid %d (%s) above it has uids %v, not root's", ancestor, st.name, st.uids)
		case ancestor == 1:
			return ""
		case !procSSHDComms[st.name]:
			return fmt.Sprintf("pid %d (%s) above it is no process of sshd", ancestor, st.name)
		}
		ancestor = st.ppid
	}
	return "pid 1 is not above it"
}

// boundSocketPaths lists the paths unix sockets are bound to, listening or not,
// from /proc/net/unix text.
func boundSocketPaths(text string) []string {
	var paths []string
	for i, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if i == 0 || len(f) < 8 || !strings.HasPrefix(f[7], "/") {
			continue
		}
		paths = append(paths, strings.Join(f[7:], " "))
	}
	return paths
}

// procUserUnit names the systemd user unit whose cgroup holds the process in
// dir (/proc/<pid> or a fixture), for the user manager of uid. It answers a
// closed question and returns false for anything else:
//
//   - <dir>/cgroup is a single cgroup v2 line, "0::<path>";
//   - path is /user.slice/user-<uid>.slice/user@<uid>.service/ followed by
//     zero or more slices and one last segment that is a .service or .scope.
//
// A process in a sub-cgroup of a unit (Delegate=yes), on a hybrid or v1
// hierarchy, or under another user's manager gets false. Any process of this
// user can write its own pid into a cgroup of its own user manager, so the
// answer is a label like the comm, not a proof.
func procUserUnit(dir string, uid int) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, "cgroup"))
	if err != nil {
		return "", false
	}
	line := strings.TrimSuffix(string(raw), "\n")
	if strings.Contains(line, "\n") {
		return "", false
	}
	path, ok := strings.CutPrefix(line, "0::")
	if !ok {
		return "", false
	}
	prefix := fmt.Sprintf("/user.slice/user-%d.slice/user@%d.service/", uid, uid)
	rest, ok := strings.CutPrefix(path, prefix)
	if !ok {
		return "", false
	}
	segments := strings.Split(rest, "/")
	for _, s := range segments[:len(segments)-1] {
		if !strings.HasSuffix(s, ".slice") || s == ".slice" {
			return "", false
		}
	}
	unit := segments[len(segments)-1]
	if unit == ".service" || unit == ".scope" || !(strings.HasSuffix(unit, ".service") || strings.HasSuffix(unit, ".scope")) {
		return "", false
	}
	return unit, true
}
