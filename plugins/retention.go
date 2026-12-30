package plugins

// retention.go owns age retention for stale temp, cache and build output
// (TIN-7495, TIN-3082, operator ruling 2026-10-29 "Fix tinyland-cleanup
// first").
//
// Why: on 2026-10-27 sting's 64 GiB /srv/fast-local/tmp-agents quota had
// 2.1 GB free with 2409 nix-shell.* roots whose pytest-of-jess subtrees
// allocated about 13.3 GB, rebuildable Cargo build directories under
// /srv/cache regrew with no retention, and pzm's data volume reached 0 bytes
// free. The dev_artifacts temp lane only reaps Nix roots at aggressive or
// critical level and judges them by the root's own mtime.
//
// Rules:
//
//   - tmp_agents: a top-level directory of a configured root whose name
//     matches name_globs (default nix-shell.*) is removed when nothing inside
//     changed (mtime or ctime) within max_age (default 24h) and no live
//     process references it: no cwd, root, open file, memory mapping or
//     command line there, and no TMPDIR, TMP, TEMP or TEMPDIR pointing inside.
//     An empty directory gets every one of these checks too: it can be the
//     TMPDIR of a live shell.
//   - cargo_targets: a Cargo target or build directory (CACHEDIR.TAG or
//     .rustc_info.json) under a configured root whose newest change is older
//     than max_age (default 7d) is removed, never while a cargo or rustc
//     process runs anywhere on the host.
//   - free_space_floor: every listed volume with less than floor_gib free
//     raises an alert line. It never deletes.
//   - darwin_leftovers: superseded Autodesk Fusion webdeploy builds and the
//     Claude desktop vm_bundles directory are reported with their sizes. It
//     never deletes.
//
// Every deleting rule reports only until its own delete flag is true. A tree
// is always kept when it belongs to another user, crosses a mount, contains
// a .git, holds agent-session data (TIN-5268), is covered by
// dev_artifacts.protect_paths, sits in a dirty or unpushed Git work tree,
// exceeds its walk bound, or when the process inventory is incomplete. Sizes
// are allocated blocks, so sparse files count what they occupy. Every check
// runs again immediately before removal.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Jesssullivan/tinyland-cleanup/config"
)

const retentionPluginName = "retention"

const (
	retentionRuleTmpAgents       = "tmp_agents"
	retentionRuleCargoTargets    = "cargo_targets"
	retentionRuleDarwinLeftovers = "darwin_leftovers"
)

// retentionEnvVars are the environment variables whose values hold a temp
// root: nix-shell points TMPDIR at its nix-shell.* directory, and nix develop
// keeps the structured attributes of a derivation in its nix-develop-*
// directory and names the two files in NIX_ATTRS_*_FILE.
var retentionEnvVars = []string{"TMPDIR", "TMP", "TEMP", "TEMPDIR", "NIX_ATTRS_SH_FILE", "NIX_ATTRS_JSON_FILE"}

// retentionActivityMaxAge is how old a process inventory may be when a
// removal is decided; an older one is taken again.
const retentionActivityMaxAge = 30 * time.Second

// RetentionPlugin applies the age retention rules (TIN-7495, TIN-3082).
type RetentionPlugin struct {
	// Test seams; nil or zero means the real implementation.
	now       func() time.Time
	activity  func(ctx context.Context, opts bbActivityOptions) *bbActivity
	removeAll func(path string) error
	statfs    func(path string) (bbUsage, error)
	lsof      string
	uid       int
	home      string
	user      string
	tmpdir    string
	goos      string
	// gcrootsDir replaces /nix/var/nix/gcroots/auto and socketTable
	// replaces /proc/net/unix in tests.
	gcrootsDir  string
	socketTable string
	// device replaces retentionDevice (a root's device id) in tests.
	device func(path string) (uint64, error)
	// mountPoints replaces bbMountPoints in tests.
	mountPoints func() ([]string, error)
	// host is what decisions against one inventory share (see hostState).
	host *retentionHost

	mu      sync.Mutex
	lastRun time.Time

	// fmu guards the floor tracking and the pressure pass times.
	fmu          sync.Mutex
	floors       map[string]*retentionFloorTrack
	pressureLast map[string]time.Time
}

// NewRetentionPlugin creates the retention plugin with the host environment.
func NewRetentionPlugin() *RetentionPlugin {
	home, _ := os.UserHomeDir()
	name := os.Getenv("USER")
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	lsof, _ := exec.LookPath("lsof")
	return &RetentionPlugin{
		uid: os.Geteuid(), home: home, user: name, tmpdir: os.Getenv("TMPDIR"),
		lsof: lsof, goos: runtime.GOOS,
	}
}

// Name returns the plugin identifier.
func (p *RetentionPlugin) Name() string { return retentionPluginName }

// Description returns the plugin description.
func (p *RetentionPlugin) Description() string {
	return "Age retention for stale agent temp roots and Cargo build dirs, a free-space floor alert, and report-only Darwin leftovers (TIN-7495, TIN-3082)"
}

// SupportedPlatforms returns supported platforms.
func (p *RetentionPlugin) SupportedPlatforms() []string {
	return []string{PlatformLinux, PlatformDarwin}
}

// Enabled checks if the plugin is enabled.
func (p *RetentionPlugin) Enabled(cfg *config.Config) bool { return cfg.Enable.Retention }

// LevelIndependent runs the plugin every cycle: age retention and the floor
// alert do not wait for the pressure ladder. retention.interval throttles it.
func (p *RetentionPlugin) LevelIndependent() bool { return true }

func (p *RetentionPlugin) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *RetentionPlugin) scan(ctx context.Context, opts bbActivityOptions) *bbActivity {
	if p.activity != nil {
		return p.activity(ctx, opts)
	}
	return bbScanActivity(ctx, opts)
}

func (p *RetentionPlugin) remove(path string) error {
	if p.removeAll != nil {
		return p.removeAll(path)
	}
	if err := os.RemoveAll(path); err != nil {
		// Nix and Bazel copies leave read-only directories behind.
		_ = bbMakeWritable(path)
		return os.RemoveAll(path)
	}
	return nil
}

func (p *RetentionPlugin) usage(path string) (bbUsage, error) {
	if p.statfs != nil {
		return p.statfs(path)
	}
	return bbStatfsUsage(path)
}

func (p *RetentionPlugin) platform() string {
	if p.goos != "" {
		return p.goos
	}
	return runtime.GOOS
}

// retentionCandidate is one inspected tree and the decision about it.
type retentionCandidate struct {
	rule   string
	root   string
	path   string
	info   os.FileInfo
	maxAge time.Duration
	target CleanupTarget
}

// retentionPass is one evaluation of every rule.
type retentionPass struct {
	candidates []retentionCandidate
	reports    []CleanupTarget
	warnings   []string
	alerts     []string
	metadata   map[string]string
	// floors are the free-space floor readings: path, free bytes, floor.
	floors []retentionFloorReading
}

type retentionFloorReading struct {
	path        string
	free, floor uint64
}

func (p *RetentionPlugin) activityOptions(cfg *config.Config, roots []string) bbActivityOptions {
	var within []string
	for _, r := range roots {
		within = append(within, uniquePaths(r, resolvedOrSelf(r))...)
	}
	return bbActivityOptions{
		Lsof:        p.lsof,
		LsofTimeout: 120 * time.Second,
		UseLsof:     p.platform() == PlatformDarwin,
		OKComms:     cfg.Retention.UninspectableOKComms,
		Within:      within,
		EnvVars:     retentionEnvVars,
		// tmpTreeHold compares them with the age of a nix-shell.* tree.
		StartTimes: cfg.Retention.TmpAgents.Enabled,
		// Someone is logged in over SSH most of the time.
		SSHDSessionSockets: true,
	}
}

// expandRoots expands and cleans roots and keeps the existing directories.
func (p *RetentionPlugin) expandRoots(roots []string) (existing []string, missing []string) {
	seen := map[string]bool{}
	for _, r := range roots {
		r = filepath.Clean(config.ExpandUserPath(r, p.home, p.user))
		if seen[r] || !filepath.IsAbs(r) || r == "/" {
			continue
		}
		seen[r] = true
		if info, err := os.Stat(r); err == nil && info.IsDir() {
			existing = append(existing, r)
		} else {
			missing = append(missing, r)
		}
	}
	return existing, missing
}

// evaluate builds the whole pass. It never removes anything.
func (p *RetentionPlugin) evaluate(ctx context.Context, cfg *config.Config) *retentionPass {
	rc := cfg.Retention
	pass := &retentionPass{metadata: map[string]string{}}
	if err := rc.Validate(); err != nil {
		pass.warnings = append(pass.warnings, "invalid retention policy, deleting rules skipped: "+err.Error())
		p.evaluateFloors(cfg, nil, pass)
		return pass
	}

	var tmpRoots, cargoRoots []string
	if rc.TmpAgents.Enabled {
		var missing []string
		tmpRoots, missing = p.expandRoots(rc.TmpAgents.Roots)
		for _, m := range missing {
			pass.metadata["tmp_agents.missing_root."+m] = "true"
		}
	}
	if rc.CargoTargets.Enabled {
		var missing []string
		cargoRoots, missing = p.expandRoots(rc.CargoTargets.Roots)
		for _, m := range missing {
			pass.metadata["cargo_targets.missing_root."+m] = "true"
		}
	}

	if len(tmpRoots)+len(cargoRoots) > 0 {
		activity := p.scan(ctx, p.activityOptions(cfg, append(append([]string{}, tmpRoots...), cargoRoots...)))
		if why := activity.complete(); why != "" {
			// Without this line a pass that can remove nothing says nothing:
			// sting's took a day and a half to notice (2026-12-28).
			pass.warnings = append(pass.warnings, "every tree kept: "+why)
		}
		if len(activity.pods) > 0 {
			pass.metadata["activity.pod_processes"] = strconv.Itoa(len(activity.pods))
		}
		if len(activity.skipped) > 0 {
			pass.metadata["activity.ssh_sessions"] = strconv.Itoa(len(activity.skipped))
		}
		deny := p.hostState(cfg, activity).deny
		git := newDevArtifactGitTracker()
		if len(tmpRoots) > 0 {
			p.evaluateTmpAgents(ctx, cfg, tmpRoots, activity, deny, git, pass)
		}
		if len(cargoRoots) > 0 {
			p.evaluateCargoTargets(ctx, cfg, cargoRoots, activity, deny, git, pass)
		}
	}

	p.evaluateFloors(cfg, append(append([]string{}, tmpRoots...), cargoRoots...), pass)
	if rc.DarwinLeftovers.Enabled && p.platform() == PlatformDarwin {
		p.evaluateDarwinLeftovers(ctx, cfg, pass)
	}
	p.summarize(pass)
	return pass
}

func (p *RetentionPlugin) evaluateTmpAgents(ctx context.Context, cfg *config.Config, roots []string, activity *bbActivity, deny *agentSessionDeny, git *devArtifactGitTracker, pass *retentionPass) {
	tc := cfg.Retention.TmpAgents
	maxAge, _ := config.ParseDuration(tc.MaxAge)
	for _, root := range roots {
		entries, err := tempScanRootsOldestFirst(root)
		if err != nil {
			pass.warnings = append(pass.warnings, fmt.Sprintf("tmp_agents root %s unreadable: %v", root, err))
			continue
		}
		inspected := 0
		for _, e := range entries {
			if ctx.Err() != nil {
				pass.warnings = append(pass.warnings, "tmp_agents pass interrupted")
				return
			}
			if !e.info.IsDir() || !retentionNameMatches(e.name, tc.NameGlobs) {
				continue // files, symlinks and other names are never candidates
			}
			if tc.MaxDirsPerCycle > 0 && inspected >= tc.MaxDirsPerCycle {
				pass.warnings = append(pass.warnings, fmt.Sprintf("tmp_agents root %s: max_dirs_per_cycle %d reached; the rest wait for the next pass", root, tc.MaxDirsPerCycle))
				break
			}
			inspected++
			c := retentionCandidate{rule: retentionRuleTmpAgents, root: root, path: e.path, info: e.info, maxAge: maxAge}
			c.target = p.decide(ctx, cfg, c, tc.Delete, tc.MaxEntriesPerDir, activity, deny, git, "")
			pass.candidates = append(pass.candidates, c)
		}
	}
}

func (p *RetentionPlugin) evaluateCargoTargets(ctx context.Context, cfg *config.Config, roots []string, activity *bbActivity, deny *agentSessionDeny, git *devArtifactGitTracker, pass *retentionPass) {
	cc := cfg.Retention.CargoTargets
	maxAge, _ := config.ParseDuration(cc.MaxAge)
	busy := retentionBusyProcess(activity, cc.BusyProcesses)
	if busy != "" {
		pass.metadata["cargo_targets.busy"] = busy
	}
	depth := cc.MaxDepth
	if depth <= 0 {
		depth = 3
	}
	for _, root := range roots {
		for _, path := range findCargoTargetDirs(ctx, root, depth) {
			if ctx.Err() != nil {
				pass.warnings = append(pass.warnings, "cargo_targets pass interrupted")
				return
			}
			info, err := os.Lstat(path)
			if err != nil || !info.IsDir() {
				continue
			}
			c := retentionCandidate{rule: retentionRuleCargoTargets, root: root, path: path, info: info, maxAge: maxAge}
			c.target = p.decide(ctx, cfg, c, cc.Delete, cc.MaxEntriesPerTarget, activity, deny, git, busy)
			pass.candidates = append(pass.candidates, c)
		}
	}
}

// findCargoTargetDirs lists Cargo target or build directories under root, at
// most depth levels down. A target directory is not searched further, and
// symlinks and .git directories are never entered.
func findCargoTargetDirs(ctx context.Context, root string, depth int) []string {
	var out []string
	var walk func(dir string, level int)
	walk = func(dir string, level int) {
		if ctx.Err() != nil || level > depth {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, e := range entries {
			if !e.IsDir() || e.Type()&fs.ModeSymlink != 0 || e.Name() == ".git" {
				continue
			}
			path := filepath.Join(dir, e.Name())
			if isCargoTargetDir(path) {
				out = append(out, path)
				continue
			}
			walk(path, level+1)
		}
	}
	walk(root, 1)
	return out
}

// isCargoTargetDir recognises a Cargo target or build-dir by the files Cargo
// writes at its top: CACHEDIR.TAG and .rustc_info.json.
func isCargoTargetDir(path string) bool {
	return bbIsRegular(filepath.Join(path, "CACHEDIR.TAG")) || bbIsRegular(filepath.Join(path, ".rustc_info.json"))
}

// retentionBusyProcess names the first process whose argv[0] base name is a
// listed name or that name followed by "-" (cargo-nextest, rustc-wrapper).
func retentionBusyProcess(activity *bbActivity, names []string) string {
	if activity == nil {
		return ""
	}
	for _, proc := range activity.procs {
		fields := strings.Fields(proc.cmdline)
		if len(fields) == 0 {
			continue
		}
		base := filepath.Base(fields[0])
		for _, n := range names {
			if n != "" && (base == n || strings.HasPrefix(base, n+"-")) {
				return fmt.Sprintf("pid %d (%s) is running", proc.pid, base)
			}
		}
	}
	return ""
}

func retentionNameMatches(name string, globs []string) bool {
	for _, g := range globs {
		if ok, _ := filepath.Match(g, name); ok {
			return true
		}
	}
	return false
}

// decide applies every rule to one tree and returns its target. busy, when
// set, keeps the tree whatever else holds.
func (p *RetentionPlugin) decide(ctx context.Context, cfg *config.Config, c retentionCandidate, deleteFlag bool, walkLimit int, activity *bbActivity, deny *agentSessionDeny, git *devArtifactGitTracker, busy string) (target CleanupTarget) {
	path := c.path
	target = CleanupTarget{
		Type: retentionTargetType(c.rule), Name: filepath.Base(path), Path: path,
		Action: "keep", Protected: true,
	}
	// A live reference is recorded whatever else keeps the tree, so the
	// report counts live trees even when a structural rule decides first.
	liveWhy := ""
	if live := activity.blockers(path); len(live) > 0 {
		liveWhy = live[0]
	}
	// The reclaim class follows the final action (delete: host, else none).
	defer func() {
		if liveWhy != "" && target.Protected && !strings.HasPrefix(target.Reason, "live reference") {
			target.Active = true
			target.Reason += "; also live reference: " + liveWhy
		}
		annotateCleanupTargetPolicy(&target, CleanupTierWarm, hostReclaimForAction(target.Action))
	}()

	if why, denied := deny.denied(path); denied {
		target.Reason = why
		return target
	}
	if why, denied := deny.containsDenied(path); denied {
		target.Reason = why
		return target
	}
	for _, prefix := range cfg.DevArtifacts.ProtectPaths {
		if prefix != "" && strings.HasPrefix(path, prefix) {
			target.Reason = "covered by dev_artifacts.protect_paths " + prefix
			return target
		}
	}
	st, ok := c.info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != p.uid {
		target.Reason = "belongs to another or unknown user"
		return target
	}

	var fixtureParents []string
	if c.rule == retentionRuleTmpAgents {
		fixtureParents = cfg.Retention.TmpAgents.FixtureRepoParents
	}
	stats, why := p.walkTree(ctx, path, uint64(st.Dev), walkLimit, fixtureParents, cfg.Retention.TmpAgents.FixtureReposWithRemote, cfg.Retention.TmpAgents.KeepFixturesWithoutConfig)
	target.Bytes = stats.allocated
	target.gitCustody = stats.gitCustody
	if stats.apparent != stats.allocated {
		target.LogicalBytes = stats.apparent
	}
	if why != "" {
		target.Reason = why
		return target
	}
	now := p.clock()
	if stats.newest.After(now.Add(-c.maxAge)) {
		target.Reason = fmt.Sprintf("recent change %s is within %s", stats.newest.UTC().Format(time.RFC3339), formatDevArtifactAge(c.maxAge))
		return target
	}
	if why := retentionGitReason(ctx, git, path); why != "" {
		target.Reason = why
		target.gitCustody = gitCustodyWorkTree
		return target
	}
	if busy != "" {
		target.Active = true
		target.Reason = "cargo_targets skipped while a build runs: " + busy
		return target
	}
	if why := activity.complete(); why != "" {
		target.Reason = why
		return target
	}
	if liveWhy != "" {
		target.Active = true
		target.Reason = "live reference: " + liveWhy
		return target
	}

	if c.rule == retentionRuleTmpAgents {
		if why := p.tmpTreeHold(cfg, c, activity); why != "" {
			target.Active = true
			target.Reason = why
			return target
		}
	}

	target.Protected = false
	reason := fmt.Sprintf("newest change %s is older than %s with no live reference", stats.newest.UTC().Format(time.RFC3339), formatDevArtifactAge(c.maxAge))
	if stats.fixtureRepos > 0 {
		kind := "remote-less fixture repo(s)"
		if c.rule == retentionRuleTmpAgents && cfg.Retention.TmpAgents.FixtureReposWithRemote {
			kind = "fixture repo(s), remotes allowed"
		}
		reason += fmt.Sprintf("; holds %d %s", stats.fixtureRepos, kind)
	}
	if deleteFlag {
		target.Action = "delete"
		target.Reason = reason
	} else {
		target.Action = "report"
		target.Reason = "would remove (report only; set retention." + c.rule + ".delete): " + reason
	}
	return target
}

// retentionHost is host state that every decision against one process inventory
// shares: the agent-session deny set and the Nix GC roots. Both list
// directories with thousands of entries, so a pass over thousands of trees
// must not read them once per tree. An inventory is at most
// retentionActivityMaxAge old at a removal, and so is this.
type retentionHost struct {
	activity   *bbActivity
	deny       *agentSessionDeny
	gcroots    []string
	gcrootsErr error
}

func (p *RetentionPlugin) hostState(cfg *config.Config, activity *bbActivity) *retentionHost {
	if p.host == nil || p.host.activity != activity {
		h := &retentionHost{activity: activity, deny: newAgentSessionDeny(p.home, p.uid, p.tmpdir, cfg.AgentSession.ExtraPaths, nil)}
		h.gcroots, h.gcrootsErr = readAutoGCRoots(p.gcrootsAutoDir())
		p.host = h
	}
	return p.host
}

// tmpTreeHold returns why a tree may be in use although no process refers to
// it: a Nix GC root link inside, or an idle interactive nix develop shell,
// whose TMPDIR the process table does not show (see retentionShells).
func (p *RetentionPlugin) tmpTreeHold(cfg *config.Config, c retentionCandidate, activity *bbActivity) string {
	e := tempScanRoot{name: filepath.Base(c.path), path: c.path, info: c.info}
	if why := pressureShells(activity, c.root).holds(c.root, e); why != "" {
		return why
	}
	if why := developOwner(activity, e); why != "" {
		return why
	}
	host := p.hostState(cfg, activity)
	if host.gcrootsErr != nil {
		return "Nix GC roots unreadable: " + host.gcrootsErr.Error()
	}
	return gcRootInside(host.gcroots, c.path)
}

// gcRootInside names a Nix GC root link at or below path. Nix records the
// target as given or from getcwd(), so a root reached through a link (Darwin
// /tmp, /var/folders) is matched both ways.
func gcRootInside(roots []string, path string) string {
	real := resolvedOrSelf(path)
	for _, g := range roots {
		if g == path || bbUnder(g, path) || g == real || bbUnder(g, real) {
			return "holds a Nix GC root link " + g
		}
	}
	return ""
}

func retentionTargetType(rule string) string {
	switch rule {
	case retentionRuleTmpAgents:
		return "tmp-agents-root"
	case retentionRuleCargoTargets:
		return "cargo-target"
	default:
		return "darwin-leftover"
	}
}

// retentionGitReason keeps a tree that holds files a Git repository tracks,
// or that sits in a work tree with uncommitted changes, unpushed commits or
// no upstream.
func retentionGitReason(ctx context.Context, git *devArtifactGitTracker, path string) string {
	repo := git.repoRootForPath(path)
	if repo == "" {
		return ""
	}
	if git.ContainsTrackedFiles(path) {
		return "holds files tracked by the Git repository at " + repo
	}
	if why := gitWorktreeProtectReason(ctx, repo); why != "" {
		return why + " (" + repo + ")"
	}
	return ""
}

// retentionTreeStats is what one walk learned about a tree.
type retentionTreeStats struct {
	newest    time.Time
	allocated int64
	apparent  int64
	entries   int
	// fixtureRepos counts the fixture repositories inside.
	fixtureRepos int
	// gitCustody is why a .git inside keeps the tree, if one does.
	gitCustody string
}

// gitCustodyWorkTree is the summary label for a retentionGitReason keep, whose
// own text names a path.
const gitCustodyWorkTree = "tracked files or unsaved work in a Git work tree"

// walkTree measures a tree and applies the structural rules. A non-empty
// reason keeps the tree.
//
// A .git keeps the tree unless it is a fixture repository (see
// retentionFixtureRepo) and fixtureParents is not empty.
func (p *RetentionPlugin) walkTree(ctx context.Context, path string, dev uint64, limit int, fixtureParents []string, allowRemote, keepWithoutConfig bool) (retentionTreeStats, string) {
	var stats retentionTreeStats
	now := p.clock()
	err := filepath.WalkDir(path, func(walked string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		stats.entries++
		if limit > 0 && stats.entries > limit {
			return fmt.Errorf("walk bound %d exceeded", limit)
		}
		if walked != path && d.Name() == config.RetentionKeepMarker {
			return errors.New("holds keep marker " + d.Name())
		}
		if d.Name() == ".git" {
			if why := retentionFixtureRepo(path, walked, d, fixtureParents, allowRemote, keepWithoutConfig); why != "" {
				stats.gitCustody = why
				return errors.New("contains a Git repository (.git): Git custody (" + why + ")")
			}
			stats.fixtureRepos++
		}
		if why := retentionOtherRepo(path, walked, d, fixtureParents, allowRemote); why != "" {
			stats.gitCustody = why
			return errors.New("kept for Git custody: " + why)
		}
		if walked != path && d.IsDir() && isAgentSessionDir(walked) {
			return errors.New("contains agent-session directory " + d.Name() + " (TIN-5268)")
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		cur, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || uint64(cur.Dev) != dev || int(cur.Uid) != p.uid {
			return errors.New("foreign owner, mount or unknown identity inside")
		}
		if t := effectiveModTime(fi, now); t.After(stats.newest) {
			stats.newest = t
		}
		if ct, ok := changeTime(fi); ok && !ct.After(now.Add(futureMtimeTolerance)) && ct.After(stats.newest) {
			stats.newest = ct
		}
		// Allocated blocks, not the apparent size: pytest stages sparse
		// multi-GB fixtures that occupy nothing (TIN-7495).
		stats.allocated += int64(cur.Blocks) * 512
		if fi.Mode().IsRegular() {
			stats.apparent += fi.Size()
		} else {
			stats.apparent += int64(cur.Blocks) * 512
		}
		return nil
	})
	if err != nil {
		return stats, "kept: " + err.Error()
	}
	return stats, ""
}

var (
	// pytestUserDir is the pytest basetemp root, which names its user.
	pytestUserDir = regexp.MustCompile(`^pytest-of-.+$`)
	// pytestRunDir is the numbered run directory pytest makes.
	pytestRunDir = regexp.MustCompile(`^pytest-[0-9]+$`)
	// coreWorktreeLine is a core.worktree setting, lower-cased.
	coreWorktreeLine = regexp.MustCompile(`(^|\])\s*worktree\s*=`)
)

// retentionFixtureRepo decides whether one .git inside a stale tmp_agents
// tree is a test fixture repository that may go with the tree (operator
// ruling TIN-7495 2026-10-29, "Allow removing remote-less fixture repos").
// It returns "" for a fixture repository and the reason to keep otherwise.
// A fixture repository is all of:
//
//   - a real .git directory (a .git file links a work tree to a repository
//     elsewhere, so it is never a fixture);
//   - below a path element of the tree that matches a fixture parent glob
//     (default pytest-of-*, the pytest basetemp root);
//   - a config that is a regular file with no [include] section, and no
//     [remote] section unless allowRemote is set (fixture_repos_with_remote,
//     operator ruling TIN-5770 2026-12-17), read directly;
//   - or no config at all, inside a numbered pytest run and with nothing in
//     the .git but a HEAD (see isHandMadeGit). Tests write such fakes by
//     hand. keepWithoutConfig (keep_fixtures_without_config) keeps such a tree,
//     as 0.5.5 did. Any other failure to read the config keeps the tree;
//   - no linked work trees (.git/worktrees), no commondir, no
//     config.worktree and no core.worktree;
//   - with allowRemote, inside a numbered pytest run (pytest-of-*/pytest-N/),
//     so a checkout that only sits below such a name is kept.
//
// Two users elsewhere are not visible from here: a clone that borrows objects
// (git clone --shared), and a work tree made with --separate-git-dir, which
// writes no core.worktree.
func retentionFixtureRepo(tree, gitPath string, d fs.DirEntry, parents []string, allowRemote, keepWithoutConfig bool) string {
	if len(parents) == 0 {
		return "fixture repositories are not allowed"
	}
	if !d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
		return ".git is not a directory"
	}
	rel, err := filepath.Rel(tree, filepath.Dir(gitPath))
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return "repository at the tree root"
	}
	elems := strings.Split(rel, string(os.PathSeparator))
	if !underFixtureParent(elems, parents, allowRemote) {
		return "not under a fixture parent " + strings.Join(parents, ", ")
	}
	raw, absent, why := readFixtureConfig(gitPath)
	if why != "" {
		return why
	}
	if absent {
		if keepWithoutConfig {
			return "config missing (keep_fixtures_without_config)"
		}
		if !inPytestRun(elems) {
			return "config missing outside a numbered pytest run"
		}
		if !isHandMadeGit(gitPath) {
			return "config missing but .git holds more than a HEAD"
		}
	}
	for _, line := range strings.Split(string(raw), "\n") {
		l := strings.ToLower(strings.TrimSpace(line))
		if strings.HasPrefix(l, "#") || strings.HasPrefix(l, ";") {
			continue
		}
		// Git allows several sections on one line, so look past its start.
		if !allowRemote && strings.Contains(l, "[remote") {
			return "a remote is configured"
		}
		if strings.Contains(l, "[include") {
			return "config includes another file"
		}
		if coreWorktreeLine.MatchString(l) {
			return "work tree is elsewhere (core.worktree)"
		}
	}
	if _, err := os.Lstat(filepath.Join(gitPath, "config.worktree")); err == nil {
		return "has a config.worktree"
	}
	if _, err := os.Lstat(filepath.Join(gitPath, "commondir")); err == nil {
		return "linked work tree (commondir)"
	}
	if entries, err := os.ReadDir(filepath.Join(gitPath, "worktrees")); err == nil && len(entries) > 0 {
		return "has linked work trees"
	}
	return ""
}

// underFixtureParent reports whether a repository, given as path elements below
// the tree, sits below a fixture parent, and with allowRemote inside a numbered
// pytest run there.
func underFixtureParent(elems []string, parents []string, allowRemote bool) bool {
	for i, e := range elems[:len(elems)-1] {
		if retentionNameMatches(e, parents) && (!allowRemote || (i+2 < len(elems) && pytestRunDir.MatchString(elems[i+1]))) {
			return true
		}
	}
	return false
}

// retentionOtherRepo returns why a repository with no .git keeps the tree, or
// "": a bare one (homeLanesBareRepo), a .hg or a .jj. Its commits may be nowhere
// else. A bare one under a fixture parent is a test's remote, and one inside a
// .git was judged with it.
func retentionOtherRepo(tree, walked string, d fs.DirEntry, parents []string, allowRemote bool) string {
	switch {
	case !d.IsDir():
		return ""
	case d.Name() == ".hg" || d.Name() == ".jj":
		return "a " + d.Name() + " repository"
	case !homeLanesBareRepo(walked):
		return ""
	}
	rel, err := filepath.Rel(tree, walked)
	if err == nil && (homeLanesInGitDir(rel) || underFixtureParent(strings.Split(rel, string(os.PathSeparator)), parents, allowRemote)) {
		return ""
	}
	return "a bare repository"
}

// Test seams for reading one .git/config.
var (
	retentionLstat    = os.Lstat
	retentionReadFile = os.ReadFile
)

// readFixtureConfig reads the config of one .git directory. absent is true
// only when lstat reports that no entry has that name. why is the reason to
// keep the tree for every other case without a readable regular file: a
// permission or I/O error, a directory, a symlink wherever it leads.
func readFixtureConfig(gitPath string) (raw []byte, absent bool, why string) {
	path := filepath.Join(gitPath, "config")
	info, err := retentionLstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, true, ""
	}
	if err != nil {
		return nil, false, "config unreadable"
	}
	if !info.Mode().IsRegular() {
		return nil, false, "config is not a regular file"
	}
	if raw, err = retentionReadFile(path); err != nil {
		return nil, false, "config unreadable"
	}
	return raw, false, ""
}

// inPytestRun reports whether a repository, given as path elements below the
// tree, sits inside pytest-of-<user>/pytest-<N>/.
func inPytestRun(elems []string) bool {
	for i := 0; i+2 < len(elems); i++ {
		if pytestUserDir.MatchString(elems[i]) && pytestRunDir.MatchString(elems[i+1]) {
			return true
		}
	}
	return false
}

// isHandMadeGit reports whether a .git without a config is a fake a test made
// by hand: empty, or a HEAD file and an empty objects directory at most. Such
// a .git holds no commit, ref, remote or submodule. Anything more may be a
// repository that lost its config or a clone that has not written it yet. A
// list of what may be there also covers ref formats and folders that a list
// of remote traces would miss (reftable, modules, a mirror's own refs).
func isHandMadeGit(gitPath string) bool {
	entries, err := os.ReadDir(gitPath)
	if err != nil {
		return false
	}
	for _, e := range entries {
		switch {
		case e.Name() == "HEAD" && e.Type().IsRegular():
		case e.Name() == "objects" && e.IsDir():
			if inside, err := os.ReadDir(filepath.Join(gitPath, "objects")); err != nil || len(inside) > 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// gitCustodySummary counts the trees kept for Git custody by reason, the most
// common first.
func gitCustodySummary(candidates []retentionCandidate) (trees int, reasons string) {
	counts := map[string]int{}
	for _, c := range candidates {
		if why := c.target.gitCustody; why != "" {
			counts[why]++
			trees++
		}
	}
	names := make([]string, 0, len(counts))
	for n := range counts {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool {
		if counts[names[i]] != counts[names[j]] {
			return counts[names[i]] > counts[names[j]]
		}
		return names[i] < names[j]
	})
	for i, n := range names {
		names[i] = fmt.Sprintf("%s: %d", n, counts[n])
	}
	return trees, strings.Join(names, "; ")
}

// evaluateFloors raises an alert for every volume under the floor.
func (p *RetentionPlugin) evaluateFloors(cfg *config.Config, roots []string, pass *retentionPass) {
	fc := cfg.Retention.FreeSpaceFloor
	if !fc.Enabled || fc.FloorGiB <= 0 {
		return
	}
	floor := uint64(fc.FloorGiB * float64(1<<30))
	paths := append([]string{}, fc.Paths...)
	for _, m := range cfg.MonitoredMounts {
		paths = append(paths, m.Path)
	}
	paths = append(paths, roots...)
	seen := map[string]bool{}
	for _, raw := range paths {
		path := filepath.Clean(config.ExpandUserPath(raw, p.home, p.user))
		if raw == "" || seen[path] {
			continue
		}
		seen[path] = true
		u, err := p.usage(path)
		if err != nil {
			if !os.IsNotExist(err) {
				pass.warnings = append(pass.warnings, fmt.Sprintf("free_space_floor: %s unreadable: %v", path, err))
			}
			continue
		}
		free := u.BytesTotal - u.BytesUsed
		below := free < floor
		pass.floors = append(pass.floors, retentionFloorReading{path: path, free: free, floor: floor})
		pass.metadata["free_space_floor."+path] = fmt.Sprintf("free_bytes=%d total_bytes=%d below_floor=%t", free, u.BytesTotal, below)
		if below {
			pass.alerts = append(pass.alerts, fmt.Sprintf("ALERT free-space floor: %s has %.1f GiB free, below the %.0f GiB floor", path, float64(free)/(1<<30), fc.FloorGiB))
		}
	}
	pass.metadata["free_space_floor.floor_gib"] = strconv.FormatFloat(fc.FloorGiB, 'f', -1, 64)
}

// fusionAppLink is the symlink the Fusion launcher points at the current
// webdeploy build.
const fusionAppLink = "Autodesk Fusion.app"

// evaluateDarwinLeftovers reports superseded Fusion builds and the listed
// report paths. Every target is protected: there is no delete rule.
func (p *RetentionPlugin) evaluateDarwinLeftovers(ctx context.Context, cfg *config.Config, pass *retentionPass) {
	dc := cfg.Retention.DarwinLeftovers
	report := func(name, path, reason string, bytes int64) {
		t := CleanupTarget{Type: "darwin-leftover", Name: name, Path: path, Bytes: bytes, Action: "report", Protected: true, Reason: reason}
		annotateCleanupTargetPolicy(&t, CleanupTierDestructive, CleanupReclaimNone)
		pass.reports = append(pass.reports, t)
	}
	if root := config.ExpandUserPath(dc.FusionWebdeployRoot, p.home, p.user); root != "" {
		if entries, err := os.ReadDir(root); err == nil {
			current := ""
			if target, err := filepath.EvalSymlinks(filepath.Join(root, fusionAppLink)); err == nil {
				realRoot := resolvedOrSelf(root)
				if rel, err := filepath.Rel(realRoot, target); err == nil && !strings.HasPrefix(rel, "..") {
					current = strings.Split(rel, string(os.PathSeparator))[0]
				}
			}
			pass.metadata["darwin_leftovers.fusion_current_build"] = current
			var superseded int64
			for _, e := range entries {
				if ctx.Err() != nil {
					return
				}
				if !e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
					continue
				}
				path := filepath.Join(root, e.Name())
				bytes, _ := getDirAllocatedBytesContext(ctx, path)
				switch {
				case current == "":
					report("fusion-webdeploy-build", path, "Fusion webdeploy build; the current build is unknown ("+fusionAppLink+" symlink missing or unresolved); report only", bytes)
				case e.Name() == current:
					report("fusion-webdeploy-current", path, "current Fusion build (target of "+fusionAppLink+"); kept", bytes)
				default:
					superseded += bytes
					report("fusion-webdeploy-superseded", path, "superseded Fusion webdeploy build (not the target of "+fusionAppLink+"); report only, no deletion rule", bytes)
				}
			}
			pass.metadata["darwin_leftovers.fusion_superseded_bytes"] = strconv.FormatInt(superseded, 10)
		} else if !os.IsNotExist(err) {
			pass.warnings = append(pass.warnings, fmt.Sprintf("darwin_leftovers: %s unreadable: %v", root, err))
		}
	}
	for _, raw := range dc.ReportPaths {
		path := config.ExpandUserPath(raw, p.home, p.user)
		info, err := os.Lstat(path)
		if err != nil {
			pass.metadata["darwin_leftovers.absent."+path] = "true"
			continue
		}
		var bytes int64
		if info.IsDir() {
			bytes, _ = getDirAllocatedBytesContext(ctx, path)
		} else if st, ok := info.Sys().(*syscall.Stat_t); ok {
			bytes = int64(st.Blocks) * 512
		}
		report(filepath.Base(path), path, "report only, no deletion rule", bytes)
	}
}

// summarize records per-rule totals: what each deleting rule would free.
func (p *RetentionPlugin) summarize(pass *retentionPass) {
	type totals struct {
		seen, eligible, active, kept              int
		eligibleBytes, eligibleLogical, keptBytes int64
	}
	byRule := map[string]*totals{retentionRuleTmpAgents: {}, retentionRuleCargoTargets: {}}
	for _, c := range pass.candidates {
		t := byRule[c.rule]
		t.seen++
		switch {
		case !c.target.Protected:
			t.eligible++
			t.eligibleBytes += c.target.Bytes
			logical := c.target.LogicalBytes
			if logical == 0 {
				logical = c.target.Bytes
			}
			t.eligibleLogical += logical
		case c.target.Active:
			t.active++
			t.keptBytes += c.target.Bytes
		default:
			t.kept++
			t.keptBytes += c.target.Bytes
		}
	}
	for rule, t := range byRule {
		pass.metadata[rule+".inspected"] = strconv.Itoa(t.seen)
		pass.metadata[rule+".eligible_count"] = strconv.Itoa(t.eligible)
		pass.metadata[rule+".eligible_bytes"] = strconv.FormatInt(t.eligibleBytes, 10)
		pass.metadata[rule+".eligible_logical_bytes"] = strconv.FormatInt(t.eligibleLogical, 10)
		pass.metadata[rule+".live_count"] = strconv.Itoa(t.active)
		pass.metadata[rule+".kept_count"] = strconv.Itoa(t.kept)
		pass.metadata[rule+".kept_bytes"] = strconv.FormatInt(t.keptBytes, 10)
	}
}

// PlanCleanup reports what the rules would do, removing nothing.
func (p *RetentionPlugin) PlanCleanup(ctx context.Context, level CleanupLevel, cfg *config.Config, logger *slog.Logger) CleanupPlan {
	plan := CleanupPlan{Plugin: p.Name(), Level: level.String()}
	pass := p.evaluate(ctx, cfg)
	rc := cfg.Retention
	for _, c := range pass.candidates {
		plan.Targets = append(plan.Targets, c.target)
		if c.target.Action == "delete" {
			plan.EstimatedBytesFreed += c.target.Bytes
		}
	}
	plan.Targets = append(plan.Targets, pass.reports...)
	plan.Warnings = append(append([]string{}, pass.alerts...), pass.warnings...)
	plan.WouldRun = rc.TmpAgents.Delete || rc.CargoTargets.Delete
	if rc.TmpAgents.Enabled && rc.TmpAgents.Pressure.Enabled {
		pr := p.pressureCycle(ctx, cfg, false, logger)
		for _, t := range pr.targets {
			plan.Targets = append(plan.Targets, t)
			if t.Action == "delete" {
				plan.EstimatedBytesFreed += t.Bytes
			}
		}
		plan.Warnings = append(plan.Warnings, pr.warnings...)
		for k, v := range pr.metadata {
			pass.metadata[k] = v
		}
		plan.WouldRun = plan.WouldRun || rc.TmpAgents.Pressure.Delete
		pass.metadata["tmp_agents.pressure.delete"] = strconv.FormatBool(rc.TmpAgents.Pressure.Delete)
	}
	if !plan.WouldRun {
		plan.SkipReason = "retention deleting rules are report-only (no delete flag set)"
	}
	plan.Summary = fmt.Sprintf("%d tree(s) inspected; tmp_agents delete=%t, cargo_targets delete=%t", len(pass.candidates), rc.TmpAgents.Delete, rc.CargoTargets.Delete)
	plan.Steps = []string{
		"Take one process inventory: cwd, root, open files, mappings, command lines and TMPDIR/TMP/TEMP/TEMPDIR/NIX_ATTRS_*_FILE",
		"tmp_agents: inspect top-level directories matching name_globs, oldest first",
		"cargo_targets: find Cargo target dirs (CACHEDIR.TAG or .rustc_info.json) under the roots; skip all while cargo or rustc runs",
		"Keep anything of another user, across a mount, with .git, agent-session data, protect_paths, Git custody, a recent change or a live reference",
		"Measure allocated blocks (sparse files count what they occupy)",
		"Remove only when the rule's delete flag is true, re-checking every tree immediately before removal",
		"Alert on volumes under free_space_floor.floor_gib; report Darwin leftovers (never deleted)",
	}
	annotateCleanupPlanTargetAccounting(&plan)
	for k, v := range pass.metadata {
		plan.Metadata[k] = v
	}
	plan.Metadata["tmp_agents.delete"] = strconv.FormatBool(rc.TmpAgents.Delete)
	plan.Metadata["cargo_targets.delete"] = strconv.FormatBool(rc.CargoTargets.Delete)
	return plan
}

// Cleanup removes eligible trees for rules whose delete flag is true. Rules
// without the flag log what they would remove and remove nothing.
func (p *RetentionPlugin) Cleanup(ctx context.Context, level CleanupLevel, cfg *config.Config, logger *slog.Logger) CleanupResult {
	result := CleanupResult{Plugin: p.Name(), Level: level}
	var floorNoted map[string]bool
	// The pressure pass reads statfs on its roots every cycle and acts on
	// its own interval, or at once on a free-space floor breach (TIN-5770).
	if rc := cfg.Retention.TmpAgents; rc.Enabled && rc.Pressure.Enabled {
		pr := p.pressureCycle(ctx, cfg, true, logger)
		floorNoted = pr.floorNoted
		for _, w := range pr.warnings {
			logger.Warn("retention", "warning", w)
		}
		result.BytesFreed += pr.freed
		result.EstimatedBytesFreed += pr.freed
		result.ItemsCleaned += pr.items
	}
	if !p.due(cfg) {
		logger.Debug("retention pass not due", "interval", cfg.Retention.Interval)
		return result
	}
	pass := p.evaluate(ctx, cfg)
	// A floor breach is logged when it starts and when it ends, not every
	// pass; FloorStatuses carries the state to the report and state file.
	for _, f := range pass.floors {
		if floorNoted[f.path] {
			continue // the pressure pass recorded this read this cycle
		}
		p.noteFloor(f.path, f.free, f.floor, logger)
	}
	for _, w := range pass.warnings {
		logger.Warn("retention", "warning", w)
	}
	for _, t := range pass.reports {
		logger.Info("retention report (never deleted)", "path", t.Path, "bytes", t.Bytes, "reason", t.Reason)
	}

	// One line a pass. A .git keeps a tree before its age is known, so the
	// counts include trees younger than max_age.
	if n, reasons := gitCustodySummary(pass.candidates); n > 0 {
		logger.Info("retention kept trees of any age for Git custody", "trees", n, "reasons", reasons)
	}

	var fresh *bbActivity
	var freshAt time.Time
	for _, c := range pass.candidates {
		t := c.target
		switch t.Action {
		case "report":
			logger.Info("retention would remove (report only)", "rule", c.rule, "path", t.Path, "bytes", t.Bytes, "logical_bytes", t.LogicalBytes, "reason", t.Reason)
			continue
		case "delete":
		default:
			logger.Debug("retention keeps tree", "rule", c.rule, "path", t.Path, "reason", t.Reason)
			continue
		}
		if ctx.Err() != nil {
			result.Error = ctx.Err()
			return result
		}
		// Fresh checks immediately before mutation: a plan is no lease.
		if fresh == nil || p.clock().Sub(freshAt) > retentionActivityMaxAge {
			fresh = p.scan(ctx, p.activityOptions(cfg, []string{c.root}))
			freshAt = p.clock()
		}
		if why := p.recheck(ctx, cfg, c, fresh); why != "" {
			logger.Info("retention keeps tree at removal time", "rule", c.rule, "path", t.Path, "reason", why)
			continue
		}
		if why := fresh.arrived(ctx, t.Path); why != "" {
			logger.Info("retention keeps tree at removal time", "rule", c.rule, "path", t.Path, "reason", why)
			if fresh.complete() != "" {
				fresh = nil // take a whole inventory for the next one
			}
			continue
		}
		if err := p.remove(t.Path); err != nil {
			logger.Warn("retention could not remove tree", "rule", c.rule, "path", t.Path, "error", err)
			continue
		}
		logger.Info("retention removed stale tree", "rule", c.rule, "path", t.Path, "bytes", t.Bytes, "max_age", formatDevArtifactAge(c.maxAge))
		result.BytesFreed += t.Bytes
		result.EstimatedBytesFreed += t.Bytes
		result.ItemsCleaned++
	}
	return result
}

// due reports whether retention.interval has passed since the last pass, and
// records this pass when it has.
func (p *RetentionPlugin) due(cfg *config.Config) bool {
	interval := time.Hour
	if cfg.Retention.Interval != "" {
		if d, err := config.ParseDuration(cfg.Retention.Interval); err == nil {
			interval = d
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.clock()
	if !p.lastRun.IsZero() && interval > 0 && now.Sub(p.lastRun) < interval {
		return false
	}
	p.lastRun = now
	return true
}

// recheck repeats every check for one tree just before removal.
func (p *RetentionPlugin) recheck(ctx context.Context, cfg *config.Config, c retentionCandidate, activity *bbActivity) string {
	current, err := os.Lstat(c.target.Path)
	if err != nil || !os.SameFile(c.info, current) {
		return "tree identity changed"
	}
	busy := ""
	deleteFlag := false
	limit := 0
	switch c.rule {
	case retentionRuleTmpAgents:
		deleteFlag, limit = cfg.Retention.TmpAgents.Delete, cfg.Retention.TmpAgents.MaxEntriesPerDir
	case retentionRuleCargoTargets:
		deleteFlag, limit = cfg.Retention.CargoTargets.Delete, cfg.Retention.CargoTargets.MaxEntriesPerTarget
		busy = retentionBusyProcess(activity, cfg.Retention.CargoTargets.BusyProcesses)
	default:
		return "rule has no deletion"
	}
	deny := p.hostState(cfg, activity).deny
	again := c
	again.info = current
	t := p.decide(ctx, cfg, again, deleteFlag, limit, activity, deny, newDevArtifactGitTracker(), busy)
	if t.Action != "delete" {
		return t.Reason
	}
	return ""
}
