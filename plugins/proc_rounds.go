package plugins

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"
)

// A process that is starting, changing its program or exiting can refuse a
// read for an instant. Lab sting 2026-12-28: one such git process made a whole
// bazel_bases cycle remove nothing. procRounds looks at a process that could
// not be read again, a bounded number of times, before it counts.
const procReadRounds = 5

// procRoundDelay is the wait before the second round. It doubles for each later
// one, so the rounds span three seconds: on a host at load 120 an exiting
// process refused reads for longer than half a second. Only a scan that would
// otherwise fail waits. Tests may shorten it.
var procRoundDelay = 200 * time.Millisecond

// procRounds calls inspect once for every process under procRoot, then again,
// up to procReadRounds rounds, for each process inspect could not settle and
// for every process that appeared since. inspect returns "" once a process is
// settled (read in full, gone, or excepted) and otherwise why it is not. The
// result lists, in pid order, the processes and reasons that still stand after
// the last round. A process counts as gone only when /proc no longer lists it or
// its files no longer exist: a refused read alone never settles one.
//
// Each round lists /proc again, so a child that an exiting process left behind
// is read too, when there is another round. A /proc that hides processes is an
// error (procHidden): what it does not list cannot be missed.
func procRounds(ctx context.Context, procRoot string, inspect func(pid int, dir string) string) ([]procUnread, error) {
	if err := procHidden(procRoot); err != nil {
		return nil, err
	}
	settled := map[int]bool{}
	open := map[int]string{}
	for round := 0; round < procReadRounds; round++ {
		if round > 0 {
			timer := time.NewTimer(procRoundDelay << (round - 1))
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
		entries, err := os.ReadDir(procRoot)
		if err != nil {
			return nil, err
		}
		listed := map[int]bool{}
		for _, e := range entries {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			pid, err := strconv.Atoi(e.Name())
			if err != nil {
				continue
			}
			listed[pid] = true
			if settled[pid] {
				continue
			}
			if why := inspect(pid, filepath.Join(procRoot, e.Name())); why != "" {
				open[pid] = why
				continue
			}
			settled[pid] = true
			delete(open, pid)
		}
		for pid := range open {
			if !listed[pid] {
				delete(open, pid)
			}
		}
		if len(open) == 0 {
			return nil, nil
		}
	}
	pids := make([]int, 0, len(open))
	for pid := range open {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	out := make([]procUnread, 0, len(pids))
	for _, pid := range pids {
		out = append(out, procUnread{pid, open[pid]})
	}
	return out, nil
}

// procUnread is a process that leaves an inventory incomplete, and why.
type procUnread struct {
	pid int
	why string
}

// procReasons lists the reasons of unread. Those of the user manager and its
// helper come first: a refusal shows only the first few, and without the two
// every cycle on the host refuses (TIN-7495).
func procReasons(m *procUserManager, unread []procUnread) []string {
	unread = append([]procUnread(nil), unread...)
	sort.SliceStable(unread, func(i, j int) bool { return m.rank(unread[i].pid) < m.rank(unread[j].pid) })
	var out []string
	for _, u := range unread {
		out = append(out, u.why)
	}
	return out
}
