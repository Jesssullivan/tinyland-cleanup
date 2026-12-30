# JSON report schema

`--output json` emits one `cycleReport` object per run. Fields marked optional
are omitted when empty. The source of truth is the `cycleReport`,
`mountReport`, and `pluginCycleReport` structs in `main.go`.

> **Effectiveness signal:** `host_free_delta_bytes` and `host_inodes_free_delta`
> are the truth for whether a cycle reclaimed space. Plugin byte estimates are
> supporting evidence and may differ (sparse images, copy-on-write filesystems).

## Top-level fields

### Context
- `timestamp` (string, RFC3339) — when the cycle started
- `dry_run` (bool) — plan only, no changes
- `forced_level` (bool) — `--level` was set
- `level` (string) — `none` | `warning` | `moderate` | `aggressive` | `critical`
- `monitor_path` (string) — primary path measured

### Byte state
- `host_free_before_bytes`, `host_free_after_bytes` (uint64)
- `host_free_delta_bytes` (int64) — net bytes freed this cycle
- `host_byte_level` (string, optional) — byte-driven level for the primary path
- `host_byte_level_after` (string, optional) — byte-driven level measured after cleanup
- `byte_no_progress_count` (int, optional) — consecutive cleanup cycles under byte pressure without `byte_progress_min_mb` of reclaim
- `byte_backoff` (bool, optional) — byte backoff engaged this cycle
- `byte_backoff_reason` (string, optional) — `no_progress` when engaged; `below_emergency_floor` when the limit was reached but free space is under the floor
- `byte_backoff_seconds` (int64, optional) — per-plugin interval applied while engaged; it doubles with each further ladder attempt that makes no progress, up to `byte_backoff_max`
- `emergency_free_bytes` (uint64, optional) — free-space floor below which byte backoff never engages
- `stalled_mounts` (array, optional): mounts at the critical level for at least `policy.stalled_alert_cycles` consecutive cycles while every plugin together reclaimed less than `policy.byte_progress_min_mb`. Each entry has `path`, `used_percent` and `cycles` (TIN-5770).
- `free_space_floors` (array, optional): every volume `retention.free_space_floor` reads, with `path`, `free_bytes`, `floor_bytes`, `below_floor`, `breached_since` (RFC3339, while below), `checks_below` (reads under the floor in this breach) and `checked_at`. The state file keeps the same records under `floors`, written when a breach starts, ends or is read again (TIN-5770).

### Inode state
- `host_inodes_total`, `host_inodes_free_before`, `host_inodes_free_after` (uint64, optional)
- `host_inodes_free_delta` (int64, optional) — net inodes freed
- `host_inodes_used_percent_before`, `host_inodes_used_percent_after` (float64, optional)
- `host_inode_level` (string, optional) — inode level for the primary path
- `max_inode_level` (string, optional) — highest inode level across all monitored mounts
- `inode_no_progress_count` (int, optional) — consecutive cycles with no inode relief
- `inode_backoff` (bool, optional) — inode circuit breaker engaged this cycle

### Target and policy
- `target_used_percent` (int) — configured max used % after cleanup: the monitored mount's `target_used_percent`, else `target_free`
- `target_free_bytes` (uint64), `target_free_deficit_bytes` (int64), `target_free_met` (bool)
- `minimum_free_bytes` (uint64, optional), `minimum_free_deficit_bytes` (int64, optional), `minimum_free_met` (bool)
- `cooldown_seconds` (int64, optional)
- `stop_reason` (string, optional) — e.g. `target_free_met`
- `state_file` (string, optional), `state_error` (string, optional)
- `state_quarantined` (string, optional) — path an undecodable state file was renamed to (`<state_file>.corrupt-<ts>`); the cycle continued with fresh state
- `host_free_error` (string, optional)

### Plan and totals
- `planned_estimated_bytes_freed`, `planned_required_free_bytes` (int64, optional) — dry-run aggregates
- `planned_targets` (int, optional)
- `total_bytes_freed` (int64), `total_items_cleaned` (int)
- `ladder_bytes_freed` (int64) — the part of `total_bytes_freed` freed by plugins the level ladder gates; the plugin side of byte progress
- `cycle_duration_ms` (int64) — wall-clock duration of this cycle
- `next_cycle_at` (string, optional, RFC3339) — daemon mode only: when the next cycle starts (this cycle's completion plus `poll_interval`)
- `next_retry_at` (string, optional, RFC3339) — earliest `retry_at` or `suppressed_until` across this cycle's plugins
- `plugin_filter` (array of string, optional) — present when `--plugins` was used

### Collections
- `mounts` (array of mountReport)
- `plugins` (array of pluginCycleReport)
- `inventory_refusals` (array, optional): `plugin` (string) and `reasons` (array of string, at most 3) for each plugin whose process inventory was incomplete this cycle. What that inventory covers was kept.
- `user_manager` (string, optional): how the unreadable systemd user manager, its helper and the listed SSH session processes were proven this cycle

## mountReport
- `label`, `path` (string); `used_percent`, `free_gb` (float64); `free_bytes` (uint64)
- `byte_level` (string), `inode_level` (string, optional — absent means inodes unmeasured)
- `inodes_total`, `inodes_free` (uint64, optional); `inodes_used_percent` (float64, optional)
- `fstype` (string, optional); `inodes_dynamic` (bool, optional) — dynamic-inode filesystem whose used percentage is not a pressure signal
- `inode_free_floor` (uint64, optional); `inode_ladder_skipped` (bool, optional) — the percentage inode ladder was not consulted
- `level` (string) — combined level; `error` (string, optional)

## pluginCycleReport
- `name`, `description` (string); `level` (string); `dry_run`, `would_run` (bool)
- `ran` (bool) — `Cleanup` was actually invoked this cycle (never true in dry-run); `would_run` is eligibility, `ran` is the outcome
- `level_independent` (bool, optional) — the plugin runs outside the level ladder (never held back by cooldown, byte backoff or zero yield) and is not a cleanup attempt for byte backoff
- `skip_reason` (string, optional) — e.g. `dry_run`, `cooldown`, `byte_backoff`, `zero_yield_backoff`, `target_free_met`, `plugin_wedged`
- `bytes_freed`, `estimated_bytes_freed`, `command_bytes_freed`, `host_bytes_freed` (int64); `items_cleaned` (int)
- `cooldown_remaining_seconds` (int64, optional); `error` (string, optional)
- `retry_at` (string, optional) — RFC3339 time a plugin held back by `cooldown`, `byte_backoff` or `zero_yield_backoff` becomes eligible again
- `zero_yield_count` (int, optional) — consecutive runs that reclaimed less than `policy.byte_progress_min_mb`
- `suppressed_until` (string, optional) — RFC3339; this run left the plugin suppressed for zero yield until then
- `zero_yield_lifted` (string, optional) — why a suppressed plugin ran anyway: `level_rose`, `config_changed`, `operator_run`, `below_emergency_floor`, `free_unknown`, `mount_pressure` (a monitored mount at moderate or higher, at most once per `policy.zero_yield_pressure_min_interval`) (`safety_critical` and `exempt_plugin` appear only for a retry time recorded before the plugin became exempt; exempt plugins are otherwise never suppressed)
- `wedged` (string, optional) — the plugin watchdog intervened: `deadline_cancelled` (the plugin passed `policy.plugin_timeout`, was cancelled and returned; `ran` is true and its counts are what it finished), `deadline_abandoned` (it did not return within the grace period and the cycle continued without it; `ran` is true, `error` says so) or `plugin_wedged` (skipped this cycle because that earlier run is still stuck)
- `wedged_since` (string, optional) — RFC3339 start of the stuck run
- `last_command` (string, optional) — the external command the wedged run started last
- `wedged_commands` (array of string, optional) — `wedged:<command>` for each external command killed at its deadline this run; can appear on a run that otherwise completed
- `plan` (object, optional) — dry-run plan with `targets`, byte accounting, and warnings
  - `plan.metadata` (object of string to string, optional) — plugin-specific keys. The `dev-artifacts` scan-budget keys include:
    - `temp_scan_max_roots_scope` — always `per_temp_scan_path`: `temp_scan_max_roots` is applied to each entry of `temp_scan_paths` separately
    - `temp_scan_paths_truncated` — decimal count of temp scan paths whose own budget was exhausted this cycle; their truncations also appear in `scan_truncated_paths` and set `scan_budget_exhausted` to `true`
    - `workspace_roots_truncated` — decimal count of workspace roots whose own share was exhausted this cycle; like temp paths, they appear in `scan_truncated_paths`, set `scan_budget_exhausted` to `true`, and do not stop the remaining roots or lanes
    - `scan_budget_shared_exhausted` — `true` when the shared budget itself ran out (the shared deadline in the temp, transcript or agent-worktree lanes, or the shared entry count in a lane that walks against it); only this stops the remaining walk lanes. Artifact-family walks use per-family pools and never set it
    - `scan_root_share` — always `carry_over`: each root's share is the lane's remaining budget divided by the roots still to come
    - `scan_sizing_entries_visited` — decimal count of entries visited while sizing artifact directories; reported, not enforced against `scan_max_entries`

## Unchanged daemon cycles

In daemon mode, a cycle whose levels, reasons, backoff state, retry times and
plugin outcomes match the last full report is written as one compact object
instead of a `cycleReport` (see `policy.log_repeat_window`). It is the only
object with a `report` field:

```json
{"report":"unchanged","timestamp":"2026-10-04T00:05:00Z","level":"critical","reason":"byte_backoff,zero_yield_backoff","free_gb":"24.0","next_retry_at":"2026-10-04T00:30:00Z","next_cycle_at":"2026-10-04T00:10:00Z","unchanged_count":1}
```

- `reason` — the stop reason, `no_pressure` at level none, or the sorted
  distinct skip reasons (plus `byte_backoff` when engaged)
- `free_gb` — free space on the monitored path before the cycle, as text
  with one decimal
- `unchanged_count` — unchanged cycles since the last full report

Text output writes the same as one `cycle unchanged:` line. `--once`,
`--level` and non-daemon runs always write the full report.

## Example (dry-run)

```json
{
  "timestamp": "2026-06-24T14:30:00Z",
  "dry_run": true,
  "level": "critical",
  "monitor_path": "/nix",
  "host_free_before_bytes": 10737418240,
  "host_byte_level": "none",
  "host_inode_level": "critical",
  "max_inode_level": "critical",
  "target_used_percent": 70,
  "target_free_met": false,
  "plugins": [
    { "name": "nix", "would_run": true, "skip_reason": "dry_run", "estimated_bytes_freed": 3221225472 },
    { "name": "bazel", "would_run": true, "skip_reason": "dry_run", "estimated_bytes_freed": 5368709120 }
  ],
  "planned_estimated_bytes_freed": 8589934592,
  "planned_targets": 16
}
```
