//go:build linux

package plugins

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Linux file system magic numbers for the inode dimension of pressure.
const (
	bbMagicXFS   = 0x58465342
	bbMagicExt   = 0xEF53
	bbMagicZFS   = 0x2fc12fc1
	bbMagicBtrfs = 0x9123683e
	bbMagicTmpfs = 0x01021994
)

func bbStatfsUsage(path string) (bbUsage, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return bbUsage{}, err
	}
	bsize := uint64(st.Bsize)
	used := (st.Blocks - st.Bfree) * bsize
	total := used + st.Bavail*bsize
	u := bbUsage{BytesTotal: total, BytesUsed: used, InodesTotal: st.Files}
	if st.Files >= st.Ffree {
		u.InodesUsed = st.Files - st.Ffree
	}
	switch uint64(st.Type) {
	case bbMagicXFS:
		// XFS f_files is the imaxpct ceiling; the 2026-10-10 sting ENOSPC
		// was this percentage running out, so it counts (R-C645).
		u.FSType, u.InodesCounted = "xfs", st.Files > 0
	case bbMagicExt:
		u.FSType, u.InodesCounted = "ext", st.Files > 0
	case bbMagicZFS:
		u.FSType = "zfs"
	case bbMagicBtrfs:
		u.FSType = "btrfs"
	case bbMagicTmpfs:
		u.FSType, u.InodesCounted = "tmpfs", st.Files > 0
	default:
		u.FSType = fmt.Sprintf("0x%x", uint64(st.Type))
		u.InodesCounted = st.Files > 0
	}
	return u, nil
}

func bbAccessTime(info os.FileInfo) (time.Time, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return time.Time{}, false
	}
	return time.Unix(int64(st.Atim.Sec), int64(st.Atim.Nsec)), true
}

func bbScanActivity(ctx context.Context, opts bbActivityOptions) *bbActivity {
	return bbScanProc(ctx, "/proc", os.Getpid(), os.Getuid(), opts)
}

// bbScanProc reads every process this user can see: command lines (world
// readable) and, where readable, cwd, root, open fds and mappings. A process
// of this user (procOurs) whose fd table cannot be read makes the inventory
// incomplete, which keeps every base (R-C622 own_uninspectable). The exceptions
// are a zombie with no thread left (procLiveThread), a listed comm
// (procUserManager.lists), a process in a listed user unit (opts.OKUnits) and,
// for a lane that sets SkipSSHDSessions, a process the kernel's own parent
// chain proves is an SSH session process. That one is recorded in skipped. A
// lane that sets SSHDSessionSockets lets it pass too and reads bound sockets.
//
// A pod process whose mounts show what it could use (procPodReach) blocks only
// that: a.reach names it. A process that cannot be read is looked at again a
// few times (procRounds), because one that is starting or exiting refuses a
// read for an instant.
//
// The systemd user manager and its helper pass in every lane when the system
// manager's record proves them (procUserManager), and only then: a list entry
// with one of their names counts for nothing (procOKComms). What they hold stays
// unread, but for the sockets they could have bound: those are in the kernel's
// table, which is then read.
func bbScanProc(ctx context.Context, procRoot string, self, uid int, opts bbActivityOptions) *bbActivity {
	a := newBBActivity()
	a.scope = runScopeFrom(ctx)
	a.manager = newProcUserManager(ctx, procRoot, uid)
	okComms := procOKComms(opts.OKComms)
	okUnits := procCommSet(opts.OKUnits)
	at := map[int]int{} // pid to its place in a.procs
	ns := newProcNamespaces(procRoot, opts.Within, a.indexer(opts.Within))
	a.here = ns.here
	read := map[int]bool{} // settled: read in full, gone or excepted
	inspect := func(pid int, d string) (why string) {
		defer func() { read[pid] = why == "" }()
		if pid == self {
			return ""
		}
		raw, _ := procCmdline(d)
		proc := bbProc{pid: pid, cmdline: strings.TrimSpace(strings.ReplaceAll(string(raw), "\x00", " "))}
		if opts.StartTimes {
			proc.start = procStartTime(procRoot, d)
		}
		if i, ok := at[pid]; ok {
			a.procs[i] = proc
		} else {
			at[pid] = len(a.procs)
			a.procs = append(a.procs, proc)
		}
		return bbReadProc(a, ns, procRoot, d, pid, uid, okComms, okUnits, opts)
	}
	sockets := func() string {
		if a.manager.count() == 0 && (!opts.SSHDSessionSockets || len(a.skipped) == 0) {
			return ""
		}
		raw, err := os.ReadFile(filepath.Join(procRoot, "net", "unix"))
		if err != nil {
			return "unix socket table unreadable: " + err.Error()
		}
		bbIndexBoundSockets(a, string(raw), opts.Within)
		return ""
	}
	a.refresh = func(ctx context.Context) string {
		passed := len(a.skipped) + a.manager.count()
		unread, err := procRounds(ctx, procRoot, func(pid int, d string) string {
			if read[pid] {
				return ""
			}
			return inspect(pid, d)
		})
		var more []string
		if err != nil {
			unread = a.manager.unproven()
			more = append(more, "process scan failed: "+err.Error())
		}
		check := a.manager.unchanged
		if len(a.skipped)+a.manager.count() > passed {
			if why := sockets(); why != "" {
				more = append(more, why)
			}
			check = a.manager.settle
		}
		unread = append(unread, check()...)
		a.incomplete = append(a.incomplete, append(procReasons(a.manager, unread), more...)...)
		return a.complete()
	}
	unread, err := procRounds(ctx, procRoot, inspect)
	if ctx.Err() != nil || err != nil {
		a.incomplete = procReasons(a.manager, a.manager.unproven())
		if ctx.Err() != nil {
			a.incomplete = append(a.incomplete, "process scan interrupted")
		} else {
			a.incomplete = append(a.incomplete, "cannot list "+procRoot+": "+err.Error())
		}
		return a
	}
	table := sockets()
	changed := a.manager.settle()
	if len(changed) == 0 {
		a.scope.noteUserManager(a.manager.note())
	}
	a.incomplete = append(a.incomplete, procReasons(a.manager, append(changed, unread...))...)
	if table != "" {
		a.incomplete = append(a.incomplete, table)
	}
	if opts.UseLsof && opts.Lsof != "" {
		bbLsofIndex(ctx, a, opts)
		if a.lsofError != "" && opts.LsofOptional && ctx.Err() == nil {
			if raw, err := os.ReadFile(filepath.Join(procRoot, "net", "unix")); err == nil {
				bbIndexBoundSockets(a, string(raw), opts.Within)
				a.lsofError = ""
			} else {
				a.lsofError += "; unix socket table unreadable: " + err.Error()
			}
		}
	}
	return a
}

// bbReadProc indexes what one process holds. It returns why the process could
// not be read when that leaves the inventory incomplete, else "".
//
// A path of a process in another mount namespace, or through a second mount on
// this host, is indexed as the kernel prints it and as the folder of the scanned
// tree it is (procNamespaces).
func bbReadProc(a *bbActivity, ns *procNamespaces, procRoot, d string, pid, uid int, okComms, okUnits map[string]bool, opts bbActivityOptions) string {
	mounts, nsErr := ns.table(pid, d)
	index := func(path, why string) {
		a.index(path, why, opts.Within)
		if mounts != nil {
			for _, p := range ns.translate(mounts, path) {
				a.index(p, why+", which is "+p+" here", opts.Within)
			}
		}
	}
	// The kernel lists the fd directory of a process with this uid even when it
	// refuses every link in it, so one refused link is an unreadable process.
	var refused error
	for _, link := range []string{"cwd", "root"} {
		t, err := tempProcReadlink(filepath.Join(d, link))
		if errors.Is(err, fs.ErrPermission) {
			refused = err
		} else if err == nil && t != "/" {
			index(t, fmt.Sprintf("pid %d %s is %s", pid, link, t))
		}
	}
	fds, ferr := tempProcReadDir(filepath.Join(d, "fd"))
	for _, fd := range fds {
		t, err := tempProcReadlink(filepath.Join(d, "fd", fd.Name()))
		if errors.Is(err, fs.ErrPermission) {
			refused = err
			break
		}
		if err == nil && strings.HasPrefix(t, "/") {
			index(t, fmt.Sprintf("pid %d holds %s", pid, t))
		}
	}
	if ferr == nil {
		ferr = refused
	}
	// A process whose first thread has ended shows nothing, whether its files are
	// refused, missing or, to root, empty. Another thread may hold a tree.
	if ferr == nil || os.IsNotExist(ferr) {
		if _, why := procLiveThread(d); why != "" {
			ferr = errors.New(why)
		}
	}
	if ferr != nil {
		if os.IsNotExist(ferr) {
			return ""
		}
		if ours, why := bbOurs(d, pid, uid); !ours {
			return why
		}
		comm, state := procCommState(d)
		zombie := state == "Z"
		if zombie {
			if _, why := procLiveThread(d); why != "" {
				zombie, ferr = false, errors.New(why)
			}
		}
		unit, inUnit := procUserUnit(d, uid)
		switch {
		case zombie || a.manager.lists(okComms, pid, comm):
			return ""
		case a.manager.passes(pid, comm):
			if nsErr != nil {
				return fmt.Sprintf("pid %d mount table unreadable: %v", pid, nsErr)
			}
			return ""
		case inUnit && okUnits[unit]:
			return ""
		case (opts.SkipSSHDSessions || opts.SSHDSessionSockets) && procIsSSHDSessionChild(procRoot, pid, uid):
			a.skipped = append(a.skipped, pid)
			return ""
		case a.indexPod(procRoot, d, pid, comm, opts.Within):
			return ""
		case inUnit:
			// Named so the operator can review the unit for an
			// uninspectable_ok_units list.
			return fmt.Sprintf("pid %d (%s) in unit %s fd unreadable: %v%s", pid, comm, unit, ferr, a.manager.doubt(pid))
		}
		return fmt.Sprintf("pid %d (%s) fd unreadable: %v%s", pid, comm, ferr, a.manager.doubt(pid))
	}
	if nsErr != nil {
		if ours, why := bbOurs(d, pid, uid); !ours {
			return why
		}
		return fmt.Sprintf("pid %d mount table unreadable: %v", pid, nsErr)
	}
	why := ""
	if len(opts.EnvVars) > 0 {
		why = bbIndexProcEnviron(a, index, procRoot, d, pid, uid, okComms, okUnits, opts)
	}
	if f, err := os.Open(filepath.Join(d, "maps")); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			fields := strings.SplitN(sc.Text(), " ", 6)
			if len(fields) == 6 {
				path := strings.TrimSpace(fields[5])
				if strings.HasPrefix(path, "/") {
					index(path, fmt.Sprintf("pid %d maps %s", pid, path))
				}
			}
		}
		f.Close()
	}
	if _, left := procLiveThread(d); why == "" && left != "" {
		// Its first thread ended during the read, so what was read may be a part.
		if ours, why := bbOurs(d, pid, uid); !ours {
			return why
		}
		return fmt.Sprintf("pid %d was not read in full: %s", pid, left)
	}
	return why
}

// bbOurs reports whether the unreadable process in d is one of uid (procOurs).
// If not, why is "" or says that its owner is not known, which leaves the
// inventory incomplete.
func bbOurs(d string, pid, uid int) (ours bool, why string) {
	ours, err := procOurs(d, uid)
	if err != nil {
		return false, fmt.Sprintf("pid %d has an unknown owner: %v", pid, err)
	}
	return ours, ""
}

// indexPod records what an unreadable pod process could be using and reports
// whether its mounts prove it.
func (a *bbActivity) indexPod(procRoot, d string, pid int, comm string, within []string) bool {
	reach, err := procPodReach(procRoot, d, within)
	if err != nil {
		return false
	}
	a.pods = append(a.pods, pid)
	for _, p := range reach {
		a.reach = append(a.reach, bbReach{path: p, why: fmt.Sprintf("pod process pid %d (%s) has %s mounted and cannot be read", pid, comm, p)})
	}
	return true
}

// bbIndexBoundSockets marks every path a unix socket is bound to, listening or
// not, from /proc/net/unix text. An lsof listing names the same paths.
func bbIndexBoundSockets(a *bbActivity, text string, within []string) {
	for _, path := range boundSocketPaths(text) {
		a.indexHere(path, "unix socket "+path, within)
	}
}

var bbProcLockRe = regexp.MustCompile(`^([0-9a-fA-F]+):([0-9a-fA-F]+):(\d+)$`)

// bbLockHolder reads /proc/locks, which lists flock, POSIX and OFD locks of
// every process on the host whatever its user or namespace. An unreadable
// table is an error, which keeps the base.
func bbLockHolder(lockPath string) (string, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(lockPath, &st); err != nil {
		return "", err
	}
	return bbProcLocksHolder("/proc/locks", uint64(st.Dev), st.Ino, os.Getpid())
}

func bbProcLocksHolder(locksFile string, dev uint64, ino uint64, self int) (string, error) {
	f, err := os.Open(locksFile)
	if err != nil {
		return "", fmt.Errorf("%s unreadable: %w", locksFile, err)
	}
	defer f.Close()
	major, minor := bbDevMajor(dev), bbDevMinor(dev)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		for i, tok := range fields {
			m := bbProcLockRe.FindStringSubmatch(tok)
			if m == nil {
				continue
			}
			ma, _ := strconv.ParseUint(m[1], 16, 64)
			mi, _ := strconv.ParseUint(m[2], 16, 64)
			in, _ := strconv.ParseUint(m[3], 10, 64)
			if ma != major || mi != minor || in != ino {
				break
			}
			pid := 0
			if i > 0 {
				pid, _ = strconv.Atoi(fields[i-1])
			}
			if pid == self && self > 0 {
				break
			}
			kind := ""
			if len(fields) > 1 {
				kind = fields[1]
				if kind == "->" && len(fields) > 2 {
					kind = fields[2]
				}
			}
			return fmt.Sprintf("its Bazel lock is held (%s lock, pid %d): a Bazel command is running", kind, pid), nil
		}
	}
	return "", sc.Err()
}

func bbDevMajor(dev uint64) uint64 {
	return ((dev >> 8) & 0xfff) | ((dev >> 32) & 0xfffff000)
}

func bbDevMinor(dev uint64) uint64 {
	return (dev & 0xff) | ((dev >> 12) & 0xffffff00)
}

// bbHoldsFlock: Linux flock and POSIX locks are independent, so the reaper
// holds both while it renames a base.
const bbHoldsFlock = true

func (l *bbPosixLock) recheckPlatform() string {
	var st syscall.Stat_t
	if err := syscall.Fstat(int(l.f.Fd()), &st); err != nil {
		return "lock state unknown: " + err.Error()
	}
	why, err := bbProcLocksHolder("/proc/locks", uint64(st.Dev), st.Ino, os.Getpid())
	if err != nil {
		return "lock state unknown: " + err.Error()
	}
	return why
}

func bbMountPoints() ([]string, error) {
	return bbReadMountinfo("/proc/self/mountinfo")
}

var bbOctalEscape = regexp.MustCompile(`\\([0-7]{3})`)

func bbReadMountinfo(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var points []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) > 4 {
			points = append(points, bbOctalEscape.ReplaceAllStringFunc(fields[4], func(m string) string {
				n, _ := strconv.ParseUint(m[1:], 8, 8)
				return string(rune(n))
			}))
		}
	}
	return points, sc.Err()
}

// bbIndexProcEnviron indexes the absolute path values of opts.EnvVars in one
// process's initial environment (/proc/<pid>/environ). A nix-shell keeps its
// TMPDIR in a temp root without holding a descriptor there, so its environment
// is the only witness. A same-user process whose environment cannot be read
// makes the inventory incomplete (the returned reason) unless it is a zombie
// (the caller looks for a thread that is left), a listed comm, in a listed user
// unit or a pod process whose mounts show what it could use.
func bbIndexProcEnviron(a *bbActivity, index func(path, why string), procRoot, d string, pid, uid int, okComms, okUnits map[string]bool, opts bbActivityOptions) string {
	raw, err := os.ReadFile(filepath.Join(d, "environ"))
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		if ours, why := bbOurs(d, pid, uid); !ours {
			return why
		}
		comm, state := procCommState(d)
		unit, inUnit := procUserUnit(d, uid)
		if state == "Z" || a.manager.lists(okComms, pid, comm) || a.manager.passes(pid, comm) || (inUnit && okUnits[unit]) || a.indexPod(procRoot, d, pid, comm, opts.Within) {
			return ""
		}
		return fmt.Sprintf("pid %d (%s) environment unreadable: %v%s", pid, comm, err, a.manager.doubt(pid))
	}
	bbIndexEnviron(index, pid, strings.Split(string(raw), "\x00"), opts)
	return ""
}
