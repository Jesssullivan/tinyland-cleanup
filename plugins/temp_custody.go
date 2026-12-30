package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Jesssullivan/tinyland-cleanup/config"
)

const disposableTempReceipt = ".tinyland-cleanup-disposable.json"

type temporaryCustodyReceipt struct {
	Path     string `json:"path"`
	OwnerUID int    `json:"owner_uid"`
	State    string `json:"state"`
	Receipt  string `json:"receipt"`
}

// tempScanRoot is one top-level entry of a temp scan path.
type tempScanRoot struct {
	name string
	path string
	info os.FileInfo // Lstat: a symlink is not a directory
}

// tempScanRootsOldestFirst lists the top-level entries of a temp scan path,
// oldest first by the modification time the staleness checks use, then by
// name. temp_scan_max_roots bounds how many roots one cycle inspects per
// path; taking the oldest first spends that budget on the roots most likely
// to be stale, a reclaimed root leaves the list, and the next cycle reaches
// further. Before this, entries came in name order, so every cycle spent the
// budget on the same lexically first roots. Entries that vanish before they
// can be inspected are left out.
func tempScanRootsOldestFirst(scanPath string) ([]tempScanRoot, error) {
	entries, err := os.ReadDir(scanPath)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	roots := make([]tempScanRoot, 0, len(entries))
	times := make([]time.Time, 0, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}
		roots = append(roots, tempScanRoot{name: entry.Name(), path: filepath.Join(scanPath, entry.Name()), info: info})
		times = append(times, effectiveModTime(info, now))
	}
	order := make([]int, len(roots))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		ta, tb := times[order[a]], times[order[b]]
		if !ta.Equal(tb) {
			return ta.Before(tb)
		}
		return roots[order[a]].name < roots[order[b]].name
	})
	sorted := make([]tempScanRoot, len(roots))
	for i, j := range order {
		sorted[i] = roots[j]
	}
	return sorted, nil
}

func temporaryRootActivityReason(roots map[string]string, path string) string {
	if reason := roots["*"]; reason != "" {
		return reason
	}
	return roots[canonicalTempArtifactPath(path)]
}

func (p *DevArtifactsPlugin) activeTemporaryRoots(ctx context.Context, cfg config.DevArtifactsConfig, home string) map[string]string {
	paths := cfg.TempScanPaths
	if p.tempActivity == nil {
		return activeTempArtifactRoots(ctx, paths, home, cfg.TempUninspectableOKComms, cfg.TempUninspectableOKUnits, tempActivityProbeTimeout(cfg))
	}
	roots, err := p.tempActivity(ctx, paths, home)
	if roots == nil {
		roots = map[string]string{}
	}
	if err != nil {
		roots["*"] = "temporary process activity could not be verified: " + err.Error()
	}
	return roots
}

// defaultTempActivityProbeTimeout bounds one temp-lane process inventory
// when dev_artifacts.temp_activity_probe_timeout is unset or not positive.
const defaultTempActivityProbeTimeout = 10 * time.Second

// tempActivityProbeTimeout is the deadline of one temp-lane process
// inventory. An inventory that runs out of time is incomplete and preserves
// every temp root, as before.
func tempActivityProbeTimeout(cfg config.DevArtifactsConfig) time.Duration {
	if d := parseNixPolicyDuration(cfg.TempActivityProbeTimeout, defaultTempActivityProbeTimeout); d > 0 {
		return d
	}
	return defaultTempActivityProbeTimeout
}

// Inspect every same-user process, including shell cwd and non-tool open files.
// Any incomplete inventory is unknown activity and protects every root. On
// Linux, okComms and okUnits name same-user processes whose cwd or open files
// may be unreadable without making the inventory incomplete (see
// temporaryRootActivityFromProc).
func inspectTemporaryRootActivity(ctx context.Context, paths []string, home string, okComms, okUnits []string, timeout time.Duration) (map[string]string, error) {
	roots := map[string]string{}
	if len(paths) == 0 {
		return roots, nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	output, err := commandContext(probeCtx, "ps", "-axo", "comm=,args=").Output()
	if err != nil {
		return roots, fmt.Errorf("ps: %w", err)
	}
	roots = tempArtifactRootsFromProcessOutput(string(output), paths, home)
	// NUL-delimited fields preserve spaces and newlines in paths; cwd records
	// are included by default alongside regular file descriptors.
	if runtime.GOOS == "linux" {
		files, err := linuxTemporaryRootActivity(probeCtx, paths, home, okComms, okUnits)
		for path, reason := range files {
			roots[path] = reason
		}
		return roots, err
	}
	var stderr bytes.Buffer
	cmd := commandContext(probeCtx, "lsof", "-nP", "-a", "-u", strconv.Itoa(os.Geteuid()), "-F0pn")
	cmd.Stderr = &stderr
	output, err = cmd.Output()
	if err != nil || stderr.Len() != 0 {
		return roots, fmt.Errorf("cwd/open-file inventory unavailable or incomplete")
	}
	for path, reason := range tempRootsFromOpenFiles(string(output), paths, home) {
		roots[path] = reason
	}
	return roots, nil
}

// Linux /proc keeps unrelated inaccessible cluster mounts outside this
// same-user observation. Permission failures for an owned process remain
// unknown unless the process is a zombie with no thread left, its comm is in
// okComms or its systemd user unit is in okUnits.
func linuxTemporaryRootActivity(ctx context.Context, paths []string, home string, okComms, okUnits []string) (map[string]string, error) {
	return temporaryRootActivityFromProc(ctx, tempProcRoot, paths, home, okComms, okUnits)
}

// tempProcReadlink and tempProcReadDir read a process's cwd and fd links.
// Tests replace them to simulate a process this user may not inspect.
var (
	tempProcReadlink = os.Readlink
	tempProcReadDir  = os.ReadDir
	// tempProcRoot is the /proc the Linux inventory reads.
	tempProcRoot = "/proc"
)

// temporaryRootActivityFromProc maps temp roots to the same-user process that
// holds them through its cwd or an open file. A same-user process whose cwd or
// open files cannot be read makes the inventory incomplete (the error), which
// protects every temp root. A process is of this user by its real, effective or
// saved uid (procOurs). Four exceptions leave the inventory complete: a
// zombie (state Z) of which no thread runs any more (procLiveThread), which
// holds no cwd or files; a process whose comm is in
// okComms, a reviewed list of non-dumpable helpers that never work inside a
// temp root (dev_artifacts.temp_uninspectable_ok_comms; the bazel_bases lane
// has the same rule as uninspectable_ok_comms), and for tailscaled only below its
// proven root parent (procUserManager.lists); and a process whose cgroup is
// a systemd user unit in okUnits (dev_artifacts.temp_uninspectable_ok_units,
// see procUserUnit), a reviewed list of services that make themselves
// non-dumpable and hold nothing in a temp root. The daemon cannot see what
// such a process holds: those exceptions are the operator's assertion, not an
// observation. The fourth is a proof: a pod process whose mounts reach none of
// the paths (procPodReach). What such a process does expose is still recorded.
//
// A process that could not be read is looked at again a few times before it
// counts (procRounds). The systemd user manager and its helper pass when the
// system manager's record proves them (procUserManager), never on an entry in
// okComms. Then a path a unix socket is bound to holds its root too.
//
// A root is also held by an environment that names it (retentionEnvVars), by a
// running process with the pid in its nix-develop-<pid>-<n> name, and by an idle
// interactive shell that may have it as TMPDIR (holdShellRoots). An empty root
// shows no other sign that it is the TMPDIR of a live shell. A pid that was
// used again keeps its root too. A container holds what it has mounted, and
// what its processes use there (procNamespaces).
func temporaryRootActivityFromProc(ctx context.Context, proc string, paths []string, home string, okComms, okUnits []string) (map[string]string, error) {
	roots := map[string]string{}
	ok := procOKComms(okComms)
	okUnit := procCommSet(okUnits)
	scanRoots := canonicalTempScanRoots(paths, home)
	// Many descriptors name the same file; each distinct path is mapped once
	// per inventory.
	mapped := map[string]string{}
	develop := developRoots(scanRoots)
	hold := func(path, why string) {
		if root := tempArtifactRootUnder(path, scanRoots); root != "" {
			roots[root] = why
		}
	}
	ns := newProcNamespaces(proc, scanRoots, hold)
	var shells []bbProc
	manager := newProcUserManager(ctx, proc, os.Geteuid())
	unread, err := procRounds(ctx, proc, func(pid int, process string) string {
		// A container of any user may have a root mounted.
		mounts, nsErr := ns.table(pid, process)
		uid := os.Geteuid()
		ours, err := procOurs(process, uid)
		if err != nil {
			return fmt.Sprintf("process ownership unknown: pid %d: %v", pid, err)
		}
		if !ours {
			return ""
		}
		// uninspectable decides an owned process whose cwd or open files
		// could not be read: "" leaves the inventory complete.
		uninspectable := func(what, left string) string {
			comm, state := procCommState(process)
			if state == "Z" {
				_, left = procLiveThread(process)
			}
			if state == "Z" && left == "" || manager.lists(ok, pid, comm) || manager.passes(pid, comm) {
				return ""
			}
			if left != "" {
				left = ": " + left
			}
			unit, known := procUserUnit(process, uid)
			if known && okUnit[unit] {
				return ""
			}
			if reach, err := procPodReach(proc, process, scanRoots); err == nil {
				if len(reach) == 0 {
					return ""
				}
				return fmt.Sprintf("owned pod process %s unavailable: pid %d (%s) has %s mounted", what, pid, comm, reach[0])
			}
			if known {
				// Named so the operator can review the unit for
				// temp_uninspectable_ok_units.
				return fmt.Sprintf("owned process %s unavailable: pid %d (%s) in unit %s%s%s", what, pid, comm, unit, left, manager.doubt(pid))
			}
			return fmt.Sprintf("owned process %s unavailable: pid %d (%s)%s%s", what, pid, comm, left, manager.doubt(pid))
		}
		// ended decides an owned process whose files are gone or were all read:
		// its first thread may have ended while another still holds a root.
		ended := func(what string) string {
			_, left := procLiveThread(process)
			if left == "" {
				return ""
			}
			return uninspectable(what, left)
		}
		record := func(path, how string) {
			path = strings.TrimSuffix(path, " (deleted)")
			root, seen := mapped[path]
			if !seen {
				root = tempArtifactRootUnder(path, scanRoots)
				mapped[path] = root
			}
			if root != "" {
				roots[root] = how + " held by pid " + strconv.Itoa(pid)
			}
			if mounts != nil {
				for _, p := range ns.translate(mounts, path) {
					hold(p, how+" held by pid "+strconv.Itoa(pid)+" through a mount")
				}
			}
		}
		if nsErr != nil {
			comm, _ := procCommState(process)
			return fmt.Sprintf("mount table of owned process unavailable: pid %d (%s): %v", pid, comm, nsErr)
		}
		if raw, err := os.ReadFile(filepath.Join(process, "cmdline")); err == nil {
			cmdline := strings.TrimSpace(strings.ReplaceAll(string(raw), "\x00", " "))
			if retentionRcFile(cmdline) != "" {
				shells = append(shells, bbProc{pid: pid, cmdline: cmdline, start: procStartTime(proc, process)})
			}
		}
		for _, root := range develop[pid] {
			roots[root] = "nix develop shell runs as pid " + strconv.Itoa(pid)
		}
		cwd, err := tempProcReadlink(filepath.Join(process, "cwd"))
		if os.IsNotExist(err) {
			return ended("cwd")
		} // exited process or kernel thread
		if err != nil {
			if why := uninspectable("cwd", ""); why != "" {
				return why
			}
		} else {
			record(cwd, "cwd/open file")
		}
		fds, err := tempProcReadDir(filepath.Join(process, "fd"))
		if os.IsNotExist(err) {
			return ended("open files")
		}
		if err != nil {
			return uninspectable("open files", "")
		}
		for _, fd := range fds {
			path, err := tempProcReadlink(filepath.Join(process, "fd", fd.Name()))
			if os.IsNotExist(err) {
				continue
			} // closed after the fd snapshot
			if err != nil {
				return uninspectable("file identity", "")
			}
			if filepath.IsAbs(path) {
				record(path, "cwd/open file")
			}
		}
		environ, err := os.ReadFile(filepath.Join(process, "environ"))
		if os.IsNotExist(err) {
			return ended("environment")
		}
		if err != nil {
			return uninspectable("environment", "")
		}
		for _, entry := range strings.Split(string(environ), "\x00") {
			name, value, _ := strings.Cut(entry, "=")
			if filepath.IsAbs(value) && slices.Contains(retentionEnvVars, name) {
				record(value, name)
			}
		}
		return ended("cwd and open files")
	})
	if err != nil {
		if why := procReasons(manager, manager.unproven()); len(why) > 0 {
			err = fmt.Errorf("%s; %w", why[0], err)
		}
		return roots, err
	}
	var table []byte
	var tableErr error
	if manager.count() > 0 {
		table, tableErr = os.ReadFile(filepath.Join(proc, "net", "unix"))
	}
	// Asked after the table is read, and also beside another refusal, which
	// would hide that of the manager.
	if why := procReasons(manager, append(manager.settle(), unread...)); len(why) > 0 {
		return roots, errors.New(why[0])
	}
	if manager.count() > 0 {
		if tableErr != nil {
			return roots, fmt.Errorf("unix socket table unreadable: %w", tableErr)
		}
		for _, path := range boundSocketPaths(string(table)) {
			for _, p := range append(ns.here(path), path) {
				hold(p, "unix socket "+path)
			}
		}
		runScopeFrom(ctx).noteUserManager(manager.note())
	}
	return roots, holdShellRoots(roots, shells, scanRoots)
}

// holdShellRoots holds the roots that may be the TMPDIR of an idle interactive
// `nix develop` shell. Such a shell sets its TMPDIR after it starts, so its
// environment does not show it (see retentionShells).
func holdShellRoots(roots map[string]string, shells []bbProc, scanRoots []string) error {
	if len(shells) == 0 {
		return nil
	}
	for _, scan := range scanRoots {
		held := pressureShells(&bbActivity{procs: shells}, scan)
		if len(held) == 0 {
			continue
		}
		entries, err := tempScanRootsOldestFirst(scan)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if why := held.holds(scan, e); why != "" {
				roots[e.path] = why
			}
		}
	}
	return nil
}

// developRoots maps the pid in each nix-develop-<pid>-<n> name directly under
// the scan roots to those directories.
func developRoots(scanRoots []string) map[int][]string {
	roots := map[int][]string{}
	for _, scan := range scanRoots {
		entries, err := os.ReadDir(scan)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if pid, ok := developPID(e.Name()); ok {
				roots[pid] = append(roots[pid], filepath.Join(scan, e.Name()))
			}
		}
	}
	return roots
}

// developPID returns the pid in a nix-develop-<pid>-<n> name.
func developPID(name string) (int, bool) {
	rest, ok := strings.CutPrefix(name, "nix-develop-")
	if !ok {
		return 0, false
	}
	digits, _, _ := strings.Cut(rest, "-")
	pid, err := strconv.Atoi(digits)
	return pid, err == nil
}

func tempRootsFromOpenFiles(output string, paths []string, home string) map[string]string {
	roots := map[string]string{}
	scanRoots := canonicalTempScanRoots(paths, home)
	pid := "unknown"
	for _, field := range strings.Split(output, "\x00") {
		field = strings.TrimLeft(field, "\n")
		if len(field) < 2 {
			continue
		}
		switch field[0] {
		case 'p':
			pid = field[1:]
		case 'n':
			path := strings.TrimSuffix(field[1:], " (deleted)")
			if root := tempArtifactRootUnder(path, scanRoots); root != "" {
				roots[root] = "cwd/open file held by pid " + pid
			}
		}
	}
	return roots
}

// Never claim a Git tree is disposable, even when it is clean and pushed.
// Dirty/untracked/ignored content and nested worktrees remain Git-owner custody.
func temporaryRootCustodyReason(ctx context.Context, root string, inventories ...temporaryMountInventory) string {
	var inventory temporaryMountInventory
	if len(inventories) > 0 {
		inventory = inventories[0]
	}
	if reason := temporaryMountProtectReason(ctx, root, inventory); reason != "" {
		return reason
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "temporary root identity is unavailable or not a real directory"
	}
	for ancestor := root; ; ancestor = filepath.Dir(ancestor) {
		if _, err := os.Lstat(filepath.Join(ancestor, ".git")); err == nil {
			return "temporary root is inside Git-owner custody"
		} else if !os.IsNotExist(err) {
			return "ancestor Git custody unavailable"
		}
		if filepath.Dir(ancestor) == ancestor {
			break
		}
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() {
		return "temporary root belongs to a different or unknown user"
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	count := 0
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := probeCtx.Err(); err != nil {
			return err
		}
		count++
		if count > 100000 {
			return fmt.Errorf("custody scan bound exceeded")
		}
		if entry.Name() == ".git" {
			return fmt.Errorf("Git worktree remains under Git-owner custody")
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		current, ok := info.Sys().(*syscall.Stat_t)
		if !ok || current.Dev != st.Dev || int(current.Uid) != os.Geteuid() {
			return fmt.Errorf("foreign owner, mount or unknown identity in temporary root")
		}
		return nil
	})
	if err != nil {
		return err.Error()
	}
	return ""
}

func releasedTemporaryRootReason(root string) string {
	path := filepath.Join(root, disposableTempReceipt)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return "disposable root custody receipt unavailable"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "disposable root custody receipt unreadable"
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || fields["owner_uid"] == nil {
		return "disposable root custody receipt has no explicit owner"
	}
	var receipt temporaryCustodyReceipt
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&receipt) != nil || decoder.Decode(new(any)) != io.EOF || receipt.State != "released" || receipt.OwnerUID != os.Geteuid() || receipt.Receipt == "" || filepath.Clean(receipt.Path) != canonicalTempArtifactPath(root) {
		return "disposable root custody receipt invalid or not released for this identity"
	}
	return ""
}

func (p *DevArtifactsPlugin) recheckTemporaryRoot(ctx context.Context, root string, previous os.FileInfo, age time.Duration, cfg config.DevArtifactsConfig) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	current, err := os.Lstat(root)
	if err != nil || !os.SameFile(previous, current) {
		return "temporary root identity changed"
	}
	if harnessSessionProtected(p, root, cfg.ProtectPaths) {
		return "root contains a protected path"
	}
	if reason := temporaryRootCustodyReason(ctx, root, p.tempMounts); reason != "" {
		return reason
	}
	home, _ := os.UserHomeDir()
	if reason := temporaryRootActivityReason(p.activeTemporaryRoots(ctx, cfg, home), root); reason != "" {
		return reason
	}
	if reason := temporaryRootIdleReason(ctx, root, age); reason != "" {
		return reason
	}
	// The walk/process checks do not hold a mount lease: observe again last.
	return temporaryMountProtectReason(ctx, root, p.tempMounts)
}

func temporaryRootIdleReason(ctx context.Context, root string, age time.Duration) string {
	newest := time.Time{}
	count := 0
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		count++
		if count > 100000 {
			return fmt.Errorf("idle scan bound exceeded")
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if staleModTime(info).After(newest) {
			newest = staleModTime(info)
		}
		return nil
	})
	if err != nil {
		return "temporary root idle age could not be verified"
	}
	if age <= 0 || newest.After(time.Now().Add(-age)) {
		return "temporary root contains recent activity"
	}

	return ""
}

// nixTempRootContentWalkLimit and nixTempRootContentTimeout bound the content
// walk of one Nix temp root, as the custody and idle walks above are bounded.
// A walk cut by either keeps the root. Tests lower the limit.
var (
	nixTempRootContentWalkLimit = 100000
	nixTempRootContentTimeout   = 5 * time.Second
)

// nixTempRootContentKeepReason reads a stale Nix temp root's content and
// returns why it stays, or "" (TIN-8526). A write deeper in a root does not
// change the root's own mtime, so the age rule alone missed live work:
//
//   - an entry modified within staleAfter keeps the root (recent content);
//   - each Git checkout inside is asked the stale work rule's closed
//     questions (gitCheckoutKeepReason). Uncommitted or untracked changes,
//     a stash, linked work trees, commits missing from every remote-tracking
//     ref, or a probe that fails or runs past its timeout keep the root. A
//     bare repository, a .hg or .jj, or more than homeLanesMaxCheckouts
//     checkouts keep it unprobed (homeLanesRepoCheck);
//   - an agent-session directory inside keeps it (TIN-5268);
//   - an unreadable entry, or a walk cut by its entry or time bound, keeps it.
//
// The walk reads modification times only. A file read but not written does
// not count, and neither does a write after the walk passed its directory.
func (p *DevArtifactsPlugin) nixTempRootContentKeepReason(ctx context.Context, root string, staleAfter time.Duration) string {
	walkCtx, cancel := context.WithTimeout(ctx, nixTempRootContentTimeout)
	defer cancel()
	now := time.Now()
	cutoff := now.Add(-staleAfter)
	recent := ""
	var checkouts []string
	count := 0
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := walkCtx.Err(); err != nil {
			return err
		}
		if count++; count > nixTempRootContentWalkLimit {
			return fmt.Errorf("content walk bound of %d entries exceeded", nixTempRootContentWalkLimit)
		}
		if err := homeLanesRepoCheck(root, path, entry, &checkouts); err != nil {
			return err
		}
		if path != root && entry.IsDir() && isAgentSessionDir(path) {
			return fmt.Errorf("agent-session directory %s inside (TIN-5268)", entry.Name())
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if t := effectiveModTime(info, now); t.After(cutoff) {
			recent = "recent content: " + path + " modified " + t.UTC().Format(time.RFC3339) + ", within " + formatDevArtifactAge(staleAfter)
			return errHomeLanesRecent
		}
		return nil
	})
	switch {
	case recent != "":
		return recent
	case err != nil:
		return "content could not be verified: " + err.Error()
	}
	for _, dir := range checkouts {
		if why := gitCheckoutKeepReason(ctx, p.gitPath, p.gitTimeout, dir); why != "" {
			return why
		}
	}
	return ""
}

func (p *DevArtifactsPlugin) planDisposableTemporaryRoots(ctx context.Context, scanPath, home string, level CleanupLevel, cfg config.DevArtifactsConfig, activity map[string]string, targets *[]CleanupTarget, budget *devArtifactScanBudget) {
	if !cfg.TempRootCleanup {
		return
	}
	age := parseNixPolicyDuration(cfg.TempArtifactStaleAfter, 7*24*time.Hour)
	entries, err := tempScanRootsOldestFirst(scanPath)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.info.IsDir() || isNixTemporaryRootName(entry.name) || isHarnessScratchContainer(entry.name, cfg) {
			continue
		}
		root := entry.path
		if !pathExists(filepath.Join(root, disposableTempReceipt)) {
			continue
		}
		if err := budget.checkTempRoot(ctx, root); err != nil {
			return
		}
		info, err := os.Lstat(root)
		if err != nil {
			continue
		}
		reason := releasedTemporaryRootReason(root)
		if reason == "" {
			reason = temporaryRootActivityReason(activity, root)
		}
		if reason == "" {
			reason = p.recheckTemporaryRoot(ctx, root, info, age, cfg)
		}
		target := CleanupTarget{Type: "disposable-temp-root", Name: entry.name, Path: root, Action: "protect", Protected: true, Reason: reason}
		if reason == "" {
			target.Bytes, err = getDirAllocatedBytesContext(ctx, root)
			if err != nil {
				target.Reason = "temporary root size could not be verified"
			} else if level < LevelAggressive {
				target.Action = "report"
				target.Reason = "root reaping requires aggressive or critical cleanup level"
			} else {
				target.Action = "delete"
				target.Protected = false
				target.Reason = "released disposable root is idle past configured age"
			}
		}
		annotateCleanupTargetPolicy(&target, CleanupTierDestructive, hostReclaimForAction(target.Action))
		*targets = append(*targets, target)
	}
}

func (p *DevArtifactsPlugin) cleanDisposableTemporaryRoots(ctx context.Context, scanPath, home string, level CleanupLevel, cfg config.DevArtifactsConfig, activity map[string]string, logger *slog.Logger, budget *devArtifactScanBudget) int64 {
	identities := map[string]os.FileInfo{}
	entries, err := os.ReadDir(scanPath)
	if err != nil {
		return 0
	}
	for _, entry := range entries {
		root := filepath.Join(scanPath, entry.Name())
		if info, err := os.Lstat(root); err == nil {
			identities[root] = info
		}
	}
	var targets []CleanupTarget
	p.planDisposableTemporaryRoots(ctx, scanPath, home, level, cfg, activity, &targets, budget)
	var freed int64
	for _, target := range targets {
		if target.Action != "delete" {
			continue
		}
		info := identities[target.Path]
		if info == nil {
			continue
		}
		// Fresh check immediately before mutation; a planning decision is no lease.
		if releasedTemporaryRootReason(target.Path) != "" || p.recheckTemporaryRoot(ctx, target.Path, info, parseNixPolicyDuration(cfg.TempArtifactStaleAfter, 7*24*time.Hour), cfg) != "" {
			continue
		}
		if err := p.removeDevArtifactPath(target.Path, logger); err != nil {
			continue
		}
		freed += target.Bytes
	}
	return freed
}
