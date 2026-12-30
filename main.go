// tinyland-cleanup is a cross-platform disk cleanup daemon.
//
// It monitors disk usage and performs graduated cleanup actions based on
// configurable thresholds. Supports Docker, Nix, Homebrew, Lima, iOS Simulator,
// and various cache cleanup operations.
//
// Usage:
//
//	tinyland-cleanup [flags]
//
// Flags:
//
//	-config string    Path to configuration file (default: ~/.config/tinyland-cleanup/config.yaml)
//	-daemon           Run as a daemon (default: false)
//	-once             Run cleanup once and exit (default: false)
//	-level string     Force cleanup level: none, warning, moderate, aggressive, critical
//	-dry-run          Show what would be cleaned without actually cleaning
//	-output string    Output format: text, json (default: text)
//	-list-plugins     List registered plugin names and exit
//	-plugins string   Comma-separated plugin names to run or plan
//	-target-used-percent int
//	                 Override target maximum used-space percentage after cleanup
//	-verbose          Enable verbose logging
//	-version          Print version and exit
//	-probe-volume-path string    Darwin-only: probe direct volume access and exit
//	-probe-result-path string    Path to write the key=value probe result summary
//	-probe-name string           Probe label used for the temporary write-test file
//	-probe-timeout-seconds int   Timeout per direct probe operation
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/Jesssullivan/tinyland-cleanup/config"
	"github.com/Jesssullivan/tinyland-cleanup/monitor"
	"github.com/Jesssullivan/tinyland-cleanup/plugins"
	"github.com/Jesssullivan/tinyland-cleanup/rootjobs"
)

// version mirrors the VERSION file; it is the dev default and is overridden at
// release time by -ldflags "-X main.version=<tag>". CI checks it matches VERSION.
var (
	version = "0.5.7"
	commit  = "dev"
	date    = "unknown"
)

// defaultInodeNoProgressLimit is the number of consecutive cleanup cycles that
// must fail to relieve inode pressure before the daemon stops bypassing
// cooldown for inode-only escalation. Used when policy.inode_no_progress_limit
// is unset.
const defaultInodeNoProgressLimit = 3

// Byte backoff defaults (TIN-3342), used when the matching policy key is
// unset or invalid.
const (
	defaultByteNoProgressLimit = 3
	defaultByteProgressMinMB   = 256
	defaultByteBackoffMax      = 30 * time.Minute
)

// Zero-yield suppression defaults (TIN-3342), used when the matching policy
// key is unset or invalid.
const (
	defaultZeroYieldLimit = 2
	// defaultStalledAlertCycles is policy.stalled_alert_cycles when unset.
	defaultStalledAlertCycles   = 6
	defaultZeroYieldBackoffBase = 30 * time.Minute
	defaultZeroYieldBackoffMax  = 6 * time.Hour
	// Mount pressure lifts suppression at most once per this interval since
	// the plugin's last run (operator ruling 2026-10-19), never more often
	// than the floor.
	defaultZeroYieldPressureMinInterval = time.Hour
	minZeroYieldPressureMinInterval     = 5 * time.Minute
)

// zeroYieldLiftMountPressure is the zero_yield_lifted reason for a monitored
// mount at moderate or higher.
const zeroYieldLiftMountPressure = "mount_pressure"

func main() {
	// Privileged one-shot modes run as root from packaging/systemd units
	// (no sudo rule): they never start the daemon.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "gcroot-unregister":
			os.Exit(rootjobs.RunGCRootUnregister(os.Args[2:], os.Stdout))
		case "profile-prune":
			os.Exit(rootjobs.RunProfilePrune(os.Args[2:], os.Stdout))
		}
	}

	// Parse command line flags
	var (
		configPath          = flag.String("config", "", "Path to configuration file")
		runDaemon           = flag.Bool("daemon", false, "Run as a daemon")
		once                = flag.Bool("once", false, "Run cleanup once and exit")
		level               = flag.String("level", "", "Force cleanup level")
		dryRun              = flag.Bool("dry-run", false, "Show what would be cleaned")
		output              = flag.String("output", "text", "Output format: text, json")
		listPlugins         = flag.Bool("list-plugins", false, "List registered plugin names and exit")
		pluginNames         = flag.String("plugins", "", "Comma-separated plugin names to run or plan")
		targetUsed          = flag.Int("target-used-percent", 0, "Override target maximum used-space percentage after cleanup")
		verbose             = flag.Bool("verbose", false, "Enable verbose logging")
		showVersion         = flag.Bool("version", false, "Print version and exit")
		probeVolumePath     = flag.String("probe-volume-path", "", "Darwin-only: probe direct volume access and exit")
		probeResultPath     = flag.String("probe-result-path", "", "Path to write the key=value probe result summary")
		probeName           = flag.String("probe-name", "tinyland-cleanup-probe", "Probe label used for the temporary write-test file")
		probeTimeoutSeconds = flag.Int("probe-timeout-seconds", 5, "Timeout per direct probe operation")

		// Internal child-operation flags used by the direct volume probe mode.
		probeVolumeOp  = flag.String("probe-volume-op", "", "internal volume probe operation")
		probePath      = flag.String("probe-path", "", "internal volume probe path")
		probeFile      = flag.String("probe-file", "", "internal volume probe file path")
		probeErrorPath = flag.String("probe-error-path", "", "internal volume probe error path")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("tinyland-cleanup %s (%s) built %s%s\n", version, commit, date, simulationSuffix())
		os.Exit(0)
	}

	if *probeVolumeOp != "" {
		os.Exit(runVolumeProbeChildOperation(*probeVolumeOp, *probePath, *probeFile, *probeErrorPath))
	}

	if *probeVolumePath != "" {
		if err := runVolumeAccessProbe(*probeVolumePath, *probeResultPath, *probeName, *probeTimeoutSeconds); err != nil {
			fmt.Fprintf(os.Stderr, "volume probe failed: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if *output != "text" && *output != "json" {
		fmt.Fprintf(os.Stderr, "invalid output format %q: expected text or json\n", *output)
		os.Exit(2)
	}
	pluginFilter, err := parsePluginFilter(*pluginNames)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(2)
	}

	// Load configuration first to get log file path
	if *configPath == "" {
		home, _ := os.UserHomeDir()
		*configPath = filepath.Join(home, ".config", "tinyland-cleanup", "config.yaml")
	}

	cfg, err := config.LoadConfig(*configPath)
	if err != nil {
		// Fall back to stderr logging if config fails
		fmt.Fprintf(os.Stderr, "failed to load config: %v\n", err)
		os.Exit(1)
	}
	if err := applyTargetUsedPercentOverride(cfg, *targetUsed); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(2)
	}

	plugins.KeepSandboxPackageLinks(cfg.AgentSession.KeepSandboxPackageLinks)

	// Create plugin registry and register all plugins.
	registry := plugins.NewRegistry()
	registerPlugins(registry)
	if err := validatePluginFilter(pluginFilter, registry); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(2)
	}
	if *listPlugins {
		if err := writePluginList(os.Stdout, *output, listPluginEntries(registry, cfg)); err != nil {
			fmt.Fprintf(os.Stderr, "failed to write plugin list: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// Setup logging - write to both stderr and log file
	logLevel := slog.LevelInfo
	if *verbose {
		logLevel = slog.LevelDebug
	}

	logWriters := []io.Writer{os.Stderr}
	var logFile *os.File
	if cfg.LogFile != "" {
		if err := ensureLogDir(cfg.LogFile); err != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to create log directory for %s: %v; continuing with stderr logging only\n", cfg.LogFile, err)
		} else if file, err := os.OpenFile(cfg.LogFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644); err != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to open log file %s: %v; continuing with stderr logging only\n", cfg.LogFile, err)
		} else {
			logFile = file
			defer logFile.Close()
			logWriters = append(logWriters, logFile)
		}
	}

	// Create multi-writer for stderr and the configured log file when available.
	multiWriter := io.MultiWriter(logWriters...)
	var handler slog.Handler = slog.NewTextHandler(multiWriter, &slog.HandlerOptions{
		Level: logLevel,
	})
	// Daemon mode bounds repeated log lines and compacts unchanged cycle
	// reports (TIN-3342). Operator runs (--once, --level, --dry-run without
	// --daemon) keep every line.
	daemonMode := *level == "" && !*once && *runDaemon
	repeatWindow := logRepeatWindow(cfg.Policy.LogRepeatWindow)
	if daemonMode {
		handler = newDedupeHandler(handler, newLogThrottle(repeatWindow, time.Now))
	}
	logger := slog.New(handler)
	if limit := applyMemoryLimit(cfg, os.Getenv); limit > 0 {
		logger.Debug("Go soft memory limit set", "limit_mb", limit/(1024*1024))
	}
	if simulationBuild {
		logger.Warn("SIMULATION BUILD: disk statistics come from " + simDiskStatsEnv + ", not statfs; never deploy this binary")
	}

	// Create disk monitor
	diskMon := monitor.NewDiskMonitorWithInodeThresholds(
		cfg.Thresholds.Warning,
		cfg.Thresholds.Moderate,
		cfg.Thresholds.Aggressive,
		cfg.Thresholds.Critical,
		cfg.InodeThresholds.Warning,
		cfg.InodeThresholds.Moderate,
		cfg.InodeThresholds.Aggressive,
		cfg.InodeThresholds.Critical,
	)
	diskMon.InodeFreeFloor = cfg.InodeFreeFloor

	// Create cleanup daemon
	d := &daemon{
		config:       cfg,
		registry:     registry,
		monitor:      diskMon,
		logger:       logger,
		dryRun:       *dryRun,
		output:       *output,
		pluginFilter: pluginFilter,
		report:       os.Stdout,
		diskStats:    diskStatsReader(),
		now:          time.Now,
		after:        time.After,
	}
	if daemonMode {
		d.reports = &reportThrottle{window: repeatWindow}
	}

	// Determine operation mode
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Handle signals
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigChan
		logger.Info("received shutdown signal")
		cancel()
	}()

	// If level is specified, force that level
	if *level != "" {
		forcedLevel := parseLevel(*level)
		if err := d.runOnce(ctx, forcedLevel); err != nil {
			logger.Error("cleanup failed", "error", err)
			os.Exit(1)
		}
		return
	}

	// Run once or as daemon
	if *once || !*runDaemon {
		if err := d.runOnce(ctx, monitor.LevelNone); err != nil {
			logger.Error("cleanup failed", "error", err)
			os.Exit(1)
		}
		return
	}

	// Run as daemon
	logger.Info("starting cleanup daemon",
		"poll_interval", cfg.PollInterval,
		"warning", cfg.Thresholds.Warning,
		"moderate", cfg.Thresholds.Moderate,
		"aggressive", cfg.Thresholds.Aggressive,
		"critical", cfg.Thresholds.Critical,
		"inode_warning", cfg.InodeThresholds.Warning,
		"inode_moderate", cfg.InodeThresholds.Moderate,
		"inode_aggressive", cfg.InodeThresholds.Aggressive,
		"inode_critical", cfg.InodeThresholds.Critical,
	)

	if err := d.run(ctx); err != nil && err != context.Canceled {
		logger.Error("daemon error", "error", err)
		os.Exit(1)
	}
}

type daemon struct {
	config       *config.Config
	registry     *plugins.Registry
	monitor      *monitor.DiskMonitor
	logger       *slog.Logger
	dryRun       bool
	output       string
	pluginFilter []string
	report       io.Writer
	diskStats    func(path string) (*monitor.DiskStats, error)
	now          func() time.Time
	// after is the scheduler's clock seam. It defaults to time.After; tests
	// inject a fake so the wait between cycles can be observed and driven.
	after func(time.Duration) <-chan time.Time
	// reports compacts unchanged cycle reports in daemon mode; nil writes
	// every report in full.
	reports *reportThrottle
	// inFlight holds plugin runs the watchdog stopped waiting for, by plugin
	// name. Only the cycle loop touches it.
	inFlight map[string]*pluginFlight
	// refusals and userManager collect noteInventory's notes of one cycle.
	refusals    []inventoryRefusal
	userManager string
	// pluginGrace overrides defaultPluginGrace; tests shorten it.
	pluginGrace time.Duration
}

// run is the daemon loop. Each pass runs one cleanup cycle and then waits a
// full poll interval measured from that cycle's completion, so a cycle that
// outlasts the interval is never followed by an immediate catch-up cycle the
// way a time.Ticker's pending tick would cause (TIN-3342).
func (d *daemon) run(ctx context.Context) error {
	interval := d.pollInterval()
	overrunning := false
	first := true

	for {
		report, err := d.runCycle(ctx, monitor.LevelNone)
		if err != nil {
			if first {
				d.logger.Error("initial cleanup failed", "error", err)
			} else {
				d.logger.Error("cleanup cycle failed", "error", err)
			}
		} else {
			nextCycleAt := d.currentTime().Add(interval)
			report.NextCycleAt = nextCycleAt.UTC().Format(time.RFC3339)
			duration := time.Duration(report.CycleDurationMs) * time.Millisecond
			if duration > interval {
				// Log once per overrun streak, not every overrunning cycle.
				if !overrunning {
					d.logger.Warn("cleanup cycle outlasted the poll interval; next cycle is scheduled from completion",
						"cycle_duration", duration.Round(time.Millisecond).String(),
						"poll_interval", interval.String(),
						"next_cycle_at", report.NextCycleAt,
					)
				}
				overrunning = true
			} else {
				overrunning = false
			}
			if werr := d.writeDaemonReport(report); werr != nil {
				d.logger.Error("cleanup cycle failed", "error", werr)
			}
		}
		first = false

		// Hand the cycle's heap back to the OS before the idle wait, so the
		// daemon's resident size between cycles is its baseline, not the
		// last scan's peak.
		debug.FreeOSMemory()

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-d.wait(interval):
		}
	}
}

// pollInterval returns the configured poll interval, never less than one
// second, so a zero or negative value cannot spin the loop.
// levelIndependent reports a plugin that runs outside the level ladder.
func levelIndependent(p plugins.Plugin) bool {
	li, ok := p.(plugins.LevelIndependent)
	return ok && li.LevelIndependent()
}

// runLevelIndependentPlugin plans (dry run) or runs one level-independent
// plugin and appends its report. It returns bytes freed and items cleaned.
func (d *daemon) runLevelIndependentPlugin(ctx context.Context, report *cycleReport, p plugins.Plugin, level plugins.CleanupLevel) (int64, int) {
	pluginReport := pluginCycleReport{
		Name:             p.Name(),
		Description:      p.Description(),
		Level:            level.String(),
		DryRun:           d.dryRun,
		WouldRun:         true,
		LevelIndependent: true,
	}
	if d.dryRun {
		pluginReport.SkipReason = "dry_run"
		if planner, ok := p.(plugins.Planner); ok {
			plan, watch := watchPlugin(d, ctx, p, func(pctx context.Context) plugins.CleanupPlan {
				return planner.PlanCleanup(pctx, level, d.config, d.logger)
			})
			if !d.applyWatch(&pluginReport, watch) {
				pluginReport.Plan = &plan
				report.PlannedEstimatedBytesFreed += plan.EstimatedBytesFreed
				report.PlannedTargets += len(plan.Targets)
			}
		}
		report.Plugins = append(report.Plugins, pluginReport)
		return 0, 0
	}
	result, watch := watchPlugin(d, ctx, p, func(pctx context.Context) plugins.CleanupResult {
		return p.Cleanup(pctx, level, d.config, d.logger)
	})
	if d.applyWatch(&pluginReport, watch) {
		pluginReport.Ran = watch.state == wedgeAbandoned
		report.Plugins = append(report.Plugins, pluginReport)
		return 0, 0
	}
	if watch.state == wedgeCancelled && result.Error == nil {
		result.Error = errors.New(watch.describe(p.Name()))
	}
	pluginReport.Ran = true
	pluginReport.BytesFreed = result.BytesFreed
	pluginReport.EstimatedBytesFreed = result.EstimatedBytesFreed
	pluginReport.ItemsCleaned = result.ItemsCleaned
	if result.Error != nil {
		pluginReport.Error = result.Error.Error()
		d.logger.Error("plugin failed", "plugin", p.Name(), "error", result.Error)
	}
	report.Plugins = append(report.Plugins, pluginReport)
	if result.Error == nil && (result.BytesFreed > 0 || result.ItemsCleaned > 0) {
		report.TotalBytesFreed += result.BytesFreed
		report.TotalItemsCleaned += result.ItemsCleaned
		return result.BytesFreed, result.ItemsCleaned
	}
	return 0, 0
}

func (d *daemon) pollInterval() time.Duration {
	interval := time.Second
	if d.config != nil && d.config.PollInterval > 0 {
		interval = time.Duration(d.config.PollInterval) * time.Second
	}
	return interval
}

func (d *daemon) wait(interval time.Duration) <-chan time.Time {
	if d.after != nil {
		return d.after(interval)
	}
	return time.After(interval)
}

// runOnce runs one cleanup cycle and writes its report. It is the entry point
// for --once, --level and the tests; the daemon loop calls runCycle directly so
// it can add scheduling fields before the report is written.
func (d *daemon) runOnce(ctx context.Context, forcedLevel monitor.CleanupLevel) error {
	report, err := d.runCycle(ctx, forcedLevel)
	if err != nil {
		return err
	}
	return d.writeReport(report)
}

// runCycle assesses the monitored mounts, runs every eligible plugin, updates
// persisted state, and returns the cycle report without writing it.
func (d *daemon) runCycle(ctx context.Context, forcedLevel monitor.CleanupLevel) (report cycleReport, err error) {
	now := d.currentTime()
	defer func() {
		elapsed := d.currentTime().Sub(now)
		if elapsed < 0 {
			elapsed = 0
		}
		report.CycleDurationMs = elapsed.Milliseconds()
		d.reportInventory(&report)
	}()

	assessment := d.assessMounts()
	level := forcedLevel

	if level == monitor.LevelNone {
		level = assessment.Level
	}

	report = cycleReport{
		Timestamp:     now.UTC().Format(time.RFC3339),
		DryRun:        d.dryRun,
		ForcedLevel:   forcedLevel != monitor.LevelNone,
		Level:         level.String(),
		MonitorPath:   d.primaryMonitorPath(assessment),
		MaxInodeLevel: assessment.InodeLevel.String(),
		Mounts:        assessment.Mounts,
		PluginFilter:  d.pluginFilter,
	}

	cooldown := d.cleanupCooldown()
	if cooldown > 0 {
		report.CooldownSeconds = int64(cooldown / time.Second)
	}
	report.MinimumFreeBytes = d.minimumFreeBytes()
	report.EmergencyFreeBytes = d.emergencyFreeBytes()
	report.StateFile = expandPathHome(d.config.Policy.StateFile)
	state, quarantined, stateErr := d.loadStateForCycle(now)
	if stateErr != nil {
		report.StateError = stateErr.Error()
		d.logger.Warn("failed to load cleanup state", "path", report.StateFile, "error", stateErr)
	}
	if quarantined != "" {
		report.StateQuarantined = quarantined
		d.logger.Warn("cleanup state was unreadable; quarantined it and continuing with fresh state",
			"path", report.StateFile,
			"quarantined_to", quarantined,
		)
	}
	if stateErr == nil {
		report.InodeNoProgressCount = state.inodeNoProgressCount(report.MonitorPath)
	}
	stateDirty := false

	beforeStats, beforeErr := d.getDiskStats(report.MonitorPath)
	if beforeErr != nil {
		report.HostFreeError = beforeErr.Error()
		d.logger.Warn("failed to measure host free space before cleanup", "path", report.MonitorPath, "error", beforeErr)
	} else {
		report.HostFreeBeforeBytes = beforeStats.Free
		report.HostInodesTotal = beforeStats.InodesTotal
		report.HostInodesFreeBefore = beforeStats.InodesFree
		report.HostInodesUsedPercentBefore = beforeStats.InodesUsedPercent
		report.HostInodeLevel = d.inodeLevelForPath(report.MonitorPath, beforeStats).String()
		report.HostByteLevel = d.byteLevelForPath(report.MonitorPath, beforeStats).String()
		d.updateTargetFreeStatus(&report, beforeStats)
		if stateErr == nil {
			report.ByteNoProgressCount = state.byteNoProgressCount(report.MonitorPath, int(parseLevel(report.HostByteLevel)))
		}
	}
	byteBackoffWasEngaged := stateErr == nil && state.byteBackoffEngaged(report.MonitorPath)

	if level == monitor.LevelNone {
		// Pressure cleared: release byte backoff and reset its counter so a
		// later episode starts from a clean slate, and lift zero-yield
		// suppression so each plugin gets one fresh run in the next episode.
		dirty := false
		if !d.dryRun && stateErr == nil && beforeErr == nil &&
			(byteBackoffWasEngaged || state.byteNoProgressPending(report.MonitorPath)) {
			state.recordByteProgress(report.MonitorPath, report.HostFreeBeforeBytes, report.HostByteLevel,
				int(monitor.LevelNone), now, true, false, false)
			if byteBackoffWasEngaged {
				d.logger.Info("byte backoff released", "path", report.MonitorPath, "reason", "pressure_cleared")
			}
			dirty = true
		}
		if !d.dryRun && stateErr == nil && state.liftZeroYieldSuppression() {
			d.logger.Info("zero-yield suppression lifted", "reason", "pressure_cleared")
			dirty = true
		}
		if !d.dryRun && stateErr == nil && state.clearStalls() {
			dirty = true
		}
		if dirty {
			if err := saveCleanupState(report.StateFile, state); err != nil {
				report.StateError = err.Error()
				d.logger.Warn("failed to save cleanup state", "path", report.StateFile, "error", err)
			}
		}
		// Level-independent plugins (R-C645) apply their own per-mount
		// pressure and idle policy, so they run with no host pressure too.
		for _, p := range filterEnabledPlugins(d.registry.GetEnabled(d.config), d.pluginFilter) {
			if levelIndependent(p) {
				d.runLevelIndependentPlugin(ctx, &report, p, plugins.LevelNone)
			}
		}
		if d.recordFloors(&report, state, stateErr) {
			if err := saveCleanupState(report.StateFile, state); err != nil {
				report.StateError = err.Error()
				d.logger.Warn("failed to save cleanup state", "path", report.StateFile, "error", err)
			}
		}
		return report, nil
	}

	// Engage the inode-pressure circuit breaker for this cycle when inode-only
	// escalation has repeatedly failed to free inodes, so cooldown is applied
	// instead of bypassed (TIN-2170). Forced runs and configurations without a
	// cooldown always run, so the breaker has no effect there.
	report.InodeBackoff = !report.ForcedLevel && d.cleanupCooldown() > 0 && d.inodeBackoffActive(report)
	if report.InodeBackoff {
		d.logger.Warn("inode pressure unrelieved by recent cleanup cycles; backing off to cooldown cadence",
			"path", report.MonitorPath,
			"inode_level", report.HostInodeLevel,
			"no_progress_count", report.InodeNoProgressCount,
		)
	}

	// Engage byte backoff when byte pressure has survived the configured number
	// of cleanup cycles without meaningful reclaim (TIN-3342). While engaged,
	// plugins stop bypassing cooldown and run at most once per backoff
	// interval, capped at policy.byte_backoff_max. It never engages below the
	// emergency free-space floor, for forced or dry runs, or right after the
	// byte level rises.
	if !report.ForcedLevel && !d.dryRun && stateErr == nil {
		report.ByteBackoff, report.ByteBackoffReason = d.byteBackoffActive(report)
	}
	if report.ByteBackoff {
		interval := d.byteBackoffIntervalFor(report.ByteNoProgressCount)
		report.ByteBackoffSeconds = int64(interval / time.Second)
		attrs := []any{
			"path", report.MonitorPath,
			"reason", report.ByteBackoffReason,
			"byte_level", report.HostByteLevel,
			"no_progress_count", report.ByteNoProgressCount,
			"interval", interval.String(),
			"free_bytes", report.HostFreeBeforeBytes,
		}
		if byteBackoffWasEngaged {
			d.logger.Debug("byte backoff engaged", attrs...)
		} else {
			d.logger.Warn("byte pressure unrelieved by recent cleanup cycles; engaging byte backoff", attrs...)
		}
	} else if byteBackoffWasEngaged && !report.ForcedLevel && !d.dryRun {
		reason := report.ByteBackoffReason
		if reason == "" {
			reason = "progress_or_escalation"
		}
		d.logger.Info("byte backoff released", "path", report.MonitorPath, "reason", reason)
	}

	// Convert monitor level to plugin level
	pluginLevel := plugins.CleanupLevel(level)

	// Run cleanup plugins
	enabledPlugins := filterEnabledPlugins(d.registry.GetEnabled(d.config), d.pluginFilter)
	d.logger.Debug("running plugins", "count", len(enabledPlugins))

	// Zero-yield suppression (TIN-3342): a plugin whose recent runs reclaimed
	// nothing is skipped until its retry time unless conditions changed.
	zeroYield := d.zeroYieldPolicy()
	digest := d.configDigest()
	minYield := d.byteProgressMinBytes()
	recordRun := func(p plugins.Plugin, pluginReport *pluginCycleReport, result plugins.CleanupResult) {
		state.recordPluginRun(p.Name(), pluginLevel, now, result)
		// A permanently exempt plugin (safety-critical or listed in
		// zero_yield_exempt_plugins) keeps its zero-yield count as evidence
		// but is never given a retry time: it would be lifted every cycle,
		// logging a fresh "extended" line and skewing next_retry_at.
		suppressible := d.zeroYieldPermanentExemption(p) == ""
		record := state.recordPluginYield(p.Name(), result.BytesFreed < minYield, now, digest, zeroYield, suppressible)
		pluginReport.ZeroYieldCount = record.ZeroYieldCount
		pluginReport.SuppressedUntil = record.SuppressedUntil
		stateDirty = true
		if record.SuppressedUntil == "" {
			return
		}
		attrs := []any{
			"plugin", p.Name(),
			"reason", "zero_yield",
			"zero_yield_count", record.ZeroYieldCount,
			"retry_at", record.SuppressedUntil,
		}
		switch {
		case record.ZeroYieldCount == zeroYield.limit:
			d.logger.Warn("plugin reclaimed nothing on repeated runs; suppressing it until conditions change", attrs...)
		case zeroYieldRecurringLift(pluginReport.ZeroYieldLifted):
			// Lifted again next cycle (operator run, emergency floor, unknown
			// free space): an Info line here would repeat every poll with a
			// new retry_at, which the log throttle cannot fold (R-C159 c5).
			d.logger.Debug("plugin still reclaiming nothing; zero-yield suppression extended", attrs...)
		default:
			d.logger.Info("plugin still reclaiming nothing; zero-yield suppression extended", attrs...)
		}
	}

	var totalFreed int64
	var totalItems int
	// ladderFreed counts only the plugins the level ladder gates. Byte
	// backoff measures whether those plugins relieve the pressure, so bytes a
	// level-independent plugin freed (a Nix GC on /nix, a bazel_bases
	// removal) never release it: those plugins run every cycle anyway.
	var ladderFreed int64
	for _, p := range enabledPlugins {
		if levelIndependent(p) {
			// Never held back by target_free_met, zero yield or cooldown.
			freed, items := d.runLevelIndependentPlugin(ctx, &report, p, pluginLevel)
			totalFreed += freed
			totalItems += items
			d.updateHostFreeAfter(&report, beforeStats, beforeErr)
			continue
		}
		pluginReport := pluginCycleReport{
			Name:        p.Name(),
			Description: p.Description(),
			Level:       level.String(),
			DryRun:      d.dryRun,
			WouldRun:    true,
		}

		if !d.dryRun && d.cleanupTargetMet(report) {
			pluginReport.WouldRun = false
			pluginReport.SkipReason = "target_free_met"
			if report.StopReason == "" {
				report.StopReason = "target_free_met"
			}
			report.Plugins = append(report.Plugins, pluginReport)
			continue
		}

		if stateErr == nil && zeroYield.limit > 0 {
			until, count, lifted, suppressed := state.zeroYieldSuppression(p.Name(), pluginLevel, now, digest)
			if suppressed {
				exempt := d.zeroYieldExemption(p, report, beforeErr == nil)
				if exempt == zeroYieldLiftMountPressure {
					// Mount pressure lifts suppression at most once per
					// pressure interval, so a plugin that keeps reclaiming
					// nothing under pressure cannot run every poll.
					if next := state.pluginLastRun(p.Name()).Add(zeroYield.pressureMin); now.Before(next) {
						exempt = ""
						if next.Before(until) {
							until = next
						}
					}
				}
				if exempt != "" {
					lifted = exempt
				} else {
					pluginReport.WouldRun = false
					pluginReport.SkipReason = "zero_yield_backoff"
					pluginReport.ZeroYieldCount = count
					pluginReport.RetryAt = until.UTC().Format(time.RFC3339)
					d.logger.Debug("plugin suppressed for zero yield",
						"plugin", p.Name(), "zero_yield_count", count, "retry_at", pluginReport.RetryAt)
					report.Plugins = append(report.Plugins, pluginReport)
					continue
				}
			}
			if lifted != "" {
				pluginReport.ZeroYieldCount = count
				pluginReport.ZeroYieldLifted = lifted
			}
		}

		if stateErr == nil {
			if pluginCooldown, reason, ok := d.pluginCooldown(report, level); ok {
				if remaining := state.cooldownRemaining(p.Name(), pluginLevel, now, pluginCooldown); remaining > 0 {
					pluginReport.WouldRun = false
					pluginReport.SkipReason = reason
					pluginReport.CooldownRemainingSeconds = int64(remaining.Round(time.Second) / time.Second)
					pluginReport.RetryAt = now.Add(remaining).UTC().Format(time.RFC3339)
					report.Plugins = append(report.Plugins, pluginReport)
					continue
				}
			}
		}

		if d.dryRun {
			pluginReport.SkipReason = "dry_run"
			if planner, ok := p.(plugins.Planner); ok {
				plan, watch := watchPlugin(d, ctx, p, func(pctx context.Context) plugins.CleanupPlan {
					return planner.PlanCleanup(pctx, pluginLevel, d.config, d.logger)
				})
				if !d.applyWatch(&pluginReport, watch) {
					pluginReport.Plan = &plan
					report.PlannedEstimatedBytesFreed += plan.EstimatedBytesFreed
					report.PlannedTargets += len(plan.Targets)
					if plan.RequiredFreeBytes > report.PlannedRequiredFreeBytes {
						report.PlannedRequiredFreeBytes = plan.RequiredFreeBytes
					}
				}
			}
			d.logger.Info("dry-run plugin plan",
				"plugin", p.Name(),
				"level", level.String(),
				"description", p.Description(),
			)
			report.Plugins = append(report.Plugins, pluginReport)
			continue
		}

		result, watch := watchPlugin(d, ctx, p, func(pctx context.Context) plugins.CleanupResult {
			return p.Cleanup(pctx, pluginLevel, d.config, d.logger)
		})
		if d.applyWatch(&pluginReport, watch) {
			if watch.state == wedgeAbandoned {
				// The run started and is still going. Record it so cooldown
				// and zero-yield accounting see a failed run.
				pluginReport.Ran = true
				if stateErr == nil {
					recordRun(p, &pluginReport, plugins.CleanupResult{
						Plugin: p.Name(),
						Level:  pluginLevel,
						Error:  errors.New(pluginReport.Error),
					})
				}
			}
			report.Plugins = append(report.Plugins, pluginReport)
			continue
		}
		if watch.state == wedgeCancelled && result.Error == nil {
			result.Error = errors.New(watch.describe(p.Name()))
		}
		pluginReport.Ran = true
		pluginReport.BytesFreed = result.BytesFreed
		pluginReport.EstimatedBytesFreed = result.EstimatedBytesFreed
		pluginReport.CommandBytesFreed = result.CommandBytesFreed
		pluginReport.HostBytesFreed = result.HostBytesFreed
		pluginReport.ItemsCleaned = result.ItemsCleaned
		if result.Error != nil {
			pluginReport.Error = result.Error.Error()
			d.logger.Error("plugin failed", "plugin", p.Name(), "error", result.Error)
			if stateErr == nil {
				recordRun(p, &pluginReport, result)
			}
			report.Plugins = append(report.Plugins, pluginReport)
			continue
		}

		if stateErr == nil {
			recordRun(p, &pluginReport, result)
		}
		report.Plugins = append(report.Plugins, pluginReport)
		if result.BytesFreed > 0 || result.ItemsCleaned > 0 {
			d.logger.Info("plugin completed",
				"plugin", p.Name(),
				"bytes_freed", result.BytesFreed,
				"items_cleaned", result.ItemsCleaned,
			)
			totalFreed += result.BytesFreed
			totalItems += result.ItemsCleaned
			ladderFreed += result.BytesFreed
		}

		d.updateHostFreeAfter(&report, beforeStats, beforeErr)
	}

	report.TotalBytesFreed = totalFreed
	report.TotalItemsCleaned = totalItems
	report.LadderBytesFreed = ladderFreed
	report.NextRetryAt = nextRetryAt(report.Plugins)

	d.updateHostFreeAfter(&report, beforeStats, beforeErr)

	// Record inode reclaim progress for the monitored path so the circuit
	// breaker can detect inode pressure that repeated cycles fail to relieve
	// (TIN-2170). A cycle counts as progress when free inodes increased or inode
	// pressure cleared; otherwise the no-progress counter advances toward the
	// backoff limit.
	if !d.dryRun && stateErr == nil && report.HostInodesTotal > 0 {
		if parseLevel(report.MaxInodeLevel) != monitor.LevelNone {
			improved := report.HostInodesFreeDelta > 0 ||
				parseLevel(report.HostInodeLevel) == monitor.LevelNone
			state.recordInodeProgress(report.MonitorPath, report.HostInodesFreeAfter,
				report.HostInodesUsedPercentAfter, report.HostInodeLevel, now, improved)
			stateDirty = true
		} else if state.inodeNoProgressCount(report.MonitorPath) > 0 {
			// Inode pressure cleared: reset the stale no-progress counter.
			state.recordInodeProgress(report.MonitorPath, report.HostInodesFreeAfter,
				report.HostInodesUsedPercentAfter, report.HostInodeLevel, now, true)
			stateDirty = true
		}
	}

	// Record byte reclaim progress for the monitored path so byte backoff can
	// detect byte pressure that repeated cycles fail to relieve (TIN-3342). A
	// cycle counts as progress when plugins or the host free-space delta reach
	// policy.byte_progress_min_mb, or when the byte level dropped or cleared.
	if !d.dryRun && stateErr == nil && beforeErr == nil && report.HostFreeError == "" {
		beforeLevel := parseLevel(report.HostByteLevel)
		if beforeLevel != monitor.LevelNone || byteBackoffWasEngaged ||
			state.byteNoProgressPending(report.MonitorPath) {
			state.recordByteProgress(report.MonitorPath, report.HostFreeAfterBytes, report.HostByteLevel,
				int(beforeLevel), now, d.byteProgressMade(report), anyLadderPluginRan(report.Plugins),
				// A forced run is exempt from backoff; it does not release it.
				report.ByteBackoff || (report.ForcedLevel && byteBackoffWasEngaged))
			stateDirty = true
		}
	}

	if !d.dryRun && stateErr == nil {
		report.StalledMounts = d.recordStalls(state, report, totalFreed < minYield, anyPluginRan(report.Plugins))
		stateDirty = true
	}

	if d.recordFloors(&report, state, stateErr) {
		stateDirty = true
	}

	if stateDirty {
		if err := saveCleanupState(report.StateFile, state); err != nil {
			report.StateError = err.Error()
			d.logger.Warn("failed to save cleanup state", "path", report.StateFile, "error", err)
		}
	}

	d.logger.Info("cleanup cycle host free-space",
		"path", report.MonitorPath,
		"level", report.Level,
		"dry_run", report.DryRun,
		"before_free_gb", bytesToGB(report.HostFreeBeforeBytes),
		"after_free_gb", bytesToGB(report.HostFreeAfterBytes),
		"delta_mb", report.HostFreeDeltaBytes/(1024*1024),
	)

	if !d.dryRun && totalFreed > 0 {
		d.logger.Info("cleanup complete",
			"total_freed_mb", totalFreed/(1024*1024),
		)
	}

	return report, nil
}

type cycleReport struct {
	Timestamp                   string  `json:"timestamp"`
	DryRun                      bool    `json:"dry_run"`
	ForcedLevel                 bool    `json:"forced_level"`
	Level                       string  `json:"level"`
	MonitorPath                 string  `json:"monitor_path"`
	HostFreeBeforeBytes         uint64  `json:"host_free_before_bytes"`
	HostFreeAfterBytes          uint64  `json:"host_free_after_bytes"`
	HostFreeDeltaBytes          int64   `json:"host_free_delta_bytes"`
	HostInodesTotal             uint64  `json:"host_inodes_total,omitempty"`
	HostInodesFreeBefore        uint64  `json:"host_inodes_free_before,omitempty"`
	HostInodesFreeAfter         uint64  `json:"host_inodes_free_after,omitempty"`
	HostInodesFreeDelta         int64   `json:"host_inodes_free_delta,omitempty"`
	HostInodesUsedPercentBefore float64 `json:"host_inodes_used_percent_before,omitempty"`
	HostInodesUsedPercentAfter  float64 `json:"host_inodes_used_percent_after,omitempty"`
	HostInodeLevel              string  `json:"host_inode_level,omitempty"`
	// HostByteLevel is the byte-driven cleanup level for the monitored primary
	// path, used to tell apart inode-only escalation from byte pressure.
	HostByteLevel string `json:"host_byte_level,omitempty"`
	// MaxInodeLevel is the highest inode-driven level across all monitored mounts
	// and gates the cleanup stop condition.
	MaxInodeLevel string `json:"max_inode_level,omitempty"`
	// InodeNoProgressCount is the number of consecutive prior cycles that failed
	// to relieve inode pressure on the primary path.
	InodeNoProgressCount int `json:"inode_no_progress_count,omitempty"`
	// InodeBackoff reports that the inode-pressure circuit breaker engaged this
	// cycle, so the daemon applied cooldown instead of bypassing it.
	InodeBackoff bool `json:"inode_backoff,omitempty"`
	// HostByteLevelAfter is the byte-driven level for the monitored primary
	// path measured after cleanup.
	HostByteLevelAfter string `json:"host_byte_level_after,omitempty"`
	// ByteNoProgressCount is the number of consecutive prior cleanup cycles
	// that ran under byte pressure without meaningful reclaim on the primary
	// path, at or below the current byte level.
	ByteNoProgressCount int `json:"byte_no_progress_count,omitempty"`
	// ByteBackoff reports that byte backoff engaged this cycle: plugins did not
	// bypass cooldown and ran at most once per ByteBackoffSeconds.
	ByteBackoff bool `json:"byte_backoff,omitempty"`
	// ByteBackoffReason explains the byte backoff decision when the no-progress
	// limit was reached: "no_progress" when engaged, "below_emergency_floor"
	// when the emergency free-space floor kept it off.
	ByteBackoffReason string `json:"byte_backoff_reason,omitempty"`
	// ByteBackoffSeconds is the per-plugin interval applied while byte backoff
	// is engaged.
	ByteBackoffSeconds int64 `json:"byte_backoff_seconds,omitempty"`
	// EmergencyFreeBytes is the free-space floor below which byte backoff
	// never engages.
	EmergencyFreeBytes uint64 `json:"emergency_free_bytes,omitempty"`
	HostFreeError      string `json:"host_free_error,omitempty"`
	StateFile          string `json:"state_file,omitempty"`
	StateError         string `json:"state_error,omitempty"`
	// StateQuarantined is the path an undecodable state file was renamed to
	// this cycle; accounting continued with fresh state.
	StateQuarantined string `json:"state_quarantined,omitempty"`
	CooldownSeconds  int64  `json:"cooldown_seconds,omitempty"`
	// CycleDurationMs is the wall-clock duration of this cycle in milliseconds.
	CycleDurationMs int64 `json:"cycle_duration_ms"`
	// NextCycleAt is when the daemon will start its next cycle: completion plus
	// the poll interval. It is empty outside daemon mode.
	NextCycleAt string `json:"next_cycle_at,omitempty"`
	// NextRetryAt is the earliest time a plugin held back this cycle (by
	// cooldown, byte backoff or zero-yield suppression) becomes eligible again.
	NextRetryAt string `json:"next_retry_at,omitempty"`
	// TargetUsedPercent is the legacy target_free config value as a maximum used percentage.
	TargetUsedPercent int `json:"target_used_percent"`
	// TargetFreeBytes is the free-space equivalent required to satisfy TargetUsedPercent.
	TargetFreeBytes uint64 `json:"target_free_bytes"`
	// TargetFreeDeficitBytes is the remaining free-space gap to the target.
	TargetFreeDeficitBytes int64 `json:"target_free_deficit_bytes"`
	// TargetFreeMet reports whether the host already satisfies the target.
	TargetFreeMet bool `json:"target_free_met"`
	// MinimumFreeBytes is an absolute free-space runway that bypasses cooldown while unmet.
	MinimumFreeBytes uint64 `json:"minimum_free_bytes,omitempty"`
	// MinimumFreeDeficitBytes is the remaining free-space gap to the absolute runway.
	MinimumFreeDeficitBytes int64 `json:"minimum_free_deficit_bytes,omitempty"`
	// MinimumFreeMet reports whether the host already satisfies the absolute runway.
	MinimumFreeMet bool `json:"minimum_free_met"`
	// StopReason explains why remaining cleanup plugins were skipped.
	StopReason string `json:"stop_reason,omitempty"`
	// PlannedEstimatedBytesFreed aggregates dry-run plugin plan estimates.
	PlannedEstimatedBytesFreed int64 `json:"planned_estimated_bytes_freed,omitempty"`
	// PlannedRequiredFreeBytes is the largest free-space preflight requirement across plugin plans.
	PlannedRequiredFreeBytes int64 `json:"planned_required_free_bytes,omitempty"`
	// PlannedTargets is the total number of dry-run cleanup targets.
	PlannedTargets    int   `json:"planned_targets,omitempty"`
	TotalBytesFreed   int64 `json:"total_bytes_freed"`
	TotalItemsCleaned int   `json:"total_items_cleaned"`
	// LadderBytesFreed is the part of TotalBytesFreed freed by plugins the
	// level ladder gates (every plugin that is not level-independent). It is
	// the plugin side of byte progress.
	LadderBytesFreed int64 `json:"ladder_bytes_freed"`
	// StalledMounts lists the monitored mounts that have stayed at the
	// critical level for at least policy.stalled_alert_cycles consecutive
	// cycles while every plugin together reclaimed nothing (TIN-5770).
	StalledMounts []stalledMount `json:"stalled_mounts,omitempty"`
	// FreeSpaceFloors is every tracked volume's free-space floor state this
	// cycle (retention.free_space_floor, TIN-5770).
	FreeSpaceFloors []plugins.FloorStatus `json:"free_space_floors,omitempty"`
	Mounts          []mountReport         `json:"mounts"`
	PluginFilter    []string              `json:"plugin_filter,omitempty"`
	Plugins         []pluginCycleReport   `json:"plugins"`
	// InventoryRefusals lists the plugins whose process inventory was
	// incomplete this cycle, which kept everything it covers (TIN-7495).
	InventoryRefusals []inventoryRefusal `json:"inventory_refusals,omitempty"`
	// UserManager says how the unreadable user manager passed an inventory of
	// this cycle.
	UserManager string `json:"user_manager,omitempty"`
}

// inventoryRefusal is one plugin's first few reasons.
type inventoryRefusal struct {
	Plugin  string   `json:"plugin"`
	Reasons []string `json:"reasons"`
}

// noteInventory keeps what one plugin run says about its process inventories
// until the end of the cycle.
func (d *daemon) noteInventory(plugin string, scope *plugins.RunScope) {
	reasons, manager := scope.Inventory()
	if len(reasons) > 0 {
		d.refusals = append(d.refusals, inventoryRefusal{Plugin: plugin, Reasons: reasons})
	}
	if manager != "" {
		d.userManager = manager
	}
}

// reportInventory moves those notes to the report and logs one line for each
// kind. The cycle's time is in the line so that the log throttle does not fold
// a refusal that stands for hours.
func (d *daemon) reportInventory(report *cycleReport) {
	report.InventoryRefusals, report.UserManager = d.refusals, d.userManager
	d.refusals, d.userManager = nil, ""
	if report.UserManager != "" {
		d.logger.Info("unreadable user manager passed on proof",
			"cycle", report.Timestamp, "proof", report.UserManager)
	}
	if len(report.InventoryRefusals) == 0 {
		return
	}
	var names, reasons []string
	for _, r := range report.InventoryRefusals {
		names = append(names, r.Plugin)
		reasons = append(reasons, r.Plugin+": "+strings.Join(r.Reasons, "; "))
	}
	d.logger.Warn("cleanup cycle refused removals: a process inventory was incomplete",
		"cycle", report.Timestamp,
		"plugins", strings.Join(names, ","),
		"reasons", strings.Join(reasons, " | "))
}

// anyPluginRan reports whether any plugin, ladder or level-independent, ran.
func anyPluginRan(reports []pluginCycleReport) bool {
	for _, r := range reports {
		if r.Ran {
			return true
		}
	}
	return false
}

// stalledMount is one mount the stall alert names.
type stalledMount struct {
	Path        string  `json:"path"`
	UsedPercent float64 `json:"used_percent"`
	Cycles      int     `json:"cycles"`
}

// stalledAlertCycles resolves policy.stalled_alert_cycles: zero uses the
// default, a negative value disables the alert (0).
func (d *daemon) stalledAlertCycles() int {
	if d.config == nil || d.config.Policy.StalledAlertCycles == 0 {
		return defaultStalledAlertCycles
	}
	if d.config.Policy.StalledAlertCycles < 0 {
		return 0
	}
	return d.config.Policy.StalledAlertCycles
}

// recordStalls updates each monitored mount's stall count and warns, once
// every stalled_alert_cycles cycles, for a mount that stays at the critical
// level while every plugin together reclaims nothing (TIN-5770). The daemon
// has no notification sender, so the warning line and the report's
// stalled_mounts field are the alert.
//
// Only a cycle that ran at least one plugin advances the count. A cycle whose
// plugins were all held back by cooldown or backoff leaves it unchanged, so
// the count measures cleanup attempts, not poll intervals.
func (d *daemon) recordStalls(state *cleanupState, report cycleReport, zeroYield, ran bool) []stalledMount {
	limit := d.stalledAlertCycles()
	var out []stalledMount
	for _, m := range report.Mounts {
		if m.Path == "" || m.Error != "" {
			continue
		}
		critical := zeroYield && m.Level == monitor.LevelCritical.String()
		if critical && !ran {
			continue
		}
		count := state.recordStall(m.Path, critical)
		if limit <= 0 || count < limit {
			continue
		}
		out = append(out, stalledMount{Path: m.Path, UsedPercent: m.UsedPercent, Cycles: count})
		if (count-limit)%limit == 0 {
			d.logger.Warn("cleanup stalled: mount stays at the critical level and every plugin reclaimed nothing",
				"path", m.Path,
				"label", m.Label,
				"used_percent", m.UsedPercent,
				"free_bytes", m.FreeBytes,
				"cycles", count,
				"total_bytes_freed", report.TotalBytesFreed,
			)
		}
	}
	return out
}

type mountReport struct {
	Label             string  `json:"label"`
	Path              string  `json:"path"`
	UsedPercent       float64 `json:"used_percent"`
	FreeGB            float64 `json:"free_gb"`
	FreeBytes         uint64  `json:"free_bytes"`
	ByteLevel         string  `json:"byte_level"`
	InodesTotal       uint64  `json:"inodes_total,omitempty"`
	InodesFree        uint64  `json:"inodes_free,omitempty"`
	InodesUsedPercent float64 `json:"inodes_used_percent,omitempty"`
	InodeLevel        string  `json:"inode_level,omitempty"`
	// Fstype is the filesystem type reported by statfs.
	Fstype string `json:"fstype,omitempty"`
	// InodesDynamic reports a dynamic-inode filesystem (XFS, APFS, ZFS, Btrfs)
	// whose used percentage is not a pressure signal.
	InodesDynamic bool `json:"inodes_dynamic,omitempty"`
	// InodeFreeFloor is the absolute free-inode floor in effect for the mount.
	InodeFreeFloor uint64 `json:"inode_free_floor,omitempty"`
	// InodeLadderSkipped reports that the percentage inode ladder was not
	// consulted (a floor is set, or the filesystem allocates inodes dynamically).
	InodeLadderSkipped bool   `json:"inode_ladder_skipped,omitempty"`
	Level              string `json:"level"`
	Error              string `json:"error,omitempty"`
}

type pluginCycleReport struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Level       string `json:"level"`
	DryRun      bool   `json:"dry_run"`
	// LevelIndependent marks a plugin that runs outside the level ladder
	// (R-C645): never held back by cooldown, byte backoff or zero yield, and
	// not counted as a cleanup attempt for byte backoff.
	LevelIndependent bool `json:"level_independent,omitempty"`
	// WouldRun reports eligibility: the plugin was not skipped by target,
	// cooldown, or filter. In a real cleanup cycle it is a precondition, not
	// an outcome; Ran is the outcome.
	WouldRun bool `json:"would_run"`
	// Ran reports that Cleanup was actually invoked this cycle (never true
	// in dry-run). A plugin with Ran and a non-empty Error ran and failed.
	Ran                      bool                 `json:"ran"`
	SkipReason               string               `json:"skip_reason,omitempty"`
	Plan                     *plugins.CleanupPlan `json:"plan,omitempty"`
	BytesFreed               int64                `json:"bytes_freed"`
	EstimatedBytesFreed      int64                `json:"estimated_bytes_freed"`
	CommandBytesFreed        int64                `json:"command_bytes_freed"`
	HostBytesFreed           int64                `json:"host_bytes_freed"`
	ItemsCleaned             int                  `json:"items_cleaned"`
	CooldownRemainingSeconds int64                `json:"cooldown_remaining_seconds,omitempty"`
	// RetryAt is when a plugin held back by cooldown, byte backoff or
	// zero-yield suppression becomes eligible again (RFC3339).
	RetryAt string `json:"retry_at,omitempty"`
	// ZeroYieldCount is the plugin's consecutive zero-yield run count.
	ZeroYieldCount int `json:"zero_yield_count,omitempty"`
	// SuppressedUntil is set when this run left the plugin suppressed for
	// zero yield: it is skipped until then unless conditions change.
	SuppressedUntil string `json:"suppressed_until,omitempty"`
	// ZeroYieldLifted names why a suppressed plugin ran anyway: level_rose,
	// config_changed, operator_run, below_emergency_floor, free_unknown or
	// mount_pressure (safety_critical or exempt_plugin only for a retry time
	// recorded before the plugin became exempt).
	ZeroYieldLifted string `json:"zero_yield_lifted,omitempty"`
	Error           string `json:"error,omitempty"`
	// Wedged is set when the plugin watchdog intervened: deadline_cancelled
	// (the plugin returned after its deadline cancelled it),
	// deadline_abandoned (it did not return and the cycle continued without
	// it) or plugin_wedged (skipped because an earlier run is still stuck).
	Wedged string `json:"wedged,omitempty"`
	// WedgedSince is when the stuck run started (RFC3339).
	WedgedSince string `json:"wedged_since,omitempty"`
	// LastCommand is the external command the wedged run started last.
	LastCommand string `json:"last_command,omitempty"`
	// WedgedCommands lists "wedged:<command>" for each external command this
	// run killed at its deadline. It can be set on a run that otherwise
	// completed.
	WedgedCommands []string `json:"wedged_commands,omitempty"`
}

type pluginListReport struct {
	Plugins []pluginListEntry `json:"plugins"`
}

type pluginListEntry struct {
	Name               string   `json:"name"`
	Description        string   `json:"description"`
	Enabled            bool     `json:"enabled"`
	Supported          bool     `json:"supported"`
	SupportedPlatforms []string `json:"supported_platforms,omitempty"`
}

type mountAssessment struct {
	Level monitor.CleanupLevel
	// InodeLevel is the highest inode-driven cleanup level across all monitored
	// mounts. It is tracked separately from Level so the cleanup stop condition
	// does not declare success while any mount still has inode pressure, even
	// when that mount is not the byte-pressure primary.
	InodeLevel monitor.CleanupLevel
	Mounts     []mountReport
}

// assessMounts monitors all configured mount points and returns the highest
// cleanup level detected across all of them. Falls back to home directory
// monitoring if no mounts are configured.
func (d *daemon) assessMounts() mountAssessment {
	assessment := mountAssessment{Level: monitor.LevelNone}

	if len(d.config.MonitoredMounts) > 0 {
		// Multi-mount monitoring: check each configured mount point
		for _, mount := range d.config.MonitoredMounts {
			stats, err := d.getDiskStats(mount.Path)
			label := mount.Label
			if label == "" {
				label = mount.Path
			}
			if err != nil {
				d.logger.Warn("failed to check mount", "path", mount.Path, "label", mount.Label, "error", err)
				assessment.Mounts = append(assessment.Mounts, mountReport{
					Label: label,
					Path:  mount.Path,
					Level: monitor.LevelNone.String(),
					Error: err.Error(),
				})
				continue
			}

			mountMonitor := d.monitorForMount(mount)
			byteLevel := mountMonitor.CheckByteLevel(stats)
			inodeLevel := mountMonitor.CheckInodeLevel(stats)
			mountLevel := mountMonitor.CheckLevel(stats)
			assessment.Mounts = append(assessment.Mounts, mountReport{
				Label:              label,
				Path:               mount.Path,
				UsedPercent:        stats.UsedPercent,
				FreeGB:             stats.FreeGB,
				FreeBytes:          stats.Free,
				ByteLevel:          byteLevel.String(),
				InodesTotal:        stats.InodesTotal,
				InodesFree:         stats.InodesFree,
				InodesUsedPercent:  stats.InodesUsedPercent,
				InodeLevel:         inodeLevelDisplay(inodeLevel, stats.InodesTotal),
				Fstype:             stats.Fstype,
				InodesDynamic:      stats.InodesDynamic,
				InodeFreeFloor:     mountMonitor.InodeFreeFloor,
				InodeLadderSkipped: mountMonitor.InodeLadderSkipped(stats),
				Level:              mountLevel.String(),
			})

			d.logger.Info("disk status",
				"mount", label,
				"path", mount.Path,
				"used_percent", fmt.Sprintf("%.1f%%", stats.UsedPercent),
				"free_gb", fmt.Sprintf("%.1fGB", stats.FreeGB),
				"inodes_used_percent", fmt.Sprintf("%.1f%%", stats.InodesUsedPercent),
				"inodes_free", stats.InodesFree,
				"byte_level", byteLevel.String(),
				"inode_level", inodeLevel.String(),
				"level", mountLevel.String(),
			)

			if mountLevel > assessment.Level {
				assessment.Level = mountLevel
			}
			if inodeLevel > assessment.InodeLevel {
				assessment.InodeLevel = inodeLevel
			}
		}
	} else {
		// Fallback: monitor home directory (original behavior)
		// On macOS, "/" is the sealed system volume, but user data is on /System/Volumes/Data
		// Using $HOME ensures we monitor the volume where data actually lives
		monitorPath := "/"
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			monitorPath = home
		}

		stats, err := d.getDiskStats(monitorPath)
		if err != nil {
			d.logger.Error("failed to check disk", "error", err)
			assessment.Mounts = append(assessment.Mounts, mountReport{
				Label: monitorPath,
				Path:  monitorPath,
				Level: monitor.LevelNone.String(),
				Error: err.Error(),
			})
			return assessment
		}
		detectedLevel := d.monitor.CheckLevel(stats)
		byteLevel := d.monitor.CheckByteLevel(stats)
		inodeLevel := d.monitor.CheckInodeLevel(stats)

		assessment.Mounts = append(assessment.Mounts, mountReport{
			Label:             monitorPath,
			Path:              monitorPath,
			UsedPercent:       stats.UsedPercent,
			FreeGB:            stats.FreeGB,
			FreeBytes:         stats.Free,
			ByteLevel:         byteLevel.String(),
			InodesTotal:       stats.InodesTotal,
			InodesFree:        stats.InodesFree,
			InodesUsedPercent: stats.InodesUsedPercent,
			InodeLevel:        inodeLevelDisplay(inodeLevel, stats.InodesTotal),
			Level:             detectedLevel.String(),
		})

		d.logger.Info("disk status",
			"used_percent", fmt.Sprintf("%.1f%%", stats.UsedPercent),
			"free_gb", fmt.Sprintf("%.1fGB", stats.FreeGB),
			"inodes_used_percent", fmt.Sprintf("%.1f%%", stats.InodesUsedPercent),
			"inodes_free", stats.InodesFree,
			"byte_level", byteLevel.String(),
			"inode_level", inodeLevel.String(),
			"level", detectedLevel.String(),
		)

		assessment.Level = detectedLevel
		assessment.InodeLevel = inodeLevel
	}

	return assessment
}

// inodeLevelDisplay returns the inode cleanup level as a string, or "" when the
// filesystem does not report a usable inode count, so callers can distinguish
// "no inode pressure" (none) from "inodes not measured" (empty).
func inodeLevelDisplay(level monitor.CleanupLevel, inodesTotal uint64) string {
	if inodesTotal == 0 {
		return ""
	}
	return level.String()
}

func (d *daemon) checkMounts() monitor.CleanupLevel {
	return d.assessMounts().Level
}

func (d *daemon) monitorForMount(mount config.MountConfig) *monitor.DiskMonitor {
	if mount.ThresholdWarning <= 0 &&
		mount.ThresholdModerate <= 0 &&
		mount.ThresholdAggressive <= 0 &&
		mount.ThresholdCritical <= 0 &&
		mount.ThresholdInodeWarning <= 0 &&
		mount.ThresholdInodeCritical <= 0 &&
		mount.InodeFreeFloor == 0 {
		return d.monitor
	}

	warning := d.config.Thresholds.Warning
	moderate := d.config.Thresholds.Moderate
	aggressive := d.config.Thresholds.Aggressive
	critical := d.config.Thresholds.Critical
	if mount.ThresholdWarning > 0 {
		warning = mount.ThresholdWarning
	}
	if mount.ThresholdCritical > 0 {
		critical = mount.ThresholdCritical
	}
	if mount.ThresholdModerate > 0 {
		moderate = mount.ThresholdModerate
	} else {
		moderate = withinMountBand(moderate, warning, critical)
	}
	if mount.ThresholdAggressive > 0 {
		aggressive = mount.ThresholdAggressive
	} else {
		aggressive = withinMountBand(aggressive, moderate, critical)
	}

	inodeWarning := d.config.InodeThresholds.Warning
	inodeModerate := d.config.InodeThresholds.Moderate
	inodeAggressive := d.config.InodeThresholds.Aggressive
	inodeCritical := d.config.InodeThresholds.Critical
	if mount.ThresholdInodeWarning > 0 {
		inodeWarning = mount.ThresholdInodeWarning
	}
	if mount.ThresholdInodeCritical > 0 {
		inodeCritical = mount.ThresholdInodeCritical
	}

	mountMonitor := monitor.NewDiskMonitorWithInodeThresholds(
		warning,
		moderate,
		aggressive,
		critical,
		inodeWarning,
		inodeModerate,
		inodeAggressive,
		inodeCritical,
	)
	mountMonitor.InodeFreeFloor = d.monitor.InodeFreeFloor
	if mount.InodeFreeFloor > 0 {
		mountMonitor.InodeFreeFloor = mount.InodeFreeFloor
	}
	return mountMonitor
}

// withinMountBand keeps a global intermediate threshold for a mount only when
// it lies inside the mount's own band (low..critical). Outside it the step is
// moved to critical, where levelForPercent never reaches it: a mount that sets
// warning 92 and critical 95 has a warning band from 92 to 95, not a global
// moderate at 85 and aggressive at 90 that would act below its warning line.
// Mounts whose band contains the global steps keep them unchanged.
func withinMountBand(step, low, critical int) int {
	if step < low || step > critical {
		return critical
	}
	return step
}

// mountConfigForPath returns the monitored mount configured for path, if any.
func (d *daemon) mountConfigForPath(path string) *config.MountConfig {
	if d.config == nil {
		return nil
	}
	for i := range d.config.MonitoredMounts {
		if d.config.MonitoredMounts[i].Path == path {
			return &d.config.MonitoredMounts[i]
		}
	}
	return nil
}

// targetUsedPercent is the used-percentage target for the cycle's monitored
// path: the mount's own target_used_percent, else the global target_free.
func (d *daemon) targetUsedPercent(path string) int {
	if mount := d.mountConfigForPath(path); mount != nil && mount.TargetUsedPercent > 0 {
		return mount.TargetUsedPercent
	}
	return d.config.TargetFree
}

func (d *daemon) inodeLevelForPath(path string, stats *monitor.DiskStats) monitor.CleanupLevel {
	if d.config != nil {
		for _, mount := range d.config.MonitoredMounts {
			if mount.Path == path {
				return d.monitorForMount(mount).CheckInodeLevel(stats)
			}
		}
	}
	return d.monitor.CheckInodeLevel(stats)
}

func (d *daemon) byteLevelForPath(path string, stats *monitor.DiskStats) monitor.CleanupLevel {
	if d.config != nil {
		for _, mount := range d.config.MonitoredMounts {
			if mount.Path == path {
				return d.monitorForMount(mount).CheckByteLevel(stats)
			}
		}
	}
	return d.monitor.CheckByteLevel(stats)
}

func (d *daemon) primaryMonitorPath(assessment mountAssessment) string {
	for _, mount := range assessment.Mounts {
		if mount.Error == "" && mount.Path != "" && mount.Level == assessment.Level.String() {
			return mount.Path
		}
	}
	for _, mount := range assessment.Mounts {
		if mount.Error == "" && mount.Path != "" {
			return mount.Path
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home
	}
	return "/"
}

// writeDaemonReport writes a daemon cycle's report, compacting it to one line
// when nothing an operator acts on changed since the last full report.
func (d *daemon) writeDaemonReport(report cycleReport) error {
	if d.reports != nil && !d.reports.full(report, d.currentTime()) {
		return writeCompactReport(d.report, d.output, report, d.reports.unchanged)
	}
	return d.writeReport(report)
}

func (d *daemon) writeReport(report cycleReport) error {
	if d.output == "json" {
		encoder := json.NewEncoder(d.report)
		encoder.SetIndent("", "  ")
		return encoder.Encode(report)
	}
	if d.output == "text" {
		return writeTextReport(d.report, report)
	}
	return nil
}

func (d *daemon) getDiskStats(path string) (*monitor.DiskStats, error) {
	if d.diskStats != nil {
		return d.diskStats(path)
	}
	return monitor.GetDiskStats(path)
}

func (d *daemon) currentTime() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

func (d *daemon) cleanupCooldown() time.Duration {
	if d.config == nil || d.config.Policy.Cooldown == "" {
		return 0
	}
	duration, err := time.ParseDuration(d.config.Policy.Cooldown)
	if err != nil || duration < 0 {
		return 0
	}
	return duration
}

func (d *daemon) loadStateForCycle(now time.Time) (*cleanupState, string, error) {
	if d.dryRun || d.config == nil {
		return newCleanupState(), "", nil
	}
	return loadCleanupState(expandPathHome(d.config.Policy.StateFile), now)
}

func (d *daemon) shouldApplyCooldown(report cycleReport, level monitor.CleanupLevel) bool {
	if report.MinimumFreeBytes > 0 && !report.MinimumFreeMet {
		return false
	}
	if d.dryRun || report.ForcedLevel || d.cleanupCooldown() <= 0 {
		return false
	}
	if level >= d.cooldownBypassLevel() {
		// An escalation at/above the bypass level normally ignores cooldown.
		// Circuit breaker: when that escalation is driven solely by inode
		// pressure that recent cycles have repeatedly failed to relieve, resume
		// applying cooldown so the daemon backs off to the cooldown cadence
		// instead of churning every poll interval (TIN-2170).
		return report.InodeBackoff
	}
	return true
}

// inodeBackoffActive reports whether the circuit breaker should engage: the
// monitor-path escalation is forced by inode pressure (not bytes) at/above the
// bypass level, and the configured number of consecutive cleanup cycles have
// failed to free inodes on that path.
func (d *daemon) inodeBackoffActive(report cycleReport) bool {
	bypass := d.cooldownBypassLevel()
	if parseLevel(report.HostInodeLevel) < bypass {
		return false
	}
	if parseLevel(report.HostByteLevel) >= bypass {
		// Bytes are independently at/above the bypass level, so cleanup is
		// expected to make byte progress; do not back off.
		return false
	}
	return report.InodeNoProgressCount >= d.inodeNoProgressLimit()
}

// pluginCooldown returns the interval that holds a plugin back after its last
// run this cycle, with the skip reason to report. Normal cooldown wins when it
// applies. Otherwise, while byte backoff is engaged, the byte backoff interval
// applies where pressure would have bypassed cooldown.
func (d *daemon) pluginCooldown(report cycleReport, level monitor.CleanupLevel) (time.Duration, string, bool) {
	if d.shouldApplyCooldown(report, level) {
		return d.cleanupCooldown(), "cooldown", true
	}
	if report.ByteBackoff {
		return d.byteBackoffIntervalFor(report.ByteNoProgressCount), "byte_backoff", true
	}
	return 0, "", false
}

// byteBackoffActive reports whether byte backoff should engage this cycle and
// why. It engages when the primary path is under byte pressure, the configured
// number of consecutive cleanup cycles have failed to make byte progress at or
// below the current level, and free space is at or above the emergency floor.
func (d *daemon) byteBackoffActive(report cycleReport) (bool, string) {
	limit := d.byteNoProgressLimit()
	if limit <= 0 || report.HostByteLevel == "" {
		return false, ""
	}
	if parseLevel(report.HostByteLevel) == monitor.LevelNone {
		return false, ""
	}
	if report.ByteNoProgressCount < limit {
		return false, ""
	}
	if floor := d.emergencyFreeBytes(); floor > 0 && report.HostFreeBeforeBytes < floor {
		return false, "below_emergency_floor"
	}
	return true, "no_progress"
}

// byteProgressMade reports whether a cycle relieved byte pressure: the byte
// level dropped or cleared, the ladder plugins freed enough bytes, or enough
// bytes appeared on the monitored path in a cycle where a ladder plugin ran.
//
// Level-independent plugins do not count. They run every cycle whatever the
// level, so their bytes say nothing about whether the gated plugins help:
// before this, every Nix GC pass (which frees /nix, not the monitored path)
// released byte backoff on a full /srv/fast-local and re-armed a critical
// cycle of every plugin (lab sting, 2026-10-17). For the same reason a free
// space delta in a cycle where every ladder plugin was held back is another
// writer's churn, not progress.
func (d *daemon) byteProgressMade(report cycleReport) bool {
	before := parseLevel(report.HostByteLevel)
	after := parseLevel(report.HostByteLevelAfter)
	if before == monitor.LevelNone || after < before {
		return true
	}
	minBytes := d.byteProgressMinBytes()
	if report.LadderBytesFreed >= minBytes {
		return true
	}
	return anyLadderPluginRan(report.Plugins) && report.HostFreeDeltaBytes >= minBytes
}

// anyLadderPluginRan reports whether a plugin the level ladder gates ran this
// cycle. Byte backoff counts these runs as cleanup attempts; a cycle in which
// only level-independent plugins ran attempted nothing it could back off.
func anyLadderPluginRan(reports []pluginCycleReport) bool {
	for _, plugin := range reports {
		if plugin.Ran && !plugin.LevelIndependent {
			return true
		}
	}
	return false
}

// byteNoProgressLimit returns the configured byte no-progress limit. Zero uses
// the default; a negative value disables byte backoff and is returned as is.
func (d *daemon) byteNoProgressLimit() int {
	if d.config == nil || d.config.Policy.ByteNoProgressLimit == 0 {
		return defaultByteNoProgressLimit
	}
	return d.config.Policy.ByteNoProgressLimit
}

func (d *daemon) byteProgressMinBytes() int64 {
	mb := defaultByteProgressMinMB
	if d.config != nil && d.config.Policy.ByteProgressMinMB > 0 {
		mb = d.config.Policy.ByteProgressMinMB
	}
	return int64(mb) * 1024 * 1024
}

// byteBackoffMax returns the configured cap on the byte backoff interval.
func (d *daemon) byteBackoffMax() time.Duration {
	if d.config == nil || d.config.Policy.ByteBackoffMax == "" {
		return defaultByteBackoffMax
	}
	duration, err := time.ParseDuration(d.config.Policy.ByteBackoffMax)
	if err != nil || duration <= 0 {
		return defaultByteBackoffMax
	}
	return duration
}

// byteBackoffInterval is the first per-plugin interval once byte backoff
// engages: the configured cooldown, capped at byte_backoff_max, or the cap
// itself when no cooldown is configured.
func (d *daemon) byteBackoffInterval() time.Duration {
	limit := d.byteBackoffMax()
	cooldown := d.cleanupCooldown()
	if cooldown <= 0 || cooldown > limit {
		return limit
	}
	return cooldown
}

// byteBackoffIntervalFor is the per-plugin interval while byte backoff is
// engaged for a path whose ladder plugins have made noProgress consecutive
// attempts without progress. It starts at byteBackoffInterval when backoff
// engages and doubles with every further attempt that frees less than
// byte_progress_min_mb, up to byte_backoff_max; any attempt that makes
// progress resets the count and so the interval. A mount whose deficit the
// enabled plugins cannot touch therefore converges to one attempt per
// byte_backoff_max instead of one per cooldown. With the default
// byte_backoff_max (30m, equal to the default cooldown) the interval does
// not grow.
func (d *daemon) byteBackoffIntervalFor(noProgress int) time.Duration {
	limit := d.byteBackoffMax()
	interval := d.byteBackoffInterval()
	for steps := noProgress - d.byteNoProgressLimit(); steps > 0 && interval < limit; steps-- {
		interval *= 2
	}
	if interval > limit {
		interval = limit
	}
	return interval
}

func (d *daemon) emergencyFreeBytes() uint64 {
	if d.config == nil || d.config.Policy.EmergencyFreeGB <= 0 {
		return 0
	}
	return uint64(d.config.Policy.EmergencyFreeGB) * 1024 * 1024 * 1024
}

// zeroYieldPolicy resolves the zero-yield suppression policy. A zero limit
// uses the default; a negative limit disables suppression (limit 0).
func (d *daemon) zeroYieldPolicy() zeroYieldPolicy {
	policy := zeroYieldPolicy{
		limit:       defaultZeroYieldLimit,
		base:        defaultZeroYieldBackoffBase,
		max:         defaultZeroYieldBackoffMax,
		pressureMin: defaultZeroYieldPressureMinInterval,
	}
	if d.config == nil {
		return policy
	}
	if duration, err := time.ParseDuration(d.config.Policy.ZeroYieldPressureMinInterval); err == nil && duration > 0 {
		policy.pressureMin = duration
	}
	if policy.pressureMin < minZeroYieldPressureMinInterval {
		policy.pressureMin = minZeroYieldPressureMinInterval
	}
	switch limit := d.config.Policy.ZeroYieldLimit; {
	case limit < 0:
		policy.limit = 0
	case limit > 0:
		policy.limit = limit
	}
	if duration, err := time.ParseDuration(d.config.Policy.ZeroYieldBackoffBase); err == nil && duration > 0 {
		policy.base = duration
	}
	if duration, err := time.ParseDuration(d.config.Policy.ZeroYieldBackoffMax); err == nil && duration > 0 {
		policy.max = duration
	}
	if policy.max < policy.base {
		policy.max = policy.base
	}
	return policy
}

// configDigest identifies the effective configuration and binary version. A
// change, such as a Home Manager switch that renders new budgets, lifts
// zero-yield suppression so every plugin gets a fresh attempt.
func (d *daemon) configDigest() string {
	h := sha256.New()
	h.Write([]byte(version))
	h.Write([]byte{0})
	if data, err := json.Marshal(d.config); err == nil {
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// zeroYieldExemption returns why plugin p runs this cycle even though it is
// suppressed for zero yield, or "" when suppression applies.
func (d *daemon) zeroYieldExemption(p plugins.Plugin, report cycleReport, freeKnown bool) string {
	if report.ForcedLevel || d.dryRun || len(d.pluginFilter) > 0 {
		return "operator_run"
	}
	if reason := d.zeroYieldPermanentExemption(p); reason != "" {
		return reason
	}
	if !freeKnown {
		return "free_unknown"
	}
	if floor := d.emergencyFreeBytes(); floor > 0 && report.HostFreeBeforeBytes < floor {
		return "below_emergency_floor"
	}
	if pressuredMount(report) != "" {
		return zeroYieldLiftMountPressure
	}
	return ""
}

// pressuredMount returns the label of the first monitored mount in the
// cycle's assessment at moderate or higher, or "". Project-quota trees
// (sting-devseat-177 on /srv/fast-local/jess) are monitored mounts like any
// other: statfs reports their project limit.
func pressuredMount(report cycleReport) string {
	for _, m := range report.Mounts {
		if m.Error != "" || parseLevel(m.Level) < monitor.LevelModerate {
			continue
		}
		if m.Label != "" {
			return m.Label
		}
		return m.Path
	}
	return ""
}

// zeroYieldPermanentExemption returns why plugin p is never suppressed for
// zero yield, whatever the cycle's conditions: "safety_critical",
// "exempt_plugin", or "".
func (d *daemon) zeroYieldPermanentExemption(p plugins.Plugin) string {
	if critical, ok := p.(plugins.SafetyCritical); ok && critical.SafetyCritical() {
		return "safety_critical"
	}
	if d.config != nil {
		for _, name := range d.config.Policy.ZeroYieldExemptPlugins {
			if strings.TrimSpace(name) == p.Name() {
				return "exempt_plugin"
			}
		}
	}
	return ""
}

// zeroYieldRecurringLift reports whether a zero-yield lift reason holds for
// as long as its condition lasts, so the plugin is lifted again every cycle.
// level_rose and config_changed are one-shot: the run records the new level
// and digest.
func zeroYieldRecurringLift(reason string) bool {
	switch reason {
	case "operator_run", "below_emergency_floor", "free_unknown", zeroYieldLiftMountPressure:
		return true
	}
	return false
}

// nextRetryAt returns the earliest retry or suppression time across plugins,
// or "" when no plugin is waiting.
func nextRetryAt(reports []pluginCycleReport) string {
	var earliest time.Time
	for _, plugin := range reports {
		for _, value := range []string{plugin.RetryAt, plugin.SuppressedUntil} {
			if value == "" {
				continue
			}
			at, err := time.Parse(time.RFC3339, value)
			if err != nil {
				continue
			}
			if earliest.IsZero() || at.Before(earliest) {
				earliest = at
			}
		}
	}
	if earliest.IsZero() {
		return ""
	}
	return earliest.UTC().Format(time.RFC3339)
}

func (d *daemon) inodeNoProgressLimit() int {
	if d.config != nil && d.config.Policy.InodeNoProgressLimit > 0 {
		return d.config.Policy.InodeNoProgressLimit
	}
	return defaultInodeNoProgressLimit
}

func (d *daemon) cooldownBypassLevel() monitor.CleanupLevel {
	if d.config == nil {
		return monitor.LevelCritical
	}
	switch strings.TrimSpace(strings.ToLower(d.config.Policy.CooldownBypassLevel)) {
	case "warning":
		return monitor.LevelWarning
	case "moderate":
		return monitor.LevelModerate
	case "aggressive":
		return monitor.LevelAggressive
	case "critical", "":
		return monitor.LevelCritical
	default:
		d.logger.Warn("invalid policy.cooldown_bypass_level, defaulting to critical", "value", d.config.Policy.CooldownBypassLevel)
		return monitor.LevelCritical
	}
}

func (d *daemon) updateHostFreeAfter(report *cycleReport, beforeStats *monitor.DiskStats, beforeErr error) {
	afterStats, afterErr := d.getDiskStats(report.MonitorPath)
	if afterErr != nil {
		report.HostFreeError = afterErr.Error()
		d.logger.Warn("failed to measure host free space after cleanup", "path", report.MonitorPath, "error", afterErr)
		return
	}

	report.HostFreeAfterBytes = afterStats.Free
	report.HostInodesTotal = afterStats.InodesTotal
	report.HostInodesFreeAfter = afterStats.InodesFree
	report.HostInodesUsedPercentAfter = afterStats.InodesUsedPercent
	report.HostInodeLevel = d.inodeLevelForPath(report.MonitorPath, afterStats).String()
	report.HostByteLevelAfter = d.byteLevelForPath(report.MonitorPath, afterStats).String()
	if beforeErr == nil && beforeStats != nil {
		report.HostFreeDeltaBytes = int64(afterStats.Free) - int64(beforeStats.Free)
		report.HostInodesFreeDelta = int64(afterStats.InodesFree) - int64(beforeStats.InodesFree)
	}
	d.updateTargetFreeStatus(report, afterStats)
}

func (d *daemon) cleanupTargetMet(report cycleReport) bool {
	// Do not declare the cleanup target met while any monitored mount still has
	// inode pressure, even if it is not the byte-pressure primary path. The byte
	// target alone is insufficient because an inode-exhausted filesystem can have
	// ample free bytes (the honey nix-store crunch, TIN-2165/TIN-2170).
	return report.TargetFreeMet && parseLevel(report.MaxInodeLevel) == monitor.LevelNone
}

func (d *daemon) updateTargetFreeStatus(report *cycleReport, stats *monitor.DiskStats) {
	if report.MinimumFreeBytes > 0 {
		if stats.Free >= report.MinimumFreeBytes {
			report.MinimumFreeDeficitBytes = 0
			report.MinimumFreeMet = true
		} else {
			report.MinimumFreeDeficitBytes = int64(report.MinimumFreeBytes - stats.Free)
			report.MinimumFreeMet = false
		}
	}

	targetUsed := d.targetUsedPercent(report.MonitorPath)
	targetFreeBytes, ok := targetFreeBytes(stats.Total, targetUsed)
	if !ok {
		return
	}

	report.TargetUsedPercent = targetUsed
	report.TargetFreeBytes = targetFreeBytes
	if stats.Free >= targetFreeBytes {
		report.TargetFreeDeficitBytes = 0
		report.TargetFreeMet = true
		return
	}

	report.TargetFreeDeficitBytes = int64(targetFreeBytes - stats.Free)
	report.TargetFreeMet = false
}

func (d *daemon) minimumFreeBytes() uint64 {
	if d.config == nil || d.config.Policy.MinimumFreeGB <= 0 {
		return 0
	}
	return uint64(d.config.Policy.MinimumFreeGB) * 1024 * 1024 * 1024
}

func targetFreeBytes(totalBytes uint64, targetUsedPercent int) (uint64, bool) {
	if totalBytes == 0 || targetUsedPercent <= 0 || targetUsedPercent >= 100 {
		return 0, false
	}

	freePercent := 100 - targetUsedPercent
	return totalBytes * uint64(freePercent) / 100, true
}

func applyTargetUsedPercentOverride(cfg *config.Config, targetUsedPercent int) error {
	if targetUsedPercent == 0 {
		return nil
	}
	if targetUsedPercent <= 0 || targetUsedPercent >= 100 {
		return fmt.Errorf("invalid target-used-percent %d: expected 1-99", targetUsedPercent)
	}
	cfg.TargetFree = targetUsedPercent
	// The flag is an operator's target for this run on every mount, so it
	// replaces each mount's own target_used_percent too.
	for i := range cfg.MonitoredMounts {
		cfg.MonitoredMounts[i].TargetUsedPercent = 0
	}
	return nil
}

func parsePluginFilter(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}

	seen := make(map[string]struct{})
	var filter []string
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			return nil, fmt.Errorf("invalid plugins filter %q: empty plugin name", raw)
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		filter = append(filter, name)
	}
	return filter, nil
}

func validatePluginFilter(filter []string, registry *plugins.Registry) error {
	if len(filter) == 0 {
		return nil
	}

	available := make(map[string]struct{})
	for _, name := range availablePluginNames(registry) {
		available[name] = struct{}{}
	}
	for _, name := range filter {
		if _, ok := available[name]; !ok {
			return fmt.Errorf("unknown plugin %q; available plugins: %s", name, strings.Join(availablePluginNames(registry), ", "))
		}
	}
	return nil
}

func availablePluginNames(registry *plugins.Registry) []string {
	seen := make(map[string]struct{})
	for _, plugin := range registry.GetAll() {
		seen[plugin.Name()] = struct{}{}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func filterEnabledPlugins(enabled []plugins.Plugin, filter []string) []plugins.Plugin {
	if len(filter) == 0 {
		return enabled
	}

	allowed := make(map[string]struct{}, len(filter))
	for _, name := range filter {
		allowed[name] = struct{}{}
	}
	filtered := make([]plugins.Plugin, 0, len(enabled))
	for _, plugin := range enabled {
		if _, ok := allowed[plugin.Name()]; ok {
			filtered = append(filtered, plugin)
		}
	}
	return filtered
}

func listPluginEntries(registry *plugins.Registry, cfg *config.Config) []pluginListEntry {
	registered := registry.GetAll()
	entries := make([]pluginListEntry, 0, len(registered))
	for _, plugin := range registered {
		supportedPlatforms := plugin.SupportedPlatforms()
		entries = append(entries, pluginListEntry{
			Name:               plugin.Name(),
			Description:        plugin.Description(),
			Enabled:            plugin.Enabled(cfg),
			Supported:          pluginSupportedOnCurrentPlatform(supportedPlatforms),
			SupportedPlatforms: supportedPlatforms,
		})
	}
	return entries
}

func pluginSupportedOnCurrentPlatform(supportedPlatforms []string) bool {
	if len(supportedPlatforms) == 0 {
		return true
	}
	for _, platform := range supportedPlatforms {
		if platform == runtime.GOOS {
			return true
		}
	}
	return false
}

func writePluginList(w io.Writer, output string, entries []pluginListEntry) error {
	if output == "json" {
		encoder := json.NewEncoder(w)
		encoder.SetIndent("", "  ")
		return encoder.Encode(pluginListReport{Plugins: entries})
	}

	if _, err := fmt.Fprintln(w, "tinyland-cleanup plugins"); err != nil {
		return err
	}
	for _, entry := range entries {
		enabled := "disabled"
		if entry.Enabled {
			enabled = "enabled"
		}
		supported := "unsupported"
		if entry.Supported {
			supported = "supported"
		}
		if len(entry.SupportedPlatforms) > 0 {
			supported += " on " + strings.Join(entry.SupportedPlatforms, ",")
		}
		if _, err := fmt.Fprintf(w, "- %s: %s, %s - %s\n", entry.Name, enabled, supported, entry.Description); err != nil {
			return err
		}
	}
	return nil
}

func expandPathHome(path string) string {
	if path == "" {
		return ""
	}
	if path == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
		return path
	}
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(path, "~/"))
		}
	}
	return path
}

func bytesToGB(bytes uint64) string {
	return fmt.Sprintf("%.1f", float64(bytes)/(1024*1024*1024))
}

func registerPlugins(registry *plugins.Registry) {
	// Core plugins (all platforms)
	registry.Register(plugins.NewDockerPlugin())
	registry.Register(plugins.NewPodmanPlugin())
	registry.Register(plugins.NewNixPlugin())
	registry.Register(plugins.NewBazelPlugin())
	registry.Register(plugins.NewBazelBasesPlugin())
	registry.Register(plugins.NewShmScratchPlugin())
	registry.Register(plugins.NewHomeLanesPlugin())
	registry.Register(plugins.NewCachePlugin())

	// Development artifact cleanup (all platforms)
	registry.Register(plugins.NewDevArtifactsPlugin())

	// Archive staging pre-image lifecycle (all platforms)
	registry.Register(plugins.NewArchiveLifecyclePlugin())

	// Report-only debris inventory (all platforms, off by default)
	registry.Register(plugins.NewDebrisReportPlugin())

	// Age retention for stale temp roots and Cargo build dirs (off by default; report-only until a delete flag)
	registry.Register(plugins.NewRetentionPlugin())

	// Kubernetes plugins (disabled by default, for future use)
	registry.Register(plugins.NewEtcdPlugin())
	registry.Register(plugins.NewRKE2Plugin())

	// Platform-specific plugins
	registerLinuxPlugins(registry)
	registerDarwinPlugins(registry)
}

func parseLevel(s string) monitor.CleanupLevel {
	switch s {
	case "warning":
		return monitor.LevelWarning
	case "moderate":
		return monitor.LevelModerate
	case "aggressive":
		return monitor.LevelAggressive
	case "critical":
		return monitor.LevelCritical
	default:
		return monitor.LevelNone
	}
}

func ensureLogDir(logFile string) error {
	dir := filepath.Dir(logFile)
	return os.MkdirAll(dir, 0755)
}
