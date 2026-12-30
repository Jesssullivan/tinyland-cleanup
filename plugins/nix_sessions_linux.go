//go:build linux

package plugins

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// nixClockTicks is USER_HZ, the unit of /proc/<pid>/stat starttime. Linux
// fixes it at 100 for userspace on every architecture lab runs.
const nixClockTicks = 100

func nixBootTime() (time.Time, error) {
	raw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "btime ") {
			secs, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "btime ")), 10, 64)
			if err != nil {
				return time.Time{}, err
			}
			return time.Unix(secs, 0), nil
		}
	}
	return time.Time{}, errors.New("no btime in /proc/stat")
}

// nixOwnProcs lists the processes of the daemon user (procOurs).
func nixOwnProcs() ([]string, error) {
	if err := procHidden(tempProcRoot); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(tempProcRoot)
	if err != nil {
		return nil, err
	}
	uid := os.Getuid()
	var dirs []string
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		dir := filepath.Join(tempProcRoot, e.Name())
		ours, err := procOurs(dir, uid)
		if err != nil {
			return nil, fmt.Errorf("cannot read the owner of %s: %w", dir, err)
		}
		if ours {
			dirs = append(dirs, dir)
		}
	}
	return dirs, nil
}

// nixProcMatches reports whether a process is a session: argv[0], the
// basename of a script's argv[1], or the comm names one of comms.
// The error is about a process that may be one and cannot be read.
func nixProcMatches(dir string, comms map[string]bool) (bool, error) {
	raw, err := procCmdline(dir)
	if procGone(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var args []string
	for _, arg := range bytes.Split(bytes.TrimRight(raw, "\x00"), []byte{0}) {
		args = append(args, string(arg))
	}
	comm, _ := procCommState(dir)
	return nixSessionMatches(args, comm, comms), nil
}

func nixProcStart(dir string, boot time.Time) (time.Time, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return time.Time{}, false
	}
	s := string(raw)
	close := strings.LastIndex(s, ")")
	if close < 0 {
		return time.Time{}, false
	}
	rest := strings.Fields(s[close+1:])
	// Fields after the command: state is field 3, starttime field 22.
	if len(rest) < 20 {
		return time.Time{}, false
	}
	ticks, err := strconv.ParseInt(rest[19], 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return boot.Add(time.Duration(ticks) * time.Second / nixClockTicks), true
}

// nixSessionStartTimes returns the start times of the daemon user's live
// session processes. Any process it cannot read is skipped only when it has
// already exited.
func nixSessionStartTimes(comms []string) ([]time.Time, error) {
	set := procCommSet(comms)
	boot, err := nixBootTime()
	if err != nil {
		return nil, err
	}
	dirs, err := nixOwnProcs()
	if err != nil {
		return nil, err
	}
	var starts []time.Time
	for _, dir := range dirs {
		session, err := nixProcMatches(dir, set)
		if err != nil {
			return nil, fmt.Errorf("cannot read the command line of %s: %w", dir, err)
		}
		if !session {
			continue
		}
		if start, ok := nixProcStart(dir, boot); ok {
			starts = append(starts, start)
		} else if _, err := os.Stat(dir); err == nil {
			return nil, errors.New("cannot read the start time of live session " + dir)
		}
	}
	return starts, nil
}

// nixLiveCwds returns the working directories of the daemon user's live
// processes. A process whose cwd cannot be read, also not in a later round
// (procRounds), fails the inspection unless its command is in okComms
// (non-dumpable helpers such as the tailscaled SSH incubator, as
// dev_artifacts.temp_uninspectable_ok_comms) or the system manager's record
// proves it is the user manager or its helper. A failure is noted for the end
// of the cycle. A cwd that reaches one of the trees in within through another
// mount is returned as the path in that tree too (procNamespaces).
func nixLiveCwds(ctx context.Context, okComms, within []string) ([]string, error) {
	ok := procOKComms(okComms)
	uid := os.Getuid()
	manager := newProcUserManager(ctx, tempProcRoot, uid)
	ns := newProcNamespaces(tempProcRoot, within, func(string, string) {})
	var cwds []string
	unread, err := procRounds(ctx, tempProcRoot, func(pid int, dir string) string {
		if ours, why := bbOurs(dir, pid, uid); !ours {
			return why // "" for another user's, or exited
		}
		cwd, err := tempProcReadlink(filepath.Join(dir, "cwd"))
		if err == nil {
			mounts, err := ns.table(pid, dir)
			if err != nil {
				return fmt.Sprintf("cannot read the mount table of pid %d: %v", pid, err)
			}
			cwds = append(cwds, filepath.Clean(strings.TrimSuffix(cwd, " (deleted)")))
			cwds = append(cwds, ns.translate(mounts, cwd)...)
			return ""
		}
		if _, statErr := os.Stat(dir); statErr != nil {
			return "" // exited
		}
		comm, state := procCommState(dir)
		zombie := state == "Z"
		if zombie {
			if _, why := procLiveThread(dir); why != "" {
				zombie, err = false, errors.New(why)
			}
		}
		if zombie || manager.lists(ok, pid, comm) || manager.passes(pid, comm) {
			return ""
		}
		return fmt.Sprintf("cannot read the cwd of pid %d (%s): %v%s", pid, comm, err, manager.doubt(pid))
	})
	if err != nil {
		if why := procReasons(manager, manager.unproven()); len(why) > 0 {
			err = fmt.Errorf("%s; %w", why[0], err)
		}
	} else if why := procReasons(manager, append(manager.settle(), unread...)); len(why) > 0 {
		err = errors.New(why[0])
	}
	if err != nil {
		NoteInventoryRefusal(ctx, err.Error())
		return nil, err
	}
	runScopeFrom(ctx).noteUserManager(manager.note())
	return cwds, nil
}
