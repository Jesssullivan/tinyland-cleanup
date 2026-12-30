// Package config provides configuration parsing for tinyland-cleanup.
package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config represents the cleanup daemon configuration.
type Config struct {
	// PollInterval in seconds between cleanup checks
	PollInterval int `yaml:"poll_interval"`

	// Thresholds for disk usage (percentage)
	Thresholds Thresholds `yaml:"thresholds"`

	// InodeThresholds for inode usage (percentage)
	InodeThresholds Thresholds `yaml:"inode_thresholds"`

	// InodeFreeFloor is an absolute minimum free-inode count. When set (> 0)
	// it replaces the percentage inode ladder: fewer free inodes than the
	// floor is critical inode pressure, otherwise none. Use it on filesystems
	// that allocate inodes dynamically (XFS, APFS, ZFS, Btrfs), where the
	// used percentage never reaches the ladder; without a floor those
	// filesystems skip inode escalation entirely.
	InodeFreeFloor uint64 `yaml:"inode_free_floor"`

	// TargetFree is the legacy config key for target maximum used percentage after cleanup.
	TargetFree int `yaml:"target_free"`

	// Policy controls daemon-level cleanup policy such as cooldown state.
	Policy PolicyConfig `yaml:"policy"`

	// LogFile path for cleanup logs
	LogFile string `yaml:"log_file"`

	// Enable flags for specific cleanup plugins
	Enable EnableFlags `yaml:"enable"`

	// Docker-specific settings
	Docker DockerConfig `yaml:"docker"`

	// Lima VM settings (Darwin)
	Lima LimaConfig `yaml:"lima"`

	// Podman-specific settings
	Podman PodmanConfig `yaml:"podman"`

	// Bazel-specific cache settings
	Bazel BazelConfig `yaml:"bazel"`

	// BazelBases configures the structural Bazel output-base reaper
	// (R-C644/R-C645): idle bases anywhere under its roots, ruled by
	// per-mount pressure instead of the host cleanup level.
	BazelBases BazelBasesConfig `yaml:"bazel_bases"`

	// ShmScratch configures the RAM-backed scratch reaper (lab R-C856): idle,
	// unheld top-level directories of tmpfs roots such as /dev/shm.
	ShmScratch ShmScratchConfig `yaml:"shm_scratch"`

	// HomeLanes configures the stale home tree reaper (lab A-082): idle
	// ~/.cache lanes and Hermes installs whose checkout is gone.
	HomeLanes HomeLanesConfig `yaml:"home_lanes"`

	// AgentSession extends the compiled-in TIN-5268 agent-session deny set.
	// Configuration can only add to it; nothing can remove a compiled entry.
	AgentSession AgentSessionConfig `yaml:"agent_session"`

	// Nix-specific cleanup settings
	Nix NixConfig `yaml:"nix"`

	// iCloud-specific settings (Darwin)
	ICloud ICloudConfig `yaml:"icloud"`

	// GitHub Actions runner settings (Linux)
	GitHubRunner GitHubRunnerConfig `yaml:"github_runner"`

	// Monitored mount points (multi-volume support)
	MonitoredMounts []MountConfig `yaml:"monitored_mounts"`

	// Dev artifact cleanup settings
	DevArtifacts DevArtifactsConfig `yaml:"dev_artifacts"`

	// Debris report settings (report-only, off by default)
	DebrisReport DebrisReportConfig `yaml:"debris_report"`

	// Darwin developer cache cleanup settings
	DarwinDevCaches DarwinDevCachesConfig `yaml:"darwin_dev_caches"`

	// APFS snapshot settings (Darwin)
	APFS APFSConfig `yaml:"apfs"`

	// Archive staging pre-image lifecycle settings
	ArchiveLifecycle ArchiveLifecycleConfig `yaml:"archive_lifecycle"`

	// Retention configures the age-based retention plugin (TIN-7495,
	// TIN-3082): stale agent temp roots, stale Cargo build directories, a
	// free-space floor alert and report-only Darwin leftovers.
	Retention RetentionConfig `yaml:"retention"`

	// Notification settings
	Notify NotifyConfig `yaml:"notify"`
}

// GitHubRunnerConfig holds GitHub Actions runner cleanup settings.
type GitHubRunnerConfig struct {
	// Home directory for the runner (default: /home/github-runner)
	Home string `yaml:"home"`
	// WorkDir is the work directory (default: <home>/_work)
	WorkDir string `yaml:"work_dir"`
	// CacheDir is the cache directory (default: <home>/cache)
	CacheDir string `yaml:"cache_dir"`
	// TempDir is the temp directory (default: <home>/tmp)
	TempDir string `yaml:"temp_dir"`
	// Instances describes multiple runner homes managed by the same host.
	Instances []GitHubRunnerInstanceConfig `yaml:"instances"`
}

// GitHubRunnerInstanceConfig holds cleanup settings for one GitHub Actions runner instance.
type GitHubRunnerInstanceConfig struct {
	// Name is a human-readable instance name for logs.
	Name string `yaml:"name"`
	// Home directory for this runner.
	Home string `yaml:"home"`
	// WorkDir is the work directory (default: <home>/_work)
	WorkDir string `yaml:"work_dir"`
	// CacheDir is the cache directory (default: <home>/cache)
	CacheDir string `yaml:"cache_dir"`
	// TempDir is the temp directory (default: <home>/tmp)
	TempDir string `yaml:"temp_dir"`
}

// MountConfig defines a mount point to monitor with optional custom thresholds.
type MountConfig struct {
	// Path is the mount point path
	Path string `yaml:"path"`
	// Label is a human-readable label for logging
	Label string `yaml:"label"`
	// ThresholdWarning overrides the global warning threshold
	ThresholdWarning int `yaml:"threshold_warning,omitempty"`
	// ThresholdModerate overrides the global moderate threshold. Unset, the
	// global value applies only when it lies inside this mount's band
	// (warning..critical); outside it the mount has no moderate step.
	ThresholdModerate int `yaml:"threshold_moderate,omitempty"`
	// ThresholdAggressive overrides the global aggressive threshold, with the
	// same band rule as ThresholdModerate.
	ThresholdAggressive int `yaml:"threshold_aggressive,omitempty"`
	// ThresholdCritical overrides the global critical threshold
	ThresholdCritical int `yaml:"threshold_critical,omitempty"`
	// TargetUsedPercent overrides the global target_free (a maximum used
	// percentage) while this mount is the cycle's monitored path: cleanup
	// stops with target_free_met once the mount is at or below it, and the
	// report's deficit is measured against it. Zero uses target_free.
	TargetUsedPercent int `yaml:"target_used_percent,omitempty"`
	// ThresholdInodeWarning overrides the global inode warning threshold
	ThresholdInodeWarning int `yaml:"threshold_inode_warning,omitempty"`
	// ThresholdInodeCritical overrides the global inode critical threshold
	ThresholdInodeCritical int `yaml:"threshold_inode_critical,omitempty"`
	// InodeFreeFloor overrides the global absolute free-inode floor for this mount
	InodeFreeFloor uint64 `yaml:"inode_free_floor,omitempty"`
}

// DebrisReportConfig holds settings for the report-only debris plugin, which
// logs stale incident/agent debris (dated bench dirs, bulkload scratch,
// rollback and carry trees, reclaim markers) without ever deleting anything.
type DebrisReportConfig struct {
	// ScanPaths are the roots scanned for debris (default: home, ~/git, temp roots).
	ScanPaths []string `yaml:"scan_paths"`
	// Patterns are filepath.Match globs applied to entry base names. A
	// trailing "/" restricts a pattern to directories.
	Patterns []string `yaml:"patterns"`
	// OlderThan is the minimum age before an entry is reported (default 24h).
	OlderThan string `yaml:"older_than"`
	// MaxDepth bounds how deep below each scan path the plugin looks (default 2).
	MaxDepth int `yaml:"max_depth"`
}

// Thresholds defines disk usage thresholds for graduated cleanup.
type Thresholds struct {
	// Warning triggers level 1 cleanup (caches)
	Warning int `yaml:"warning"`
	// Moderate triggers level 2 cleanup (container images)
	Moderate int `yaml:"moderate"`
	// Aggressive triggers level 3 cleanup (volumes)
	Aggressive int `yaml:"aggressive"`
	// Critical triggers level 4 cleanup (emergency)
	Critical int `yaml:"critical"`
}

// EnableFlags controls which cleanup plugins are enabled.
type EnableFlags struct {
	// Cache cleanup (pip, npm, homebrew caches)
	Cache bool `yaml:"cache"`
	// NixGC for nix-collect-garbage
	NixGC bool `yaml:"nix_gc"`
	// Docker for container image/volume cleanup
	Docker bool `yaml:"docker"`
	// Podman for Podman container/image/volume cleanup
	Podman bool `yaml:"podman"`
	// Lima for Lima VM cleanup (Darwin)
	Lima bool `yaml:"lima"`
	// Homebrew for brew cleanup (Darwin)
	Homebrew bool `yaml:"homebrew"`
	// IOSSimulator for iOS Simulator cleanup (Darwin)
	IOSSimulator bool `yaml:"ios_simulator"`
	// GitHubRunner for GitHub Actions runner cleanup (Linux)
	GitHubRunner bool `yaml:"github_runner"`
	// Yum for DNF/YUM package cache cleanup (Linux)
	Yum bool `yaml:"yum"`
	// ICloud for iCloud Drive eviction (Darwin)
	ICloud bool `yaml:"icloud"`
	// Photos for Photos library cache cleanup (Darwin)
	Photos bool `yaml:"photos"`
	// DevArtifacts for stale development artifact cleanup
	DevArtifacts bool `yaml:"dev_artifacts"`
	// Bazel for Bazel output base and cache cleanup planning
	Bazel bool `yaml:"bazel"`
	// BazelBases for the structural output-base reaper (R-C644/R-C645).
	// When it is enabled in apply mode it owns output-base deletion and the
	// bazel plugin keeps every output base it finds.
	BazelBases bool `yaml:"bazel_bases"`
	// ShmScratch for the RAM-backed scratch reaper (lab R-C856, Linux).
	ShmScratch bool `yaml:"shm_scratch"`
	// HomeLanes for the stale home tree reaper (lab A-082, Linux).
	HomeLanes bool `yaml:"home_lanes"`
	// APFSSnapshots for APFS snapshot thinning (Darwin)
	APFSSnapshots bool `yaml:"apfs_snapshots"`
	// ArchiveLifecycle for retiring verified archive staging pre-images
	ArchiveLifecycle bool `yaml:"archive_lifecycle"`
	// DebrisReport for the report-only stale debris inventory (off by default)
	DebrisReport bool `yaml:"debris_report"`
	// Retention for the age-based retention plugin (off by default; every
	// deleting rule inside it is report-only until its own delete flag).
	Retention bool `yaml:"retention"`
}

// ArchiveLifecycleConfig holds settings for retiring archive staging pre-images
// whose contents are provably present in a durable archive target.
type ArchiveLifecycleConfig struct {
	// DryRun keeps the plugin planning-only even outside global --dry-run.
	//
	// It defaults to false (operator ruling R14, 2026-08-13). The per-file
	// verification is itself the gate: nothing is retired that has not been
	// proved byte-for-byte redundant against the archive target, the proof is
	// re-run immediately before deletion, and every ambiguity fails the whole
	// group. A second planning-only default would delay reclamation without
	// adding safety. The knob stays for hosts that want a planning-only pass.
	DryRun bool `yaml:"dry_run"`
	// RetireAfter is the default age a staging group must reach before it is
	// eligible for retirement. Per-source values override it.
	RetireAfter string `yaml:"retire_after"`
	// MaxGroupsPerCycle bounds how many staging groups are verified per cycle so
	// one very large staging tree cannot monopolize a cleanup pass.
	MaxGroupsPerCycle int `yaml:"max_groups_per_cycle"`
	// Sources are the staging/target pairs to reconcile.
	Sources []ArchiveSourceConfig `yaml:"sources"`
}

// ArchiveSourceConfig describes one staging pre-image tree and the durable
// archive target that is supposed to already contain it.
type ArchiveSourceConfig struct {
	// Name is a human-readable source name used in plans and logs.
	Name string `yaml:"name"`
	// StagingDir is the pre-image root. Relative paths under it must line up
	// with relative paths under TargetDir, so a staging tree that carries a
	// host prefix should be configured including that prefix.
	StagingDir string `yaml:"staging_dir"`
	// TargetDir is the durable archive root that must already hold every
	// staging file, optionally in compressed form.
	TargetDir string `yaml:"target_dir"`
	// GroupDepth is the directory depth below StagingDir at which retirement is
	// decided. The codex session archive is day-partitioned, so depth 3
	// (YYYY/MM/DD) retires one verified day at a time.
	GroupDepth int `yaml:"group_depth"`
	// RetireAfter overrides the global age threshold for this source.
	RetireAfter string `yaml:"retire_after"`
}

// PolicyConfig holds daemon-level cleanup policy settings.
type PolicyConfig struct {
	// Cooldown skips repeated non-critical daemon-triggered plugin cleanup within this duration.
	Cooldown string `yaml:"cooldown"`
	// CooldownBypassLevel is the minimum cleanup level that ignores cooldown.
	CooldownBypassLevel string `yaml:"cooldown_bypass_level"`
	// MinimumFreeGB bypasses cooldown until the monitored filesystem has this much free space.
	MinimumFreeGB int `yaml:"minimum_free_gb"`
	// StateFile stores daemon cleanup state such as per-plugin last-run timestamps.
	StateFile string `yaml:"state_file"`
	// InodeNoProgressLimit is the number of consecutive cleanup cycles that fail
	// to relieve inode pressure before the daemon stops bypassing cooldown for
	// inode-only escalation and backs off to the cooldown cadence. Zero uses the
	// built-in default.
	InodeNoProgressLimit int `yaml:"inode_no_progress_limit"`
	// ByteNoProgressLimit is the number of consecutive cleanup cycles under
	// byte pressure that fail to free ByteProgressMinMB before the daemon
	// engages byte backoff: plugins stop bypassing cooldown (critical level and
	// an unmet minimum_free_gb runway no longer force a run every poll) and run
	// at most once per ByteBackoffMax (TIN-3342). Zero uses the built-in
	// default; a negative value disables byte backoff.
	ByteNoProgressLimit int `yaml:"byte_no_progress_limit"`
	// ByteProgressMinMB is the smallest reclaim, in MiB, that counts as byte
	// progress. Either plugin-reported bytes or the host free-space delta may
	// satisfy it. Zero uses the built-in default.
	ByteProgressMinMB int `yaml:"byte_progress_min_mb"`
	// ByteBackoffMax caps how long byte backoff holds a plugin back. While
	// backoff is engaged a plugin runs again once min(cooldown, ByteBackoffMax)
	// has passed since its last run; with no cooldown configured it waits
	// ByteBackoffMax. Empty or invalid uses the built-in default.
	ByteBackoffMax string `yaml:"byte_backoff_max"`
	// EmergencyFreeGB is a free-space floor in GiB. While the monitored path
	// has less free space than this, byte backoff never engages and cleanup
	// runs on the normal pressure cadence. Zero disables the floor.
	EmergencyFreeGB int `yaml:"emergency_free_gb"`
	// ZeroYieldLimit is the number of consecutive runs of one plugin that
	// reclaim less than ByteProgressMinMB before that plugin is suppressed
	// (TIN-3342). A suppressed plugin is skipped until its retry time, which
	// starts at ZeroYieldBackoffBase and doubles with each further zero-yield
	// run up to ZeroYieldBackoffMax. Suppression lifts early when the cleanup
	// level rises above the plugin's last run, when the configuration or
	// binary version changes, when free space is below EmergencyFreeGB, or,
	// at most once per ZeroYieldPressureMinInterval, while a monitored mount
	// is at moderate or higher.
	// Zero uses the built-in default; a negative value disables suppression.
	ZeroYieldLimit int `yaml:"zero_yield_limit"`
	// ZeroYieldBackoffBase is the first suppression interval. Empty or invalid
	// uses the built-in default.
	ZeroYieldBackoffBase string `yaml:"zero_yield_backoff_base"`
	// ZeroYieldBackoffMax caps the suppression interval. Empty or invalid uses
	// the built-in default.
	ZeroYieldBackoffMax string `yaml:"zero_yield_backoff_max"`
	// ZeroYieldPressureMinInterval bounds how often mount pressure lifts
	// zero-yield suppression. While any monitored mount is at moderate or
	// higher, a suppressed plugin runs again once this long has passed since
	// its last run, instead of waiting out its full backoff (operator ruling
	// 2026-10-19, "Quota pressure retries"). Empty or invalid uses the
	// built-in default (1h); values under 5m are raised to 5m.
	ZeroYieldPressureMinInterval string `yaml:"zero_yield_pressure_min_interval"`
	// ZeroYieldExemptPlugins lists plugins that are never suppressed, in
	// addition to the plugins that declare themselves safety-critical
	// (apfs-snapshots).
	ZeroYieldExemptPlugins []string `yaml:"zero_yield_exempt_plugins"`
	// LogRepeatWindow bounds repeated daemon log lines and cycle reports
	// (TIN-3342). A line whose content is unchanged is emitted at most once
	// per window, carrying repeats_suppressed; Error lines use at most 15m.
	// An unchanged cycle report is written as one line. Empty or invalid uses
	// the built-in default (1h); "0s" disables throttling.
	LogRepeatWindow string `yaml:"log_repeat_window"`
	// StalledAlertCycles warns when a monitored mount stays at the critical
	// level for this many consecutive cleanup cycles while every plugin
	// together reclaims less than ByteProgressMinMB (TIN-5770). The warning
	// repeats every StalledAlertCycles cycles while the stall lasts. Zero
	// uses the built-in default (6); a negative value disables the alert.
	StalledAlertCycles int `yaml:"stalled_alert_cycles"`
	// PluginTimeout is the watchdog deadline for one plugin run. At the
	// deadline the plugin's context is cancelled, which terminates any
	// command it started; a plugin that still does not return is left behind
	// and the cycle continues with the next plugin. Empty or invalid uses the
	// built-in default (45m).
	PluginTimeout string `yaml:"plugin_timeout"`
	// PluginTimeouts overrides PluginTimeout per plugin name.
	PluginTimeouts map[string]string `yaml:"plugin_timeouts"`
	// ExecTimeout is the deadline for a probe command (a listing, a status
	// query) that sets no deadline of its own. Empty or invalid uses the
	// built-in default (60s).
	ExecTimeout string `yaml:"exec_timeout"`
	// ExecTimeouts overrides ExecTimeout per plugin name.
	ExecTimeouts map[string]string `yaml:"exec_timeouts"`
	// ExecReclaimTimeout is the deadline for a reclaim command (a prune, a
	// clean) that sets no deadline of its own. Empty or invalid uses the
	// built-in default (15m).
	ExecReclaimTimeout string `yaml:"exec_reclaim_timeout"`
	// MemoryLimitMB is the Go runtime soft memory limit in MiB. Zero uses the
	// built-in default (256); a negative value sets no limit. GOMEMLIMIT in
	// the environment takes precedence.
	MemoryLimitMB int `yaml:"memory_limit_mb"`
}

// DockerConfig holds Docker-specific cleanup settings.
type DockerConfig struct {
	// Socket path (unix:///var/run/docker.sock or ~/.colima/default/docker.sock)
	Socket string `yaml:"socket"`
	// PruneImagesAge for images older than this duration
	PruneImagesAge string `yaml:"prune_images_age"`
	// ProtectRunningContainers prevents pruning images used by running containers
	ProtectRunningContainers bool `yaml:"protect_running_containers"`
}

// LimaConfig holds Lima VM cleanup settings.
type LimaConfig struct {
	// VMNames to check for Docker cleanup
	VMNames []string `yaml:"vm_names"`
	// CompactOffline enables offline qcow2 compaction at Critical level
	CompactOffline bool `yaml:"compact_offline"`
}

// PodmanConfig holds Podman-specific cleanup settings.
type PodmanConfig struct {
	// PruneImagesAge for images older than this duration
	PruneImagesAge string `yaml:"prune_images_age"`
	// ProtectRunningContainers prevents pruning images used by running containers
	ProtectRunningContainers bool `yaml:"protect_running_containers"`
	// ProtectedImages are image references (pin them by digest, for example
	// docker.io/kicad/kicad@sha256:...) that the moderate-level age prune never
	// removes. Empty keeps the plain `podman image prune -af --filter until=`
	// path. The opt-in critical system prune does not honor this list.
	ProtectedImages []string `yaml:"protected_images"`
	// ProtectedImagesFile names a file of more image references, one per line
	// ('#' starts a comment), read on every cycle so a harness can write its
	// pins without a config change. A missing file adds nothing; a file that
	// exists but cannot be read stops the age prune for that cycle.
	ProtectedImagesFile string `yaml:"protected_images_file"`
	// ProtectedLabels keeps every image, container, volume and network that
	// carries one of these labels (a key, or key=value) out of every prune.
	// Each becomes a `--filter label!=<entry>` on the prune commands.
	ProtectedLabels []string `yaml:"protected_labels"`
	// PruneByUse is the prune-by-use pass on Linux rootless podman (TIN-8526):
	// "off" (default), "report" (log what it would remove) or "apply" (remove
	// each image no container uses and each dangling volume once older than
	// PruneImagesAge, images by ID and volumes by name, without --force).
	// Apply replaces the moderate age prune and the aggressive dangling-volume
	// prune. The pass also runs at critical whenever the broad system prune
	// does not. Darwin is unaffected.
	PruneByUse string `yaml:"prune_by_use"`
	// MachineNames to check for cleanup (Darwin)
	MachineNames []string `yaml:"machine_names"`
	// BuildKitPrune enables targeted BuildKit cache pruning at critical level
	BuildKitPrune bool `yaml:"buildkit_prune"`
	// BuildKitPruneKeepDuration preserves BuildKit records newer than this duration
	BuildKitPruneKeepDuration string `yaml:"buildkit_prune_keep_duration"`
	// BuildKitPruneKeepStorageMB preserves this much BuildKit cache after pruning
	BuildKitPruneKeepStorageMB int `yaml:"buildkit_prune_keep_storage_mb"`
	// BuildKitPruneMinReclaimGB skips BuildKit pruning below this reclaimable cache size
	BuildKitPruneMinReclaimGB int `yaml:"buildkit_prune_min_reclaim_gb"`
	// CriticalSystemPrune enables broad critical system prune with volumes.
	CriticalSystemPrune bool `yaml:"critical_system_prune"`
	// CleanInsideVM enables cleanup inside Podman machine VM (Darwin)
	CleanInsideVM bool `yaml:"clean_inside_vm"`
	// TrimVMDisk enables fstrim inside VM to reclaim sparse disk space (Darwin)
	TrimVMDisk bool `yaml:"trim_vm_disk"`
	// CompactDiskOffline enables offline raw disk compaction at Critical level
	CompactDiskOffline bool `yaml:"compact_disk_offline"`
	// CompactMinReclaimGB is the minimum physical allocation worth compacting
	CompactMinReclaimGB int `yaml:"compact_min_reclaim_gb"`
	// CompactRequireNoActiveContainers skips offline compaction when containers are running
	CompactRequireNoActiveContainers bool `yaml:"compact_require_no_active_containers"`
	// CompactKeepBackupUntilRestart preserves the original image until restart verifies the compacted image
	CompactKeepBackupUntilRestart bool `yaml:"compact_keep_backup_until_restart"`
	// CompactProviderAllowlist restricts offline compaction to known providers
	CompactProviderAllowlist []string `yaml:"compact_provider_allowlist"`
	// CompactScratchDir stores the temporary compacted image; empty keeps it beside the VM disk
	CompactScratchDir string `yaml:"compact_scratch_dir"`
	// CompactQemuImgPath overrides qemu-img discovery for offline compaction
	CompactQemuImgPath string `yaml:"compact_qemu_img_path"`
}

// BazelConfig holds Bazel output base and cache cleanup settings.
type BazelConfig struct {
	// Roots are directories that may contain Bazel output-user-root trees or caches.
	Roots []string `yaml:"roots"`
	// WorkspaceRoots are developer workspace roots scanned for repo-local bazel-* symlinks after output-base deletion.
	WorkspaceRoots []string `yaml:"workspace_roots"`
	// BazeliskCache is the Bazelisk download cache path.
	BazeliskCache string `yaml:"bazelisk_cache"`
	// MaxTotalGB is the review budget across detected Bazel caches.
	MaxTotalGB int `yaml:"max_total_gb"`
	// KeepRecentOutputBases preserves this many newest output bases.
	KeepRecentOutputBases int `yaml:"keep_recent_output_bases"`
	// StaleAfter is the normal age threshold for output-base deletion candidates.
	StaleAfter string `yaml:"stale_after"`
	// CriticalStaleAfter is the critical-level age threshold.
	CriticalStaleAfter string `yaml:"critical_stale_after"`
	// ProtectWorkspaces preserves output bases reachable from these workspaces.
	ProtectWorkspaces []string `yaml:"protect_workspaces"`
	// AllowStopIdleServers allows future cleanup to stop idle Bazel servers.
	AllowStopIdleServers bool `yaml:"allow_stop_idle_servers"`
	// AllowDeleteActiveOutputBases allows future cleanup to delete active output bases.
	AllowDeleteActiveOutputBases bool `yaml:"allow_delete_active_output_bases"`
	// ReapOrphanedOutputBases enables deletion of output bases whose DO_NOT_BUILD_HERE
	// workspace path has been removed. Orphan candidates bypass
	// keep_recent_output_bases but never bypass active-use or workspace protection.
	ReapOrphanedOutputBases bool `yaml:"reap_orphaned_output_bases"`
	// OrphanStaleAfter is the age threshold applied to orphaned output bases. It is
	// independent of stale_after because a removed workspace cannot come back to
	// reuse its output base.
	OrphanStaleAfter string `yaml:"orphan_stale_after"`
	// OrphanWorkspaceMountRoots are directories treated as mount containers when
	// resolving a removed workspace path. When the nearest existing ancestor of a
	// DO_NOT_BUILD_HERE path is one of these (or the filesystem root), the workspace
	// is treated as unreachable rather than deleted, so an unmounted volume never
	// makes every workspace on it look orphaned.
	OrphanWorkspaceMountRoots []string `yaml:"orphan_workspace_mount_roots"`
	// DiskCacheMaxAge is the age retention for individual disk_cache entries
	// (TIN-3082): an ac/ or cas/ entry whose last use (the later of atime and
	// mtime) is older than this is expired. Empty or "0" disables the rule.
	DiskCacheMaxAge string `yaml:"disk_cache_max_age"`
	// DiskCacheAgeDelete removes expired entries. False (the default)
	// reports them only.
	DiskCacheAgeDelete bool `yaml:"disk_cache_age_delete"`
	// DiskCachePaths are disk_cache directories outside Roots (for example
	// a --disk_cache path that is not named disk_cache). "~" and "{user}"
	// are expanded.
	DiskCachePaths []string `yaml:"disk_cache_paths"`
	// DiskCacheMaxEntries bounds one disk_cache walk (default 2000000).
	DiskCacheMaxEntries int `yaml:"disk_cache_max_entries"`
	// RepoContentsDedupe removes unreferenced duplicate copies from the
	// repository contents cache (<repository_cache>/contents/<key>/<uuid>,
	// TIN-5770). A copy that any output base's external/ symlink resolves to
	// is always kept, so this class runs while a Bazel server is up.
	RepoContentsDedupe bool `yaml:"repo_contents_dedupe"`
	// RepoContentsMinAge keeps every copy used more recently than this (the
	// later of the copy's mtime and its .recorded_inputs mtime). Default 72h,
	// floor 1h. It is the main guard for a copy linked only from an output
	// base outside the scanned roots.
	RepoContentsMinAge string `yaml:"repo_contents_min_age"`
	// RepoContentsKeepRecent keeps this many newest unreferenced copies of
	// each key in addition to every referenced copy. Default 3, at least 1.
	RepoContentsKeepRecent int `yaml:"repo_contents_keep_recent"`
}

// Bazel output-base reaper modes.
const (
	// BazelBasesModeReport discovers and classifies output bases and writes a
	// plan, but removes nothing.
	BazelBasesModeReport = "report"
	// BazelBasesModeApply removes eligible output bases.
	BazelBasesModeApply = "apply"
)

// R-C645 floors: a configured idle window may be longer, never shorter.
const (
	// BazelBasesMinIdleAfter is the R-C645 idle floor outside pressure.
	BazelBasesMinIdleAfter = 12 * time.Hour
	// BazelBasesMinPressureIdleAfter is the R-C645 idle floor under pressure.
	BazelBasesMinPressureIdleAfter = 2 * time.Hour
)

// BazelBasesConfig configures the structural Bazel output-base reaper
// (R-C644, R-C645; a port of the lab R-C622/R-C632 seat reaper).
//
// An output base is recognised by structure, never by path: an execroot/
// directory, external/ or server/, and one of Bazel's own top-level files
// (lock, DO_NOT_BUILD_HERE, javalog.properties). A live server, a process that
// names or holds anything under the base, or a held lock always keeps it.
type BazelBasesConfig struct {
	// Mode is "report" (plan only) or "apply" (remove eligible bases).
	Mode string `yaml:"mode"`
	// Roots are walked by structure for output bases. The walk never follows
	// a symlink, never leaves the root's file system, and stops at each base.
	Roots []string `yaml:"roots"`
	// RootMounts optionally maps a root to the mount point it must sit on. A
	// root whose mount is not mounted is skipped, never walked.
	RootMounts map[string]string `yaml:"root_mounts"`
	// BasesOnlyRoots are copy trees (R-C632) walked despite SkipNameGlobs;
	// inside them only the output base itself is ever removed.
	BasesOnlyRoots []string `yaml:"bases_only_roots"`
	// HeldPaths are never walked and never removed (R-C606 held copies).
	HeldPaths []string `yaml:"held_paths"`
	// SkipPaths are trees the walk never enters, so nothing inside them is
	// discovered or removed. They are for large trees that hold no output
	// base worth a walk of every directory in them: a seat's git checkouts,
	// a migration landing that must stay identical to its source. Unlike
	// HeldPaths they assert no custody, only walk scope.
	SkipPaths []string `yaml:"skip_paths"`
	// SkipDirNames are directory names never descended into. ".git" is required.
	SkipDirNames []string `yaml:"skip_dir_names"`
	// SkipNameGlobs are base-name globs (backup, transfer, evidence, archive,
	// custody, held-*) never descended into outside BasesOnlyRoots.
	SkipNameGlobs []string `yaml:"skip_name_globs"`
	// MaxDepth bounds the walk below each root.
	MaxDepth int `yaml:"max_depth"`
	// IdleAfter is the R-C645 idle window outside pressure (at least 12h).
	IdleAfter string `yaml:"idle_after"`
	// PressureIdleAfter is the idle window on a mount under pressure (at least 2h).
	PressureIdleAfter string `yaml:"pressure_idle_after"`
	// BasesOnlyIdleAfter is the idle window inside BasesOnlyRoots, pressure or
	// not (R-C632 kept 48h for copy trees). Never shorter than IdleAfter.
	BasesOnlyIdleAfter string `yaml:"bases_only_idle_after"`
	// PressureStartPercent puts a mount under pressure when its byte or inode
	// use reaches it (R-C645: 70).
	PressureStartPercent int `yaml:"pressure_start_percent"`
	// PressureStopPercent releases pressure once both byte and inode use are
	// below it (R-C645: 60).
	PressureStopPercent int `yaml:"pressure_stop_percent"`
	// RootPressure overrides the pressure start and stop percentages for the
	// file system a root's bases sit on. A tree with an XFS project quota
	// reports its project limit through statfs, so its own ruled lines can
	// differ from the other roots'.
	RootPressure []BazelBasesRootPressure `yaml:"root_pressure"`
	// EarlyWalkMinYieldMB is the least an early pressure walk must remove
	// to count as productive. A walk that removes less counts as empty and
	// doubles the wait before the next early walk. Zero uses 256.
	EarlyWalkMinYieldMB int `yaml:"early_walk_min_yield_mb"`
	// EarlyWalkMaxDutyPercent bounds the share of wall time early pressure
	// walks may take: after a walk the next early walk waits at least the
	// walk's own duration times (100 - duty) / duty. Zero uses 20.
	EarlyWalkMaxDutyPercent int `yaml:"early_walk_max_duty_percent"`
	// SiblingUserRoot names a run's own output user root beside a base; it is
	// removed with the base only when it holds nothing but that base's install.
	SiblingUserRoot string `yaml:"sibling_user_root"`
	// MaxSecondsPerCycle bounds a cycle with no pressured mount.
	MaxSecondsPerCycle int `yaml:"max_seconds_per_cycle"`
	// PressureMaxSeconds bounds a cycle with a pressured mount.
	PressureMaxSeconds int `yaml:"pressure_max_seconds"`
	// DiscoveryInterval is the minimum time between full walks while no root
	// mount is under pressure. Under pressure the walk runs every cycle.
	DiscoveryInterval string `yaml:"discovery_interval"`
	// MaxDiscoverySeconds bounds one walk; a partial walk only finds fewer bases.
	MaxDiscoverySeconds int `yaml:"max_discovery_seconds"`
	// UninspectableOKComms are process names of this user whose fd tables may
	// be unreadable without making the activity inventory incomplete. A name
	// is only a claim: a process can set its own. So systemd, (sd-pam) and
	// sd-pam pass nothing by themselves in this or any other name list, and
	// tailscaled only below its proven root parent (docs/configuration.md,
	// "User manager proof"). SSH session processes are proved by their parent
	// chain instead, so they are not listed here.
	UninspectableOKComms []string `yaml:"uninspectable_ok_comms"`
	// UninspectableOKUnits are systemd user units (the last segment of
	// /proc/<pid>/cgroup under this user's manager, matched exactly, as
	// dev_artifacts.temp_uninspectable_ok_units) whose processes may be
	// unreadable without making the activity inventory incomplete. Each entry
	// asserts that the unit holds nothing in any output base under these
	// roots: the daemon cannot check it. It is separate from the temp and
	// home_lanes lists because a unit that holds nothing there may still use
	// an output base. Only bazel_bases reads it, not the Bazel repository
	// contents dedupe that shares uninspectable_ok_comms. Empty by default.
	// Linux only (TIN-8526).
	UninspectableOKUnits []string `yaml:"uninspectable_ok_units"`
	// Git is the git binary used for the tracked-files guard (empty: PATH).
	Git string `yaml:"git"`
	// Lsof is the lsof binary used as the second open-file witness. Required on
	// Darwin, where it is the open-file inventory; optional on Linux.
	Lsof string `yaml:"lsof"`
	// LsofTimeoutSeconds bounds one lsof listing.
	LsofTimeoutSeconds int `yaml:"lsof_timeout_seconds"`
	// ReceiptDir receives the latest plan, the candidates TSV and the
	// append-only removal receipts.
	ReceiptDir string `yaml:"receipt_dir"`
	// OnlyListed names a reviewed candidates TSV; when set, only its rows
	// marked decision=eligible may be removed.
	OnlyListed string `yaml:"only_listed"`
	// Owners label bases by path glob; the label drives reporting and the
	// per-kind idle overrides, never eligibility.
	Owners []BazelBasesOwner `yaml:"owners"`
	// Kinds carries per-kind idle overrides. They may lengthen a window, never
	// shorten it below the R-C645 floors.
	Kinds map[string]BazelBasesKind `yaml:"kinds"`
}

// BazelBasesRootPressure is one root's own pressure lines.
type BazelBasesRootPressure struct {
	Root         string `yaml:"root"`
	StartPercent int    `yaml:"start_percent"`
	StopPercent  int    `yaml:"stop_percent"`
}

// BazelBasesOwner labels output bases by path glob.
type BazelBasesOwner struct {
	Glob  string `yaml:"glob"`
	Owner string `yaml:"owner"`
	Kind  string `yaml:"kind"`
}

// BazelBasesKind is a per-kind idle override.
type BazelBasesKind struct {
	IdleAfter         string `yaml:"idle_after"`
	PressureIdleAfter string `yaml:"pressure_idle_after"`
}

// RAM-backed scratch reaper modes.
const (
	// ShmScratchModeReport plans only and removes nothing.
	ShmScratchModeReport = "report"
	// ShmScratchModeApply removes eligible directories.
	ShmScratchModeApply = "apply"
)

// ShmScratchMinIdleAfter is the R-C856 floor: a tree idle for less than a
// day is never touched.
const ShmScratchMinIdleAfter = 24 * time.Hour

// ShmScratchConfig configures the RAM-backed scratch reaper (lab R-C856,
// TIN-5770). Top-level directories of each tmpfs root that have been idle
// for idle_after and that no process holds (cwd, root, open file, memory
// mapping or command line) are removed in apply mode. Files at the top level
// are never touched.
type ShmScratchConfig struct {
	// Mode is "report" (plan only) or "apply" (remove eligible directories).
	Mode string `yaml:"mode"`
	// Roots are tmpfs directories whose top-level directories are inspected.
	// A root on any other file system is skipped.
	Roots []string `yaml:"roots"`
	// IdleAfter is how long the newest change in a tree must be past (at
	// least 24h, R-C856).
	IdleAfter string `yaml:"idle_after"`
	// MaxRootsPerCycle bounds the directories inspected per root per cycle
	// (0 means no bound).
	MaxRootsPerCycle int `yaml:"max_roots_per_cycle"`
	// UninspectableOKComms are process names of this user whose fd tables may
	// be unreadable without making the activity inventory incomplete.
	UninspectableOKComms []string `yaml:"uninspectable_ok_comms"`
}

// Validate checks the shm_scratch section. It is called by LoadConfig when
// the plugin is enabled, so a malformed policy refuses to load.
func (c ShmScratchConfig) Validate() error {
	switch c.Mode {
	case ShmScratchModeReport, ShmScratchModeApply:
	default:
		return fmt.Errorf("shm_scratch.mode must be %q or %q, got %q", ShmScratchModeReport, ShmScratchModeApply, c.Mode)
	}
	if len(c.Roots) == 0 {
		return fmt.Errorf("shm_scratch.roots must name at least one root")
	}
	for _, root := range c.Roots {
		if !filepath.IsAbs(root) || filepath.Clean(root) == "/" {
			return fmt.Errorf("shm_scratch root %q must be an absolute directory other than /", root)
		}
	}
	idle, err := ParseDuration(c.IdleAfter)
	if err != nil {
		return fmt.Errorf("shm_scratch.idle_after: %w", err)
	}
	if idle < ShmScratchMinIdleAfter {
		return fmt.Errorf("shm_scratch.idle_after %s is below the R-C856 floor %s", idle, ShmScratchMinIdleAfter)
	}
	if c.MaxRootsPerCycle < 0 {
		return fmt.Errorf("shm_scratch.max_roots_per_cycle must not be negative")
	}
	return nil
}

// Stale home tree reaper modes.
const (
	// HomeLanesModeReport plans only and removes nothing.
	HomeLanesModeReport = "report"
	// HomeLanesModeApply removes eligible trees at moderate level or higher.
	HomeLanesModeApply = "apply"
)

// The A-082 idle floors. A shorter window refuses to load.
const (
	HomeLanesMinCacheIdleAfter  = 72 * time.Hour
	HomeLanesMinHermesIdleAfter = 24 * time.Hour
	// HomeLanesMinStaleWorkIdleAfter is the floor for stale_work_idle_after
	// (TIN-8526). The operator ruled 14 days for ~/build.
	HomeLanesMinStaleWorkIdleAfter = 7 * 24 * time.Hour
)

// HomeLanesConfig configures the stale home tree reaper (lab A-082, TIN-5770).
// Direct children of cache_root that match cache_lane_globs, and of
// hermes_installs_root whose recorded checkout is gone, are removed in apply
// mode once idle, unheld and free of file locks. A root left empty is not
// inspected.
type HomeLanesConfig struct {
	// Mode is "report" (plan only) or "apply" (remove eligible trees).
	Mode string `yaml:"mode"`
	// CacheRoot is the directory whose direct children are lane candidates.
	CacheRoot string `yaml:"cache_root"`
	// CacheLaneGlobs is the allowlist of lane names. A name no glob matches is
	// a tool's cache and is never a candidate. Empty inspects no lanes.
	CacheLaneGlobs []string `yaml:"cache_lane_globs"`
	// CacheIdleAfter is how long the newest use in a lane must be past (at
	// least 72h).
	CacheIdleAfter string `yaml:"cache_idle_after"`
	// HermesInstallsRoot is the directory of per-checkout Hermes dependency
	// state.
	HermesInstallsRoot string `yaml:"hermes_installs_root"`
	// HermesCheckoutRoots are the directories a recorded checkout must sit
	// under for its absence to prove deletion. Each must exist.
	HermesCheckoutRoots []string `yaml:"hermes_checkout_roots"`
	// HermesIdleAfter is how long the newest use in an orphaned install must
	// be past (at least 24h).
	HermesIdleAfter string `yaml:"hermes_idle_after"`
	// StaleWorkRoots are directories of work trees, such as ~/build, whose
	// direct entries are removed once stale (TIN-8526). An entry is stale when
	// no file under it was modified within StaleWorkIdleAfter. A Git checkout
	// anywhere inside with uncommitted changes, a stash, linked work trees or
	// commits missing from every remote-tracking ref keeps the entry. Empty
	// inspects none.
	StaleWorkRoots []string `yaml:"stale_work_roots"`
	// StaleWorkIdleAfter is how long the newest modification in a stale work
	// entry must be past (at least 7d).
	StaleWorkIdleAfter string `yaml:"stale_work_idle_after"`
	// FreeTargetGB is the free space, in GiB, at which the plugin stops
	// removing on a root's mount for the cycle. 0 sets no target, and every
	// eligible tree up to max_removals_per_cycle goes.
	FreeTargetGB int `yaml:"free_target_gb"`
	// MaxRemovalsPerCycle bounds the trees one cycle removes.
	MaxRemovalsPerCycle int `yaml:"max_removals_per_cycle"`
	// UninspectableOKComms are process names of this user whose fd tables may
	// be unreadable without making the activity inventory incomplete.
	UninspectableOKComms []string `yaml:"uninspectable_ok_comms"`
	// UninspectableOKUnits are systemd user units (the last segment of
	// /proc/<pid>/cgroup under this user's manager, matched exactly, as
	// dev_artifacts.temp_uninspectable_ok_units) whose processes may be
	// unreadable without making the activity inventory incomplete. Each entry
	// asserts that the unit holds nothing under these roots: the daemon
	// cannot check it. It is separate from the temp list because a unit that
	// holds nothing in a temp root may still work in ~/build. Empty by
	// default. Linux only (TIN-8526).
	UninspectableOKUnits []string `yaml:"uninspectable_ok_units"`
}

// Validate checks the home_lanes section. It is called by LoadConfig when the
// plugin is enabled, so a malformed policy refuses to load.
func (c HomeLanesConfig) Validate() error {
	switch c.Mode {
	case HomeLanesModeReport, HomeLanesModeApply:
	default:
		return fmt.Errorf("home_lanes.mode must be %q or %q, got %q", HomeLanesModeReport, HomeLanesModeApply, c.Mode)
	}
	for _, glob := range c.CacheLaneGlobs {
		if _, err := filepath.Match(glob, "x"); err != nil {
			return fmt.Errorf("home_lanes.cache_lane_globs: bad glob %q: %w", glob, err)
		}
		if strings.Trim(glob, "*?") == "" {
			return fmt.Errorf("home_lanes.cache_lane_globs: %q would match every cache", glob)
		}
	}
	cacheIdle, err := ParseDuration(c.CacheIdleAfter)
	if err != nil {
		return fmt.Errorf("home_lanes.cache_idle_after: %w", err)
	}
	if cacheIdle < HomeLanesMinCacheIdleAfter {
		return fmt.Errorf("home_lanes.cache_idle_after %s is below the A-082 floor %s", cacheIdle, HomeLanesMinCacheIdleAfter)
	}
	hermesIdle, err := ParseDuration(c.HermesIdleAfter)
	if err != nil {
		return fmt.Errorf("home_lanes.hermes_idle_after: %w", err)
	}
	if hermesIdle < HomeLanesMinHermesIdleAfter {
		return fmt.Errorf("home_lanes.hermes_idle_after %s is below the A-082 floor %s", hermesIdle, HomeLanesMinHermesIdleAfter)
	}
	if c.HermesInstallsRoot != "" && len(c.HermesCheckoutRoots) == 0 {
		return fmt.Errorf("home_lanes.hermes_checkout_roots must name a root when hermes_installs_root is set")
	}
	for _, root := range c.HermesCheckoutRoots {
		if !strings.HasPrefix(root, "~") && !filepath.IsAbs(root) {
			return fmt.Errorf("home_lanes.hermes_checkout_roots: %q must be absolute or start with ~", root)
		}
	}
	if len(c.StaleWorkRoots) > 0 || c.StaleWorkIdleAfter != "" {
		staleIdle, err := ParseDuration(c.StaleWorkIdleAfter)
		if err != nil {
			return fmt.Errorf("home_lanes.stale_work_idle_after: %w", err)
		}
		if staleIdle < HomeLanesMinStaleWorkIdleAfter {
			return fmt.Errorf("home_lanes.stale_work_idle_after %s is below the floor %s", staleIdle, HomeLanesMinStaleWorkIdleAfter)
		}
	}
	home, _ := os.UserHomeDir()
	for _, root := range c.StaleWorkRoots {
		if err := validateStaleWorkRoot(root, home); err != nil {
			return err
		}
	}
	if c.FreeTargetGB < 0 {
		return fmt.Errorf("home_lanes.free_target_gb must not be negative")
	}
	if c.MaxRemovalsPerCycle < 1 {
		return fmt.Errorf("home_lanes.max_removals_per_cycle must be at least 1")
	}
	return nil
}

// validateStaleWorkRoot refuses a root whose entries would include the home
// directory or the filesystem root, since every entry of a stale work root
// without a Git checkout is removable.
func validateStaleWorkRoot(root, home string) error {
	expanded := root
	switch {
	case root == "~":
		expanded = home
	case strings.HasPrefix(root, "~/"):
		if home == "" {
			return fmt.Errorf("home_lanes.stale_work_roots: %q needs a home directory", root)
		}
		expanded = filepath.Join(home, root[2:])
	case !filepath.IsAbs(root):
		return fmt.Errorf("home_lanes.stale_work_roots: %q must be absolute or start with ~/", root)
	}
	expanded = filepath.Clean(expanded)
	if expanded == "/" || filepath.Dir(expanded) == "/" {
		return fmt.Errorf("home_lanes.stale_work_roots: %q is too close to /", root)
	}
	if home != "" {
		h := filepath.Clean(home)
		if expanded == h || strings.HasPrefix(h, expanded+"/") {
			return fmt.Errorf("home_lanes.stale_work_roots: %q holds the home directory", root)
		}
	}
	return nil
}

// AgentSessionConfig extends the compiled-in TIN-5268 agent-session deny set.
type AgentSessionConfig struct {
	// ExtraPaths are absolute paths or one-element globs added to the deny set
	// (for example the physical stores a host links ~/.codex to).
	ExtraPaths []string `yaml:"extra_paths"`
	// BazelBaseCarveouts are absolute globs under a denied tree whose
	// structural Bazel output bases bazel_bases alone may remove (the oauth-mux
	// output roots under CODEX_HOME, R-C620). Nothing else under them is ever
	// touched, and no other plugin honours them.
	BazelBaseCarveouts []string `yaml:"bazel_base_carveouts"`
	// KeepSandboxPackageLinks keeps a tree with an npm package's own .claude
	// in a Bazel sandbox, as 0.5.5 did. Without it such a folder of links is no
	// session data (0.5.6). For a host that may not remove such trees yet.
	KeepSandboxPackageLinks bool `yaml:"keep_sandbox_package_links"`
}

// ValidatePruneByUse checks podman.prune_by_use. A value other than off,
// report or apply refuses to load rather than guessing. An empty value is
// off.
func (c PodmanConfig) ValidatePruneByUse() error {
	switch strings.ToLower(strings.TrimSpace(c.PruneByUse)) {
	case "", "off", "report", "apply":
		return nil
	default:
		return fmt.Errorf("podman.prune_by_use %q: want off, report or apply", c.PruneByUse)
	}
}

// ParseDuration parses Go durations plus a trailing "d" for days.
func ParseDuration(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if strings.HasSuffix(value, "d") {
		days, err := strconv.ParseFloat(strings.TrimSuffix(value, "d"), 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q", value)
		}
		return time.Duration(days * float64(24*time.Hour)), nil
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q", value)
	}
	return d, nil
}

// Validate checks the bazel_bases section. It is called by LoadConfig when
// the plugin is enabled, so a malformed policy refuses to load rather than
// reaping on a guess.
func (c BazelBasesConfig) Validate() error {
	switch c.Mode {
	case BazelBasesModeReport, BazelBasesModeApply:
	default:
		return fmt.Errorf("bazel_bases.mode must be %q or %q, got %q", BazelBasesModeReport, BazelBasesModeApply, c.Mode)
	}
	if len(c.Roots) == 0 {
		return fmt.Errorf("bazel_bases.roots must name at least one root")
	}
	idle, err := ParseDuration(c.IdleAfter)
	if err != nil {
		return fmt.Errorf("bazel_bases.idle_after: %w", err)
	}
	if idle < BazelBasesMinIdleAfter {
		return fmt.Errorf("bazel_bases.idle_after %s is below the R-C645 floor %s", idle, BazelBasesMinIdleAfter)
	}
	pidle, err := ParseDuration(c.PressureIdleAfter)
	if err != nil {
		return fmt.Errorf("bazel_bases.pressure_idle_after: %w", err)
	}
	if pidle < BazelBasesMinPressureIdleAfter || pidle > idle {
		return fmt.Errorf("bazel_bases.pressure_idle_after %s must be between %s (R-C645) and idle_after %s", pidle, BazelBasesMinPressureIdleAfter, idle)
	}
	bidle, err := ParseDuration(c.BasesOnlyIdleAfter)
	if err != nil {
		return fmt.Errorf("bazel_bases.bases_only_idle_after: %w", err)
	}
	if bidle < idle {
		return fmt.Errorf("bazel_bases.bases_only_idle_after %s must not be shorter than idle_after %s", bidle, idle)
	}
	if c.PressureStopPercent <= 0 || c.PressureStartPercent <= c.PressureStopPercent || c.PressureStartPercent > 100 {
		return fmt.Errorf("bazel_bases needs 0 < pressure_stop_percent (%d) < pressure_start_percent (%d) <= 100", c.PressureStopPercent, c.PressureStartPercent)
	}
	roots := map[string]bool{}
	for _, r := range c.Roots {
		roots[filepath.Clean(r)] = true
	}
	for _, rp := range c.RootPressure {
		if !roots[filepath.Clean(rp.Root)] {
			return fmt.Errorf("bazel_bases.root_pressure root %q is not one of bazel_bases.roots", rp.Root)
		}
		if rp.StopPercent <= 0 || rp.StartPercent <= rp.StopPercent || rp.StartPercent > 100 {
			return fmt.Errorf("bazel_bases.root_pressure %s needs 0 < stop_percent (%d) < start_percent (%d) <= 100", rp.Root, rp.StopPercent, rp.StartPercent)
		}
	}
	for _, sp := range c.SkipPaths {
		if !filepath.IsAbs(sp) && !strings.HasPrefix(sp, "~/") {
			return fmt.Errorf("bazel_bases.skip_paths entry %q must be absolute or start with ~/", sp)
		}
		for r := range roots {
			if filepath.Clean(sp) == r {
				return fmt.Errorf("bazel_bases.skip_paths entry %q is a root; drop the root instead", sp)
			}
		}
	}
	if c.EarlyWalkMinYieldMB < 0 {
		return fmt.Errorf("bazel_bases.early_walk_min_yield_mb must not be negative, got %d", c.EarlyWalkMinYieldMB)
	}
	if c.EarlyWalkMaxDutyPercent < 0 || c.EarlyWalkMaxDutyPercent > 100 {
		return fmt.Errorf("bazel_bases.early_walk_max_duty_percent must be 0-100, got %d", c.EarlyWalkMaxDutyPercent)
	}
	hasGit := false
	for _, name := range c.SkipDirNames {
		if name == ".git" {
			hasGit = true
		}
	}
	if !hasGit {
		return fmt.Errorf("bazel_bases.skip_dir_names must name .git")
	}
	if _, err := ParseDuration(c.DiscoveryInterval); err != nil {
		return fmt.Errorf("bazel_bases.discovery_interval: %w", err)
	}
	for kind, override := range c.Kinds {
		if override.IdleAfter != "" {
			d, err := ParseDuration(override.IdleAfter)
			if err != nil || d < BazelBasesMinIdleAfter {
				return fmt.Errorf("bazel_bases.kinds.%s.idle_after must be a duration of at least %s", kind, BazelBasesMinIdleAfter)
			}
		}
		if override.PressureIdleAfter != "" {
			d, err := ParseDuration(override.PressureIdleAfter)
			if err != nil || d < BazelBasesMinPressureIdleAfter {
				return fmt.Errorf("bazel_bases.kinds.%s.pressure_idle_after must be a duration of at least %s", kind, BazelBasesMinPressureIdleAfter)
			}
		}
	}
	for _, root := range c.Roots {
		if !filepath.IsAbs(expandConfigHome(root)) {
			return fmt.Errorf("bazel_bases root %q must be absolute", root)
		}
		for _, held := range c.HeldPaths {
			if pathWithin(expandConfigHome(root), expandConfigHome(held)) {
				return fmt.Errorf("bazel_bases root %s lies inside held path %s (R-C606)", root, held)
			}
		}
	}
	for _, b := range c.BasesOnlyRoots {
		b = expandConfigHome(b)
		inside := false
		for _, root := range c.Roots {
			root = expandConfigHome(root)
			if pathWithin(b, root) && filepath.Clean(b) != filepath.Clean(root) {
				inside = true
			}
		}
		if !inside {
			return fmt.Errorf("bazel_bases bases-only root %s is not strictly inside a root (R-C632)", b)
		}
		for _, held := range c.HeldPaths {
			held = expandConfigHome(held)
			if pathWithin(b, held) || pathWithin(held, b) {
				return fmt.Errorf("bazel_bases bases-only root %s overlaps held path %s (R-C606, R-C632)", b, held)
			}
		}
	}
	return nil
}

func expandConfigHome(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(path, "~"))
		}
	}
	return path
}

func pathWithin(path, parent string) bool {
	path = filepath.Clean(path)
	parent = filepath.Clean(parent)
	if path == parent || parent == "/" {
		return true
	}
	return strings.HasPrefix(path, parent+string(filepath.Separator))
}

// NixConfig holds Nix store and profile generation cleanup settings.
type NixConfig struct {
	// MinUserGenerations preserves at least this many user profile generations.
	MinUserGenerations int `yaml:"min_user_generations"`
	// MinHomeManagerGenerations preserves at least this many Home Manager generations.
	MinHomeManagerGenerations int `yaml:"min_home_manager_generations"`
	// MinSystemGenerations preserves at least this many system/darwin generations when visible.
	MinSystemGenerations int `yaml:"min_system_generations"`
	// MaxUserGenerations caps retained user profile generations when greater than zero.
	MaxUserGenerations int `yaml:"max_user_generations"`
	// MaxHomeManagerGenerations caps retained Home Manager generations when greater than zero.
	MaxHomeManagerGenerations int `yaml:"max_home_manager_generations"`
	// HostMeasurePath is the filesystem path used for plugin-isolated host free-space deltas.
	HostMeasurePath string `yaml:"host_measure_path"`
	// DeleteGenerationsOlderThan is the normal generation age policy.
	DeleteGenerationsOlderThan string `yaml:"delete_generations_older_than"`
	// CriticalDeleteGenerationsOlderThan is the critical-level generation age policy.
	CriticalDeleteGenerationsOlderThan string `yaml:"critical_delete_generations_older_than"`
	// DeleteHomeManagerGenerations enables home-manager remove-generations for selected generations.
	DeleteHomeManagerGenerations bool `yaml:"delete_home_manager_generations"`
	// HomeManagerDeleteGenerationsOlderThan is the normal Home Manager generation age policy.
	HomeManagerDeleteGenerationsOlderThan string `yaml:"home_manager_delete_generations_older_than"`
	// HomeManagerCriticalDeleteGenerationsOlderThan is the critical-level Home Manager generation age policy.
	HomeManagerCriticalDeleteGenerationsOlderThan string `yaml:"home_manager_critical_delete_generations_older_than"`
	// AllowStoreOptimize enables nix-store --optimize at critical level.
	AllowStoreOptimize bool `yaml:"allow_store_optimize"`
	// SkipWhenDaemonBusy skips Nix cleanup when active Nix work is detected.
	SkipWhenDaemonBusy bool `yaml:"skip_when_daemon_busy"`
	// DaemonBusyBackoff is the operator-facing backoff after busy detection.
	DaemonBusyBackoff string `yaml:"daemon_busy_backoff"`
	// MaxBusyDeferrals bounds how many consecutive due passes active Nix
	// work or a failed process inspection may defer before a pass runs
	// anyway, still behind the hook-path pins and the serialization lock (0
	// disables this bound).
	MaxBusyDeferrals int `yaml:"max_busy_deferrals"`
	// MaxBusyDeferralDuration bounds how long active Nix work may defer due
	// passes, from the first deferral, before a pass runs anyway (empty or
	// "0" disables this bound). Either bound releases the pass.
	MaxBusyDeferralDuration string `yaml:"max_busy_deferral_duration"`
	// CriticalMaxBusyDeferrals is a lower max_busy_deferrals for a pass at
	// critical level: once that many consecutive due passes have been
	// deferred, a critical pass runs anyway behind the same pins and lock.
	// 0 (the default) leaves critical passes under max_busy_deferrals and
	// max_busy_deferral_duration only.
	CriticalMaxBusyDeferrals int `yaml:"critical_max_busy_deferrals"`
	// CriticalMaxFreedPerPass replaces max_freed_per_pass for a pass at
	// critical level (same syntax). Empty uses max_freed_per_pass.
	CriticalMaxFreedPerPass string `yaml:"critical_max_freed_per_pass"`
	// PinExpiryRoots are the lane directories whose named GC-root symlinks
	// (nix build -o links, gcroots entries) expire. Entries are directories
	// or globs, with ~ expanded. Empty turns expiry off.
	PinExpiryRoots []string `yaml:"pin_expiry_roots"`
	// PinExpiryAfter is how old a link's own mtime must be before it expires
	// (default 14d).
	PinExpiryAfter string `yaml:"pin_expiry_after"`
	// PinExpiryMaxDepth bounds the walk below each root (default 6).
	PinExpiryMaxDepth int `yaml:"pin_expiry_max_depth"`
	// PinExpiryMaxPerPass bounds removals in one pass (default 500).
	PinExpiryMaxPerPass int `yaml:"pin_expiry_max_per_pass"`
	// PinExpiryReceiptFile receives one JSON line per removed link (default
	// ~/.local/state/tinyland-cleanup/pin-expiry-receipts.jsonl).
	PinExpiryReceiptFile string `yaml:"pin_expiry_receipt_file"`
	// PinExpiryStateFile records, per link, when its target was last seen in
	// use, so a link used within pin_expiry_after is spared (default
	// ~/.local/state/tinyland-cleanup/pin-expiry-state.json). An unreadable
	// state file stops removals.
	PinExpiryStateFile string `yaml:"pin_expiry_state_file"`
	// PinExpiryLsof is the lsof binary for the in-use check. Empty uses
	// bazel_bases.lsof, then on Darwin the lsof on PATH. Required on Darwin,
	// where it is the open-file inventory; a second witness on Linux.
	PinExpiryLsof string `yaml:"pin_expiry_lsof"`
	// PinExpiryUninspectableOKComms are process names of this user whose fd
	// tables may be unreadable without making the in-use inventory
	// incomplete. Each entry asserts that the process holds no lane pin's
	// store path. Empty by default.
	PinExpiryUninspectableOKComms []string `yaml:"pin_expiry_uninspectable_ok_comms"`
	// PinExpiryUninspectableOKUnits are systemd user units (the last segment
	// of /proc/<pid>/cgroup) with the same assertion. Linux only. Empty by
	// default.
	PinExpiryUninspectableOKUnits []string `yaml:"pin_expiry_uninspectable_ok_units"`
	// MaxGCDuration bounds nix-collect-garbage and related Nix commands.
	MaxGCDuration string `yaml:"max_gc_duration"`
	// RootAttributionLimit limits visible GC root targets in low-reclaim dry-runs.
	RootAttributionLimit int `yaml:"root_attribution_limit"`
	// ReapStaleGCRoots lists stale indirect GC roots the daemon user owns
	// before each Nix GC pass: nix-direnv roots (.direnv/flake-profile-*,
	// .direnv/flake-inputs/*) of a checkout not loaded within
	// direnv_gc_root_stale_after or no longer a git checkout, and store
	// out-links under temp_gc_root_paths older than temp_gc_root_stale_after.
	// Stale roots are listed in gc_root_candidates_file for a root job to
	// unregister (auto entry only); the out-link itself is never touched.
	// Roots under a "gcroots" or "profiles" path component are never touched.
	ReapStaleGCRoots bool `yaml:"reap_stale_gc_roots"`
	// DirenvGCRootStaleAfter is how long a checkout's nix-direnv roots may go
	// unloaded before they are listed (default 7d).
	DirenvGCRootStaleAfter string `yaml:"direnv_gc_root_stale_after"`
	// TempGCRootStaleAfter is how old a temporary out-link may be before it is
	// listed (default 72h).
	TempGCRootStaleAfter string `yaml:"temp_gc_root_stale_after"`
	// TempGCRootPaths are the directories under which an out-link counts as
	// temporary. Empty means dev_artifacts.temp_scan_paths.
	TempGCRootPaths []string `yaml:"temp_gc_root_paths"`
	// GCRootCandidatesFile is the user-owned file the reaper writes its stale
	// roots to, one "<auto entry name>\t<out-link>" line each, for a root job
	// on the host to re-check and unregister. The reaper holds no privilege
	// and never deletes the out-link. Empty means report only.
	GCRootCandidatesFile string `yaml:"gc_root_candidates_file"`
	// AgentTreePrefixes name the top-level entries of a temp root that are
	// agent-session trees (TIN-5268). A stale out-link inside one is listed
	// only after AgentTreeIdleAfter and while no live process of the daemon
	// user has its working directory inside the tree.
	AgentTreePrefixes []string `yaml:"agent_tree_prefixes"`
	// AgentTreeIdleAfter is the idle age an agent-session out-link needs
	// before it is listed (default 7d, the R-C316 idle rule).
	AgentTreeIdleAfter string `yaml:"agent_tree_idle_after"`
	// PeriodicGCInterval runs a plain Nix GC at least this often whatever the
	// disk pressure (empty or 0 disables it). Pressure still triggers GC.
	PeriodicGCInterval string `yaml:"periodic_gc_interval"`
	// MinGCInterval is the least time between two Nix GC passes, applied
	// even at critical (default 30m).
	MinGCInterval string `yaml:"min_gc_interval"`
	// MaxFreedPerPass bounds one Nix GC pass (nix-collect-garbage
	// --max-freed): bytes, or a number with a binary K/M/G/T suffix. The next
	// pass continues after MinGCInterval. Empty or "0" is unbounded; an
	// invalid value uses the 50G default.
	MaxFreedPerPass string `yaml:"max_freed_per_pass"`
	// GCStateFile records the last Nix GC pass for the two intervals above,
	// so they survive a daemon restart. Empty keeps it in memory only.
	GCStateFile string `yaml:"gc_state_file"`
	// HookPinFiles are config files (Claude settings.json, Codex config)
	// whose /nix/store references a running session may still execute.
	// Before each GC every referenced path is rooted under HookPinDir, and a
	// path is released only once no session in HookPinSessionComms that
	// started while it was referenced is still alive.
	HookPinFiles []string `yaml:"hook_pin_files"`
	// HookPinDir holds those roots. It must have a "gcroots" path component,
	// so the stale-root reaper never lists them.
	HookPinDir string `yaml:"hook_pin_dir"`
	// HookPinSessionComms are the session process names (argv[0] or the
	// script argv[1] basename) whose start times hold pins.
	HookPinSessionComms []string `yaml:"hook_pin_session_comms"`
	// HookPinRequired refuses every Nix GC pass whose hook pins could not be
	// established.
	HookPinRequired bool `yaml:"hook_pin_required"`
	// GCLockFile serializes Nix GC with the host's other store collectors.
	// Before a pass the plugin takes a non-blocking flock(2) on this file
	// (created 0600 if absent, in a 0700 directory; it must be a regular file
	// the daemon user owns that no one else can read or write) and holds it
	// until the pass ends. While another process holds it the pass is
	// deferred to a later poll. Empty disables it.
	GCLockFile string `yaml:"gc_lock_file"`
	// GCDeferPaths defer a Nix GC pass while any of them exists: the mkdir
	// locks and markers of switches, deliveries or other collectors. They are
	// checked before the pass and again just before nix-collect-garbage.
	// Nothing is created or removed.
	GCDeferPaths []string `yaml:"gc_defer_paths"`
}

// ICloudConfig holds iCloud-specific cleanup settings (Darwin).
type ICloudConfig struct {
	// EvictAfterDays - only evict files not accessed for this many days
	EvictAfterDays int `yaml:"evict_after_days"`
	// ExcludePaths - paths within iCloud Drive to never evict
	ExcludePaths []string `yaml:"exclude_paths"`
	// MinFileSizeMB - only evict files larger than this (MB)
	MinFileSizeMB int `yaml:"min_file_size_mb"`
}

// DevArtifactsConfig holds development artifact cleanup settings.
type DevArtifactsConfig struct {
	// ScanPaths is the list of directories to scan for dev artifacts
	ScanPaths []string `yaml:"scan_paths"`
	// ScanMaxDuration bounds filesystem walking for incident dry-runs
	ScanMaxDuration string `yaml:"scan_max_duration"`
	// ScanMaxEntries bounds recursive filesystem entries visited per dev-artifact scan
	ScanMaxEntries int `yaml:"scan_max_entries"`
	// WorkspaceScanMaxRoots bounds top-level workspace roots visited per artifact family per cycle.
	WorkspaceScanMaxRoots int `yaml:"workspace_scan_max_roots"`
	// TempArtifacts enables review-only reporting for large top-level temp artifacts
	TempArtifacts bool `yaml:"temp_artifacts"`
	// TempRootCleanup reaps only released, same-user roots with explicit custody receipts.
	TempRootCleanup bool `yaml:"temp_root_cleanup"`
	// TempScanPaths are top-level temporary directories scanned for large generated artifacts
	TempScanPaths []string `yaml:"temp_scan_paths"`
	// TempScanMaxRoots bounds top-level temp roots inspected per temp scan
	// path per cycle. Roots are taken oldest first, so a path with more roots
	// than this reclaims its oldest stale roots and the rest wait for a later
	// cycle; the path is never skipped as a whole.
	TempScanMaxRoots int `yaml:"temp_scan_max_roots"`
	// TempUninspectableOKComms are command names (/proc/<pid>/stat comm) of
	// this user's processes whose cwd or open files may be unreadable without
	// making the temp lane's activity inventory incomplete. Any other owned
	// process that cannot be read still protects every temp root. A zombie is
	// ignored once all its threads have ended. The rule for the systemd and
	// tailscaled names is that of bazel_bases.uninspectable_ok_comms. Linux
	// only: Darwin uses lsof, which has no such gap.
	TempUninspectableOKComms []string `yaml:"temp_uninspectable_ok_comms"`
	// TempUninspectableOKUnits are systemd user units (the last segment of
	// /proc/<pid>/cgroup under this user's manager, such as
	// "app.slice/foo.service" -> "foo.service") whose processes may be
	// unreadable without making the temp lane's activity inventory
	// incomplete. Each entry asserts that the unit holds nothing in a temp
	// root: the daemon cannot check it. Empty by default. Linux only.
	TempUninspectableOKUnits []string `yaml:"temp_uninspectable_ok_units"`
	// TempActivityProbeTimeout bounds one temp-lane process inventory (Go
	// duration, default 10s). An inventory that runs out of time preserves
	// every temp root that cycle.
	TempActivityProbeTimeout string `yaml:"temp_activity_probe_timeout"`
	// TempArtifactMinMB is the minimum physical size for review-only temporary artifact targets
	TempArtifactMinMB int `yaml:"temp_artifact_min_mb"`
	// TempArtifactStaleAfter is the age after which temp artifacts become review candidates
	TempArtifactStaleAfter string `yaml:"temp_artifact_stale_after"`
	// HarnessScratch enables session-level cleanup of agent-harness scratch
	// containers (e.g. /private/tmp/claude-<uid>/<project>/<session-uuid>)
	// found under temp_scan_paths. Sessions are evaluated individually so a
	// huge container is never sized or protected as one opaque root.
	HarnessScratch bool `yaml:"harness_scratch"`
	// HarnessScratchDirPatterns are glob patterns matching top-level temp
	// entries treated as harness scratch containers.
	HarnessScratchDirPatterns []string `yaml:"harness_scratch_dir_patterns"`
	// HarnessScratchStaleAfter is the age after which an idle scratch session
	// becomes a deletion candidate. Deliberately its own knob (NOT
	// temp_artifact_stale_after, which gates review-only reporting) and
	// conservative by default: idle-but-open multi-day sessions are normal.
	HarnessScratchStaleAfter string `yaml:"harness_scratch_stale_after"`
	// NixTempRoots enables deletion of stale top-level nix-shell/nix-develop temp roots
	NixTempRoots bool `yaml:"nix_temp_roots"`
	// NixTempRootMinMB is the minimum physical size for stale Nix temp-root
	// deletion candidates. 0 sets no floor, so empty stale roots are reaped
	// too (they cost inodes); a negative value means the 1 MB default.
	NixTempRootMinMB int `yaml:"nix_temp_root_min_mb"`
	// NixTempRootStaleAfter is the age after which Nix temp roots become deletion candidates
	NixTempRootStaleAfter string `yaml:"nix_temp_root_stale_after"`
	// NixTempRootHolderMaxAge lets the final holder check before a Nix temp
	// root's removal reuse a process inventory that started at most this long
	// ago (Go duration). Empty or 0s takes a fresh inventory for every root,
	// as before. Each reuse widens the window in which a process can start
	// using a root after the check (TIN-8526).
	NixTempRootHolderMaxAge string `yaml:"nix_temp_root_holder_max_age"`
	// NixTempRootMakeWritable gives the owner write and search permission on
	// read-only directories inside a stale Nix temp root that passed its
	// final check, before removing it. Only directories this uid owns on the
	// root's device change; symlinks are never followed. Off by default: a
	// root with read-only directories is then not removed, as before. Linux
	// only (TIN-8526).
	NixTempRootMakeWritable bool `yaml:"nix_temp_root_make_writable"`
	// NodeModules enables node_modules cleanup
	NodeModules bool `yaml:"node_modules"`
	// PythonVenvs enables .venv cleanup
	PythonVenvs bool `yaml:"python_venvs"`
	// RustTargets enables Rust target/ cleanup
	RustTargets bool `yaml:"rust_targets"`
	// ZigArtifacts enables Zig .zig-cache/ and zig-out/ cleanup
	ZigArtifacts bool `yaml:"zig_artifacts"`
	// AgentWorktreeArtifacts enables cleanup of generated outputs inside agent worktree roots.
	AgentWorktreeArtifacts bool `yaml:"agent_worktree_artifacts"`
	// AgentWorktreeRootCleanup enables deletion of stale top-level agent worktree roots.
	AgentWorktreeRootCleanup bool `yaml:"agent_worktree_root_cleanup"`
	// AgentWorktreeRoots are top-level directories containing agent scratch worktrees.
	AgentWorktreeRoots []string `yaml:"agent_worktree_roots"`
	// AgentWorktreeStaleAfter is the age after which top-level agent worktrees are cleanup candidates.
	AgentWorktreeStaleAfter string `yaml:"agent_worktree_stale_after"`
	// AgentTranscriptCompression enables gzip compression for stale agent transcript JSONL files.
	AgentTranscriptCompression bool `yaml:"agent_transcript_compression"`
	// AgentTranscriptRoots are directories scanned recursively for agent transcript JSONL files.
	AgentTranscriptRoots []string `yaml:"agent_transcript_roots"`
	// AgentTranscriptCompressAfter is the age after which JSONL transcripts are compressed.
	AgentTranscriptCompressAfter string `yaml:"agent_transcript_compress_after"`
	// AgentTranscriptCodec is the compression codec used for new transcript
	// writes: "zstd" (default) or "gzip". The existing .jsonl.gz corpus stays
	// readable and recognized either way, and an already-archived transcript is
	// never re-encoded into the other codec.
	AgentTranscriptCodec string `yaml:"agent_transcript_codec"`
	// PnpmStore enables pnpm store prune for the rebuildable global package store.
	PnpmStore bool `yaml:"pnpm_store"`
	// GoBuildCache enables Go build cache cleanup
	GoBuildCache bool `yaml:"go_build_cache"`
	// HaskellCache enables .ghcup/cache and .cabal/store cleanup
	HaskellCache bool `yaml:"haskell_cache"`
	// LMStudioModels enables .lmstudio model cleanup (opt-in)
	LMStudioModels bool `yaml:"lmstudio_models"`
	// LargeLocalArtifacts enables review-only reporting for large disk images and VM bundles
	LargeLocalArtifacts bool `yaml:"large_local_artifacts"`
	// LargeLocalArtifactMinMB is the minimum physical size for review-only large local artifact targets
	LargeLocalArtifactMinMB int `yaml:"large_local_artifact_min_mb"`
	// ProtectPaths are paths that should never be cleaned
	ProtectPaths []string `yaml:"protect_paths"`
}

// DarwinDevCachesConfig holds macOS developer-cache budget settings.
type DarwinDevCachesConfig struct {
	// Enabled controls typed Darwin developer-cache planning.
	Enabled bool `yaml:"enabled"`
	// Enforce enables real deletion of eligible Darwin developer-cache targets.
	// Defaults false so the typed target surface remains review-only unless operators opt in.
	Enforce bool `yaml:"enforce"`
	// MaxTotalGB is the review budget across known Darwin developer caches.
	MaxTotalGB int `yaml:"max_total_gb"`
	// JetBrains controls JetBrains cache planning.
	JetBrains DarwinDevCacheToolConfig `yaml:"jetbrains"`
	// Playwright controls Playwright browser cache planning.
	Playwright DarwinDevCacheToolConfig `yaml:"playwright"`
	// Bazelisk controls Bazelisk download cache planning.
	Bazelisk DarwinDevCacheToolConfig `yaml:"bazelisk"`
	// Pip controls pip cache planning.
	Pip DarwinDevCacheToolConfig `yaml:"pip"`
	// NPM controls npm package cache planning.
	NPM DarwinDevCacheToolConfig `yaml:"npm"`
	// UV controls uv package cache planning.
	UV DarwinDevCacheToolConfig `yaml:"uv"`
	// Bun controls Bun cache planning.
	Bun DarwinDevCacheToolConfig `yaml:"bun"`
	// OpenCode controls opencode cache planning.
	OpenCode DarwinDevCacheToolConfig `yaml:"opencode"`
	// VSCode controls Visual Studio Code cache planning.
	VSCode DarwinDevCacheToolConfig `yaml:"vscode"`
	// Cursor controls Cursor cache planning.
	Cursor DarwinDevCacheToolConfig `yaml:"cursor"`
}

// DarwinDevCacheToolConfig holds per-tool cache budget settings.
type DarwinDevCacheToolConfig struct {
	// Enabled controls this cache family.
	Enabled bool `yaml:"enabled"`
	// MaxGB is the review budget for this cache family.
	MaxGB int `yaml:"max_gb,omitempty"`
	// StaleAfterDays is the age after which entries become cleanup candidates.
	StaleAfterDays int `yaml:"stale_after_days,omitempty"`
	// KeepLatest keeps this many newest entries when versioned.
	KeepLatest int `yaml:"keep_latest,omitempty"`
	// KeepLatestPerFamily keeps the newest entry for each detected browser/tool family.
	KeepLatestPerFamily bool `yaml:"keep_latest_per_family,omitempty"`
	// KeepActiveVersions preserves versions with active-use evidence.
	KeepActiveVersions bool `yaml:"keep_active_versions,omitempty"`
	// Paths are extra cache roots for a directory family (pip, npm, uv, bun,
	// opencode), for a host that relocated the cache, for example with
	// UV_CACHE_DIR or XDG_CACHE_HOME (TIN-5770). "~" and "{user}" are
	// expanded; each must be absolute and not "/". A listed root is trimmed
	// entry by entry: at moderate pressure or above, unheld top-level entries
	// go oldest first, stale entries first and then down to max_gb. A live
	// process with an open file, cwd or executable under an entry keeps it,
	// and the root is never removed in one piece. Empty (the default) keeps
	// the compiled paths and their whole-root rule unchanged.
	Paths []string `yaml:"paths,omitempty"`
}

// DarwinDevCachePathFamilies are the directory cache families whose paths key
// is read. The versioned and editor families keep their compiled layout.
var DarwinDevCachePathFamilies = []string{"pip", "npm", "uv", "bun", "opencode"}

// Validate checks the paths keys: only the directory families take one, and
// every entry is absolute (after "~") and not "/".
func (c DarwinDevCachesConfig) Validate() error {
	families := map[string]DarwinDevCacheToolConfig{
		"jetbrains": c.JetBrains, "playwright": c.Playwright, "bazelisk": c.Bazelisk,
		"vscode": c.VSCode, "cursor": c.Cursor,
		"pip": c.Pip, "npm": c.NPM, "uv": c.UV, "bun": c.Bun, "opencode": c.OpenCode,
	}
	allowed := map[string]bool{}
	for _, f := range DarwinDevCachePathFamilies {
		allowed[f] = true
	}
	for name, tool := range families {
		if len(tool.Paths) == 0 {
			continue
		}
		if !allowed[name] {
			return fmt.Errorf("darwin_dev_caches.%s.paths: only %s take a paths key", name, strings.Join(DarwinDevCachePathFamilies, ", "))
		}
		for _, p := range tool.Paths {
			if p == "" || (p[0] != '~' && (!filepath.IsAbs(p) || filepath.Clean(p) == "/")) {
				return fmt.Errorf("darwin_dev_caches.%s.paths: %q must be an absolute directory other than /", name, p)
			}
			if p == "~" || p == "~/" {
				return fmt.Errorf("darwin_dev_caches.%s.paths: %q is the home directory", name, p)
			}
		}
		if tool.MaxGB < 0 || tool.StaleAfterDays < 0 {
			return fmt.Errorf("darwin_dev_caches.%s: max_gb and stale_after_days must not be negative", name)
		}
	}
	return nil
}

// APFSConfig holds APFS snapshot cleanup settings (Darwin).
type APFSConfig struct {
	// ThinEnabled enables APFS snapshot thinning
	ThinEnabled bool `yaml:"thin_enabled"`
	// MaxThinGB is the maximum GB to request for thinning
	MaxThinGB int `yaml:"max_thin_gb"`
	// KeepRecentDays keeps snapshots newer than this many days
	KeepRecentDays int `yaml:"keep_recent_days"`
	// DeleteOSUpdates allows deleting pre-update snapshots at Critical level
	DeleteOSUpdates bool `yaml:"delete_os_updates"`
}

// NotifyConfig holds notification settings.
type NotifyConfig struct {
	// Enabled for notifications
	Enabled bool `yaml:"enabled"`
	// WebhookURL for Slack/Discord notifications
	WebhookURL string `yaml:"webhook_url"`
}

// DefaultConfig returns the default configuration.
func DefaultConfig() *Config {
	home, _ := os.UserHomeDir()
	logFile := filepath.Join(home, ".local", "log", "disk-cleanup.log")
	stateFile := filepath.Join(home, ".local", "state", "tinyland-cleanup", "state.json")

	defaultScanPaths := []string{
		filepath.Join(home, "git"),
		filepath.Join(home, "src"),
		filepath.Join(home, "projects"),
	}
	defaultTempScanPaths := []string{"/tmp"}
	if runtime.GOOS == "darwin" {
		defaultTempScanPaths = []string{"/private/tmp"}
	}
	bazeliskCache := filepath.Join(home, ".cache", "bazelisk")
	if runtime.GOOS == "darwin" {
		bazeliskCache = filepath.Join(home, "Library", "Caches", "bazelisk")
	}

	config := &Config{
		PollInterval: 60,
		Thresholds: Thresholds{
			Warning:    80,
			Moderate:   85,
			Aggressive: 90,
			Critical:   95,
		},
		InodeThresholds: Thresholds{
			Warning:    80,
			Moderate:   85,
			Aggressive: 90,
			Critical:   95,
		},
		TargetFree: 70,
		Policy: PolicyConfig{
			Cooldown:             "30m",
			CooldownBypassLevel:  "critical",
			MinimumFreeGB:        0,
			StateFile:            stateFile,
			InodeNoProgressLimit: 3,
			ByteNoProgressLimit:  3,
			ByteProgressMinMB:    256,
			ByteBackoffMax:       "30m",
			EmergencyFreeGB:      20,
			ZeroYieldLimit:       2,
			ZeroYieldBackoffBase: "30m",
			ZeroYieldBackoffMax:  "6h",
			// Operator ruling 2026-10-19 ("Quota pressure retries").
			ZeroYieldPressureMinInterval: "1h",
			LogRepeatWindow:              "1h",
		},
		LogFile: logFile,
		Enable: EnableFlags{
			Cache:            true,
			NixGC:            true,
			Docker:           true,
			Podman:           true,
			Lima:             runtime.GOOS == "darwin",
			Homebrew:         runtime.GOOS == "darwin",
			IOSSimulator:     runtime.GOOS == "darwin",
			ICloud:           runtime.GOOS == "darwin",
			Photos:           runtime.GOOS == "darwin",
			DevArtifacts:     true,
			Bazel:            true,
			APFSSnapshots:    runtime.GOOS == "darwin",
			ArchiveLifecycle: true,
			DebrisReport:     false,
		},
		DebrisReport: DebrisReportConfig{
			ScanPaths: append([]string{home, filepath.Join(home, "git")}, defaultTempScanPaths...),
			Patterns:  DefaultDebrisPatterns(),
			OlderThan: "24h",
			MaxDepth:  2,
		},
		Docker: DockerConfig{
			PruneImagesAge:           "24h",
			ProtectRunningContainers: true,
		},
		Podman: PodmanConfig{
			PruneImagesAge:                   "24h",
			ProtectRunningContainers:         true,
			PruneByUse:                       "off",
			MachineNames:                     []string{"podman-machine-default"},
			BuildKitPrune:                    true,
			BuildKitPruneKeepDuration:        "24h",
			BuildKitPruneKeepStorageMB:       8192,
			BuildKitPruneMinReclaimGB:        4,
			CriticalSystemPrune:              false,
			CleanInsideVM:                    true,
			TrimVMDisk:                       true,
			CompactMinReclaimGB:              8,
			CompactRequireNoActiveContainers: true,
			CompactKeepBackupUntilRestart:    true,
			CompactProviderAllowlist:         []string{"applehv", "libkrun", "qemu"},
		},
		Bazel: BazelConfig{
			Roots:                 defaultBazelRoots(home),
			WorkspaceRoots:        defaultScanPaths,
			BazeliskCache:         bazeliskCache,
			MaxTotalGB:            20,
			KeepRecentOutputBases: 5,
			StaleAfter:            "14d",
			CriticalStaleAfter:    "3d",
			ProtectWorkspaces: []string{
				filepath.Join(home, "git", "lab"),
				filepath.Join(home, "git", "GloriousFlywheel"),
			},
			AllowStopIdleServers:         true,
			AllowDeleteActiveOutputBases: false,
			ReapOrphanedOutputBases:      true,
			OrphanStaleAfter:             "7d",
			OrphanWorkspaceMountRoots:    defaultOrphanWorkspaceMountRoots(),
			DiskCacheMaxAge:              "14d",
			DiskCacheAgeDelete:           false,
			DiskCacheMaxEntries:          2000000,
			RepoContentsDedupe:           true,
			RepoContentsMinAge:           "72h",
			RepoContentsKeepRecent:       3,
		},
		Retention: DefaultRetentionConfig(home),
		HomeLanes: HomeLanesConfig{
			Mode:                HomeLanesModeReport,
			CacheRoot:           "~/.cache",
			CacheIdleAfter:      "7d",
			HermesIdleAfter:     "72h",
			StaleWorkIdleAfter:  "14d",
			MaxRemovalsPerCycle: 8,
			// The temp lane's reviewed list, as shm_scratch keeps it.
			UninspectableOKComms: []string{"tailscaled", "(sd-pam)", "sd-pam", "systemd"},
		},
		ShmScratch: ShmScratchConfig{
			Mode:             ShmScratchModeReport,
			Roots:            []string{"/dev/shm"},
			IdleAfter:        "24h",
			MaxRootsPerCycle: 256,
			// The temp lane's reviewed list: same-user processes the kernel
			// does not let this user inspect (the tailscaled SSH incubator,
			// the systemd user manager and its (sd-pam) helper). None of
			// them works inside /dev/shm. Each needs its proof as well.
			UninspectableOKComms: []string{"tailscaled", "(sd-pam)", "sd-pam", "systemd"},
		},
		BazelBases: BazelBasesConfig{
			Mode:                 BazelBasesModeReport,
			Roots:                defaultBazelRoots(home),
			SkipDirNames:         []string{".git", "node_modules"},
			SkipNameGlobs:        []string{"*backup*", "*transfer*", "*evidence*", "*-relocated", "*archive*", "*custody*", "held-*"},
			MaxDepth:             8,
			IdleAfter:            "12h",
			PressureIdleAfter:    "2h",
			BasesOnlyIdleAfter:   "48h",
			PressureStartPercent: 70,
			PressureStopPercent:  60,
			SiblingUserRoot:      "bazel-user-root",
			MaxSecondsPerCycle:   900,
			PressureMaxSeconds:   5400,
			DiscoveryInterval:    "30m",
			MaxDiscoverySeconds:  600,
			UninspectableOKComms: []string{"tailscaled", "(sd-pam)", "sd-pam"},
			LsofTimeoutSeconds:   120,
			ReceiptDir:           filepath.Join(home, ".local", "state", "tinyland-cleanup", "bazel-bases"),
		},
		Nix: NixConfig{
			MinUserGenerations:                            5,
			MinHomeManagerGenerations:                     5,
			MinSystemGenerations:                          3,
			MaxUserGenerations:                            0,
			MaxHomeManagerGenerations:                     0,
			HostMeasurePath:                               "/nix/store",
			DeleteGenerationsOlderThan:                    "14d",
			CriticalDeleteGenerationsOlderThan:            "3d",
			DeleteHomeManagerGenerations:                  false,
			HomeManagerDeleteGenerationsOlderThan:         "14d",
			HomeManagerCriticalDeleteGenerationsOlderThan: "3d",
			AllowStoreOptimize:                            false,
			SkipWhenDaemonBusy:                            true,
			DaemonBusyBackoff:                             "30m",
			MaxBusyDeferrals:                              72,
			MaxBusyDeferralDuration:                       "6h",
			MaxGCDuration:                                 "20m",
			RootAttributionLimit:                          20,
			ReapStaleGCRoots:                              false,
			DirenvGCRootStaleAfter:                        "7d",
			TempGCRootStaleAfter:                          "72h",
			AgentTreePrefixes:                             []string{"claude-*", "codex*", ".tmp*"},
			AgentTreeIdleAfter:                            "7d",
			MinGCInterval:                                 "30m",
			MaxFreedPerPass:                               "50G",
			HookPinDir:                                    filepath.Join(home, ".local", "state", "tinyland-cleanup", "gcroots", "hook-pins"),
			HookPinSessionComms:                           []string{"claude", "codex", "pi", "opencode"},
		},
		Lima: LimaConfig{
			VMNames: []string{"colima", "unified"},
		},
		ICloud: ICloudConfig{
			EvictAfterDays: 30,
			ExcludePaths:   []string{},
			MinFileSizeMB:  10,
		},
		DevArtifacts: DevArtifactsConfig{
			ScanPaths:              defaultScanPaths,
			ScanMaxDuration:        "30s",
			ScanMaxEntries:         250000,
			WorkspaceScanMaxRoots:  8,
			TempArtifacts:          true,
			TempScanPaths:          defaultTempScanPaths,
			TempScanMaxRoots:       128,
			TempArtifactMinMB:      256,
			TempArtifactStaleAfter: "6h",
			HarnessScratch:         true,
			HarnessScratchDirPatterns: []string{
				"claude-*",
			},
			HarnessScratchStaleAfter: "36h",
			NixTempRoots:             true,
			NixTempRootMinMB:         1,
			NixTempRootStaleAfter:    "24h",
			NodeModules:              true,
			PythonVenvs:              true,
			RustTargets:              true,
			ZigArtifacts:             true,
			AgentWorktreeArtifacts:   false,
			AgentWorktreeRootCleanup: false,
			AgentWorktreeRoots: []string{
				filepath.Join(home, ".claude", "worktrees"),
			},
			AgentWorktreeStaleAfter:      "14d",
			AgentTranscriptCompression:   false,
			AgentTranscriptRoots:         []string{filepath.Join(home, ".codex", "sessions")},
			AgentTranscriptCompressAfter: "14d",
			AgentTranscriptCodec:         "zstd",
			PnpmStore:                    false,
			GoBuildCache:                 true,
			HaskellCache:                 true,
			LMStudioModels:               false,
			LargeLocalArtifacts:          true,
			LargeLocalArtifactMinMB:      1024,
			ProtectPaths:                 []string{},
			// Same-user processes the kernel does not let this user inspect:
			// the tailscaled SSH incubator ("tailscaled be-child ssh"), the
			// systemd user manager and its (sd-pam) helper. None of them
			// works inside a temp root. Each needs its proof as well.
			TempUninspectableOKComms: []string{
				"tailscaled", "(sd-pam)", "sd-pam", "systemd",
			},
			TempActivityProbeTimeout: "10s",
		},
		DarwinDevCaches: DarwinDevCachesConfig{
			Enabled:    runtime.GOOS == "darwin",
			Enforce:    false,
			MaxTotalGB: 15,
			JetBrains: DarwinDevCacheToolConfig{
				Enabled:            true,
				MaxGB:              8,
				StaleAfterDays:     14,
				KeepActiveVersions: true,
			},
			Playwright: DarwinDevCacheToolConfig{
				Enabled:             true,
				KeepLatestPerFamily: true,
			},
			Bazelisk: DarwinDevCacheToolConfig{
				Enabled:    true,
				KeepLatest: 2,
			},
			Pip: DarwinDevCacheToolConfig{
				Enabled:        true,
				StaleAfterDays: 14,
			},
			NPM: DarwinDevCacheToolConfig{
				Enabled:        true,
				StaleAfterDays: 14,
			},
			UV: DarwinDevCacheToolConfig{
				Enabled:        true,
				StaleAfterDays: 14,
			},
			Bun: DarwinDevCacheToolConfig{
				Enabled:        true,
				StaleAfterDays: 14,
			},
			OpenCode: DarwinDevCacheToolConfig{
				Enabled:        true,
				StaleAfterDays: 14,
			},
			VSCode: DarwinDevCacheToolConfig{
				Enabled:            true,
				MaxGB:              4,
				StaleAfterDays:     14,
				KeepActiveVersions: true,
			},
			Cursor: DarwinDevCacheToolConfig{
				Enabled:            true,
				MaxGB:              4,
				StaleAfterDays:     14,
				KeepActiveVersions: true,
			},
		},
		APFS: APFSConfig{
			ThinEnabled:     true,
			MaxThinGB:       50,
			KeepRecentDays:  1,
			DeleteOSUpdates: true,
		},
		ArchiveLifecycle: ArchiveLifecycleConfig{
			DryRun:            false,
			RetireAfter:       "14d",
			MaxGroupsPerCycle: 32,
		},
		Notify: NotifyConfig{
			Enabled: false,
		},
	}

	// Platform-specific socket defaults
	if runtime.GOOS == "darwin" {
		config.Docker.Socket = filepath.Join(home, ".colima", "default", "docker.sock")
	} else {
		config.Docker.Socket = "/var/run/docker.sock"
	}

	return config
}

// DefaultDebrisPatterns returns the base-name globs the debris report plugin
// inventories by default. A trailing "/" restricts a pattern to directories.
func DefaultDebrisPatterns() []string {
	return []string{
		"*-20[0-9][0-9][01][0-9][0-3][0-9]*",
		".bulkload-*",
		"pre-boundary-*",
		"continuity-*",
		"rollback/",
		"*-carry/",
		".RECLAIM-PENDING-*",
	}
}

func defaultBazelRoots(home string) []string {
	roots := []string{filepath.Join(home, ".cache", "bazel")}
	if runtime.GOOS == "darwin" {
		if user := os.Getenv("USER"); user != "" {
			roots = append(roots,
				filepath.Join("/private", "var", "tmp", "_bazel_"+user),
				filepath.Join("/var", "tmp", "_bazel_"+user),
			)
		}
		roots = append(roots, "/private/tmp")
	}
	return roots
}

// defaultOrphanWorkspaceMountRoots returns the directories that only ever hold
// mount points. A DO_NOT_BUILD_HERE workspace whose nearest surviving ancestor
// is one of these is unreachable rather than deleted: an unmounted external
// volume must not make every workspace it hosted look orphaned.
func defaultOrphanWorkspaceMountRoots() []string {
	roots := []string{"/"}
	if runtime.GOOS == "darwin" {
		return append(roots, "/Volumes", "/System/Volumes", "/net", "/private/var/folders")
	}
	return append(roots, "/mnt", "/media", "/run/media", "/net", "/srv")
}

// LoadConfig loads configuration from a YAML file, merging with defaults.
func LoadConfig(path string) (*Config, error) {
	config := DefaultConfig()

	if path == "" {
		return config, nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return config, nil
		}
		return nil, err
	}

	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return config, nil
	}

	decoder := yaml.NewDecoder(bytes.NewReader(trimmed))
	decoder.KnownFields(true)
	if err := decoder.Decode(config); err != nil {
		return nil, err
	}
	if config.Enable.BazelBases {
		if err := config.BazelBases.Validate(); err != nil {
			return nil, err
		}
	}
	if config.Enable.ShmScratch {
		if err := config.ShmScratch.Validate(); err != nil {
			return nil, err
		}
	}
	if config.Enable.HomeLanes {
		if err := config.HomeLanes.Validate(); err != nil {
			return nil, err
		}
	}
	if config.Enable.Retention {
		if err := config.Retention.Validate(); err != nil {
			return nil, err
		}
	}
	if config.Enable.Cache {
		if err := config.DarwinDevCaches.Validate(); err != nil {
			return nil, err
		}
	}
	if config.Enable.Podman {
		if err := config.Podman.ValidatePruneByUse(); err != nil {
			return nil, err
		}
	}
	if config.Enable.Bazel {
		if err := config.Bazel.ValidateDiskCacheAge(); err != nil {
			return nil, err
		}
		if err := config.Bazel.ValidateRepoContents(); err != nil {
			return nil, err
		}
	}
	for _, mount := range config.MonitoredMounts {
		if err := mount.Validate(); err != nil {
			return nil, err
		}
	}

	return config, nil
}

// Validate checks a monitored mount's own thresholds: each one set is a
// percentage from 1 to 100, the byte ladder ascends (warning <= moderate <=
// aggressive <= critical, among those set), and target_used_percent is 1-99.
func (m MountConfig) Validate() error {
	name := m.Label
	if name == "" {
		name = m.Path
	}
	ladder := []struct {
		key   string
		value int
	}{
		{"threshold_warning", m.ThresholdWarning},
		{"threshold_moderate", m.ThresholdModerate},
		{"threshold_aggressive", m.ThresholdAggressive},
		{"threshold_critical", m.ThresholdCritical},
	}
	prevKey, prev := "", 0
	for _, step := range ladder {
		if step.value == 0 {
			continue
		}
		if step.value < 0 || step.value > 100 {
			return fmt.Errorf("monitored_mounts %s: %s %d is not a percentage from 1 to 100", name, step.key, step.value)
		}
		if step.value < prev {
			return fmt.Errorf("monitored_mounts %s: %s %d is below %s %d; the ladder must ascend", name, step.key, step.value, prevKey, prev)
		}
		prevKey, prev = step.key, step.value
	}
	if m.TargetUsedPercent < 0 || m.TargetUsedPercent >= 100 {
		return fmt.Errorf("monitored_mounts %s: target_used_percent %d is not from 1 to 99", name, m.TargetUsedPercent)
	}
	return nil
}

// SaveConfig saves configuration to a YAML file.
func SaveConfig(config *Config, path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}

	data, err := yaml.Marshal(config)
	if err != nil {
		return err
	}

	return os.WriteFile(path, data, 0644)
}
