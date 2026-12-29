// Package plugins provides cleanup plugin implementations.
// devartifacts.go scans for stale development artifacts like node_modules,
// .venv, Rust target/, Zig artifacts, agent worktree outputs, pnpm store,
// Go build cache, Haskell caches, LM Studio models, and review-only large
// local artifacts.
package plugins

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Jesssullivan/tinyland-cleanup/config"
	"github.com/klauspost/compress/zstd"
)

const devArtifactRecentOutputGrace = 2 * time.Hour

var absoluteDevArtifactPathPattern = regexp.MustCompile(`(?:~|/)[^\s"'<>]+`)
var nixTempRootNamePattern = regexp.MustCompile(`^(?:nix-shell\.[A-Za-z0-9]+|nix-develop-\d+-\d+|nix-\d+-\d+|nix-build-[A-Za-z0-9._+@=-]+-\d+)$`)
var temporaryProofLaneNamePattern = regexp.MustCompile(`^t[0-9]+[A-Za-z]*-[A-Za-z0-9._-]+$`)
var tcfsRustTargetCacheNamePattern = regexp.MustCompile(`^tcfs-[A-Za-z0-9._]+-target$`)

type devArtifactActivity struct {
	familyReasons   map[string]string
	unscopedReasons map[string]string
	scopedRoots     map[string]map[string]string
}

type devArtifactProcessCandidate struct {
	PID        string
	TargetType string
	Reason     string
	Line       string
}

// DevArtifactsPlugin handles stale development artifact cleanup.
type DevArtifactsPlugin struct {
	activeProcesses func(context.Context) (map[string]string, error)
	tempActivity    func(context.Context, []string, string) (map[string]string, error)
	tempMounts      temporaryMountInventory
	// removeAll is os.RemoveAll unless a test injects a fake.
	removeAll func(string) error
	// dirBytes sizes a stale Nix temp root before its removal; it is
	// getDirAllocatedBytesContext unless a test injects a fake.
	dirBytes func(context.Context, string) (int64, error)
	// gitPath and gitTimeout override the git binary and the per-command
	// timeout of the Nix temp root Git probe (gitCheckoutKeepReason).
	gitPath    string
	gitTimeout time.Duration

	// undeletable remembers paths whose removal failed with EACCES, EPERM
	// or EBUSY so the daemon does not size and retry them every cycle
	// (OI-1001-Q4). It lives for the plugin's (daemon's) lifetime.
	undeletableMu       sync.Mutex
	undeletable         map[string]struct{}
	undeletableFullWarn sync.Once
}

// maxRememberedUndeletablePaths bounds the undeletable-path memory.
const maxRememberedUndeletablePaths = 4096

var errUndeletableDevArtifactPath = errors.New("dev artifact path is not deletable by this daemon")

func isUndeletableRemoveError(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EBUSY)
}

// knownUndeletable reports whether path previously failed removal with a
// permission or busy error during this daemon's lifetime.
func (p *DevArtifactsPlugin) knownUndeletable(path string) bool {
	p.undeletableMu.Lock()
	defer p.undeletableMu.Unlock()
	_, ok := p.undeletable[filepath.Clean(path)]
	return ok
}

// rememberUndeletable records path and reports whether it was newly
// remembered. full is true when the cache is at capacity and path could not
// be recorded.
func (p *DevArtifactsPlugin) rememberUndeletable(path string) (added, full bool) {
	p.undeletableMu.Lock()
	defer p.undeletableMu.Unlock()
	if p.undeletable == nil {
		p.undeletable = map[string]struct{}{}
	}
	clean := filepath.Clean(path)
	if _, ok := p.undeletable[clean]; ok {
		return false, false
	}
	if len(p.undeletable) >= maxRememberedUndeletablePaths {
		return false, true
	}
	p.undeletable[clean] = struct{}{}
	return true, false
}

// removeDevArtifactPath removes path unless it is already known to be
// undeletable. Permission/busy failures are remembered and logged once; the
// returned error then wraps errUndeletableDevArtifactPath so callers can skip
// their own per-cycle failure logging.
func (p *DevArtifactsPlugin) removeDevArtifactPath(path string, logger *slog.Logger) error {
	if p.knownUndeletable(path) {
		return errUndeletableDevArtifactPath
	}
	remove := p.removeAll
	if remove == nil {
		remove = os.RemoveAll
	}
	err := remove(path)
	if err == nil || !isUndeletableRemoveError(err) {
		return err
	}
	added, full := p.rememberUndeletable(path)
	if logger != nil {
		switch {
		case added:
			logger.Warn("dev artifact path is not deletable; skipping it for the rest of this daemon's lifetime", "path", path, "error", err)
		case full:
			// Once the cache is full, new undeletable paths are retried
			// every cycle again; say so once rather than per path.
			p.undeletableFullWarn.Do(func() {
				logger.Warn("undeletable cache full; further undeletable paths will be retried every cycle", "limit", maxRememberedUndeletablePaths, "path", path, "error", err)
			})
		}
	}
	return fmt.Errorf("%w: %v", errUndeletableDevArtifactPath, err)
}

// NewDevArtifactsPlugin creates a new development artifact cleanup plugin.
func NewDevArtifactsPlugin() *DevArtifactsPlugin {
	return &DevArtifactsPlugin{}
}

// Name returns the plugin identifier.
func (p *DevArtifactsPlugin) Name() string {
	return "dev-artifacts"
}

// Description returns the plugin description.
func (p *DevArtifactsPlugin) Description() string {
	return "Cleans stale development artifacts (node_modules, .venv, target/, zig, go cache, haskell, lmstudio) and reports large local artifacts"
}

// SupportedPlatforms returns supported platforms (all).
func (p *DevArtifactsPlugin) SupportedPlatforms() []string {
	return nil // All platforms
}

// Enabled checks if dev artifact cleanup is enabled.
func (p *DevArtifactsPlugin) Enabled(cfg *config.Config) bool {
	return cfg.Enable.DevArtifacts
}

// PlanCleanup reports stale development artifact candidates without deleting them.
func (p *DevArtifactsPlugin) PlanCleanup(ctx context.Context, level CleanupLevel, cfg *config.Config, logger *slog.Logger) CleanupPlan {
	_ = logger

	home, _ := os.UserHomeDir()
	daCfg := withAgentSessionTempProtection(cfg.DevArtifacts, home)
	nodeAge, venvAge, rustAge, zigAge, mutates := devArtifactThresholds(level)
	scanBudget := newDevArtifactScanBudgetForConfig(cfg, false)
	scanCtx, cancelScan := scanBudget.context(ctx)
	defer cancelScan()
	plan := CleanupPlan{
		Plugin:   p.Name(),
		Level:    level.String(),
		Summary:  "Development artifact cleanup plan",
		WouldRun: true,
		Steps: []string{
			"Scan configured development workspaces for rebuildable artifact directories",
			"Surface large top-level temporary proof/output directories for manual review without deleting them",
			"Use project marker mtimes to classify stale node_modules, .venv, Rust target, and Zig artifact directories",
			"Protect artifact families when matching package manager, compiler, language server, or runtime processes are active",
			"Report large disk images and VM bundles for manual review without deleting them",
			"Honor configured protected paths before any deletion candidate is eligible",
		},
		Metadata: map[string]string{
			"scan_path_count":      strconv.Itoa(len(daCfg.ScanPaths)),
			"temp_scan_path_count": strconv.Itoa(len(daCfg.TempScanPaths)),
			"mutates":              strconv.FormatBool(mutates),
		},
	}
	if !mutates {
		plan.Warnings = append(plan.Warnings, "warning level reports development artifacts only; moderate or higher is required for deletion")
	}

	active, activeErr := p.activeDevArtifactActivity(ctx, append(append([]string{}, daCfg.ScanPaths...), daCfg.TempScanPaths...), home)
	if activeErr != nil {
		plan.Warnings = append(plan.Warnings, fmt.Sprintf("could not inspect active development processes: %v", activeErr))
	} else if active.HasActivity() {
		plan.Metadata["active_dev_artifacts"] = strings.Join(active.ActivityReasons(), ", ")
		if scoped := active.ScopedRootReasons(); len(scoped) > 0 {
			plan.Metadata["active_dev_artifact_roots"] = strings.Join(scoped, ", ")
		}
		if skipped := activeGlobalGeneratedArtifactScanSkips(active, daCfg); len(skipped) > 0 {
			plan.Metadata["global_active_dev_artifact_scan_skips"] = strings.Join(devArtifactActivityReasons(skipped), ", ")
		}
	}

	tracker := newDevArtifactGitTracker()
	mountedImages := map[string]string{}
	if daCfg.LargeLocalArtifacts {
		mountedImages = largeLocalMountedDiskImages(ctx)
	}

	var targets []CleanupTarget
	if daCfg.TempArtifacts {
		activeTempRoots := p.activeTemporaryRoots(ctx, daCfg, home)
		activeScratchSessions := activeHarnessScratchSessions(ctx, daCfg.TempScanPaths, home, daCfg)
		tempMinBytes := tempArtifactMinBytes(daCfg)
		tempStaleAfter := parseNixPolicyDuration(daCfg.TempArtifactStaleAfter, 6*time.Hour)
		tempPaths := existingTempScanPaths(daCfg.TempScanPaths, home)
		tempPool := scanBudget.rootPool(len(tempPaths))
		for _, expanded := range tempPaths {
			// Each temp scan path gets its own root budget so one huge path
			// (e.g. /tmp full of nix-shell.*) cannot starve the next one.
			// Unused shares carry over to the paths after it.
			pathBudget := tempPool.child(scanBudget.tempMaxRoots)
			pathCtx, cancelPath := pathBudget.context(scanCtx)
			// Known-heavy harness scratch first: it is the payload the scan
			// budget must never starve (TIN-2690).
			if daCfg.HarnessScratch {
				p.planHarnessScratchSessions(pathCtx, expanded, home, parseNixPolicyDuration(daCfg.HarnessScratchStaleAfter, 36*time.Hour), level, daCfg, activeScratchSessions, &targets, pathBudget)
			}
			nixTempRootMinBytes := nixTempRootMinBytes(daCfg)
			nixTempRootStaleAfter := parseNixPolicyDuration(daCfg.NixTempRootStaleAfter, 24*time.Hour)
			nixTempRootDeletes := level >= LevelAggressive
			if daCfg.NixTempRoots {
				p.planNixTemporaryRoots(pathCtx, expanded, nixTempRootMinBytes, nixTempRootStaleAfter, nixTempRootDeletes, daCfg, activeTempRoots, &targets, pathBudget)
			}
			p.planTemporaryArtifacts(pathCtx, expanded, tempMinBytes, tempStaleAfter, daCfg, activeTempRoots, &targets, pathBudget)
			p.planDisposableTemporaryRoots(pathCtx, expanded, home, level, daCfg, activeTempRoots, &targets, pathBudget)
			p.planTemporaryGeneratedArtifacts(pathCtx, expanded, tempMinBytes, tempStaleAfter, nodeAge, venvAge, rustAge, zigAge, mutates, daCfg, active, activeTempRoots, tracker, &targets, pathBudget)
			cancelPath()
			tempPool.done(pathBudget)
			scanBudget.mergeTempPathBudget(pathBudget)
		}
	}
	if daCfg.AgentTranscriptCompression {
		p.planAgentTranscripts(scanCtx, home, parseNixPolicyDuration(daCfg.AgentTranscriptCompressAfter, 14*24*time.Hour), mutates, daCfg, &targets, scanBudget)
	}
	if daCfg.AgentWorktreeRootCleanup {
		p.planAgentWorktreeRoots(scanCtx, home, level, daCfg, &targets, scanBudget)
	}
	for _, scanPath := range daCfg.ScanPaths {
		expanded := expandHome(scanPath, home)
		if !pathExistsAndIsDir(expanded) {
			continue
		}
		if daCfg.NodeModules && !active.GlobalFamilyActive("node_modules") {
			p.planNodeModules(ctx, expanded, nodeAge, mutates, daCfg.ProtectPaths, active, tracker, &targets, scanBudget)
		}
		if daCfg.PythonVenvs && !active.GlobalFamilyActive("python-venv") {
			p.planPythonVenvs(ctx, expanded, venvAge, mutates, daCfg.ProtectPaths, active, tracker, &targets, scanBudget)
		}
		if daCfg.RustTargets && !active.GlobalFamilyActive("rust-target") {
			p.planRustTargets(ctx, expanded, rustAge, mutates, daCfg.ProtectPaths, active, tracker, &targets, scanBudget)
		}
		if daCfg.ZigArtifacts && !active.GlobalFamilyActive("zig-artifact") {
			p.planZigArtifacts(ctx, expanded, zigAge, mutates, daCfg.ProtectPaths, active, tracker, &targets, scanBudget)
		}
		if daCfg.LargeLocalArtifacts {
			p.planLargeLocalArtifacts(scanCtx, expanded, largeLocalArtifactMinBytes(daCfg), daCfg.ProtectPaths, mountedImages, &targets, scanBudget)
		}
	}
	if daCfg.AgentWorktreeArtifacts && daCfg.RustTargets && !active.GlobalFamilyActive("rust-target") {
		p.planAgentWorktreeArtifacts(scanCtx, home, rustAge, mutates, daCfg, active, tracker, &targets, scanBudget)
	}
	if daCfg.RustTargets && !active.GlobalFamilyActive("rust-target") {
		p.planTCFSRustTargetCaches(scanCtx, home, rustAge, mutates, daCfg, active, &targets, scanBudget)
	}

	if daCfg.GoBuildCache {
		p.planGoBuildCache(ctx, level, active, &targets)
	}
	if daCfg.PnpmStore {
		p.planPnpmStore(ctx, home, level, active, &targets)
	}
	if daCfg.HaskellCache {
		p.planHaskellCaches(ctx, home, level, active, &targets)
	}
	if daCfg.LMStudioModels {
		p.planLMStudioModels(ctx, home, level, active, &targets)
	}

	sort.Slice(targets, func(i, j int) bool {
		if targets[i].Bytes == targets[j].Bytes {
			return targets[i].Path < targets[j].Path
		}
		return targets[i].Bytes > targets[j].Bytes
	})

	var estimated int64
	for _, target := range targets {
		if target.Action == "delete" || target.Action == "compress" || target.Action == "clean-cache" {
			estimated += target.Bytes
		}
	}
	plan.Targets = targets
	plan.EstimatedBytesFreed = estimated
	annotateCleanupPlanTargetAccounting(&plan)
	scanBudget.annotatePlan(&plan)

	return plan
}

// Cleanup performs dev artifact cleanup at the specified level.
func (p *DevArtifactsPlugin) Cleanup(ctx context.Context, level CleanupLevel, cfg *config.Config, logger *slog.Logger) CleanupResult {
	result := CleanupResult{
		Plugin: p.Name(),
		Level:  level,
	}

	home, _ := os.UserHomeDir()
	daCfg := withAgentSessionTempProtection(cfg.DevArtifacts, home)
	scanBudget := newDevArtifactScanBudgetForConfig(cfg, true)
	scanCtx, cancelScan := scanBudget.context(ctx)
	defer cancelScan()

	// Determine staleness thresholds based on level
	nodeAge, venvAge, rustAge, zigAge, mutates := devArtifactThresholds(level)
	if !mutates {
		// Report only - no deletion
		p.reportArtifacts(scanCtx, daCfg, home, logger, scanBudget)
		if scanBudget.exhausted() {
			logger.Warn("dev artifact report stopped after scan budget was exhausted", "truncated_paths", strings.Join(scanBudget.truncatedDetails(), "; "))
		}
		return result
	}

	active, activeErr := p.activeDevArtifactActivity(ctx, append(append([]string{}, daCfg.ScanPaths...), daCfg.TempScanPaths...), home)
	if activeErr != nil {
		logger.Warn("skipping dev artifact cleanup because active process inspection failed", "error", activeErr)
		return result
	}

	tracker := newDevArtifactGitTracker()

	// Incident-oriented temp roots are cheap to classify and should run before
	// deep workspace walks so a large ~/git tree cannot starve /private/tmp cleanup.
	if daCfg.TempArtifacts {
		activeTempRoots := p.activeTemporaryRoots(ctx, daCfg, home)
		activeScratchSessions := activeHarnessScratchSessions(ctx, daCfg.TempScanPaths, home, daCfg)
		tempMinBytes := tempArtifactMinBytes(daCfg)
		tempStaleAfter := parseNixPolicyDuration(daCfg.TempArtifactStaleAfter, 6*time.Hour)
		nixTempRootMinBytes := nixTempRootMinBytes(daCfg)
		nixTempRootStaleAfter := parseNixPolicyDuration(daCfg.NixTempRootStaleAfter, 24*time.Hour)
		tempPaths := existingTempScanPaths(daCfg.TempScanPaths, home)
		tempPool := scanBudget.rootPool(len(tempPaths))
		for _, expanded := range tempPaths {
			// Each temp scan path gets its own root budget so one huge path
			// (e.g. /tmp full of nix-shell.*) cannot starve the next one.
			// Unused shares carry over to the paths after it.
			pathBudget := tempPool.child(scanBudget.tempMaxRoots)
			pathCtx, cancelPath := pathBudget.context(scanCtx)
			p.cleanTemporaryScanPath(pathCtx, expanded, home, level, daCfg, active, activeTempRoots, activeScratchSessions, tracker, logger, pathBudget,
				tempMinBytes, tempStaleAfter, nixTempRootMinBytes, nixTempRootStaleAfter, nodeAge, venvAge, rustAge, zigAge, &result)
			cancelPath()
			if pathBudget.exhausted() {
				logger.Warn("temp scan path budget exhausted; continuing with next temp scan path", "path", expanded, "truncated_paths", strings.Join(pathBudget.truncatedDetails(), "; "))
			}
			tempPool.done(pathBudget)
			scanBudget.mergeTempPathBudget(pathBudget)
		}
	}
	if daCfg.AgentTranscriptCompression {
		freed := p.compressAgentTranscripts(scanCtx, home, parseNixPolicyDuration(daCfg.AgentTranscriptCompressAfter, 14*24*time.Hour), daCfg, logger, scanBudget)
		result.BytesFreed += freed
		if freed > 0 {
			result.ItemsCleaned++
		}
	}
	if daCfg.AgentWorktreeRootCleanup {
		freed := p.cleanAgentWorktreeRoots(scanCtx, home, level, daCfg, logger, scanBudget)
		result.BytesFreed += freed
		if freed > 0 {
			result.ItemsCleaned++
		}
	}
	if scanBudget.exhausted() {
		logger.Warn("stopping dev artifact walks because the shared scan budget was exhausted; global cache lanes still run", "truncated_paths", strings.Join(scanBudget.truncatedDetails(), "; "))
		p.cleanGlobalDevCaches(ctx, level, home, daCfg, active, logger, &result)
		return result
	}

	// Scan configured paths for dev artifacts
	for _, scanPath := range daCfg.ScanPaths {
		expanded := expandHome(scanPath, home)
		if !pathExistsAndIsDir(expanded) {
			continue
		}

		if daCfg.NodeModules && !active.GlobalFamilyActive("node_modules") {
			freed := p.cleanNodeModules(ctx, expanded, nodeAge, daCfg.ProtectPaths, active, tracker, logger, scanBudget)
			result.BytesFreed += freed
			if freed > 0 {
				result.ItemsCleaned++
			}
		}
		if scanBudget.exhausted() {
			logger.Warn("stopping dev artifact walks because the shared scan budget was exhausted; global cache lanes still run", "truncated_paths", strings.Join(scanBudget.truncatedDetails(), "; "))
			p.cleanGlobalDevCaches(ctx, level, home, daCfg, active, logger, &result)
			return result
		}

		if daCfg.PythonVenvs && !active.GlobalFamilyActive("python-venv") {
			freed := p.cleanPythonVenvs(ctx, expanded, venvAge, daCfg.ProtectPaths, active, tracker, logger, scanBudget)
			result.BytesFreed += freed
			if freed > 0 {
				result.ItemsCleaned++
			}
		}
		if scanBudget.exhausted() {
			logger.Warn("stopping dev artifact walks because the shared scan budget was exhausted; global cache lanes still run", "truncated_paths", strings.Join(scanBudget.truncatedDetails(), "; "))
			p.cleanGlobalDevCaches(ctx, level, home, daCfg, active, logger, &result)
			return result
		}

		if daCfg.RustTargets && !active.GlobalFamilyActive("rust-target") {
			freed := p.cleanRustTargets(ctx, expanded, rustAge, daCfg.ProtectPaths, active, tracker, logger, scanBudget)
			result.BytesFreed += freed
			if freed > 0 {
				result.ItemsCleaned++
			}
		}
		if scanBudget.exhausted() {
			logger.Warn("stopping dev artifact walks because the shared scan budget was exhausted; global cache lanes still run", "truncated_paths", strings.Join(scanBudget.truncatedDetails(), "; "))
			p.cleanGlobalDevCaches(ctx, level, home, daCfg, active, logger, &result)
			return result
		}

		if daCfg.ZigArtifacts && !active.GlobalFamilyActive("zig-artifact") {
			freed := p.cleanZigArtifacts(ctx, expanded, zigAge, daCfg.ProtectPaths, active, tracker, logger, scanBudget)
			result.BytesFreed += freed
			if freed > 0 {
				result.ItemsCleaned++
			}
		}
		if scanBudget.exhausted() {
			logger.Warn("stopping dev artifact walks because the shared scan budget was exhausted; global cache lanes still run", "truncated_paths", strings.Join(scanBudget.truncatedDetails(), "; "))
			p.cleanGlobalDevCaches(ctx, level, home, daCfg, active, logger, &result)
			return result
		}
	}
	if daCfg.AgentWorktreeArtifacts && daCfg.RustTargets && !active.GlobalFamilyActive("rust-target") {
		freed := p.cleanAgentWorktreeArtifacts(scanCtx, home, rustAge, daCfg, active, tracker, logger, scanBudget)
		result.BytesFreed += freed
		if freed > 0 {
			result.ItemsCleaned++
		}
	}
	if daCfg.RustTargets && !active.GlobalFamilyActive("rust-target") {
		freed := p.cleanTCFSRustTargetCaches(scanCtx, home, rustAge, daCfg, active, logger, scanBudget)
		result.BytesFreed += freed
		if freed > 0 {
			result.ItemsCleaned++
		}
	}
	if scanBudget.exhausted() {
		logger.Warn("stopping dev artifact walks because the shared scan budget was exhausted; global cache lanes still run", "truncated_paths", strings.Join(scanBudget.truncatedDetails(), "; "))
		p.cleanGlobalDevCaches(ctx, level, home, daCfg, active, logger, &result)
		return result
	}

	p.cleanGlobalDevCaches(ctx, level, home, daCfg, active, logger, &result)
	return result
}

// cleanGlobalDevCaches runs the global cache lanes (Go build cache, pnpm
// store, Haskell caches, LM Studio models). They do not walk the configured
// roots and do not depend on scan evidence, so an exhausted walk budget does
// not skip them (TIN-3342 PR4).
func (p *DevArtifactsPlugin) cleanGlobalDevCaches(ctx context.Context, level CleanupLevel, home string, daCfg config.DevArtifactsConfig, active devArtifactActivity, logger *slog.Logger, result *CleanupResult) {
	// Go build cache (not path-dependent - it's a global cache)
	if daCfg.GoBuildCache && !active.GlobalFamilyActive("go-build-cache") {
		freed := p.cleanGoBuildCache(ctx, level, logger)
		result.BytesFreed += freed
		if freed > 0 {
			result.ItemsCleaned++
		}
	}

	if daCfg.PnpmStore && !active.GlobalFamilyActive("node_modules") {
		freed := p.cleanPnpmStore(ctx, home, level, logger)
		result.BytesFreed += freed
		if freed > 0 {
			result.ItemsCleaned++
		}
	}

	// Haskell cache cleanup
	if daCfg.HaskellCache && !active.GlobalFamilyActive("haskell-cache") {
		freed := p.cleanHaskellCache(ctx, level, home, logger)
		result.BytesFreed += freed
		if freed > 0 {
			result.ItemsCleaned++
		}
	}

	// LM Studio models (opt-in only)
	if daCfg.LMStudioModels && !active.GlobalFamilyActive("lmstudio-models") {
		freed := p.cleanLMStudioModels(ctx, level, home, logger)
		result.BytesFreed += freed
		if freed > 0 {
			result.ItemsCleaned++
		}
	}

}

// existingTempScanPaths expands the configured temp scan paths and keeps the
// ones that exist as directories, so per-path budgets are split only across
// paths that will actually be scanned.
func existingTempScanPaths(scanPaths []string, home string) []string {
	paths := make([]string, 0, len(scanPaths))
	for _, scanPath := range scanPaths {
		expanded := expandHome(scanPath, home)
		if pathExistsAndIsDir(expanded) {
			paths = append(paths, expanded)
		}
	}
	return paths
}

// cleanTemporaryScanPath runs the temp lanes for one temp scan path against
// that path's own budget. A budget hit stops the remaining lanes for this
// path only.
func (p *DevArtifactsPlugin) cleanTemporaryScanPath(ctx context.Context, expanded, home string, level CleanupLevel, daCfg config.DevArtifactsConfig, active devArtifactActivity, activeTempRoots, activeScratchSessions map[string]string, tracker *devArtifactGitTracker, logger *slog.Logger, budget *devArtifactScanBudget,
	tempMinBytes int64, tempStaleAfter time.Duration, nixTempRootMinBytes int64, nixTempRootStaleAfter time.Duration, nodeAge, venvAge, rustAge, zigAge time.Duration, result *CleanupResult) {
	if reason := activeTempRoots["*"]; reason != "" {
		logger.Warn("preserving temporary scan path because activity inventory is incomplete", "path", expanded, "reason", reason)
		return
	}
	record := func(freed int64) {
		result.BytesFreed += freed
		if freed > 0 {
			result.ItemsCleaned++
		}
	}
	if daCfg.TempRootCleanup && level >= LevelAggressive {
		record(p.cleanDisposableTemporaryRoots(ctx, expanded, home, level, daCfg, activeTempRoots, logger, budget))
	}
	// Known-heavy harness scratch first: it is the payload the scan
	// budget must never starve (TIN-2690).
	if daCfg.HarnessScratch && level >= LevelAggressive {
		record(p.cleanHarnessScratchSessions(ctx, expanded, home, parseNixPolicyDuration(daCfg.HarnessScratchStaleAfter, 36*time.Hour), daCfg, activeScratchSessions, logger, budget))
	}
	if budget.exhausted() {
		return
	}
	if daCfg.NixTempRoots && level >= LevelAggressive {
		record(p.cleanNixTemporaryRoots(ctx, expanded, nixTempRootMinBytes, nixTempRootStaleAfter, daCfg, activeTempRoots, logger, budget))
	}
	if budget.exhausted() {
		return
	}
	record(p.cleanTemporaryGeneratedArtifacts(ctx, expanded, tempMinBytes, tempStaleAfter, nodeAge, venvAge, rustAge, zigAge, daCfg, active, activeTempRoots, tracker, logger, budget))
}

func devArtifactThresholds(level CleanupLevel) (nodeAge, venvAge, rustAge, zigAge time.Duration, mutates bool) {
	switch level {
	case LevelModerate:
		return 30 * 24 * time.Hour, 60 * 24 * time.Hour, 30 * 24 * time.Hour, 30 * 24 * time.Hour, true
	case LevelAggressive:
		return 7 * 24 * time.Hour, 14 * 24 * time.Hour, 7 * 24 * time.Hour, 7 * 24 * time.Hour, true
	case LevelCritical:
		return 0, 0, 0, 0, true
	default:
		return 0, 0, 0, 0, false
	}
}

func (p *DevArtifactsPlugin) planNodeModules(ctx context.Context, scanPath string, maxAge time.Duration, mutates bool, protectPaths []string, active devArtifactActivity, tracker *devArtifactGitTracker, targets *[]CleanupTarget, budgets ...*devArtifactScanBudget) {
	budget := optionalDevArtifactScanBudget(budgets)
	p.findArtifactDirs(ctx, scanPath, "node_modules", "package.json", func(dir string, size int64) {
		marker := filepath.Join(filepath.Dir(dir), "package.json")
		stale := maxAge == 0 || p.isFileStale(marker, maxAge)
		*targets = append(*targets, p.devArtifactTarget("node_modules", "node_modules", dir, size, stale, mutates, p.isProtected(dir, protectPaths), "", tracker.ContainsTrackedFiles(dir), "package.json", maxAge, active))
	}, budget)
}

func (p *DevArtifactsPlugin) planPythonVenvs(ctx context.Context, scanPath string, maxAge time.Duration, mutates bool, protectPaths []string, active devArtifactActivity, tracker *devArtifactGitTracker, targets *[]CleanupTarget, budgets ...*devArtifactScanBudget) {
	budget := optionalDevArtifactScanBudget(budgets)
	markers := []string{"pyproject.toml", "setup.py", "requirements.txt"}
	p.findArtifactDirs(ctx, scanPath, ".venv", "", func(dir string, size int64) {
		stale := maxAge == 0 || p.pythonProjectStale(filepath.Dir(dir), markers, maxAge)
		*targets = append(*targets, p.devArtifactTarget("python-venv", ".venv", dir, size, stale, mutates, p.isProtected(dir, protectPaths), "", tracker.ContainsTrackedFiles(dir), strings.Join(markers, ", "), maxAge, active))
	}, budget)
}

func (p *DevArtifactsPlugin) planRustTargets(ctx context.Context, scanPath string, maxAge time.Duration, mutates bool, protectPaths []string, active devArtifactActivity, tracker *devArtifactGitTracker, targets *[]CleanupTarget, budgets ...*devArtifactScanBudget) {
	budget := optionalDevArtifactScanBudget(budgets)
	p.findArtifactDirs(ctx, scanPath, "target", "Cargo.toml", func(dir string, size int64) {
		marker := filepath.Join(filepath.Dir(dir), "Cargo.toml")
		stale := maxAge == 0 || p.isFileStale(marker, maxAge)
		*targets = append(*targets, p.devArtifactTarget("rust-target", "target", dir, size, stale, mutates, p.isProtected(dir, protectPaths), "", tracker.ContainsTrackedFiles(dir), "Cargo.toml", maxAge, active))
	}, budget)
}

func (p *DevArtifactsPlugin) planZigArtifacts(ctx context.Context, scanPath string, maxAge time.Duration, mutates bool, protectPaths []string, active devArtifactActivity, tracker *devArtifactGitTracker, targets *[]CleanupTarget, budgets ...*devArtifactScanBudget) {
	budget := optionalDevArtifactScanBudget(budgets)
	for _, artifactName := range []string{".zig-cache", "zig-out"} {
		p.findArtifactDirs(ctx, scanPath, artifactName, "build.zig", func(dir string, size int64) {
			marker := filepath.Join(filepath.Dir(dir), "build.zig")
			stale := maxAge == 0 || p.isFileStale(marker, maxAge)
			protected := p.isProtected(dir, protectPaths)
			tracked := tracker.ContainsTrackedFiles(dir)
			recentReason := ""
			if !protected && !tracked {
				recentReason = devArtifactRecentOutputProtectReasonContext(ctx, dir)
			}
			*targets = append(*targets, p.devArtifactTarget("zig-artifact", artifactName, dir, size, stale, mutates, protected || recentReason != "", recentReason, tracked, "build.zig", maxAge, active))
		}, budget)
	}
}

func (p *DevArtifactsPlugin) planAgentWorktreeArtifacts(ctx context.Context, home string, rustAge time.Duration, mutates bool, daCfg config.DevArtifactsConfig, active devArtifactActivity, tracker *devArtifactGitTracker, targets *[]CleanupTarget, budgets ...*devArtifactScanBudget) {
	for _, root := range agentWorktreeRoots(home) {
		if !pathExistsAndIsDir(root) {
			continue
		}
		p.planRustTargets(ctx, root, rustAge, mutates, daCfg.ProtectPaths, active, tracker, targets, budgets...)
	}
}

func (p *DevArtifactsPlugin) planTCFSRustTargetCaches(ctx context.Context, home string, maxAge time.Duration, mutates bool, daCfg config.DevArtifactsConfig, active devArtifactActivity, targets *[]CleanupTarget, budgets ...*devArtifactScanBudget) {
	p.forEachTCFSRustTargetCache(ctx, home, daCfg, active, func(path string, info os.FileInfo, bytes int64, protected bool, activeReason string) {
		*targets = append(*targets, p.tcfsRustTargetCacheTarget(path, bytes, staleModTime(info), maxAge, mutates, protected, activeReason))
	}, budgets...)
}

func (p *DevArtifactsPlugin) planAgentTranscripts(ctx context.Context, home string, staleAfter time.Duration, mutates bool, daCfg config.DevArtifactsConfig, targets *[]CleanupTarget, budgets ...*devArtifactScanBudget) {
	p.forEachAgentTranscript(ctx, home, staleAfter, daCfg, func(path string, info os.FileInfo, activeReason string) {
		*targets = append(*targets, p.agentTranscriptTarget(home, path, info.Size(), staleAfter, mutates, activeReason))
	}, budgets...)
}

func (p *DevArtifactsPlugin) planAgentWorktreeRoots(ctx context.Context, home string, level CleanupLevel, daCfg config.DevArtifactsConfig, targets *[]CleanupTarget, budgets ...*devArtifactScanBudget) {
	staleAfter := parseNixPolicyDuration(daCfg.AgentWorktreeStaleAfter, 14*24*time.Hour)
	p.forEachAgentWorktreeRoot(ctx, home, staleAfter, daCfg, func(path string, info os.FileInfo, bytes int64, activeReason string) {
		protectReason := ""
		if p.isProtected(path, daCfg.ProtectPaths) {
			protectReason = "path is covered by dev_artifacts.protect_paths"
		} else if reason := gitWorktreeProtectReason(ctx, path); reason != "" {
			protectReason = reason
		}
		*targets = append(*targets, p.agentWorktreeRootTarget(path, bytes, staleModTime(info), staleAfter, time.Now(), level >= LevelCritical, protectReason, activeReason))
	}, budgets...)
}

func (p *DevArtifactsPlugin) planLargeLocalArtifacts(ctx context.Context, scanPath string, minBytes int64, protectPaths []string, mountedImages map[string]string, targets *[]CleanupTarget, budgets ...*devArtifactScanBudget) {
	budget := optionalDevArtifactScanBudget(budgets)
	p.findLargeLocalArtifacts(ctx, scanPath, minBytes, protectPaths, mountedImages, func(target CleanupTarget) {
		*targets = append(*targets, target)
	}, budget)
}

func agentWorktreeRoots(home string) []string {
	return []string{
		filepath.Join(home, ".claude", "worktrees"),
	}
}

func configuredAgentWorktreeRoots(home string, daCfg config.DevArtifactsConfig) []string {
	roots := daCfg.AgentWorktreeRoots
	if len(roots) == 0 {
		roots = agentWorktreeRoots(home)
	}
	return expandConfiguredAgentRoots(home, roots)
}

func configuredAgentTranscriptRoots(home string, daCfg config.DevArtifactsConfig) []string {
	roots := daCfg.AgentTranscriptRoots
	if len(roots) == 0 {
		roots = []string{filepath.Join(home, ".codex", "sessions")}
	}
	return expandConfiguredAgentRoots(home, roots)
}

func expandConfiguredAgentRoots(home string, roots []string) []string {
	seen := map[string]struct{}{}
	var expanded []string
	for _, rawRoot := range roots {
		root := filepath.Clean(expandHome(rawRoot, home))
		matches := []string{root}
		if strings.ContainsAny(root, "*?[") {
			if globMatches, err := filepath.Glob(root); err == nil && len(globMatches) > 0 {
				matches = globMatches
			}
		}
		for _, match := range matches {
			clean := filepath.Clean(match)
			if _, ok := seen[clean]; ok {
				continue
			}
			seen[clean] = struct{}{}
			expanded = append(expanded, clean)
		}
	}
	sort.Strings(expanded)
	return expanded
}

func (p *DevArtifactsPlugin) forEachAgentTranscript(ctx context.Context, home string, staleAfter time.Duration, daCfg config.DevArtifactsConfig, callback func(path string, info os.FileInfo, activeReason string), budgets ...*devArtifactScanBudget) {
	budget := optionalDevArtifactScanBudget(budgets)
	roots := configuredAgentTranscriptRoots(home, daCfg)
	activeRefs := activeAgentPathReferences(ctx, roots, home)
	now := time.Now()
	for _, root := range roots {
		if !pathExistsAndIsDir(root) {
			continue
		}
		filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err := budget.checkPath(ctx, path); err != nil {
				return err
			}
			if err != nil || info == nil {
				return nil
			}
			if info.IsDir() {
				if path != root && agentTranscriptDirExcluded(info.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if !info.Mode().IsRegular() || !strings.HasSuffix(path, ".jsonl") {
				return nil
			}
			if staleAfter > 0 && staleModTime(info).After(now.Add(-staleAfter)) {
				return nil
			}
			callback(path, info, activeRefs[filepath.Clean(path)])
			return nil
		})
	}
}

// agentTranscriptDirExcluded reports directories inside a transcript root that
// must never be rewritten in place.
//
// Dotfile directories under ~/.codex/sessions are not session partitions: they
// are incident pre-images and recovery snapshots (.incident-backup-*), which
// exist precisely so a forensic copy survives untouched. Compressing a file
// inside one replaces the evidence with a re-encoded copy, which is a mutation
// even though gzip is lossless. Archive directories are excluded for the same
// reason: they are the durable side of an archival, not a compression target.
func agentTranscriptDirExcluded(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	switch name {
	case "archived_sessions", "archive", "backups", "receipts":
		return true
	default:
		return false
	}
}

func (p *DevArtifactsPlugin) forEachAgentWorktreeRoot(ctx context.Context, home string, staleAfter time.Duration, daCfg config.DevArtifactsConfig, callback func(path string, info os.FileInfo, bytes int64, activeReason string), budgets ...*devArtifactScanBudget) {
	budget := optionalDevArtifactScanBudget(budgets)
	roots := configuredAgentWorktreeRoots(home, daCfg)
	activeRefs := activeAgentPathReferences(ctx, roots, home)
	now := time.Now()
	for _, root := range roots {
		if !pathExistsAndIsDir(root) {
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if ctx.Err() != nil {
				return
			}
			if !entry.IsDir() {
				continue
			}
			path := filepath.Join(root, entry.Name())
			if err := budget.checkPath(ctx, path); err != nil {
				return
			}
			info, err := entry.Info()
			if err != nil {
				continue
			}
			if staleAfter > 0 && staleModTime(info).After(now.Add(-staleAfter)) {
				continue
			}
			bytes, err := getDirAllocatedBytesContext(ctx, path)
			if err != nil {
				budget.markContextError(ctx, path)
				return
			}
			callback(path, info, bytes, activeRefs[filepath.Clean(path)])
		}
	}
}

func (p *DevArtifactsPlugin) agentTranscriptTarget(home string, path string, bytes int64, staleAfter time.Duration, mutates bool, activeReason string) CleanupTarget {
	active := activeReason != ""
	target := CleanupTarget{
		Type:      "agent-transcript",
		Name:      devArtifactHomeRelativePath(home, path),
		Path:      path,
		Bytes:     bytes,
		Active:    active,
		Protected: active || !mutates,
	}
	switch {
	case active:
		target.Action = "protect"
		target.Reason = "active process references this transcript: " + activeReason
	case !mutates:
		target.Action = "report"
		target.Reason = "warning level reports agent transcripts without compressing them"
	default:
		target.Action = "compress"
		target.Reason = fmt.Sprintf("agent transcript JSONL is older than %s and can be gzip-compressed without deleting history", formatDevArtifactAge(staleAfter))
	}
	annotateCleanupTargetPolicy(&target, CleanupTierSafe, hostReclaimForAction(target.Action))
	return target
}

func (p *DevArtifactsPlugin) tcfsRustTargetCacheTarget(path string, bytes int64, modTime time.Time, maxAge time.Duration, mutates bool, protected bool, activeReason string) CleanupTarget {
	active := activeReason != ""
	stale := maxAge == 0 || !modTime.After(time.Now().Add(-maxAge))
	target := CleanupTarget{
		Type:      "tcfs-rust-target",
		Name:      filepath.Base(path),
		Path:      path,
		Bytes:     bytes,
		Active:    active,
		Protected: active || protected || !stale,
	}
	switch {
	case active:
		target.Action = "protect"
		target.Reason = "active development process detected: " + activeReason
	case protected:
		target.Action = "protect"
		target.Reason = "path is covered by dev_artifacts.protect_paths"
	case !mutates:
		target.Action = "report"
		target.Reason = "warning level reports TCFS Rust target caches without deleting them"
	case stale:
		target.Action = "delete"
		target.Reason = fmt.Sprintf("TCFS Rust target cache is stale for %s", formatDevArtifactAge(maxAge))
	default:
		target.Action = "protect"
		target.Reason = fmt.Sprintf("TCFS Rust target cache is newer than %s", formatDevArtifactAge(maxAge))
	}
	annotateCleanupTargetPolicy(&target, CleanupTierWarm, hostReclaimForAction(target.Action))
	return target
}

func (p *DevArtifactsPlugin) agentWorktreeRootTarget(path string, bytes int64, modTime time.Time, staleAfter time.Duration, now time.Time, canDelete bool, protectReason string, activeReason string) CleanupTarget {
	active := activeReason != ""
	protected := protectReason != ""
	target := CleanupTarget{
		Type:      "agent-worktree-root",
		Name:      filepath.Base(path),
		Path:      path,
		Bytes:     bytes,
		Active:    active,
		Protected: active || protected || !canDelete,
	}
	switch {
	case active:
		target.Action = "protect"
		target.Reason = "active process references this agent worktree: " + activeReason
	case protected:
		target.Action = "protect"
		target.Reason = protectReason
	case staleAfter > 0 && modTime.After(now.Add(-staleAfter)):
		target.Action = "protect"
		target.Protected = true
		target.Reason = fmt.Sprintf("agent worktree root is newer than %s", formatDevArtifactAge(staleAfter))
	case !canDelete:
		target.Action = "report"
		target.Reason = "agent worktree root deletion requires critical cleanup level"
	default:
		target.Action = "delete"
		target.Reason = fmt.Sprintf("top-level agent scratch worktree is older than %s", formatDevArtifactAge(staleAfter))
	}
	annotateCleanupTargetPolicy(&target, CleanupTierDestructive, hostReclaimForAction(target.Action))
	return target
}

func (p *DevArtifactsPlugin) planPnpmStore(ctx context.Context, home string, level CleanupLevel, active devArtifactActivity, targets *[]CleanupTarget) {
	path := pnpmStorePath(home)
	if !pathExistsAndIsDir(path) {
		return
	}
	size, err := getDirAllocatedBytesContext(ctx, path)
	if err != nil || size == 0 {
		return
	}

	target := CleanupTarget{
		Type:  "pnpm-store",
		Name:  ".local/share/pnpm",
		Path:  path,
		Bytes: size,
	}
	if activeReason, ok := active.FamilyReason("node_modules"); ok {
		target.Action = "protect"
		target.Active = true
		target.Protected = true
		target.Reason = "active package manager or Node process detected: " + activeReason
	} else if level >= LevelModerate {
		target.Action = "clean-cache"
		target.Reason = "pnpm store prune removes unreferenced rebuildable package-store entries"
	} else {
		target.Action = "report"
		target.Protected = true
		target.Reason = "warning level reports pnpm store without pruning it"
	}
	annotateCleanupTargetPolicy(&target, CleanupTierSafe, hostReclaimForAction(target.Action))
	*targets = append(*targets, target)
}

func pnpmStorePath(home string) string {
	return filepath.Join(home, ".local", "share", "pnpm")
}

func (p *DevArtifactsPlugin) cleanAgentWorktreeArtifacts(ctx context.Context, home string, rustAge time.Duration, daCfg config.DevArtifactsConfig, active devArtifactActivity, tracker *devArtifactGitTracker, logger *slog.Logger, budgets ...*devArtifactScanBudget) int64 {
	var totalFreed int64
	for _, root := range agentWorktreeRoots(home) {
		if !pathExistsAndIsDir(root) {
			continue
		}
		totalFreed += p.cleanRustTargets(ctx, root, rustAge, daCfg.ProtectPaths, active, tracker, logger, budgets...)
	}
	return totalFreed
}

func (p *DevArtifactsPlugin) compressAgentTranscripts(ctx context.Context, home string, staleAfter time.Duration, daCfg config.DevArtifactsConfig, logger *slog.Logger, budgets ...*devArtifactScanBudget) int64 {
	var totalFreed int64
	codec, err := normalizeAgentTranscriptCodec(daCfg.AgentTranscriptCodec)
	if err != nil {
		// An unrecognized codec is a config error, not a reason to guess.
		logger.Warn("skipping agent transcript compression", "error", err)
		return 0
	}
	p.forEachAgentTranscript(ctx, home, staleAfter, daCfg, func(path string, info os.FileInfo, activeReason string) {
		if activeReason != "" {
			logger.Debug("preserving active agent transcript", "path", path, "reason", activeReason)
			return
		}
		freed, err := compressAgentTranscript(path, info, codec)
		if err != nil {
			logger.Warn("failed to compress agent transcript", "path", path, "error", err)
			return
		}
		totalFreed += freed
		if freed > 0 {
			logger.Info("compressed agent transcript", "path", path, "codec", codec, "freed_mb", freed/(1024*1024))
		}
	}, budgets...)
	return totalFreed
}

func (p *DevArtifactsPlugin) cleanAgentWorktreeRoots(ctx context.Context, home string, level CleanupLevel, daCfg config.DevArtifactsConfig, logger *slog.Logger, budgets ...*devArtifactScanBudget) int64 {
	if level < LevelCritical {
		return 0
	}
	var totalFreed int64
	staleAfter := parseNixPolicyDuration(daCfg.AgentWorktreeStaleAfter, 14*24*time.Hour)
	p.forEachAgentWorktreeRoot(ctx, home, staleAfter, daCfg, func(path string, _ os.FileInfo, bytes int64, activeReason string) {
		if activeReason != "" {
			logger.Debug("preserving active agent worktree", "path", path, "reason", activeReason)
			return
		}
		if p.isProtected(path, daCfg.ProtectPaths) {
			logger.Debug("preserving protected agent worktree", "path", path)
			return
		}
		if reason := gitWorktreeProtectReason(ctx, path); reason != "" {
			logger.Debug("preserving git agent worktree", "path", path, "reason", reason)
			return
		}
		if err := p.removeDevArtifactPath(path, logger); err != nil {
			if !errors.Is(err, errUndeletableDevArtifactPath) {
				logger.Warn("failed to delete stale agent worktree", "path", path, "error", err)
			}
			return
		}
		totalFreed += bytes
		logger.Info("deleted stale agent worktree", "path", path, "freed_mb", bytes/(1024*1024))
	}, budgets...)
	return totalFreed
}

func (p *DevArtifactsPlugin) planTemporaryArtifacts(ctx context.Context, scanPath string, minBytes int64, staleAfter time.Duration, daCfg config.DevArtifactsConfig, activeRoots map[string]string, targets *[]CleanupTarget, budgets ...*devArtifactScanBudget) {
	budget := optionalDevArtifactScanBudget(budgets)
	entries, err := os.ReadDir(scanPath)
	if err != nil {
		return
	}
	now := time.Now()
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(scanPath, entry.Name())
		if err := budget.checkTempRoot(ctx, path); err != nil {
			return
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if isHarnessScratchContainer(entry.Name(), daCfg) {
			// Harness scratch containers are handled per-session by the
			// harness-scratch lane; sizing them as one opaque root is what
			// exhausted the scan budget (TIN-2690).
			continue
		}
		activeReason := temporaryRootActivityReason(activeRoots, path)
		protected := p.isProtected(path, daCfg.ProtectPaths)
		if activeReason != "" {
			*targets = append(*targets, p.temporaryArtifactTarget(path, 0, staleModTime(info), staleAfter, now, protected, activeReason))
			continue
		}
		// Staleness gates the recursive size walk: fresh or protected roots
		// are not actionable (the lane is review-only), so walking them only
		// burns the shared scan budget before it reaches deletable families.
		if protected || (staleAfter > 0 && staleModTime(info).After(now.Add(-staleAfter))) {
			continue
		}
		size, err := getDirAllocatedBytesContext(ctx, path)
		if err != nil {
			budget.markContextError(ctx, path)
			return
		}
		if size < minBytes {
			continue
		}
		*targets = append(*targets, p.temporaryArtifactTarget(path, size, staleModTime(info), staleAfter, now, protected, ""))
	}
}

// isHarnessScratchContainer reports whether a top-level temp entry is an
// agent-harness scratch container (e.g. claude-501) whose children are
// per-project directories holding per-session scratch directories.
func isHarnessScratchContainer(name string, daCfg config.DevArtifactsConfig) bool {
	if !daCfg.HarnessScratch {
		return false
	}
	for _, pattern := range daCfg.HarnessScratchDirPatterns {
		if ok, err := filepath.Match(pattern, name); err == nil && ok {
			return true
		}
	}
	return false
}

// newestShallowMtime returns the newest modification time found on dir itself
// and entries up to `levels` directory levels below it. It is a bounded probe:
// harness session directories funnel activity through shallow paths (tasks/,
// scratchpad/), so a small depth catches live sessions without walking the
// full tree.
func newestShallowMtime(ctx context.Context, dir string, levels int, budget *devArtifactScanBudget) (time.Time, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		// Vanished mid-scan (live sessions churn constantly): treat as empty
		// rather than aborting the whole lane for the cycle.
		return time.Time{}, nil
	}
	newest := staleModTime(info)
	if levels <= 0 {
		return newest, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return newest, nil
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if err := budget.checkPath(ctx, path); err != nil {
			return newest, err
		}
		if entry.IsDir() {
			childNewest, err := newestShallowMtime(ctx, path, levels-1, budget)
			if err != nil {
				return newest, err
			}
			if childNewest.After(newest) {
				newest = childNewest
			}
			continue
		}
		if info, err := entry.Info(); err == nil && staleModTime(info).After(newest) {
			newest = staleModTime(info)
		}
	}
	return newest, nil
}

// harnessSessionTranscriptMtime returns the modification time of the harness
// transcript backing a scratch session, when one exists. A live Claude Code
// session appends to ~/.claude/projects/<project>/<session>.jsonl continuously
// even when its scratch directory is idle, so the transcript is the strongest
// cheap liveness signal (an idle-but-open session holds no process whose args
// reference its scratch path, and its scratch mtimes go stale).
func harnessSessionTranscriptMtime(home, project, session string) time.Time {
	if home == "" {
		return time.Time{}
	}
	transcript := filepath.Join(home, ".claude", "projects", project, session+".jsonl")
	if info, err := os.Lstat(transcript); err == nil {
		return staleModTime(info)
	}
	return time.Time{}
}

// harnessSessionProtected extends protect_paths to cover entries that point
// INSIDE a session: pinning any subtree of a session protects the whole
// session, because the lane deletes at session granularity.
func harnessSessionProtected(p *DevArtifactsPlugin, sessionPath string, protectPaths []string) bool {
	if p.isProtected(sessionPath, protectPaths) {
		return true
	}
	canonical := canonicalTempArtifactPath(sessionPath)
	for _, protect := range protectPaths {
		expanded := canonicalTempArtifactPath(protect)
		if strings.HasPrefix(expanded, canonical+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

// harnessOwnerHome resolves the home directory of the container's OWNER so a
// root-run daemon probes the right user's transcript store instead of
// /root/.claude (the container name encodes the uid: claude-501).
func harnessOwnerHome(container, fallback string) string {
	info, err := os.Stat(container)
	if err != nil {
		return fallback
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) == os.Getuid() {
		// Same-user daemon: the caller's home is authoritative.
		return fallback
	}
	if owner, err := user.LookupId(strconv.FormatUint(uint64(stat.Uid), 10)); err == nil && owner.HomeDir != "" {
		return owner.HomeDir
	}
	return fallback
}

// forEachStaleHarnessScratchSession visits stale per-session scratch
// directories (container/<project>/<session>) under recognized harness
// containers of scanPath. Staleness keys on the session directory, never the
// container: containers stay perpetually fresh while any session is active,
// which previously hid every expired session from cleanup (TIN-2690).
func (p *DevArtifactsPlugin) forEachStaleHarnessScratchSession(ctx context.Context, scanPath, home string, staleAfter time.Duration, daCfg config.DevArtifactsConfig, activeSessions map[string]string, callback func(session string, modTime time.Time, activeReason string, stale bool), budgets ...*devArtifactScanBudget) {
	budget := optionalDevArtifactScanBudget(budgets)
	entries, err := os.ReadDir(scanPath)
	if err != nil {
		return
	}
	now := time.Now()
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		if !entry.IsDir() || !isHarnessScratchContainer(entry.Name(), daCfg) {
			continue
		}
		container := filepath.Join(scanPath, entry.Name())
		if err := budget.checkTempRoot(ctx, container); err != nil {
			return
		}
		projects, err := os.ReadDir(container)
		if err != nil {
			continue
		}
		for _, project := range projects {
			if ctx.Err() != nil {
				return
			}
			if !project.IsDir() {
				continue
			}
			projectPath := filepath.Join(container, project.Name())
			sessions, err := os.ReadDir(projectPath)
			if err != nil {
				continue
			}
			for _, session := range sessions {
				if ctx.Err() != nil {
					return
				}
				if !session.IsDir() {
					continue
				}
				sessionPath := filepath.Join(projectPath, session.Name())
				if err := budget.checkPath(ctx, sessionPath); err != nil {
					return
				}
				if harnessSessionProtected(p, sessionPath, daCfg.ProtectPaths) {
					continue
				}
				if activeReason := activeSessions[canonicalTempArtifactPath(sessionPath)]; activeReason != "" {
					// Live sessions need no staleness probe.
					callback(sessionPath, now, activeReason, false)
					continue
				}
				newest, err := newestShallowMtime(ctx, sessionPath, 3, budget)
				if err != nil {
					budget.markContextError(ctx, sessionPath)
					return
				}
				if transcript := harnessSessionTranscriptMtime(harnessOwnerHome(container, home), project.Name(), session.Name()); transcript.After(newest) {
					newest = transcript
				}
				stale := staleAfter > 0 && !newest.After(now.Add(-staleAfter))
				callback(sessionPath, newest, "", stale)
			}
		}
	}
}

func (p *DevArtifactsPlugin) planHarnessScratchSessions(ctx context.Context, scanPath, home string, staleAfter time.Duration, level CleanupLevel, daCfg config.DevArtifactsConfig, activeSessions map[string]string, targets *[]CleanupTarget, budgets ...*devArtifactScanBudget) {
	budget := optionalDevArtifactScanBudget(budgets)
	canDelete := level >= LevelAggressive
	p.forEachStaleHarnessScratchSession(ctx, scanPath, home, staleAfter, daCfg, activeSessions, func(session string, modTime time.Time, activeReason string, stale bool) {
		if !stale && activeReason == "" {
			return
		}
		var size int64
		if stale && activeReason == "" {
			measured, err := getDirAllocatedBytesContext(ctx, session)
			if err != nil {
				// Keep the partial figure: the target must still surface so
				// dry-runs never hide the lane payload behind a budget hit.
				budget.markContextError(ctx, session)
			}
			size = measured
		}
		*targets = append(*targets, p.harnessScratchSessionTarget(session, size, staleAfter, activeReason, canDelete))
	}, budgets...)
}

func (p *DevArtifactsPlugin) cleanHarnessScratchSessions(ctx context.Context, scanPath, home string, staleAfter time.Duration, daCfg config.DevArtifactsConfig, activeSessions map[string]string, logger *slog.Logger, budgets ...*devArtifactScanBudget) int64 {
	budget := optionalDevArtifactScanBudget(budgets)
	var totalFreed int64
	p.forEachStaleHarnessScratchSession(ctx, scanPath, home, staleAfter, daCfg, activeSessions,
		func(session string, modTime time.Time, activeReason string, stale bool) {
			if !stale || activeReason != "" {
				return
			}
			if p.knownUndeletable(session) {
				return
			}
			// Size is accounting only. On a budget hit keep the partial figure
			// and DELETE ANYWAY: skipping would strand the very payload this
			// lane exists for and re-burn the budget every cycle (TIN-2690).
			size, sizeErr := getDirAllocatedBytesContext(ctx, session)
			if sizeErr != nil {
				budget.markContextError(ctx, session)
			}
			// The size walk of a large session takes real time: re-check the
			// cheap liveness signals immediately before deleting so a
			// just-resumed session survives.
			if harnessSessionRevived(session, home, staleAfter) {
				logger.Info("skipping revived harness scratch session", "path", session)
				return
			}
			if err := p.removeDevArtifactPath(session, logger); err != nil {
				if !errors.Is(err, errUndeletableDevArtifactPath) {
					logger.Warn("failed to delete stale harness scratch session", "path", session, "error", err)
				}
				return
			}
			totalFreed += size
			logger.Info("deleted stale harness scratch session", "path", session, "freed_mb", size/(1024*1024))
		}, budgets...)
	// Emptied per-project directories are retained: pruning them races the
	// harness's own MkdirAll(project/session) at session start.
	return totalFreed
}

// harnessSessionRevived re-probes the cheap liveness signals (session dir
// mtime + transcript mtime) right before deletion.
func harnessSessionRevived(session, home string, staleAfter time.Duration) bool {
	if staleAfter <= 0 {
		return false
	}
	threshold := time.Now().Add(-staleAfter)
	if info, err := os.Lstat(session); err == nil && staleModTime(info).After(threshold) {
		return true
	}
	projectPath := filepath.Dir(session)
	container := filepath.Dir(projectPath)
	transcript := harnessSessionTranscriptMtime(harnessOwnerHome(container, home), filepath.Base(projectPath), filepath.Base(session))
	return transcript.After(threshold)
}

func (p *DevArtifactsPlugin) harnessScratchSessionTarget(path string, physicalBytes int64, staleAfter time.Duration, activeReason string, canDelete bool) CleanupTarget {
	action := "delete"
	reason := fmt.Sprintf("harness scratch session is older than %s", formatDevArtifactAge(staleAfter))
	active := activeReason != ""
	isProtected := false
	switch {
	case active:
		action = "protect"
		reason = "active process references this scratch session: " + activeReason
		isProtected = true
	case !canDelete:
		action = "report"
		reason = "harness scratch session deletion requires aggressive or critical cleanup level"
		isProtected = true
	}
	target := CleanupTarget{
		Type:      "harness-scratch-session",
		Name:      filepath.Join(filepath.Base(filepath.Dir(path)), filepath.Base(path)),
		Path:      path,
		Bytes:     physicalBytes,
		Active:    active,
		Protected: isProtected,
		Action:    action,
		Reason:    reason,
	}
	annotateCleanupTargetPolicy(&target, CleanupTierDestructive, hostReclaimForAction(target.Action))
	return target
}

// activeHarnessScratchSessions attributes live process paths to individual
// session directories (container/<project>/<session>) instead of the whole
// container, so one live session no longer shields every expired sibling.
func activeHarnessScratchSessions(ctx context.Context, scanPaths []string, home string, daCfg config.DevArtifactsConfig) map[string]string {
	if len(scanPaths) == 0 || !daCfg.HarnessScratch {
		return nil
	}
	psCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	cmd := commandContext(psCtx, "ps", "-axo", "comm=,args=")
	output, err := cmd.Output()
	if err != nil {
		return nil
	}
	sessions := harnessScratchSessionsFromProcessOutput(string(output), scanPaths, home, daCfg)
	// argv attribution misses processes whose WORKING DIRECTORY is inside a
	// session (deep background jobs reference no scratch path in args). One
	// bounded all-process lsof cwd sweep closes that gap.
	if lsofPath, err := exec.LookPath("lsof"); err == nil {
		lsofCtx, cancelLsof := context.WithTimeout(ctx, 10*time.Second)
		defer cancelLsof()
		if cwdOutput, err := commandContext(lsofCtx, lsofPath, "-a", "-d", "cwd", "-Fpn").Output(); err == nil {
			for pid, cwd := range parseDevArtifactProcessCWDs(string(cwdOutput)) {
				if session := harnessScratchSessionForPath(cwd, scanPaths, home, daCfg); session != "" {
					if _, ok := sessions[session]; !ok {
						if sessions == nil {
							sessions = map[string]string{}
						}
						sessions[session] = "cwd of pid " + pid
					}
				}
			}
		}
	}
	return sessions
}

func harnessScratchSessionsFromProcessOutput(output string, scanPaths []string, home string, daCfg config.DevArtifactsConfig) map[string]string {
	sessions := map[string]string{}
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		command := filepath.Base(fields[0])
		if len(fields) > 1 {
			command = filepath.Base(fields[1])
		}
		for _, rawPath := range absoluteDevArtifactPathPattern.FindAllString(line, -1) {
			if session := harnessScratchSessionForPath(rawPath, scanPaths, home, daCfg); session != "" {
				if _, ok := sessions[session]; !ok {
					sessions[session] = command
				}
			}
		}
	}
	return sessions
}

func harnessScratchSessionForPath(path string, scanPaths []string, home string, daCfg config.DevArtifactsConfig) string {
	path = canonicalTempArtifactPath(path)
	for _, scanPath := range scanPaths {
		root := canonicalTempArtifactPath(expandHome(scanPath, home))
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			continue
		}
		parts := strings.Split(rel, string(os.PathSeparator))
		if len(parts) < 3 {
			continue
		}
		if !isHarnessScratchContainer(parts[0], daCfg) {
			continue
		}
		return filepath.Join(root, parts[0], parts[1], parts[2])
	}
	return ""
}

func (p *DevArtifactsPlugin) planNixTemporaryRoots(ctx context.Context, scanPath string, minBytes int64, staleAfter time.Duration, canDelete bool, daCfg config.DevArtifactsConfig, activeRoots map[string]string, targets *[]CleanupTarget, budgets ...*devArtifactScanBudget) {
	budget := optionalDevArtifactScanBudget(budgets)
	roots, err := tempScanRootsOldestFirst(scanPath)
	if err != nil {
		return
	}
	now := time.Now()
	for _, root := range roots {
		if ctx.Err() != nil {
			return
		}
		if !root.info.IsDir() || !isNixTemporaryRootName(root.name) {
			continue
		}
		path, info := root.path, root.info
		if !canManageDevTempRoot(info) {
			continue
		}
		activeReason := temporaryRootActivityReason(activeRoots, path)
		protected := p.isProtected(path, daCfg.ProtectPaths)
		target := p.nixTemporaryRootTarget(path, 0, staleModTime(info), staleAfter, now, protected, activeReason, canDelete)
		if target.Action == "delete" {
			if why := p.nixTempRootContentKeepReason(ctx, path, staleAfter); why != "" {
				nixTemporaryRootKept(&target, why)
			}
		}
		if target.Action != "delete" {
			if err := budget.checkTempRoot(ctx, path); err != nil {
				return
			}
			*targets = append(*targets, target)
			continue
		}
		size, err := getDirAllocatedBytesContext(ctx, path)
		if err != nil {
			budget.markContextError(ctx, path)
			return
		}
		if size < minBytes {
			continue
		}
		if err := budget.checkTempRoot(ctx, path); err != nil {
			return
		}
		target.Bytes = size
		*targets = append(*targets, target)
	}
}

// cleanNixTemporaryRoots removes stale Nix temp roots. The cycle's holder
// snapshot (activeRoots) only filters; each root is checked again by
// recheckNixTemporaryRoot immediately before its removal.
func (p *DevArtifactsPlugin) cleanNixTemporaryRoots(ctx context.Context, scanPath string, minBytes int64, staleAfter time.Duration, daCfg config.DevArtifactsConfig, activeRoots map[string]string, logger *slog.Logger, budgets ...*devArtifactScanBudget) int64 {
	protectPaths := daCfg.ProtectPaths
	budget := optionalDevArtifactScanBudget(budgets)
	roots, err := tempScanRootsOldestFirst(scanPath)
	if err != nil {
		return 0
	}
	now := time.Now()
	holders := p.newNixTempRootHolders(ctx, daCfg)
	var totalFreed int64
	for _, root := range roots {
		if ctx.Err() != nil {
			return totalFreed
		}
		if !root.info.IsDir() || !isNixTemporaryRootName(root.name) {
			continue
		}
		path, info := root.path, root.info
		if !canManageDevTempRoot(info) {
			continue
		}
		if p.knownUndeletable(path) {
			continue
		}
		activeReason := temporaryRootActivityReason(activeRoots, path)
		target := p.nixTemporaryRootTarget(path, 0, staleModTime(info), staleAfter, now, p.isProtected(path, protectPaths), activeReason, true)
		// The content check runs before the size walk, as in
		// planNixTemporaryRoots: a kept root costs its bounded content walk,
		// not a full size walk (TIN-8526: 3.9 seconds for one 143,000-entry
		// root with a recent file, every cycle).
		if target.Action == "delete" {
			if why := p.nixTempRootContentKeepReason(ctx, path, staleAfter); why != "" {
				nixTemporaryRootKept(&target, why)
			}
		}
		if target.Action != "delete" {
			if err := budget.checkTempRoot(ctx, path); err != nil {
				return totalFreed
			}
			continue
		}
		sizeDir := p.dirBytes
		if sizeDir == nil {
			sizeDir = getDirAllocatedBytesContext
		}
		size, err := sizeDir(ctx, path)
		if err != nil {
			budget.markContextError(ctx, path)
			return totalFreed
		}
		if size < minBytes {
			continue
		}
		if err := budget.checkTempRoot(ctx, path); err != nil {
			return totalFreed
		}
		if why := p.recheckNixTemporaryRoot(ctx, path, info, staleAfter, daCfg, holders); why != "" {
			logger.Debug("preserving stale Nix temporary root after final check", "path", path, "reason", why)
			continue
		}
		if daCfg.NixTempRootMakeWritable {
			if err := makeTempRootWritable(ctx, path, info); err != nil {
				if errors.Is(err, errTempRootIdentityChanged) {
					logger.Debug("preserving stale Nix temporary root after final check", "path", path, "reason", err.Error())
					continue
				}
				if ctx.Err() != nil {
					// Out of budget: the root waits for a later cycle
					// instead of being marked not deletable.
					budget.markContextError(ctx, path)
					return totalFreed
				}
				// The removal below still runs; if it fails, it reports the
				// root once with its own error.
				logger.Debug("could not make every directory in stale Nix temporary root writable", "path", path, "error", err)
			}
		}
		if err := p.removeDevArtifactPath(path, logger); err != nil {
			if !errors.Is(err, errUndeletableDevArtifactPath) {
				logger.Debug("failed to remove stale Nix temporary root", "path", path, "error", err)
			}
			continue
		}
		logger.Info("removed stale Nix temporary root", "path", path, "bytes", size, "rule", "nix_temp_roots")
		totalFreed += size
	}
	if totalFreed > 0 {
		logger.Info("cleaned stale Nix temporary roots", "freed_mb", totalFreed/(1024*1024))
	}
	return totalFreed
}

func (p *DevArtifactsPlugin) planTemporaryGeneratedArtifacts(ctx context.Context, scanPath string, minBytes int64, staleAfter, nodeAge, venvAge, rustAge, zigAge time.Duration, mutates bool, daCfg config.DevArtifactsConfig, active devArtifactActivity, activeRoots map[string]string, tracker *devArtifactGitTracker, targets *[]CleanupTarget, budgets ...*devArtifactScanBudget) {
	budget := optionalDevArtifactScanBudget(budgets)
	p.forEachStaleTemporaryRoot(ctx, scanPath, minBytes, staleAfter, daCfg.ProtectPaths, activeRoots, func(root string) {
		if daCfg.NodeModules && !active.GlobalFamilyActive("node_modules") {
			p.planNodeModules(ctx, root, nodeAge, mutates, daCfg.ProtectPaths, active, tracker, targets, budget)
		}
		if daCfg.PythonVenvs && !active.GlobalFamilyActive("python-venv") {
			p.planPythonVenvs(ctx, root, venvAge, mutates, daCfg.ProtectPaths, active, tracker, targets, budget)
		}
		if daCfg.RustTargets && !active.GlobalFamilyActive("rust-target") {
			p.planRustTargets(ctx, root, rustAge, mutates, daCfg.ProtectPaths, active, tracker, targets, budget)
		}
		if daCfg.ZigArtifacts && !active.GlobalFamilyActive("zig-artifact") {
			p.planZigArtifacts(ctx, root, zigAge, mutates, daCfg.ProtectPaths, active, tracker, targets, budget)
		}
	}, budget)
}

func (p *DevArtifactsPlugin) cleanTemporaryGeneratedArtifacts(ctx context.Context, scanPath string, minBytes int64, staleAfter, nodeAge, venvAge, rustAge, zigAge time.Duration, daCfg config.DevArtifactsConfig, active devArtifactActivity, activeRoots map[string]string, tracker *devArtifactGitTracker, logger *slog.Logger, budgets ...*devArtifactScanBudget) int64 {
	var totalFreed int64
	budget := optionalDevArtifactScanBudget(budgets)
	p.forEachStaleTemporaryRoot(ctx, scanPath, minBytes, staleAfter, daCfg.ProtectPaths, activeRoots, func(root string) {
		rootInfo, err := os.Lstat(root)
		if err != nil {
			return
		}
		var targets []CleanupTarget
		if daCfg.NodeModules && !active.GlobalFamilyActive("node_modules") {
			p.planNodeModules(ctx, root, nodeAge, true, daCfg.ProtectPaths, active, tracker, &targets, budget)
		}
		if daCfg.PythonVenvs && !active.GlobalFamilyActive("python-venv") {
			p.planPythonVenvs(ctx, root, venvAge, true, daCfg.ProtectPaths, active, tracker, &targets, budget)
		}
		if daCfg.RustTargets && !active.GlobalFamilyActive("rust-target") {
			p.planRustTargets(ctx, root, rustAge, true, daCfg.ProtectPaths, active, tracker, &targets, budget)
		}
		if daCfg.ZigArtifacts && !active.GlobalFamilyActive("zig-artifact") {
			p.planZigArtifacts(ctx, root, zigAge, true, daCfg.ProtectPaths, active, tracker, &targets, budget)
		}
		for _, target := range targets {
			if target.Action != "delete" || !pathWithin(target.Path, root) {
				continue
			}
			// Recheck activity, Git custody, root identity and idle age after the walk.
			if reason := p.recheckTemporaryRoot(ctx, root, rootInfo, staleAfter, daCfg); reason != "" {
				logger.Debug("preserving temporary root after final check", "path", root, "reason", reason)
				return
			}
			targetInfo, err := os.Lstat(target.Path)
			if err != nil || targetInfo.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if newDevArtifactGitTracker().ContainsTrackedFiles(target.Path) {
				continue
			}
			if err := p.removeDevArtifactPath(target.Path, logger); err != nil {
				continue
			}
			logger.Info("removed rebuildable directory in idle temporary root", "path", target.Path, "bytes", target.Bytes, "rule", target.Type)
			totalFreed += target.Bytes
		}
	}, budget)
	return totalFreed
}

func (p *DevArtifactsPlugin) forEachStaleTemporaryRoot(ctx context.Context, scanPath string, minBytes int64, staleAfter time.Duration, protectPaths []string, activeRoots map[string]string, callback func(root string), budgets ...*devArtifactScanBudget) {
	budget := optionalDevArtifactScanBudget(budgets)
	entries, err := tempScanRootsOldestFirst(scanPath)
	if err != nil {
		return
	}
	now := time.Now()
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		if !entry.info.IsDir() {
			continue
		}
		root, info := entry.path, entry.info
		if err := budget.checkTempRoot(ctx, root); err != nil {
			return
		}
		if harnessSessionProtected(p, root, protectPaths) || pathExists(filepath.Join(root, disposableTempReceipt)) || temporaryRootCustodyReason(ctx, root, p.tempMounts) != "" {
			continue
		}
		if temporaryRootActivityReason(activeRoots, root) != "" {
			continue
		}
		if staleAfter > 0 && staleModTime(info).After(now.Add(-staleAfter)) {
			continue
		}
		if minBytes > 0 {
			size, err := getDirAllocatedBytesContext(ctx, root)
			if err != nil {
				budget.markContextError(ctx, root)
				return
			}
			if size < minBytes {
				continue
			}
		}
		if reason := temporaryRootIdleReason(ctx, root, staleAfter); reason != "" {
			continue
		}
		callback(root)
	}
}

func (p *DevArtifactsPlugin) temporaryArtifactTarget(path string, physicalBytes int64, modTime time.Time, staleAfter time.Duration, now time.Time, protected bool, activeReason string) CleanupTarget {
	action := "review_temp_artifact"
	reason := fmt.Sprintf("large top-level temporary artifact is older than %s; manual review required before deletion", formatDevArtifactAge(staleAfter))
	targetType := "temporary-dev-artifact"
	if isTemporaryProofLaneName(filepath.Base(path)) {
		targetType = "temporary-proof-lane"
		action = "review_temp_proof_lane"
		reason = fmt.Sprintf("known temporary proof lane is older than %s; root deletion requires manual review, nested rebuildable artifacts may be cleaned separately", formatDevArtifactAge(staleAfter))
	}
	active := activeReason != ""
	isProtected := true
	switch {
	case active:
		action = "protect"
		reason = "active process references this temporary path: " + activeReason
	case protected:
		action = "protect"
		reason = "path is covered by dev_artifacts.protect_paths"
	case staleAfter > 0 && modTime.After(now.Add(-staleAfter)):
		action = "protect"
		reason = fmt.Sprintf("temporary artifact is newer than %s", formatDevArtifactAge(staleAfter))
	}
	target := CleanupTarget{
		Type:      targetType,
		Name:      filepath.Base(path),
		Path:      path,
		Bytes:     physicalBytes,
		Active:    active,
		Protected: isProtected,
		Action:    action,
		Reason:    reason,
	}
	annotateCleanupTargetPolicy(&target, CleanupTierDestructive, CleanupReclaimNone)
	return target
}

func isTemporaryProofLaneName(name string) bool {
	return temporaryProofLaneNamePattern.MatchString(name)
}

func (p *DevArtifactsPlugin) nixTemporaryRootTarget(path string, physicalBytes int64, modTime time.Time, staleAfter time.Duration, now time.Time, protected bool, activeReason string, canDelete bool) CleanupTarget {
	action := "delete"
	reason := fmt.Sprintf("stale Nix temporary root is older than %s", formatDevArtifactAge(staleAfter))
	active := activeReason != ""
	isProtected := false
	switch {
	case active:
		action = "protect"
		reason = "active process references this temporary path: " + activeReason
		isProtected = true
	case protected:
		action = "protect"
		reason = "path is covered by dev_artifacts.protect_paths"
		isProtected = true
	case staleAfter > 0 && modTime.After(now.Add(-staleAfter)):
		action = "protect"
		reason = fmt.Sprintf("Nix temporary root is newer than %s", formatDevArtifactAge(staleAfter))
		isProtected = true
	case !canDelete:
		action = "report"
		reason = "Nix temporary root deletion requires aggressive or critical cleanup level"
		isProtected = true
	}
	target := CleanupTarget{
		Type:      "nix-temp-root",
		Name:      filepath.Base(path),
		Path:      path,
		Bytes:     physicalBytes,
		Active:    active,
		Protected: isProtected,
		Action:    action,
		Reason:    reason,
	}
	annotateCleanupTargetPolicy(&target, CleanupTierWarm, hostReclaimForAction(target.Action))
	return target
}

// nixTemporaryRootKept turns a delete target into a kept one, for a reason
// found in the root's content (nixTempRootContentKeepReason).
func nixTemporaryRootKept(target *CleanupTarget, why string) {
	target.Action = "protect"
	target.Protected = true
	target.Reason = "Nix temporary root kept: " + why
	annotateCleanupTargetPolicy(target, CleanupTierWarm, hostReclaimForAction(target.Action))
}

// nixTempRootHolders hands the final check of each Nix temp root a holder
// inventory. With maxAge 0 every call takes a fresh one. With maxAge > 0 an
// inventory that started at most maxAge ago is reused
// (dev_artifacts.nix_temp_root_holder_max_age, TIN-8526): one inventory took
// about 1 second on sting, so a fresh one per root let a 5 second temp path
// share remove about 5 roots.
type nixTempRootHolders struct {
	maxAge  time.Duration
	now     func() time.Time
	take    func() map[string]string
	roots   map[string]string
	started time.Time
}

func (h *nixTempRootHolders) current() map[string]string {
	now := h.now()
	if h.roots != nil && h.maxAge > 0 && now.Sub(h.started) <= h.maxAge {
		return h.roots
	}
	h.roots, h.started = h.take(), now
	return h.roots
}

// newNixTempRootHolders returns the holder source for one pass of the Nix
// temp root lane.
func (p *DevArtifactsPlugin) newNixTempRootHolders(ctx context.Context, daCfg config.DevArtifactsConfig) *nixTempRootHolders {
	home, _ := os.UserHomeDir()
	maxAge := parseNixPolicyDuration(daCfg.NixTempRootHolderMaxAge, 0)
	if maxAge < 0 {
		maxAge = 0
	}
	return &nixTempRootHolders{
		maxAge: maxAge,
		now:    time.Now,
		take:   func() map[string]string { return p.activeTemporaryRoots(ctx, daCfg, home) },
	}
}

// recheckNixTemporaryRoot repeats every keep check for one stale Nix temp
// root immediately before removal: identity, protect paths, the root's own
// age, its content and Git state, and a holder inventory, consulted last.
// The inventory is fresh unless nix_temp_root_holder_max_age lets one that
// started at most that long ago stand in. A write or a new holder can still
// arrive after the inventory and before the removal; it goes with the root.
func (p *DevArtifactsPlugin) recheckNixTemporaryRoot(ctx context.Context, root string, previous os.FileInfo, staleAfter time.Duration, daCfg config.DevArtifactsConfig, holders *nixTempRootHolders) string {
	current, err := os.Lstat(root)
	if err != nil || !os.SameFile(previous, current) {
		return "temporary root identity changed"
	}
	if p.isProtected(root, daCfg.ProtectPaths) {
		return "path is covered by dev_artifacts.protect_paths"
	}
	if staleAfter > 0 && staleModTime(current).After(time.Now().Add(-staleAfter)) {
		return "Nix temporary root is newer than " + formatDevArtifactAge(staleAfter)
	}
	if why := p.nixTempRootContentKeepReason(ctx, root, staleAfter); why != "" {
		return why
	}
	if holders == nil {
		holders = p.newNixTempRootHolders(ctx, daCfg)
	}
	if why := temporaryRootActivityReason(holders.current(), root); why != "" {
		return "active process references this temporary path: " + why
	}
	return ""
}

func tempArtifactMinBytes(cfg config.DevArtifactsConfig) int64 {
	if cfg.TempArtifactMinMB <= 0 {
		return 256 * 1024 * 1024
	}
	return int64(cfg.TempArtifactMinMB) * 1024 * 1024
}

// nixTempRootMinBytes is the size floor for stale Nix temp-root deletion.
// 0 sets no floor: an empty stale root holds no bytes but still costs an
// inode, and nix-develop leaves them empty. A negative value is the 1 MB
// default.
func nixTempRootMinBytes(cfg config.DevArtifactsConfig) int64 {
	if cfg.NixTempRootMinMB < 0 {
		return 1024 * 1024
	}
	return int64(cfg.NixTempRootMinMB) * 1024 * 1024
}

func isNixTemporaryRootName(name string) bool {
	return nixTempRootNamePattern.MatchString(name)
}

func canManageDevTempRoot(info os.FileInfo) bool {
	if os.Geteuid() == 0 {
		return true
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid()
}

func (p *DevArtifactsPlugin) findLargeLocalArtifacts(ctx context.Context, scanPath string, minBytes int64, protectPaths []string, mountedImages map[string]string, callback func(CleanupTarget), budgets ...*devArtifactScanBudget) {
	budget := optionalDevArtifactScanBudget(budgets)
	scanDepth := strings.Count(scanPath, string(os.PathSeparator))
	fileKinds := largeLocalArtifactFileKinds()
	dirKinds := largeLocalArtifactDirKinds()

	filepath.Walk(scanPath, func(path string, info os.FileInfo, err error) error {
		if err := budget.checkPath(ctx, path); err != nil {
			return err
		}
		if err != nil {
			return nil
		}

		currentDepth := strings.Count(path, string(os.PathSeparator)) - scanDepth
		if currentDepth > 4 {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		baseName := filepath.Base(path)
		lowerBase := strings.ToLower(baseName)
		if info.IsDir() {
			if strings.HasPrefix(baseName, ".") {
				return filepath.SkipDir
			}
			ext := filepath.Ext(lowerBase)
			if kind, ok := dirKinds[ext]; ok {
				size, err := getDirAllocatedBytesContext(ctx, path)
				if err != nil {
					budget.markContextError(ctx, path)
					return err
				}
				if size >= minBytes {
					callback(p.largeLocalArtifactTarget(kind, path, size, largeLocalArtifactDirLogicalBytes(ext, path), p.isProtected(path, protectPaths), mountedImages[filepath.Clean(path)]))
				}
				return filepath.SkipDir
			}
			return nil
		}

		if !info.Mode().IsRegular() {
			return nil
		}
		kind, ok := fileKinds[filepath.Ext(lowerBase)]
		if !ok {
			return nil
		}
		physicalBytes, err := getFileAllocatedBytes(path)
		if err != nil {
			physicalBytes = info.Size()
		}
		if physicalBytes < minBytes {
			return nil
		}
		callback(p.largeLocalArtifactTarget(kind, path, physicalBytes, info.Size(), p.isProtected(path, protectPaths), mountedImages[filepath.Clean(path)]))
		return nil
	})
}

func (p *DevArtifactsPlugin) largeLocalArtifactTarget(kind, path string, physicalBytes, logicalBytes int64, protected bool, mountPoint string) CleanupTarget {
	action := "review"
	reason := largeLocalArtifactReviewReason(kind)
	active := mountPoint != ""
	if active {
		action = "protect"
		reason = "disk/image artifact is mounted at " + mountPoint + "; detach before manual cleanup"
	} else if protected {
		action = "protect"
		reason = "path is covered by dev_artifacts.protect_paths"
	}
	target := CleanupTarget{
		Type:         "large-local-artifact",
		Name:         kind,
		Path:         path,
		Bytes:        physicalBytes,
		LogicalBytes: logicalBytes,
		Active:       active,
		Protected:    true,
		Action:       action,
		Reason:       reason,
	}
	annotateCleanupTargetPolicy(&target, CleanupTierDestructive, CleanupReclaimNone)
	return target
}

func largeLocalArtifactReviewReason(kind string) string {
	if kind == "sparse bundle disk image" {
		return "sparsebundle requires manual review; automatic compaction is not assumed to reclaim host space"
	}
	return "large local disk/image artifact requires manual review before removal"
}

func largeLocalArtifactDirLogicalBytes(ext string, path string) int64 {
	if ext != ".sparsebundle" {
		return 0
	}
	return sparseBundleLogicalBytes(path)
}

func sparseBundleLogicalBytes(path string) int64 {
	value, err := plistIntegerValue(filepath.Join(path, "Info.plist"), "size")
	if err != nil || value <= 0 {
		return 0
	}
	return value
}

func plistIntegerValue(path string, key string) (int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()

	decoder := xml.NewDecoder(file)
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return 0, io.EOF
		}
		if err != nil {
			return 0, err
		}

		start, ok := token.(xml.StartElement)
		if !ok || start.Name.Local != "key" {
			continue
		}

		var foundKey string
		if err := decoder.DecodeElement(&foundKey, &start); err != nil {
			return 0, err
		}
		if strings.TrimSpace(foundKey) != key {
			continue
		}

		for {
			token, err := decoder.Token()
			if errors.Is(err, io.EOF) {
				return 0, io.EOF
			}
			if err != nil {
				return 0, err
			}
			start, ok := token.(xml.StartElement)
			if !ok {
				continue
			}
			if start.Name.Local != "integer" {
				return 0, fmt.Errorf("plist key %q is %s, not integer", key, start.Name.Local)
			}
			var rawValue string
			if err := decoder.DecodeElement(&rawValue, &start); err != nil {
				return 0, err
			}
			return strconv.ParseInt(strings.TrimSpace(rawValue), 10, 64)
		}
	}
}

func largeLocalMountedDiskImages(ctx context.Context) map[string]string {
	hdiutil, err := exec.LookPath("hdiutil")
	if err != nil {
		return nil
	}
	infoCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	output, err := commandContext(infoCtx, hdiutil, "info").Output()
	if err != nil {
		return nil
	}
	return parseLargeLocalMountedDiskImages(string(output))
}

func parseLargeLocalMountedDiskImages(output string) map[string]string {
	mounted := map[string]string{}
	currentImage := ""
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "image-path") {
			if _, value, ok := strings.Cut(trimmed, ":"); ok {
				currentImage = filepath.Clean(strings.TrimSpace(value))
			}
			continue
		}
		if currentImage == "" || !strings.HasPrefix(trimmed, "/dev/") {
			continue
		}
		mountPoint := largeLocalMountPointFromHdiutilLine(trimmed)
		if mountPoint != "" {
			mounted[currentImage] = mountPoint
		}
	}
	return mounted
}

func largeLocalMountPointFromHdiutilLine(line string) string {
	parts := strings.Split(line, "\t")
	if len(parts) > 1 {
		mountPoint := strings.TrimSpace(parts[len(parts)-1])
		if strings.HasPrefix(mountPoint, "/") {
			return mountPoint
		}
	}
	fields := strings.Fields(line)
	if len(fields) > 0 && strings.HasPrefix(fields[len(fields)-1], "/") {
		return fields[len(fields)-1]
	}
	return ""
}

func largeLocalArtifactMinBytes(cfg config.DevArtifactsConfig) int64 {
	if cfg.LargeLocalArtifactMinMB <= 0 {
		return 1024 * 1024 * 1024
	}
	return int64(cfg.LargeLocalArtifactMinMB) * 1024 * 1024
}

func largeLocalArtifactFileKinds() map[string]string {
	return map[string]string{
		".dmg":   "disk image",
		".img":   "disk image",
		".iso":   "ISO image",
		".qcow2": "qcow2 disk image",
		".raw":   "raw disk image",
		".vhd":   "VHD disk image",
		".vhdx":  "VHDX disk image",
	}
}

func largeLocalArtifactDirKinds() map[string]string {
	return map[string]string{
		".pvm":          "Parallels VM bundle",
		".sparsebundle": "sparse bundle disk image",
		".utm":          "UTM VM bundle",
		".vmwarevm":     "VMware VM bundle",
	}
}

func (p *DevArtifactsPlugin) devArtifactTarget(targetType, name, path string, bytes int64, stale, mutates, protected bool, protectReason string, tracked bool, marker string, maxAge time.Duration, active devArtifactActivity) CleanupTarget {
	activeReason, isActive := active.TargetReason(targetType, path)
	target := CleanupTarget{
		Type:      targetType,
		Name:      name,
		Path:      path,
		Bytes:     bytes,
		Active:    isActive,
		Protected: isActive || protected || tracked || !stale,
	}
	switch {
	case isActive:
		target.Action = "protect"
		target.Reason = "active development process detected: " + activeReason
	case protected:
		if protectReason == "" {
			protectReason = "path is covered by dev_artifacts.protect_paths"
		}
		target.Action = "protect"
		target.Reason = protectReason
	case tracked:
		target.Action = "protect"
		target.Reason = "artifact directory contains files tracked by Git"
	case !mutates:
		target.Action = "report"
		target.Reason = "warning level reports development artifacts without deleting them"
	case stale:
		target.Action = "delete"
		target.Reason = fmt.Sprintf("project marker %s is stale for %s", marker, formatDevArtifactAge(maxAge))
	default:
		target.Action = "protect"
		target.Reason = fmt.Sprintf("project marker %s is newer than %s", marker, formatDevArtifactAge(maxAge))
	}
	annotateCleanupTargetPolicy(&target, devArtifactTier(targetType), hostReclaimForAction(target.Action))
	return target
}

func devArtifactTier(targetType string) string {
	switch targetType {
	case "go-build-cache", "haskell-ghcup-cache", "pnpm-store":
		return CleanupTierSafe
	case "lmstudio-models", "large-local-artifact", "temporary-proof-lane":
		return CleanupTierDestructive
	default:
		return CleanupTierWarm
	}
}

func (p *DevArtifactsPlugin) pythonProjectStale(parentDir string, markers []string, maxAge time.Duration) bool {
	for _, marker := range markers {
		markerPath := filepath.Join(parentDir, marker)
		if !p.isFileStale(markerPath, maxAge) {
			return false
		}
	}
	return true
}

func (p *DevArtifactsPlugin) planGoBuildCache(ctx context.Context, level CleanupLevel, active devArtifactActivity, targets *[]CleanupTarget) {
	dir := p.getGoCacheDir(ctx)
	if dir == "" || !pathExistsAndIsDir(dir) {
		return
	}
	size, err := getDirAllocatedBytesContext(ctx, dir)
	if err != nil {
		return
	}
	if size == 0 {
		return
	}
	target := CleanupTarget{
		Type:  "go-build-cache",
		Name:  "GOCACHE",
		Path:  dir,
		Bytes: size,
	}
	if activeReason, ok := active.FamilyReason("go-build-cache"); ok {
		target.Action = "protect"
		target.Active = true
		target.Protected = true
		target.Reason = "active development process detected: " + activeReason
		annotateCleanupTargetPolicy(&target, CleanupTierSafe, hostReclaimForAction(target.Action))
		*targets = append(*targets, target)
		return
	}
	switch level {
	case LevelModerate:
		target.Action = "clean-testcache"
		target.Protected = true
		target.Reason = "moderate level runs go clean -testcache; full build cache is preserved"
	case LevelAggressive, LevelCritical:
		target.Action = "clean-cache"
		target.Reason = "aggressive or critical level runs go clean -cache"
	default:
		target.Action = "report"
		target.Protected = true
		target.Reason = "warning level reports Go build cache without deleting it"
	}
	annotateCleanupTargetPolicy(&target, CleanupTierSafe, hostReclaimForAction(target.Action))
	*targets = append(*targets, target)
}

func (p *DevArtifactsPlugin) planHaskellCaches(ctx context.Context, home string, level CleanupLevel, active devArtifactActivity, targets *[]CleanupTarget) {
	ghcupCache := filepath.Join(home, ".ghcup", "cache")
	if pathExistsAndIsDir(ghcupCache) {
		bytes, err := getDirAllocatedBytesContext(ctx, ghcupCache)
		if err != nil {
			return
		}
		target := CleanupTarget{
			Type:  "haskell-ghcup-cache",
			Name:  ".ghcup/cache",
			Path:  ghcupCache,
			Bytes: bytes,
		}
		if activeReason, ok := active.FamilyReason("haskell-cache"); ok {
			target.Action = "protect"
			target.Active = true
			target.Protected = true
			target.Reason = "active development process detected: " + activeReason
		} else if level >= LevelModerate {
			target.Action = "delete"
			target.Reason = ".ghcup/cache contains rebuildable/downloadable artifacts"
		} else {
			target.Action = "report"
			target.Protected = true
			target.Reason = "warning level reports Haskell caches without deleting them"
		}
		annotateCleanupTargetPolicy(&target, CleanupTierSafe, hostReclaimForAction(target.Action))
		*targets = append(*targets, target)
	}

	cabalStore := filepath.Join(home, ".cabal", "store")
	if pathExistsAndIsDir(cabalStore) {
		bytes, err := getDirAllocatedBytesContext(ctx, cabalStore)
		if err != nil {
			return
		}
		target := CleanupTarget{
			Type:  "haskell-cabal-store",
			Name:  ".cabal/store",
			Path:  cabalStore,
			Bytes: bytes,
		}
		if activeReason, ok := active.FamilyReason("haskell-cache"); ok {
			target.Action = "protect"
			target.Active = true
			target.Protected = true
			target.Reason = "active development process detected: " + activeReason
			annotateCleanupTargetPolicy(&target, CleanupTierWarm, hostReclaimForAction(target.Action))
			*targets = append(*targets, target)
			return
		}
		if level >= LevelAggressive {
			target.Action = "clean-stale-files"
			target.Reason = "aggressive or critical level deletes old .cabal/store files"
		} else {
			target.Action = "report"
			target.Protected = true
			target.Reason = "moderate and warning levels preserve .cabal/store"
		}
		annotateCleanupTargetPolicy(&target, CleanupTierWarm, hostReclaimForAction(target.Action))
		*targets = append(*targets, target)
	}
}

func (p *DevArtifactsPlugin) planLMStudioModels(ctx context.Context, home string, level CleanupLevel, active devArtifactActivity, targets *[]CleanupTarget) {
	dir := filepath.Join(home, ".lmstudio", "models")
	if !pathExistsAndIsDir(dir) {
		return
	}
	bytes, err := getDirAllocatedBytesContext(ctx, dir)
	if err != nil {
		return
	}
	target := CleanupTarget{
		Type:  "lmstudio-models",
		Name:  ".lmstudio/models",
		Path:  dir,
		Bytes: bytes,
	}
	if activeReason, ok := active.FamilyReason("lmstudio-models"); ok {
		target.Action = "protect"
		target.Active = true
		target.Protected = true
		target.Reason = "active development process detected: " + activeReason
		annotateCleanupTargetPolicy(&target, CleanupTierDestructive, hostReclaimForAction(target.Action))
		*targets = append(*targets, target)
		return
	}
	if level >= LevelCritical {
		target.Action = "clean-stale-files"
		target.Reason = "critical level deletes LM Studio model files older than 30 days"
	} else {
		target.Action = "report"
		target.Protected = true
		target.Reason = "LM Studio model cleanup is opt-in and reports until critical"
	}
	annotateCleanupTargetPolicy(&target, CleanupTierDestructive, hostReclaimForAction(target.Action))
	*targets = append(*targets, target)
}

func (p *DevArtifactsPlugin) activeDevArtifactActivity(ctx context.Context, scanPaths []string, home string) (devArtifactActivity, error) {
	if p.activeProcesses != nil {
		active, err := p.activeProcesses(ctx)
		return newUnscopedDevArtifactActivity(active), err
	}

	psCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	cmd := commandContext(psCtx, "ps", "-axo", "pid=,comm=,args=")
	output, err := cmd.Output()
	if err != nil {
		return devArtifactActivity{}, err
	}
	candidates := devArtifactProcessCandidates(string(output))
	cwds := devArtifactProcessCWDs(ctx, candidates)
	return devArtifactActivityFromProcessEvidence(candidates, cwds, scanPaths, home), nil
}

func devArtifactBusyProcessReasons(output string) map[string]string {
	active := map[string]string{}
	for _, candidate := range devArtifactProcessCandidates(output) {
		if _, ok := active[candidate.TargetType]; !ok {
			active[candidate.TargetType] = candidate.Reason
		}
	}
	return active
}

func devArtifactProcessCandidates(output string) []devArtifactProcessCandidate {
	var candidates []devArtifactProcessCandidate
	for _, line := range strings.Split(output, "\n") {
		candidate, ok := devArtifactProcessCandidateFromLine(line)
		if ok {
			candidates = append(candidates, candidate)
		}
	}
	return candidates
}

func devArtifactProcessCandidateFromLine(line string) (devArtifactProcessCandidate, bool) {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return devArtifactProcessCandidate{}, false
	}
	idx := 0
	pid := ""
	if _, err := strconv.Atoi(fields[0]); err == nil {
		pid = fields[0]
		idx = 1
	}
	if idx >= len(fields) {
		return devArtifactProcessCandidate{}, false
	}
	command := filepath.Base(strings.ToLower(fields[idx]))
	arg0 := command
	if idx+1 < len(fields) {
		arg0 = filepath.Base(strings.ToLower(fields[idx+1]))
	}
	normalized := strings.ToLower(line)

	targetType := ""
	reason := ""
	switch {
	case command == "npm" || command == "pnpm" || command == "yarn" || command == "bun" ||
		arg0 == "npm" || arg0 == "pnpm" || arg0 == "yarn" || arg0 == "bun" ||
		command == "node" || arg0 == "node":
		targetType = "node_modules"
		reason = "Node.js package manager or runtime"
	case command == "python" || command == "python3" || command == "pip" || command == "pip3" ||
		command == "uv" || command == "poetry" || command == "pytest" ||
		arg0 == "python" || arg0 == "python3" || arg0 == "pip" || arg0 == "pip3" ||
		arg0 == "uv" || arg0 == "poetry" || arg0 == "pytest":
		targetType = "python-venv"
		reason = "Python toolchain process"
	case command == "cargo" || command == "rustc" || command == "rust-analyzer" ||
		arg0 == "cargo" || arg0 == "rustc" || arg0 == "rust-analyzer":
		targetType = "rust-target"
		reason = "Rust toolchain process"
	case command == "zig" || command == "zls" ||
		arg0 == "zig" || arg0 == "zls":
		targetType = "zig-artifact"
		reason = "Zig toolchain process"
	case (command == "go" || arg0 == "go") &&
		(strings.Contains(normalized, " go build") ||
			strings.Contains(normalized, " go test") ||
			strings.Contains(normalized, " go run") ||
			strings.Contains(normalized, " go install") ||
			strings.Contains(normalized, " go clean") ||
			strings.Contains(normalized, " go work")):
		targetType = "go-build-cache"
		reason = "Go toolchain process"
	case command == "gopls" || arg0 == "gopls":
		targetType = "go-build-cache"
		reason = "Go language server process"
	case command == "cabal" || command == "stack" || command == "ghcup" || command == "ghc" ||
		arg0 == "cabal" || arg0 == "stack" || arg0 == "ghcup" || arg0 == "ghc":
		targetType = "haskell-cache"
		reason = "Haskell toolchain process"
	case strings.Contains(normalized, "lm studio") || strings.Contains(normalized, "lmstudio"):
		targetType = "lmstudio-models"
		reason = "LM Studio process"
	default:
		return devArtifactProcessCandidate{}, false
	}

	return devArtifactProcessCandidate{
		PID:        pid,
		TargetType: targetType,
		Reason:     reason,
		Line:       line,
	}, true
}

func newDevArtifactActivity() devArtifactActivity {
	return devArtifactActivity{
		familyReasons:   map[string]string{},
		unscopedReasons: map[string]string{},
		scopedRoots:     map[string]map[string]string{},
	}
}

func newUnscopedDevArtifactActivity(active map[string]string) devArtifactActivity {
	activity := newDevArtifactActivity()
	for targetType, reason := range active {
		activity.addUnscoped(targetType, reason)
	}
	return activity
}

func devArtifactActivityFromProcessEvidence(candidates []devArtifactProcessCandidate, cwds map[string]string, scanPaths []string, home string) devArtifactActivity {
	activity := newDevArtifactActivity()
	for _, candidate := range candidates {
		if devArtifactGlobalCacheFamily(candidate.TargetType) {
			activity.addUnscoped(candidate.TargetType, candidate.Reason)
			continue
		}
		roots := devArtifactScopedRootsForCandidate(candidate, cwds[candidate.PID], scanPaths, home)
		if len(roots) == 0 {
			if cwds[candidate.PID] != "" && !devArtifactCandidateTouchesScanPath(candidate, cwds[candidate.PID], scanPaths, home) {
				continue
			}
			activity.addUnscoped(candidate.TargetType, candidate.Reason)
			continue
		}
		for _, root := range roots {
			activity.addScoped(candidate.TargetType, root, candidate.Reason)
		}
	}
	return activity
}

func (a devArtifactActivity) HasActivity() bool {
	return len(a.familyReasons) > 0
}

func (a devArtifactActivity) FamilyReason(targetType string) (string, bool) {
	reason, ok := a.familyReasons[targetType]
	return reason, ok
}

func (a devArtifactActivity) GlobalFamilyActive(targetType string) bool {
	_, ok := a.unscopedReasons[targetType]
	return ok
}

func (a devArtifactActivity) TargetReason(targetType string, path string) (string, bool) {
	if reason, ok := a.unscopedReasons[targetType]; ok {
		return reason, true
	}
	projectRoot := devArtifactProjectRootForTarget(targetType, path)
	for root, reason := range a.scopedRoots[targetType] {
		if pathWithin(projectRoot, root) || pathWithin(root, projectRoot) {
			return reason, true
		}
	}
	return "", false
}

func (a devArtifactActivity) ActivityReasons() []string {
	reasons := make([]string, 0, len(a.familyReasons))
	for targetType, reason := range a.familyReasons {
		if _, ok := a.unscopedReasons[targetType]; ok {
			reasons = append(reasons, targetType+": "+reason)
			continue
		}
		reasons = append(reasons, targetType+": "+reason+" (path-scoped)")
	}
	sort.Strings(reasons)
	return reasons
}

func (a devArtifactActivity) ScopedRootReasons() []string {
	var roots []string
	for targetType, byRoot := range a.scopedRoots {
		for root, reason := range byRoot {
			roots = append(roots, targetType+": "+root+" ("+reason+")")
		}
	}
	sort.Strings(roots)
	return roots
}

func (a *devArtifactActivity) addUnscoped(targetType string, reason string) {
	if a.familyReasons == nil {
		*a = newDevArtifactActivity()
	}
	if _, ok := a.familyReasons[targetType]; !ok {
		a.familyReasons[targetType] = reason
	}
	if _, ok := a.unscopedReasons[targetType]; !ok {
		a.unscopedReasons[targetType] = reason
	}
}

func (a *devArtifactActivity) addScoped(targetType string, root string, reason string) {
	if a.familyReasons == nil {
		*a = newDevArtifactActivity()
	}
	root = filepath.Clean(root)
	if _, ok := a.familyReasons[targetType]; !ok {
		a.familyReasons[targetType] = reason
	}
	if a.scopedRoots[targetType] == nil {
		a.scopedRoots[targetType] = map[string]string{}
	}
	if _, ok := a.scopedRoots[targetType][root]; !ok {
		a.scopedRoots[targetType][root] = reason
	}
}

func devArtifactGlobalCacheFamily(targetType string) bool {
	switch targetType {
	case "go-build-cache", "haskell-cache", "lmstudio-models":
		return true
	default:
		return false
	}
}

func activeGlobalGeneratedArtifactScanSkips(active devArtifactActivity, daCfg config.DevArtifactsConfig) map[string]string {
	skipped := map[string]string{}
	add := func(enabled bool, targetType string) {
		if !enabled {
			return
		}
		if reason, ok := active.unscopedReasons[targetType]; ok {
			skipped[targetType] = reason
		}
	}
	add(daCfg.NodeModules, "node_modules")
	add(daCfg.PythonVenvs, "python-venv")
	add(daCfg.RustTargets, "rust-target")
	add(daCfg.ZigArtifacts, "zig-artifact")
	return skipped
}

func devArtifactScopedRootsForCandidate(candidate devArtifactProcessCandidate, cwd string, scanPaths []string, home string) []string {
	seen := map[string]struct{}{}
	var roots []string
	addPath := func(path string) {
		root := devArtifactActiveProjectRootForPath(path, candidate.TargetType, scanPaths, home)
		if root == "" {
			return
		}
		if _, ok := seen[root]; ok {
			return
		}
		seen[root] = struct{}{}
		roots = append(roots, root)
	}
	if cwd != "" {
		addPath(cwd)
	}
	for _, path := range absoluteDevArtifactPathPattern.FindAllString(candidate.Line, -1) {
		addPath(path)
	}
	sort.Strings(roots)
	return roots
}

func devArtifactCandidateTouchesScanPath(candidate devArtifactProcessCandidate, cwd string, scanPaths []string, home string) bool {
	if len(scanPaths) == 0 {
		return true
	}
	if cwd != "" && devArtifactPathUnderAnyScanPath(cwd, scanPaths, home) {
		return true
	}
	for _, path := range absoluteDevArtifactPathPattern.FindAllString(candidate.Line, -1) {
		if devArtifactPathUnderAnyScanPath(path, scanPaths, home) {
			return true
		}
	}
	return false
}

func devArtifactPathUnderAnyScanPath(path string, scanPaths []string, home string) bool {
	path = filepath.Clean(expandHome(path, home))
	for _, scanPath := range scanPaths {
		root := filepath.Clean(expandHome(scanPath, home))
		if pathWithin(path, root) {
			return true
		}
	}
	return false
}

func devArtifactActiveProjectRootForPath(path string, targetType string, scanPaths []string, home string) string {
	path = expandHome(path, home)
	path = filepath.Clean(path)
	for _, scanPath := range scanPaths {
		root := filepath.Clean(expandHome(scanPath, home))
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		if projectRoot := devArtifactProjectRootFromArtifactSegment(path, root, targetType); projectRoot != "" {
			return projectRoot
		}
		if projectRoot := devArtifactNearestProjectRoot(path, root, devArtifactProjectMarkers(targetType)); projectRoot != "" {
			return projectRoot
		}
	}
	return ""
}

func devArtifactProjectRootFromArtifactSegment(path string, stopRoot string, targetType string) string {
	artifactNames := devArtifactNames(targetType)
	if len(artifactNames) == 0 {
		return ""
	}
	current := filepath.Clean(path)
	for {
		base := filepath.Base(current)
		for _, artifactName := range artifactNames {
			if base == artifactName {
				parent := filepath.Dir(current)
				if pathWithin(parent, stopRoot) {
					return parent
				}
				return ""
			}
		}
		if current == stopRoot || current == string(os.PathSeparator) || current == "." {
			return ""
		}
		parent := filepath.Dir(current)
		if parent == current {
			return ""
		}
		current = parent
	}
}

func devArtifactNames(targetType string) []string {
	switch targetType {
	case "node_modules":
		return []string{"node_modules"}
	case "python-venv":
		return []string{".venv"}
	case "rust-target":
		return []string{"target"}
	case "zig-artifact":
		return []string{".zig-cache", "zig-out"}
	default:
		return nil
	}
}

func devArtifactNearestProjectRoot(path string, stopRoot string, markers []string) string {
	if len(markers) == 0 {
		return ""
	}
	current := path
	if info, err := os.Stat(current); err == nil && !info.IsDir() {
		current = filepath.Dir(current)
	}
	for {
		for _, marker := range markers {
			if pathExists(filepath.Join(current, marker)) {
				return current
			}
		}
		if current == stopRoot || current == string(os.PathSeparator) || current == "." {
			return ""
		}
		parent := filepath.Dir(current)
		if parent == current {
			return ""
		}
		current = parent
	}
}

func devArtifactProjectMarkers(targetType string) []string {
	switch targetType {
	case "node_modules":
		return []string{"package.json"}
	case "python-venv":
		return []string{"pyproject.toml", "setup.py", "requirements.txt"}
	case "rust-target":
		return []string{"Cargo.toml"}
	case "zig-artifact":
		return []string{"build.zig"}
	default:
		return nil
	}
}

func devArtifactProjectRootForTarget(targetType string, targetPath string) string {
	switch targetType {
	case "node_modules", "python-venv", "rust-target", "zig-artifact":
		return filepath.Clean(filepath.Dir(targetPath))
	default:
		return filepath.Clean(targetPath)
	}
}

func pathWithin(path string, root string) bool {
	path = filepath.Clean(path)
	root = filepath.Clean(root)
	if path == root {
		return true
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func devArtifactHomeRelativePath(home string, path string) string {
	if rel, err := filepath.Rel(home, path); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return filepath.Base(path)
}

func activeAgentPathReferences(ctx context.Context, roots []string, home string) map[string]string {
	if len(roots) == 0 {
		return nil
	}
	psCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	cmd := commandContext(psCtx, "ps", "-axo", "comm=,args=")
	output, err := cmd.Output()
	if err != nil {
		return nil
	}
	return activeAgentPathReferencesFromProcessOutput(string(output), roots, home)
}

func activeAgentPathReferencesFromProcessOutput(output string, roots []string, home string) map[string]string {
	refs := map[string]string{}
	cleanRoots := make([]string, 0, len(roots))
	for _, root := range roots {
		cleanRoots = append(cleanRoots, filepath.Clean(expandHome(root, home)))
	}
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		command := agentCommandNameFromProcessLine(line)
		for _, rawPath := range absoluteDevArtifactPathPattern.FindAllString(line, -1) {
			path := filepath.Clean(expandHome(rawPath, home))
			for _, root := range cleanRoots {
				if !pathWithin(path, root) {
					continue
				}
				for _, target := range agentPathReferenceTargets(path, root) {
					if _, ok := refs[target]; !ok {
						refs[target] = command
					}
				}
			}
		}
	}
	return refs
}

func agentPathReferenceTargets(path string, root string) []string {
	targets := []string{path}
	if rel, err := filepath.Rel(root, path); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		parts := strings.Split(rel, string(os.PathSeparator))
		if len(parts) > 0 && parts[0] != "" {
			targets = append(targets, filepath.Join(root, parts[0]))
		}
	}
	return targets
}

func agentCommandNameFromProcessLine(line string) string {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return "unknown"
	}
	command := filepath.Base(fields[0])
	if len(fields) > 1 {
		command = filepath.Base(fields[1])
	}
	return command
}

// Agent transcript compression codecs. gzip is the historical codec and the
// existing .jsonl.gz corpus stays readable and recognized forever; zstd is the
// default for new writes (operator ruling R14, 2026-08-13) because it roughly
// halves the archived footprint of JSONL transcripts at comparable CPU cost.
const (
	agentTranscriptCodecGzip = "gzip"
	agentTranscriptCodecZstd = "zstd"
)

// agentTranscriptCompressedSuffixes are the suffixes that mean a transcript has
// already been archived. A .jsonl.gz written by an earlier release is never
// rewritten as .jsonl.zst: re-encoding an archived transcript buys a little
// space and spends provenance.
var agentTranscriptCompressedSuffixes = []string{".gz", ".zst"}

// normalizeAgentTranscriptCodec resolves the configured codec, falling back to
// zstd for an empty value and rejecting anything unrecognized rather than
// silently picking a codec the operator did not ask for.
func normalizeAgentTranscriptCodec(codec string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "":
		return agentTranscriptCodecZstd, nil
	case agentTranscriptCodecGzip:
		return agentTranscriptCodecGzip, nil
	case agentTranscriptCodecZstd:
		return agentTranscriptCodecZstd, nil
	default:
		return "", fmt.Errorf("unsupported agent transcript codec %q; want %q or %q", codec, agentTranscriptCodecGzip, agentTranscriptCodecZstd)
	}
}

func agentTranscriptCodecSuffix(codec string) string {
	if codec == agentTranscriptCodecGzip {
		return ".gz"
	}
	return ".zst"
}

// agentTranscriptAlreadyArchived reports whether a transcript already has a
// compressed counterpart in any supported codec.
func agentTranscriptAlreadyArchived(path string) bool {
	for _, suffix := range agentTranscriptCompressedSuffixes {
		if pathExists(path + suffix) {
			return true
		}
	}
	return false
}

// newAgentTranscriptCompressor returns a WriteCloser that encodes into w.
func newAgentTranscriptCompressor(w io.Writer, codec string) (io.WriteCloser, error) {
	if codec == agentTranscriptCodecGzip {
		return gzip.NewWriterLevel(w, gzip.BestCompression)
	}
	return zstd.NewWriter(w,
		zstd.WithEncoderLevel(zstd.SpeedBetterCompression),
		// Frame_Content_Size lets archive-lifecycle prove redundancy from the
		// frame header alone, with no decompression pass.
		zstd.WithEncoderCRC(true),
	)
}

// compressAgentTranscript replaces a transcript JSONL with a compressed
// counterpart, preserving mode and mtime. It is atomic at the rename: a failure
// anywhere before it leaves the original untouched and removes the temp file.
func compressAgentTranscript(path string, info os.FileInfo, codec string) (int64, error) {
	codec, err := normalizeAgentTranscriptCodec(codec)
	if err != nil {
		return 0, err
	}
	if info == nil {
		info, err = os.Stat(path)
		if err != nil {
			return 0, err
		}
	}
	if !info.Mode().IsRegular() {
		return 0, nil
	}
	if agentTranscriptAlreadyArchived(path) {
		return 0, nil
	}

	suffix := agentTranscriptCodecSuffix(codec)
	dest := path + suffix

	input, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer input.Close()

	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*"+suffix)
	if err != nil {
		return 0, err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	writer, err := newAgentTranscriptCompressor(tmp, codec)
	if err != nil {
		_ = tmp.Close()
		return 0, err
	}
	if _, err := io.Copy(writer, input); err != nil {
		_ = writer.Close()
		_ = tmp.Close()
		return 0, err
	}
	if err := writer.Close(); err != nil {
		_ = tmp.Close()
		return 0, err
	}
	if err := tmp.Chmod(info.Mode().Perm()); err != nil {
		_ = tmp.Close()
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	if err := os.Chtimes(tmpPath, info.ModTime(), info.ModTime()); err != nil {
		return 0, err
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		return 0, err
	}
	cleanupTmp = false
	if err := os.Remove(path); err != nil {
		return 0, err
	}
	compressedInfo, err := os.Stat(dest)
	if err != nil {
		return 0, err
	}
	return safeBytesDiff(info.Size(), compressedInfo.Size()), nil
}

func devArtifactProcessCWDs(ctx context.Context, candidates []devArtifactProcessCandidate) map[string]string {
	var pids []string
	seen := map[string]struct{}{}
	for _, candidate := range candidates {
		if candidate.PID == "" {
			continue
		}
		if _, ok := seen[candidate.PID]; ok {
			continue
		}
		seen[candidate.PID] = struct{}{}
		pids = append(pids, candidate.PID)
	}
	if len(pids) == 0 {
		return nil
	}
	lsof, err := exec.LookPath("lsof")
	if err != nil {
		return nil
	}
	lsofCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	args := []string{"-a", "-d", "cwd", "-Fpn", "-p", strings.Join(pids, ",")}
	output, err := commandContext(lsofCtx, lsof, args...).CombinedOutput()
	if err != nil && len(output) == 0 {
		return nil
	}
	return parseDevArtifactProcessCWDs(string(output))
}

func parseDevArtifactProcessCWDs(output string) map[string]string {
	cwds := map[string]string{}
	currentPID := ""
	for _, line := range strings.Split(output, "\n") {
		if line == "" {
			continue
		}
		switch line[0] {
		case 'p':
			currentPID = strings.TrimPrefix(line, "p")
		case 'n':
			if currentPID != "" {
				cwds[currentPID] = strings.TrimPrefix(line, "n")
			}
		}
	}
	return cwds
}

func activeTempArtifactRoots(ctx context.Context, scanPaths []string, home string, okComms, okUnits []string, timeout time.Duration) map[string]string {
	roots, err := inspectTemporaryRootActivity(ctx, scanPaths, home, okComms, okUnits, timeout)
	if err != nil {
		roots["*"] = "temporary process activity could not be verified: " + err.Error()
		NoteInventoryRefusal(ctx, roots["*"])
	}
	return roots
}

func tempArtifactRootsFromProcessOutput(output string, scanPaths []string, home string) map[string]string {
	roots := map[string]string{}
	scanRoots := canonicalTempScanRoots(scanPaths, home)
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		command := filepath.Base(fields[0])
		if len(fields) > 1 {
			command = filepath.Base(fields[1])
		}
		for _, rawPath := range absoluteDevArtifactPathPattern.FindAllString(line, -1) {
			if root := tempArtifactRootUnder(expandHome(rawPath, home), scanRoots); root != "" {
				if _, ok := roots[root]; !ok {
					roots[root] = command
				}
			}
		}
	}
	return roots
}

func tempArtifactRootForPath(path string, scanPaths []string, home string) string {
	return tempArtifactRootUnder(path, canonicalTempScanRoots(scanPaths, home))
}

// canonicalTempScanRoots resolves the temp scan paths once, so a process
// inventory that maps thousands of open files does not resolve every scan
// path again for each file (TIN-8526: about 1.1 of the 1.3 seconds one
// inventory took on sting).
func canonicalTempScanRoots(scanPaths []string, home string) []string {
	roots := make([]string, 0, len(scanPaths))
	for _, scanPath := range scanPaths {
		roots = append(roots, canonicalTempArtifactPath(expandHome(scanPath, home)))
	}
	return roots
}

// tempArtifactRootUnder maps path to the top-level entry of the first
// already-canonical scan root that contains it, or "".
func tempArtifactRootUnder(path string, roots []string) string {
	path = canonicalTempArtifactPath(path)
	for _, root := range roots {
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		first := strings.Split(rel, string(os.PathSeparator))[0]
		if first == "" || first == "." || first == ".." {
			continue
		}
		return filepath.Join(root, first)
	}
	return ""
}

func canonicalTempArtifactPath(path string) string {
	path = filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	if strings.HasPrefix(path, "/tmp/") {
		if resolved, err := filepath.EvalSymlinks("/tmp"); err == nil {
			return filepath.Join(resolved, strings.TrimPrefix(path, "/tmp/"))
		}
	}
	return path
}

func devArtifactActivityReasons(active map[string]string) []string {
	reasons := make([]string, 0, len(active))
	for targetType, reason := range active {
		reasons = append(reasons, targetType+": "+reason)
	}
	sort.Strings(reasons)
	return reasons
}

func devArtifactFamilyActive(active map[string]string, targetType string) bool {
	_, ok := active[targetType]
	return ok
}

func formatDevArtifactAge(maxAge time.Duration) string {
	if maxAge <= 0 {
		return "any age"
	}
	if maxAge%(24*time.Hour) == 0 {
		days := int(maxAge / (24 * time.Hour))
		if days == 1 {
			return "1 day"
		}
		return fmt.Sprintf("%d days", days)
	}
	return maxAge.String()
}

type devArtifactGitTracker struct {
	gitPath            string
	repoRootByDir      map[string]string
	trackedFilesByRoot map[string][]string
	// trackedOrder lists the cached repository roots, oldest first.
	trackedOrder []string
}

func newDevArtifactGitTracker() *devArtifactGitTracker {
	gitPath, _ := exec.LookPath("git")
	return &devArtifactGitTracker{
		gitPath:            gitPath,
		repoRootByDir:      make(map[string]string),
		trackedFilesByRoot: make(map[string][]string),
	}
}

func devArtifactContainsTrackedFiles(path string) bool {
	return newDevArtifactGitTracker().ContainsTrackedFiles(path)
}

func gitWorktreeProtectReason(ctx context.Context, path string) string {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		if pathExists(filepath.Join(path, ".git")) {
			return "git worktree cannot be verified because git is unavailable"
		}
		return ""
	}

	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := commandContext(checkCtx, gitPath, "-C", path, "rev-parse", "--is-inside-work-tree")
	output, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(output)) != "true" {
		return ""
	}

	statusCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	statusCmd := commandContext(statusCtx, gitPath, "-C", path, "status", "--porcelain", "--untracked-files=all")
	statusOutput, err := statusCmd.Output()
	if err != nil {
		return "git worktree status could not be verified"
	}
	if strings.TrimSpace(string(statusOutput)) != "" {
		return "git worktree has uncommitted changes"
	}

	upstreamCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	upstreamCmd := commandContext(upstreamCtx, gitPath, "-C", path, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}")
	upstreamOutput, err := upstreamCmd.Output()
	if err != nil || strings.TrimSpace(string(upstreamOutput)) == "" {
		return "git worktree has no upstream branch"
	}

	aheadCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	aheadCmd := commandContext(aheadCtx, gitPath, "-C", path, "rev-list", "--count", "@{u}..HEAD")
	aheadOutput, err := aheadCmd.Output()
	if err != nil {
		return "git worktree upstream comparison could not be verified"
	}
	ahead, err := strconv.Atoi(strings.TrimSpace(string(aheadOutput)))
	if err != nil {
		return "git worktree upstream comparison could not be parsed"
	}
	if ahead > 0 {
		return "git worktree has unpushed commits"
	}

	return ""
}

func (t *devArtifactGitTracker) ContainsTrackedFiles(path string) bool {
	if t == nil || t.gitPath == "" {
		return false
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	repoRoot := t.repoRootForPath(absPath)
	if repoRoot == "" {
		return false
	}
	files := t.trackedFiles(repoRoot)
	if len(files) == 0 {
		return false
	}
	rel, err := filepath.Rel(repoRoot, absPath)
	if err != nil {
		return false
	}
	return devArtifactTrackedFilesContain(files, filepath.ToSlash(filepath.Clean(rel)))
}

func (t *devArtifactGitTracker) repoRootForPath(path string) string {
	info, err := os.Stat(path)
	if err == nil && !info.IsDir() {
		path = filepath.Dir(path)
	}

	var visited []string
	dir := path
	for {
		if root, ok := t.repoRootByDir[dir]; ok {
			for _, visitedDir := range visited {
				t.repoRootByDir[visitedDir] = root
			}
			return root
		}
		visited = append(visited, dir)

		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			for _, visitedDir := range visited {
				t.repoRootByDir[visitedDir] = dir
			}
			return dir
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			for _, visitedDir := range visited {
				t.repoRootByDir[visitedDir] = ""
			}
			return ""
		}
		dir = parent
	}
}

func (t *devArtifactGitTracker) trackedFiles(repoRoot string) []string {
	if files, ok := t.trackedFilesByRoot[repoRoot]; ok {
		return files
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := commandContext(ctx, t.gitPath, "-C", repoRoot, "ls-files", "-z")
	files, err := readNULRecords(cmd)
	if err != nil {
		t.remember(repoRoot, nil)
		return nil
	}
	sort.Strings(files)
	t.remember(repoRoot, files)
	return files
}

// devArtifactGitTrackerRepos is how many repositories' tracked-file lists the
// tracker keeps. A scan visits one repository's artifacts together, so a
// small window serves every lookup while a scan across hundreds of
// repositories no longer holds every list until it ends.
const devArtifactGitTrackerRepos = 8

func (t *devArtifactGitTracker) remember(repoRoot string, files []string) {
	if _, ok := t.trackedFilesByRoot[repoRoot]; !ok {
		t.trackedOrder = append(t.trackedOrder, repoRoot)
	}
	t.trackedFilesByRoot[repoRoot] = files
	for len(t.trackedOrder) > devArtifactGitTrackerRepos {
		delete(t.trackedFilesByRoot, t.trackedOrder[0])
		t.trackedOrder = t.trackedOrder[1:]
	}
}

// readNULRecords runs cmd and returns its NUL-separated stdout records. It
// reads the output as a stream, so the raw output is never held in full
// beside the records cut from it.
func readNULRecords(cmd *exec.Cmd) ([]string, error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	var records []string
	reader := bufio.NewReaderSize(stdout, 64*1024)
	var readErr error
	for {
		record, err := reader.ReadString(0)
		if len(record) > 0 && record[len(record)-1] == 0 {
			record = record[:len(record)-1]
		}
		if record != "" {
			records = append(records, record)
		}
		if err != nil {
			if err != io.EOF {
				readErr = err
			}
			break
		}
	}
	if err := cmd.Wait(); err != nil {
		return nil, err
	}
	if readErr != nil {
		return nil, readErr
	}
	return records, nil
}

func devArtifactTrackedFilesContain(files []string, rel string) bool {
	if rel == "." {
		return len(files) > 0
	}
	idx := sort.SearchStrings(files, rel)
	if idx < len(files) && files[idx] == rel {
		return true
	}

	prefix := rel + "/"
	idx = sort.Search(len(files), func(i int) bool {
		return files[i] >= prefix
	})
	return idx < len(files) && strings.HasPrefix(files[idx], prefix)
}

var errRecentDevArtifactContent = errors.New("recent dev artifact content")

func devArtifactRecentOutputProtectReason(path string) string {
	return devArtifactRecentOutputProtectReasonContext(context.Background(), path)
}

func devArtifactRecentOutputProtectReasonContext(ctx context.Context, path string) string {
	if !devArtifactHasRecentContent(ctx, path, devArtifactRecentOutputGrace) {
		return ""
	}
	return fmt.Sprintf("artifact directory contains files modified within recent output grace %s", formatDevArtifactAge(devArtifactRecentOutputGrace))
}

func devArtifactHasRecentContent(ctx context.Context, path string, grace time.Duration) bool {
	cutoff := time.Now().Add(-grace)
	err := streamWalk(path, func(_ string, info os.FileInfo, err error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err != nil {
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if staleModTime(info).After(cutoff) {
			return errRecentDevArtifactContent
		}
		return nil
	})
	return errors.Is(err, errRecentDevArtifactContent)
}

// reportArtifacts reports sizes of all detected dev artifacts without cleaning.
func (p *DevArtifactsPlugin) reportArtifacts(ctx context.Context, daCfg config.DevArtifactsConfig, home string, logger *slog.Logger, budgets ...*devArtifactScanBudget) {
	budget := optionalDevArtifactScanBudget(budgets)
	for _, scanPath := range daCfg.ScanPaths {
		expanded := expandHome(scanPath, home)
		if !pathExistsAndIsDir(expanded) {
			continue
		}

		// Find and report node_modules
		if daCfg.NodeModules {
			p.findArtifactDirs(ctx, expanded, "node_modules", "package.json", func(dir string, size int64) {
				logger.Info("found node_modules", "path", dir, "size_mb", size/(1024*1024))
			}, budget)
		}

		// Find and report .venv
		if daCfg.PythonVenvs {
			p.findArtifactDirs(ctx, expanded, ".venv", "", func(dir string, size int64) {
				logger.Info("found .venv", "path", dir, "size_mb", size/(1024*1024))
			}, budget)
		}

		// Find and report target/
		if daCfg.RustTargets {
			p.findArtifactDirs(ctx, expanded, "target", "Cargo.toml", func(dir string, size int64) {
				logger.Info("found Rust target", "path", dir, "size_mb", size/(1024*1024))
			}, budget)
		}

		// Find and report Zig artifacts
		if daCfg.ZigArtifacts {
			for _, artifactName := range []string{".zig-cache", "zig-out"} {
				p.findArtifactDirs(ctx, expanded, artifactName, "build.zig", func(dir string, size int64) {
					logger.Info("found Zig artifact", "path", dir, "size_mb", size/(1024*1024))
				}, budget)
			}
		}

		// Find and report large local artifacts for manual review.
		if daCfg.LargeLocalArtifacts {
			p.findLargeLocalArtifacts(ctx, expanded, largeLocalArtifactMinBytes(daCfg), daCfg.ProtectPaths, nil, func(target CleanupTarget) {
				logger.Info("found large local artifact", "path", target.Path, "size_mb", target.Bytes/(1024*1024), "type", target.Name)
			}, budget)
		}
	}

	// Report Go build cache
	if daCfg.GoBuildCache {
		goCacheDir := p.getGoCacheDir(ctx)
		if goCacheDir != "" {
			size, _ := getDirSizeContext(ctx, goCacheDir)
			if size > 0 {
				logger.Info("found Go build cache", "path", goCacheDir, "size_mb", size/(1024*1024))
			}
		}
	}

	// Report Haskell caches
	if daCfg.HaskellCache {
		ghcupCache := filepath.Join(home, ".ghcup", "cache")
		cabalStore := filepath.Join(home, ".cabal", "store")
		if size, _ := getDirSizeContext(ctx, ghcupCache); size > 0 {
			logger.Info("found .ghcup/cache", "size_mb", size/(1024*1024))
		}
		if size, _ := getDirSizeContext(ctx, cabalStore); size > 0 {
			logger.Info("found .cabal/store", "size_mb", size/(1024*1024))
		}
	}

	// Report LM Studio models
	if daCfg.LMStudioModels {
		lmStudioDir := filepath.Join(home, ".lmstudio", "models")
		if size, _ := getDirSizeContext(ctx, lmStudioDir); size > 0 {
			logger.Info("found .lmstudio/models", "size_mb", size/(1024*1024))
		}
	}
}

// cleanNodeModules removes stale node_modules directories.
// A node_modules is considered stale if the sibling package.json hasn't been
// modified within the maxAge threshold.
func (p *DevArtifactsPlugin) cleanNodeModules(ctx context.Context, scanPath string, maxAge time.Duration, protectPaths []string, active devArtifactActivity, tracker *devArtifactGitTracker, logger *slog.Logger, budgets ...*devArtifactScanBudget) int64 {
	var totalFreed int64
	budget := optionalDevArtifactScanBudget(budgets)

	p.findArtifactDirsOutside(ctx, scanPath, "node_modules", "package.json", protectPaths, func(dir string, size int64) {
		if p.isProtected(dir, protectPaths) {
			return
		}
		if reason, ok := active.TargetReason("node_modules", dir); ok {
			logger.Debug("preserving active node_modules", "path", dir, "reason", reason)
			return
		}
		if tracker.ContainsTrackedFiles(dir) {
			logger.Debug("preserving node_modules containing tracked files", "path", dir)
			return
		}

		// Check project staleness via package.json mtime
		packageJSON := filepath.Join(filepath.Dir(dir), "package.json")
		if maxAge > 0 && !p.isFileStale(packageJSON, maxAge) {
			return
		}

		logger.Debug("removing stale node_modules", "path", dir, "size_mb", size/(1024*1024))
		if err := p.removeDevArtifactPath(dir, logger); err != nil {
			if !errors.Is(err, errUndeletableDevArtifactPath) {
				logger.Debug("failed to remove node_modules", "path", dir, "error", err)
			}
			return
		}
		totalFreed += size
	}, budget)

	if totalFreed > 0 {
		logger.Info("cleaned stale node_modules", "freed_mb", totalFreed/(1024*1024))
	}

	return totalFreed
}

// cleanPythonVenvs removes stale Python virtual environments.
// A .venv is stale if sibling pyproject.toml/setup.py/requirements.txt hasn't
// been modified within the maxAge threshold.
func (p *DevArtifactsPlugin) cleanPythonVenvs(ctx context.Context, scanPath string, maxAge time.Duration, protectPaths []string, active devArtifactActivity, tracker *devArtifactGitTracker, logger *slog.Logger, budgets ...*devArtifactScanBudget) int64 {
	var totalFreed int64
	pythonMarkers := []string{"pyproject.toml", "setup.py", "requirements.txt"}
	budget := optionalDevArtifactScanBudget(budgets)

	p.findArtifactDirsOutside(ctx, scanPath, ".venv", "", protectPaths, func(dir string, size int64) {
		if p.isProtected(dir, protectPaths) {
			return
		}
		if reason, ok := active.TargetReason("python-venv", dir); ok {
			logger.Debug("preserving active .venv", "path", dir, "reason", reason)
			return
		}
		if tracker.ContainsTrackedFiles(dir) {
			logger.Debug("preserving .venv containing tracked files", "path", dir)
			return
		}

		// Check project staleness via any Python project marker
		parentDir := filepath.Dir(dir)
		isStale := true
		for _, marker := range pythonMarkers {
			markerPath := filepath.Join(parentDir, marker)
			if maxAge > 0 && !p.isFileStale(markerPath, maxAge) {
				isStale = false
				break
			}
		}

		// At Critical level (maxAge == 0), check if any marker file exists
		// If none exist, it's an orphaned venv
		if maxAge == 0 {
			hasMarker := false
			for _, marker := range pythonMarkers {
				if pathExists(filepath.Join(parentDir, marker)) {
					hasMarker = true
					break
				}
			}
			if hasMarker {
				// Has a marker but project might be active - still clean at Critical
				isStale = true
			}
		}

		if !isStale {
			return
		}

		logger.Debug("removing stale .venv", "path", dir, "size_mb", size/(1024*1024))
		if err := p.removeDevArtifactPath(dir, logger); err != nil {
			if !errors.Is(err, errUndeletableDevArtifactPath) {
				logger.Debug("failed to remove .venv", "path", dir, "error", err)
			}
			return
		}
		totalFreed += size
	}, budget)

	if totalFreed > 0 {
		logger.Info("cleaned stale Python venvs", "freed_mb", totalFreed/(1024*1024))
	}

	return totalFreed
}

func (p *DevArtifactsPlugin) cleanTCFSRustTargetCaches(ctx context.Context, home string, maxAge time.Duration, daCfg config.DevArtifactsConfig, active devArtifactActivity, logger *slog.Logger, budgets ...*devArtifactScanBudget) int64 {
	var totalFreed int64
	p.forEachTCFSRustTargetCache(ctx, home, daCfg, active, func(path string, info os.FileInfo, bytes int64, protected bool, activeReason string) {
		if protected || activeReason != "" {
			return
		}
		if maxAge > 0 && staleModTime(info).After(time.Now().Add(-maxAge)) {
			return
		}
		logger.Debug("removing stale TCFS Rust target cache", "path", path, "size_mb", bytes/(1024*1024))
		if err := p.removeDevArtifactPath(path, logger); err != nil {
			if !errors.Is(err, errUndeletableDevArtifactPath) {
				logger.Debug("failed to remove TCFS Rust target cache", "path", path, "error", err)
			}
			return
		}
		totalFreed += bytes
	}, budgets...)
	if totalFreed > 0 {
		logger.Info("cleaned stale TCFS Rust target caches", "freed_mb", totalFreed/(1024*1024))
	}
	return totalFreed
}

func (p *DevArtifactsPlugin) forEachTCFSRustTargetCache(ctx context.Context, home string, daCfg config.DevArtifactsConfig, active devArtifactActivity, callback func(path string, info os.FileInfo, bytes int64, protected bool, activeReason string), budgets ...*devArtifactScanBudget) {
	cacheRoot := filepath.Join(home, ".cache")
	entries, err := os.ReadDir(cacheRoot)
	if err != nil {
		return
	}
	budget := optionalDevArtifactScanBudget(budgets)
	for _, entry := range entries {
		if !entry.IsDir() || !tcfsRustTargetCacheNamePattern.MatchString(entry.Name()) {
			continue
		}
		path := filepath.Join(cacheRoot, entry.Name())
		if budget != nil {
			if err := budget.checkPath(ctx, path); err != nil {
				return
			}
		} else if err := ctx.Err(); err != nil {
			return
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		bytes, err := getDirSizeContext(ctx, path)
		if err != nil {
			if budget != nil {
				budget.markContextError(ctx, path)
			}
			return
		}
		if bytes <= 0 {
			continue
		}
		activeReason, _ := active.TargetReason("rust-target", path)
		callback(path, info, bytes, p.isProtected(path, daCfg.ProtectPaths), activeReason)
	}
}

// cleanRustTargets removes stale Rust target/ directories.
// A target/ is stale if sibling Cargo.toml hasn't been modified within maxAge.
func (p *DevArtifactsPlugin) cleanRustTargets(ctx context.Context, scanPath string, maxAge time.Duration, protectPaths []string, active devArtifactActivity, tracker *devArtifactGitTracker, logger *slog.Logger, budgets ...*devArtifactScanBudget) int64 {
	var totalFreed int64
	budget := optionalDevArtifactScanBudget(budgets)

	p.findArtifactDirsOutside(ctx, scanPath, "target", "Cargo.toml", protectPaths, func(dir string, size int64) {
		if p.isProtected(dir, protectPaths) {
			return
		}
		if reason, ok := active.TargetReason("rust-target", dir); ok {
			logger.Debug("preserving active Rust target", "path", dir, "reason", reason)
			return
		}
		if tracker.ContainsTrackedFiles(dir) {
			logger.Debug("preserving Rust target containing tracked files", "path", dir)
			return
		}

		cargoToml := filepath.Join(filepath.Dir(dir), "Cargo.toml")
		if maxAge > 0 && !p.isFileStale(cargoToml, maxAge) {
			return
		}

		logger.Debug("removing stale Rust target", "path", dir, "size_mb", size/(1024*1024))
		if err := p.removeDevArtifactPath(dir, logger); err != nil {
			if !errors.Is(err, errUndeletableDevArtifactPath) {
				logger.Debug("failed to remove Rust target", "path", dir, "error", err)
			}
			return
		}
		totalFreed += size
	}, budget)

	if totalFreed > 0 {
		logger.Info("cleaned stale Rust targets", "freed_mb", totalFreed/(1024*1024))
	}

	return totalFreed
}

// cleanZigArtifacts removes stale Zig .zig-cache and zig-out directories.
// A Zig artifact is stale if sibling build.zig hasn't been modified within maxAge.
func (p *DevArtifactsPlugin) cleanZigArtifacts(ctx context.Context, scanPath string, maxAge time.Duration, protectPaths []string, active devArtifactActivity, tracker *devArtifactGitTracker, logger *slog.Logger, budgets ...*devArtifactScanBudget) int64 {
	var totalFreed int64
	budget := optionalDevArtifactScanBudget(budgets)

	for _, artifactName := range []string{".zig-cache", "zig-out"} {
		p.findArtifactDirsOutside(ctx, scanPath, artifactName, "build.zig", protectPaths, func(dir string, size int64) {
			if p.isProtected(dir, protectPaths) {
				return
			}
			if reason, ok := active.TargetReason("zig-artifact", dir); ok {
				logger.Debug("preserving active Zig artifact", "path", dir, "reason", reason)
				return
			}
			if tracker.ContainsTrackedFiles(dir) {
				logger.Debug("preserving Zig artifact containing tracked files", "path", dir)
				return
			}
			if reason := devArtifactRecentOutputProtectReasonContext(ctx, dir); reason != "" {
				logger.Debug("preserving recent Zig artifact", "path", dir, "reason", reason)
				return
			}

			buildZig := filepath.Join(filepath.Dir(dir), "build.zig")
			if maxAge > 0 && !p.isFileStale(buildZig, maxAge) {
				return
			}

			logger.Debug("removing stale Zig artifact", "path", dir, "size_mb", size/(1024*1024))
			if err := p.removeDevArtifactPath(dir, logger); err != nil {
				if !errors.Is(err, errUndeletableDevArtifactPath) {
					logger.Debug("failed to remove Zig artifact", "path", dir, "error", err)
				}
				return
			}
			totalFreed += size
		}, budget)
	}

	if totalFreed > 0 {
		logger.Info("cleaned stale Zig artifacts", "freed_mb", totalFreed/(1024*1024))
	}

	return totalFreed
}

// cleanGoBuildCache cleans the Go build cache using go clean.
func (p *DevArtifactsPlugin) cleanGoBuildCache(ctx context.Context, level CleanupLevel, logger *slog.Logger) int64 {
	if _, err := exec.LookPath("go"); err != nil {
		return 0
	}

	goCacheDir := p.getGoCacheDir(ctx)
	if goCacheDir == "" {
		return 0
	}

	sizeBefore := getDirSize(goCacheDir)
	if sizeBefore == 0 {
		return 0
	}

	switch level {
	case LevelModerate:
		// Clean test cache only
		logger.Debug("cleaning Go test cache")
		reclaimCommandContext(ctx, "go", "clean", "-testcache").Run()
	case LevelAggressive:
		// Clean full build cache
		logger.Debug("cleaning Go build cache")
		reclaimCommandContext(ctx, "go", "clean", "-cache").Run()
	case LevelCritical:
		// Clean everything: build cache + module cache
		logger.Debug("cleaning Go build cache and module cache")
		reclaimCommandContext(ctx, "go", "clean", "-cache", "-testcache").Run()
	}

	sizeAfter := getDirSize(goCacheDir)
	freed := safeBytesDiff(sizeBefore, sizeAfter)
	if freed > 0 {
		logger.Info("cleaned Go build cache", "freed_mb", freed/(1024*1024))
	}
	return freed
}

func (p *DevArtifactsPlugin) cleanPnpmStore(ctx context.Context, home string, level CleanupLevel, logger *slog.Logger) int64 {
	if level < LevelModerate {
		return 0
	}
	if _, err := exec.LookPath("pnpm"); err != nil {
		return 0
	}

	storePath := pnpmStorePath(home)
	sizeBefore := getDirSize(storePath)
	if sizeBefore == 0 {
		return 0
	}

	logger.Debug("pruning pnpm store", "path", storePath)
	if output, err := reclaimCommandContext(ctx, "pnpm", "store", "prune").CombinedOutput(); err != nil {
		logger.Debug("pnpm store prune failed", "error", err, "output", strings.TrimSpace(string(output)))
		return 0
	}

	sizeAfter := getDirSize(storePath)
	freed := safeBytesDiff(sizeBefore, sizeAfter)
	if freed > 0 {
		logger.Info("pruned pnpm store", "freed_mb", freed/(1024*1024))
	}
	return freed
}

// cleanHaskellCache cleans Haskell-related caches.
func (p *DevArtifactsPlugin) cleanHaskellCache(ctx context.Context, level CleanupLevel, home string, logger *slog.Logger) int64 {
	var totalFreed int64

	// .ghcup/cache - always safe to clean (downloaded tarballs)
	ghcupCache := filepath.Join(home, ".ghcup", "cache")
	if level >= LevelModerate {
		if size := getDirSize(ghcupCache); size > 0 {
			os.RemoveAll(ghcupCache)
			totalFreed += size
			logger.Debug("cleaned .ghcup/cache", "freed_mb", size/(1024*1024))
		}
	}

	// .cabal/store - old package builds (aggressive+)
	if level >= LevelAggressive {
		cabalStore := filepath.Join(home, ".cabal", "store")
		if _, err := os.Stat(cabalStore); err == nil {
			sizeBefore := getDirSize(cabalStore)
			deleteOldFiles(cabalStore, 30*24*time.Hour)
			sizeAfter := getDirSize(cabalStore)
			freed := safeBytesDiff(sizeBefore, sizeAfter)
			if freed > 0 {
				totalFreed += freed
				logger.Debug("cleaned old .cabal/store entries", "freed_mb", freed/(1024*1024))
			}
		}
	}

	// .ghcup old toolchain versions (critical only)
	if level >= LevelCritical {
		if _, err := exec.LookPath("ghcup"); err == nil {
			logger.Debug("running ghcup gc")
			reclaimCommandContext(ctx, "ghcup", "gc", "--cache").Run()
		}

		// Clean stack cache
		stackRoot := filepath.Join(home, ".stack")
		if _, err := os.Stat(stackRoot); err == nil {
			// Stack's pantry cache can get large
			pantryCachePath := filepath.Join(stackRoot, "pantry", "hackage")
			if size := getDirSize(pantryCachePath); size > 500*1024*1024 {
				sizeBefore := size
				deleteOldFiles(pantryCachePath, 14*24*time.Hour)
				sizeAfter := getDirSize(pantryCachePath)
				freed := safeBytesDiff(sizeBefore, sizeAfter)
				totalFreed += freed
			}
		}
	}

	if totalFreed > 0 {
		logger.Info("cleaned Haskell caches", "freed_mb", totalFreed/(1024*1024))
	}

	return totalFreed
}

// cleanLMStudioModels cleans LM Studio model files.
func (p *DevArtifactsPlugin) cleanLMStudioModels(ctx context.Context, level CleanupLevel, home string, logger *slog.Logger) int64 {
	lmStudioDir := filepath.Join(home, ".lmstudio", "models")
	if !pathExistsAndIsDir(lmStudioDir) {
		return 0
	}

	switch level {
	case LevelWarning, LevelModerate:
		// Report only
		size := getDirSize(lmStudioDir)
		if size > 0 {
			logger.Info("LM Studio models", "size_mb", size/(1024*1024))
		}
		return 0
	case LevelAggressive:
		// Report only at aggressive
		size := getDirSize(lmStudioDir)
		if size > 0 {
			logger.Warn("LM Studio models taking space", "size_mb", size/(1024*1024),
				"suggestion", "manually remove unused models from ~/.lmstudio/models/")
		}
		return 0
	case LevelCritical:
		// Delete models older than 30 days
		sizeBefore := getDirSize(lmStudioDir)
		deleteOldFiles(lmStudioDir, 30*24*time.Hour)
		sizeAfter := getDirSize(lmStudioDir)
		freed := safeBytesDiff(sizeBefore, sizeAfter)
		if freed > 0 {
			logger.Warn("CRITICAL: cleaned old LM Studio models", "freed_mb", freed/(1024*1024))
		}
		return freed
	}

	return 0
}

// findArtifactDirs walks scanPath looking for directories named targetName.
// If markerFile is set, only reports dirs that have a sibling marker file.
// Callback receives the artifact dir path and its size.
// Limits directory depth to 4 levels to avoid excessive scanning.
func (p *DevArtifactsPlugin) findArtifactDirs(ctx context.Context, scanPath string, targetName string, markerFile string, callback func(dir string, size int64), budgets ...*devArtifactScanBudget) {
	p.findArtifactDirsOutside(ctx, scanPath, targetName, markerFile, nil, callback, budgets...)
}

// findArtifactDirsOutside is findArtifactDirs that never enters a directory
// covered by protectPaths (the same literal prefix match as isProtected).
// The deleting lanes use it. They skip every protected artifact anyway, so
// walking and sizing a protected tree only spent the shared scan budget: on
// sting (2026-10-17) the lanes walked /srv/fast-local/jess/git, about 7M
// freshly landed files, and sized each node_modules there before discarding
// it as protected. A directory under a protected prefix holds only protected
// artifacts, so what the lanes delete is unchanged. Report and plan lanes
// keep walking protected trees, which they list as protected.
func (p *DevArtifactsPlugin) findArtifactDirsOutside(ctx context.Context, scanPath string, targetName string, markerFile string, protectPaths []string, callback func(dir string, size int64), budgets ...*devArtifactScanBudget) {
	budget := optionalDevArtifactScanBudget(budgets)
	roots := p.devArtifactWorkspaceRoots(scanPath, targetName, markerFile)
	if len(protectPaths) > 0 {
		unprotected := roots[:0:0]
		for _, root := range roots {
			if !p.isProtected(root, protectPaths) {
				unprotected = append(unprotected, root)
			}
		}
		roots = unprotected
	}
	key := devArtifactWorkspaceCursorKey(scanPath, targetName, markerFile)
	selectedRoots := roots
	if budget != nil {
		selectedRoots = budget.selectWorkspaceRoots(key, roots)
	}
	// Each root walks against its own share of the family's budget. A root
	// that uses its whole share is truncated on its own (partial evidence)
	// and the walk continues with the next root, which inherits whatever the
	// earlier roots left unused. Only the caller's own context ending stops
	// the remaining roots; the family lanes pass the outer context, so that
	// is a cancel, not the shared scan deadline.
	pool := budget.rootPool(len(selectedRoots))
	for _, root := range selectedRoots {
		if ctx.Err() != nil {
			budget.markContextError(ctx, root)
			return
		}
		rootBudget := budget
		if budget != nil {
			rootBudget = pool.child(0)
		}
		rootCtx, cancel := rootBudget.context(ctx)
		p.findArtifactDirsInRoot(rootCtx, scanPath, root, targetName, markerFile, protectPaths, callback, rootBudget)
		cancel()
		if budget != nil {
			pool.done(rootBudget)
			budget.mergeWorkspaceRootBudget(rootBudget)
			budget.recordWorkspaceCursor(key, root)
		}
	}
}

func (p *DevArtifactsPlugin) devArtifactWorkspaceRoots(scanPath string, targetName string, markerFile string) []string {
	cleanScanPath := filepath.Clean(scanPath)
	if devArtifactScanPathHasProjectMarker(cleanScanPath, targetName, markerFile) {
		return []string{cleanScanPath}
	}
	entries, err := os.ReadDir(cleanScanPath)
	if err != nil {
		return []string{cleanScanPath}
	}
	roots := make([]string, 0, len(entries)+1)
	if markerFile == "" && pathExistsAndIsDir(filepath.Join(cleanScanPath, targetName)) {
		roots = append(roots, cleanScanPath)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name == targetName {
			continue
		}
		if strings.HasPrefix(name, ".") && name != ".venv" {
			continue
		}
		roots = append(roots, filepath.Join(cleanScanPath, name))
	}
	if len(roots) == 0 {
		return []string{cleanScanPath}
	}
	sort.Strings(roots)
	return roots
}

func devArtifactScanPathHasProjectMarker(scanPath string, targetName string, markerFile string) bool {
	if markerFile != "" {
		return pathExists(filepath.Join(scanPath, markerFile))
	}
	if targetName == ".venv" {
		for _, marker := range []string{"pyproject.toml", "setup.py", "requirements.txt"} {
			if pathExists(filepath.Join(scanPath, marker)) {
				return true
			}
		}
	}
	return false
}

func devArtifactWorkspaceCursorKey(scanPath string, targetName string, markerFile string) string {
	return filepath.Clean(scanPath) + "|" + targetName + "|" + markerFile
}

func (p *DevArtifactsPlugin) findArtifactDirsInRoot(ctx context.Context, scanPath string, root string, targetName string, markerFile string, protectPaths []string, callback func(dir string, size int64), budget *devArtifactScanBudget) {
	scanDepth := strings.Count(scanPath, string(os.PathSeparator))

	filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err := budget.checkPath(ctx, path); err != nil {
			return err
		}
		if err != nil {
			return nil
		}

		// Limit depth to 4 levels below scan path
		currentDepth := strings.Count(path, string(os.PathSeparator)) - scanDepth
		if currentDepth > 4 {
			return filepath.SkipDir
		}

		if !info.IsDir() {
			return nil
		}
		if len(protectPaths) > 0 && p.isProtected(path, protectPaths) {
			return filepath.SkipDir
		}

		// Skip hidden directories other than .venv
		baseName := filepath.Base(path)
		if strings.HasPrefix(baseName, ".") && baseName != ".venv" && baseName != targetName {
			return filepath.SkipDir
		}

		if baseName != targetName {
			return nil
		}

		// If marker file is required, check for it in parent
		if markerFile != "" {
			parentDir := filepath.Dir(path)
			if !pathExists(filepath.Join(parentDir, markerFile)) {
				return filepath.SkipDir
			}
		}

		size, err := budget.sizeDir(ctx, path)
		if err != nil {
			budget.markContextError(ctx, path)
			return err
		}
		if size > 0 {
			callback(path, size)
		}

		return filepath.SkipDir // Don't descend into the artifact dir
	})
}

// getGoCacheDir returns the Go build cache directory.
// It never starts `go`; see goBuildCacheDir.
func (p *DevArtifactsPlugin) getGoCacheDir(ctx context.Context) string {
	return goBuildCacheDir()
}

// isFileStale returns true if a file's mtime is older than maxAge.
// Returns true if the file doesn't exist (consider project abandoned).
func (p *DevArtifactsPlugin) isFileStale(path string, maxAge time.Duration) bool {
	info, err := os.Stat(path)
	if err != nil {
		return true // File doesn't exist = project abandoned
	}
	cutoff := time.Now().Add(-maxAge)
	return staleModTime(info).Before(cutoff)
}

// withAgentSessionTempProtection returns daCfg with the agent-session temp
// trees (TIN-5268, R-W17 item 4) added to ProtectPaths: claude-*, codex*,
// .tmp* and pi-* directly under every temp scan path, the host temp
// directories and $TMPDIR. Every dev_artifacts lane consults ProtectPaths,
// so no lane deletes a session's scratch directory or a build tree inside
// one: not the harness-scratch lane, not the generated-artifact lanes and
// not the workspace scan. The set is compiled in; configuration cannot
// remove an entry. The caller's slice is not modified.
func withAgentSessionTempProtection(daCfg config.DevArtifactsConfig, home string) config.DevArtifactsConfig {
	roots := make([]string, 0, len(daCfg.TempScanPaths)+len(agentSessionTempRoots)+1)
	for _, scanPath := range daCfg.TempScanPaths {
		roots = append(roots, expandHome(scanPath, home))
	}
	roots = append(roots, agentSessionTempRoots...)
	roots = append(roots, os.Getenv("TMPDIR"))
	protect := make([]string, 0, len(daCfg.ProtectPaths)+4*len(roots))
	protect = append(protect, daCfg.ProtectPaths...)
	protect = append(protect, agentSessionTempProtectPrefixes(roots)...)
	daCfg.ProtectPaths = protect
	return daCfg
}

// isProtected checks if a path is in the protect list.
func (p *DevArtifactsPlugin) isProtected(path string, protectPaths []string) bool {
	for _, protect := range protectPaths {
		if strings.HasPrefix(path, protect) {
			return true
		}
	}
	return false
}

// expandHome expands ~ to the home directory in a path.
func expandHome(path string, home string) string {
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(home, path[2:])
	}
	if path == "~" {
		return home
	}
	return path
}
