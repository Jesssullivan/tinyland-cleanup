# Configuration

`tinyland-cleanup` reads YAML from `--config`, defaulting to
`~/.config/tinyland-cleanup/config.yaml`. Without a config file, it runs with
built-in conservative defaults.

Home Manager users should configure `tinyland.cleanup.*` options in Nix. The
rendered YAML is managed by Home Manager and overwritten on each switch.

## Pressure thresholds

Byte thresholds and inode thresholds are independent. Cleanup escalates to the
highest level triggered by either signal.

```yaml
thresholds:
  warning: 70
  moderate: 80
  aggressive: 90
  critical: 95

inode_thresholds:
  warning: 80
  moderate: 85
  aggressive: 90
  critical: 95
```

On filesystems that allocate inodes dynamically (XFS, APFS, ZFS, Btrfs) the
used percentage is not a pressure signal, and the percentage inode ladder is
skipped. Set `inode_free_floor` (an absolute free-inode count) to get inode
escalation there: fewer free inodes than the floor is critical, otherwise none.
A floor, global or per mount, replaces the ladder on every filesystem.

```yaml
inode_free_floor: 2000000
```

Per-mount overrides use `monitored_mounts`:

```yaml
monitored_mounts:
  - path: /nix
    label: nix-store
    threshold_warning: 70
    threshold_critical: 85
    threshold_inode_warning: 70
    threshold_inode_critical: 90
    inode_free_floor: 1000000
```

A mount can carry its whole byte ladder and its own target. This suits a
directory tree with an XFS project quota, where statfs reports the project's
soft limit as the size and the tree's own ruled lines are what matter, not
the volume's:

```yaml
monitored_mounts:
  - path: /srv/fast-local/jess
    label: devseat-177
    threshold_warning: 90
    threshold_moderate: 92
    threshold_aggressive: 95
    threshold_critical: 98
    target_used_percent: 92
```

- Set thresholds must ascend (warning <= moderate <= aggressive <=
  critical); a descending ladder is a config error.
- A global moderate or aggressive step applies to a mount only when it falls
  inside the mount's own band (its warning to its critical). Outside the band
  the mount has no such step. A mount with warning 92 and critical 98 is
  therefore report-only from 92 to 98, not moderate from the global 85.
- `target_used_percent` replaces `target_free` while that mount is the
  cycle's monitored path. `--target-used-percent` replaces both.

## Cleanup policy

```yaml
policy:
  cooldown: 6h
  cooldown_bypass_level: aggressive
  minimum_free_gb: 25
  state_file: ~/.local/state/tinyland-cleanup/state.json
```

- `cooldown` avoids repeated cleanup churn.
- `cooldown_bypass_level` lets urgent pressure bypass cooldown.
- `minimum_free_gb` keeps cleaning until the host reaches a free-space runway.
- `state_file` stores cooldown and no-progress state.

### Byte backoff

```yaml
policy:
  byte_no_progress_limit: 3
  byte_progress_min_mb: 256
  byte_backoff_max: 30m
  emergency_free_gb: 20
```

Under byte pressure, critical level and an unmet `minimum_free_gb` runway both
bypass cooldown, so every plugin runs every poll interval. When nothing is
reclaimable that becomes a scan storm. Byte backoff stops it:

- A cleanup cycle under byte pressure counts as **no progress** when the
  ladder plugins freed less than `byte_progress_min_mb` MiB, the byte level
  did not drop, and, in a cycle where a ladder plugin ran, the host
  free-space delta is below the same amount.
- Ladder plugins are every plugin that is not level-independent. Bytes a
  level-independent plugin frees (the nix plugin's GC of `/nix`,
  `bazel_bases`) never count: those plugins run every cycle whatever the
  level, so their yield says nothing about whether the gated plugins help.
  A free-space delta in a cycle where every ladder plugin was held back is
  another writer's churn and does not count either.
- After `byte_no_progress_limit` consecutive no-progress cycles, byte backoff
  engages. Each plugin then runs at most once per `min(cooldown,
  byte_backoff_max)`, or once per `byte_backoff_max` when no cooldown is set.
  Skipped plugins report `skip_reason: byte_backoff` and `retry_at`.
- Every further ladder attempt that makes no progress doubles that interval,
  up to `byte_backoff_max`; an attempt that makes progress resets it. A
  mount whose deficit the enabled plugins cannot touch converges to one
  attempt per `byte_backoff_max`. With the default `byte_backoff_max` (30m,
  the default cooldown) the interval does not grow; raise it (for example to
  6h) to let it.
- Cycles in which no ladder plugin ran do not advance the counter.
- Backoff releases on progress, when the byte level rises (an escalation earns
  a fresh attempt), and when pressure clears.
- It never engages while free space is below `emergency_free_gb` GiB, for
  `--level` runs, or for `--dry-run`.
- The counter lives in `state_file`, so it survives daemon restarts.
- `byte_no_progress_limit: 0` uses the default of 3; a negative value disables
  byte backoff. `emergency_free_gb: 0` disables the floor.

### Zero-yield suppression

```yaml
policy:
  zero_yield_limit: 2
  zero_yield_backoff_base: 30m
  zero_yield_backoff_max: 6h
  zero_yield_pressure_min_interval: 1h
  zero_yield_exempt_plugins: []
```

Byte backoff spaces out every plugin; zero-yield suppression stops rerunning
the particular expensive passes that keep finding nothing:

- A plugin run that reclaims less than `byte_progress_min_mb` MiB (or fails)
  is a **zero-yield** run. A run that reclaims at least that much resets the
  count.
- After `zero_yield_limit` consecutive zero-yield runs the plugin is
  suppressed for `zero_yield_backoff_base`. Each further zero-yield run doubles
  the interval, capped at `zero_yield_backoff_max`. Suppressed plugins report
  `skip_reason: zero_yield_backoff` and `retry_at`; the cycle reports
  `next_retry_at`.
- Suppression lifts early, and the report names why in `zero_yield_lifted`,
  when conditions change: the cleanup level rises above the plugin's last run
  (`level_rose`), the configuration or binary version changes, for example
  after a Home Manager switch (`config_changed`), or free space is below
  `emergency_free_gb` (`below_emergency_floor`). When pressure clears, every
  suppression is lifted and each plugin gets one fresh run in the next
  episode; the count is kept, so a plugin that still yields nothing is
  suppressed again at once.
- Mount pressure (operator ruling 2026-10-19, "Quota pressure retries"):
  while any monitored mount is at moderate or higher, a suppressed plugin
  runs again once `zero_yield_pressure_min_interval` (default `1h`, never
  under `5m`) has passed since its last run, rather than waiting out a
  backoff of up to `zero_yield_backoff_max` (`mount_pressure`). This covers
  project-quota trees such as sting's `/srv/fast-local/jess`, whose statfs
  reports the project limit. The interval is the bound: a plugin that keeps
  reclaiming nothing under pressure runs at most once per interval, and its
  count and backoff keep growing, so the full backoff returns once no mount
  is at moderate or higher.
- It never applies to `--level`, `--dry-run` or `--plugins` runs
  (`operator_run`), to plugins in `zero_yield_exempt_plugins`, or to
  safety-critical plugins (`apfs-snapshots`). Exempt and safety-critical
  plugins still report `zero_yield_count` as evidence but are never given a
  `suppressed_until`, so they do not drive `next_retry_at`.
- While a lift recurs every cycle (`operator_run`, `below_emergency_floor`,
  `free_unknown`, `mount_pressure`), re-extending a plugin's suppression logs
  at debug level only, so the log stays bounded.
- The count and retry time live in `state_file`, so they survive restarts.
- `zero_yield_limit: 0` uses the default of 2; a negative value disables
  suppression.

### Deadlines and the plugin watchdog

```yaml
policy:
  plugin_timeout: 45m
  plugin_timeouts: {}        # per plugin, e.g. {nix: 90m}
  exec_timeout: 60s
  exec_timeouts: {}          # per plugin, e.g. {cache: 20s}
  exec_reclaim_timeout: 15m
```

Nothing the daemon starts can hold it indefinitely:

- **Commands.** A probe or listing that sets no deadline of its own gets
  `exec_timeout`; a command that deletes or prunes gets
  `exec_reclaim_timeout`. A VM stop or disk image conversion gets 2h and a VM
  start 10m; those two are fixed. At the deadline the child is sent SIGTERM,
  then SIGKILL 5s later. The plugin report lists it under `wedged_commands`
  as `wedged:<command>`, and the same program is not started again in that
  plugin run. Deadlines a plugin sets itself (`nix.max_gc_duration`, the
  Homebrew and Docker limits, the 5-10s process and git probes) are used as
  they are.
- **Plugins.** Each plugin run has `plugin_timeout`. At the deadline its
  context is cancelled, which ends its commands; a plugin that then returns
  is reported with `wedged: deadline_cancelled`. One that does not return
  within 30s is reported with `wedged: deadline_abandoned` and the cycle
  continues with the next plugin. It is skipped with
  `skip_reason: plugin_wedged` until the stuck run returns.
- Empty or invalid values use the defaults shown. Set `plugin_timeouts` for a
  plugin whose healthy run is long on your host, for example `nix` with a
  `max_gc_duration` above 30m.

### Memory

```yaml
policy:
  memory_limit_mb: 256
```

The daemon sets this as its Go soft memory limit and returns freed heap to
the OS after every cycle. `GOMEMLIMIT` in the environment takes precedence;
a negative value sets no limit. The process itself peaks at roughly 60 to
110 MiB on a large developer host.
A service manager's memory figure for the daemon is usually much larger,
because the kernel charges the directory-entry and inode cache built by the
scans to the service's cgroup. That cache is reclaimable. Size a service
memory cap for it (lab uses `MemoryHigh` below `MemoryMax`), not for the
heap.

### Bounded repeated logs

```yaml
policy:
  log_repeat_window: 1h
```

In daemon mode, a pinned host otherwise repeats the same lines every poll.
The daemon bounds that:

- A log line is emitted when its content changes and otherwise at most once
  per `log_repeat_window`. The restated line carries `repeats_suppressed=N`,
  the number of copies held back. Error lines are restated at least every
  15 minutes.
- A line's identity is its level, message and its `plugin`, `path`, `mount`,
  `label` or `instance` attributes. Measurements that drift every cycle
  (`free_gb`, `used_percent`, `inodes_free`, the free-space deltas) are not a
  change, so the `disk status` line is logged when a level changes, not every
  poll. A new `reason` or `retry_at` is a change and is logged at once.
- A cycle report whose levels, reasons, backoff state, retry times and plugin
  outcomes match the last full report is written as one line (see the JSON
  report schema). The full report is written on any change and at least once
  per window.
- Debug lines (`--verbose`) and operator runs (`--once`, `--level`,
  non-daemon `--dry-run`) are never throttled.
- `0s` disables throttling. The throttle lives in memory, so a restart logs
  everything once.

## Plugins

The `enable` map controls plugin availability:

```yaml
enable:
  cache: true
  nix_gc: true
  bazel: true
  docker: false
  podman: false
  dev_artifacts: true
```

Use `tinyland-cleanup --list-plugins --output json` to inspect the effective
plugin set for a host. Plugin-specific keys are documented in
[Plugins](plugins.md) and the policy docs ([Nix](nix-cleanup-policy.md),
[Bazel](bazel-cache-policy.md), [Darwin caches](darwin-dev-caches.md)).

## Temporary scan paths

The `dev_artifacts` temp lane walks the top-level entries of each
`temp_scan_paths` directory. It reaps stale `nix-shell.*`, `nix-develop-*`,
`nix-<n>-<n>` and `nix-build-*` roots at aggressive or critical level, prunes
rebuildable output inside other idle roots, and reaps released roots that carry
a custody receipt. Agent-session trees (`claude-*`, `codex*`, `.tmp*`, `pi-*`)
directly under a temp scan path, the host temp directories and `$TMPDIR` are
always protected, whatever the configuration.

```yaml
dev_artifacts:
  temp_scan_max_roots: 128
  temp_uninspectable_ok_comms: [tailscaled, "(sd-pam)", sd-pam, systemd]
  temp_uninspectable_ok_units: []
  temp_activity_probe_timeout: 10s
  nix_temp_root_min_mb: 1
  nix_temp_root_stale_after: 24h
  nix_temp_root_holder_max_age: ""
  nix_temp_root_make_writable: false
```

- `temp_scan_max_roots` bounds the roots one cycle inspects in each temp scan
  path. Roots are taken oldest first (by modification time, then by name), so
  a path with more roots than the budget reclaims its oldest stale roots this
  cycle and the rest in later cycles. The cut is reported in
  `temp_scan_paths_truncated` and `scan_truncated_paths`; the later temp paths
  still run.
- A root that a same-user process holds, as its cwd or through an open file,
  is never removed. On Linux the lane reads `/proc/<pid>/cwd` and
  `/proc/<pid>/fd` for every process of the daemon's user. If it cannot read
  them for one process, it does not know what that process holds, so the
  inventory is incomplete and every temp root of every temp scan path is kept
  that cycle ("preserving temporary scan path because activity inventory is
  incomplete").
  On Linux a process also holds a root that its `TMPDIR`, `TMP`, `TEMP`,
  `TEMPDIR` or `NIX_ATTRS_*_FILE` names, and the `nix-develop-<pid>-<n>` root
  that carries its pid. An idle interactive `nix develop` shell exports its
  `TMPDIR` after it starts. The lane keeps every `nix-shell.*` and
  `nix-develop-*` root that was made after the first such shell started.
- `temp_uninspectable_ok_comms` lists the exceptions: command names (the
  `comm` field of `/proc/<pid>/stat`) of same-user processes the kernel does
  not let the user inspect and that never work inside a temp root. The default
  covers the tailscaled SSH incubator (`tailscaled be-child ssh`). Its entries
  for the systemd user manager and `(sd-pam)` pass nothing by themselves: those
  two need the [proof](#user-manager-proof), and so does `tailscaled`. A zombie
  (state `Z`) is ignored only when [no thread of it runs](#processes-whose-first-thread-has-ended).
  What a listed process does expose is still recorded. Setting the
  key replaces the default list. `sshd-session` is deliberately not listed:
  it stays unreadable for the whole SSH session, and it may hold a forwarded
  agent socket under `/tmp`. So an open SSH session preserves every temp root
  on this lane. Darwin reads the inventory with `lsof`
  and does not use this list. `bazel_bases.uninspectable_ok_comms` is the same
  rule for the Bazel output-base lane.
- `temp_uninspectable_ok_units` (default empty) lists systemd user units
  whose processes may be unreadable without making the inventory
  incomplete. A service that calls `prctl(PR_SET_DUMPABLE, 0)` to protect
  secrets in its memory hides its `cwd` and `fd` from its own user for as
  long as it runs. On sting on November 17, 2026 the log named pid 3362224,
  a python3 process of `cade-annotation-page.service` that does this, as the
  reason the lane kept every temp root. The unit is read from
  `/proc/<pid>/cgroup`, which stays readable. It counts only when the file is one cgroup v2 line and the path
  is `/user.slice/user-<uid>.slice/user@<uid>.service/`, then slices, then
  the unit as the last segment. A process in a sub-cgroup of the unit does
  not count. An entry is the operator's assertion that the unit holds
  nothing in a temp root. The daemon cannot check what such a process
  holds, and a process of the same user can move itself into the unit's
  cgroup, as it can rename itself. List a unit only after reading its
  `WorkingDirectory`, its temp use and its config. When an unlisted unit
  blocks the inventory, the log reason names it: `pid <n> (<comm>) in unit
  <unit>`.
- `temp_activity_probe_timeout` (default `10s`) bounds one process
  inventory. An inventory that runs out of time is incomplete, so every
  temp root is kept that cycle ("context deadline exceeded"). The lane runs
  one inventory per cycle and another before each removal of a released
  root, a stale Nix root or generated output inside a temp root, so a longer timeout
  lengthens cycles. On sting at a load average
  near 130, a full inventory of about 3,600 processes took 7 to 12 seconds.
- `nix_temp_root_min_mb` is the size floor for reaping a stale Nix root. `0`
  sets no floor, so empty stale roots are reaped too; they cost an inode each.
  A negative value means the 1 MB default.
- A Nix root whose own mtime is past `nix_temp_root_stale_after` is also read
  inside (TIN-8526). A write deeper in a root leaves the root's own mtime
  unchanged. The root is kept when any entry was modified within the stale
  age, or when a Git checkout inside has uncommitted or untracked changes, a
  stash, linked work trees or commits missing from every remote-tracking ref,
  the questions `home_lanes` asks of a stale work entry. A bare repository, a
  `.hg` or `.jj`, an agent-session directory (TIN-5268), a git probe that
  fails or runs past its timeout, an
  unreadable entry, or a walk over 100,000 entries or 5 seconds also keeps
  it. The plan gives the reason as `Nix temporary root kept: ...`. Immediately
  before each removal the lane checks the root again: identity, protect
  paths, age, content, Git and a fresh process inventory. A write after that
  inventory goes with the root. Ignored files in a clean, pushed checkout do
  not keep it.
- `nix_temp_root_holder_max_age` (default empty) lets that final holder
  check use an inventory that started at most this long ago (a Go duration).
  Empty or `0s` takes a fresh inventory for every root. One inventory took
  about 1 second on sting on November 17, 2026, at a load average near 30,
  so a fresh one per root lets a 5 second temp path share remove about 5
  roots. With `2s`, a fixture of 400 empty stale roots went in 1 second. The
  cost: a process that starts using a root up to this long before its
  removal is not seen. Identity, protect paths, age, content and Git are
  still checked for each root just before its removal (TIN-8526).
- `nix_temp_root_make_writable` (default `false`, Linux only) lets the lane
  remove a root that holds read-only directories. Pytest fixtures and copied
  store trees leave directories without owner write permission, and
  `os.RemoveAll` then fails with `permission denied` on the files inside.
  With the key on, after a root passes its final check, the lane adds owner
  read, write and search permission to each directory in it that lacks one.
  It changes only directories this uid owns on the root's device. It opens
  each directory relative to its parent without following symlinks, so it
  never leaves the root. It does not enter a directory it may not change,
  and it stops after 100,000 directories. Files keep their modes. A root
  that still cannot be removed is logged once as `dev artifact path is not
  deletable`, skipped for the rest of the daemon's life, and the next roots
  in the pass are still tried. A failed `os.RemoveAll` has already removed
  what it could, and that touches the modification times of the directories
  it emptied, so the content rule keeps such a root for
  `nix_temp_root_stale_after` after the attempt.
- Each removal by the stale Nix root rule and the rebuildable directory
  rule logs one Info line with the path, its `bytes` and its `rule`:
  `removed stale Nix temporary root` (rule `nix_temp_roots`) and `removed
  rebuildable directory in idle temporary root` (rule `node_modules`,
  `python-venv`, `rust-target` or `zig-artifact`).

## Bazel output bases: walk scope and early walks

```yaml
bazel_bases:
  skip_paths:
    - /srv/fast-local/jess/git
    - /srv/fast-local/jess/estate
  root_pressure:
    - root: /srv/fast-local/jess
      start_percent: 92
      stop_percent: 90
  early_walk_min_yield_mb: 256
  early_walk_max_duty_percent: 20
```

- `skip_paths` are trees the discovery walk never enters, so nothing in them
  is discovered or removed. Use them for large trees that hold no output base
  worth a walk of every directory: a seat's git checkouts, or a migration
  landing that must stay identical to its source. They assert no custody;
  `held_paths` does.
- `root_pressure` gives one root its own pressure start and stop lines. A
  tree with an XFS project quota reports its project limit through statfs,
  so its ruled fill can sit above the plugin-wide 70%.
- Under pressure the plugin may walk again before `discovery_interval`. An
  early walk that removes less than `early_walk_min_yield_mb` (default 256)
  counts as empty and doubles the wait before the next one, and the wait is
  never shorter than the last walk's own duration times `(100 - duty) /
  duty` for `early_walk_max_duty_percent` (default 20). A 10-minute walk is
  followed by at least 40 minutes without one.

The `dev_artifacts` deleting lanes (node_modules, `.venv`, Rust `target`,
Zig) never enter a directory covered by `protect_paths`; they skipped every
artifact there anyway. Report and plan lanes still list protected artifacts.

### Pod processes and the process inventory

A Kubernetes pod may run under the daemon's own numeric user. The kernel then
refuses the daemon that process's `cwd`, `fd`, `environ` and `maps`, because
its group or capabilities differ. On sting from December 26, 2026 18:45 EST one
pause process, uid 1000 and gid 0, kept every temp root and refused the lanes
that read the whole inventory for a day and a half.

On Linux such a process blocks only what it could be using, and the kernel says
what that is. `/proc/<pid>/mountinfo` is readable by everyone and names, for
each mount in the process's namespace, the device and the directory of that
device it shows. A path under a root, or above one, that a pod mounts is kept.
Everything else is not reachable for the pod. This holds only when all of these
are read:

- its cgroup v2 path starts at `/kubepods.slice/` or `/kubepods/`;
- none of its mount ids is in the mount table of the daemon or of pid 1;
- it has a pid namespace of its own and not the host's `/proc`;
- its table has a mount at `/`, and every mount is a virtual, disk or overlay
  file system. Overlay layers, and the host mount each one is on, are compared
  as well. A network, fuse or loop
  mount, or an overlay with a relative or missing layer, proves nothing;
- its start time and cgroup are the same before and after.

Without the whole proof the process keeps everything, as any other unreadable
process of this user does. The rule covers every lane that reads `/proc`:
`bazel_bases`, the repository contents dedupe, `retention`, `home_lanes`,
`shm_scratch`, pin expiry and the `dev_artifacts` temp lane. The temp lane keeps
every root when a pod mounts any part of one. The `bazel_bases` cycle records
the count as `inventory_pods`, and the retention plan as
`activity.pod_processes`. One thing is not visible: a file that a host process
opened and handed to the pod as a descriptor.

A process that is starting or exiting refuses a read for an instant. An
unreadable process is therefore read again, five times in all over three
seconds. One that is gone, or that can be read by then, no longer counts.

### Containers and the process inventory

The kernel prints a process's `cwd`, `root`, open files and mappings as paths of
its own mount namespace. A container with `/srv/tmp/job` mounted at `/data` shows
`/data`, and one rooted in that folder shows `/`. On sting on December 28, 2026
three nginx processes and one java process ran that way from folders of the temp
root, and the inventory held nothing for them.

On Linux every inventory therefore reads `/proc/<pid>/mountinfo` of each process
in another mount namespace, once per namespace and for every user:

- a folder inside a root that such a namespace, or this host, mounts anywhere is
  held, and so is one that backs an overlay layer there;
- a namespace that mounts the whole root, or more, holds nothing by that alone.
  Each path of its processes that can be read is translated to the folder it is
  on this host.

The same holds for this host. When a root is mounted a second time here, the
paths of host processes and bound sockets under that second mount are translated
to the folder in the root.

A process of this user whose table cannot be read makes the inventory
incomplete.

### User manager proof

The kernel lets a process read another's descriptors only when it holds every
capability the other holds. The systemd user manager holds `CAP_WAKE_ALARM`, so
its own user can never read them. Its helper `(sd-pam)` is not readable either.

On Linux every inventory passes these two when they are proven, with no setting.
The names `systemd`, `(sd-pam)` and `sd-pam` never pass a process by themselves
in any lane, whatever a name list says. Any process can take a name.

The daemon runs `/usr/bin/systemctl --system show user@<uid>.service` when a
scan first meets such a process, and again after the scan. Each call has 5
seconds, and one that gets no answer is made once more. It gets an empty
environment, so `PATH` and the bus variables of the daemon do not reach it.
`systemctl` and the unit's program must be files only root can change.

The manager is proven when all of this holds:

- its pid is the unit's `MainPID`, the unit is active, runs as this user and
  lets no other process name its main pid (`NotifyAccess=main`);
- its parent is pid 1, its name is `systemd` and all its uids are this user;
- its control group is `init.scope` of that unit;
- its start time in `/proc/<pid>/stat` is no later than the unit's start or
  handoff time and at most 10 seconds before the start.

The helper is proven when the manager is and all of this holds:

- its parent is the manager, its name is `(sd-pam)` and all its uids are this
  user;
- it is in the same `init.scope` and has no children;
- it started no later than `ExecMainHandoffTimestampMonotonic`. systemd forks it
  before it executes the manager, and every user service starts after that;
- no other process fits. Start times are in ticks of 10 ms, so a service forked
  in the tick of the handoff can fit too. Then the inventory is incomplete.

Both must have the same start time after the scan.

Without the proof the inventory is incomplete, and the lane removes nothing that
depends on it. The log and the report name the pid and the reason. That is so
when:

- `systemctl` is missing, fails, is slow twice or gives an answer that is not
  accepted;
- systemd is older than 256 and gives no handoff time;
- the host has been suspended since it booted. The kernel's start times then
  count on another clock than the system manager's. The daemon reads
  `CLOCK_MONOTONIC`, `CLOCK_BOOTTIME` and `CLOCK_MONOTONIC` before each question
  and goes on only when the second is at most 1 ms ahead of the first. It tries
  10 times. A clock that cannot be read refuses too.

So a laptop that sleeps gets nothing from these lanes after its first suspend,
until it boots again.

A proven manager is still read where that is possible. Its command line and
mount table count. Its children are in the same inventory. Every path a unix
socket is bound to is held, because the manager can hold sockets for a
`.socket` unit. `bazel_bases` reads the server pid file and the lock of each
base, and an eligible row lists the proven pids in `user_manager_pids`. Files
that a service stored with the manager (`FileDescriptorStoreMax=`)
are not seen.

The name lists (`uninspectable_ok_comms` and its kin) apply to every other name,
except those of SSH session processes. The unit lists apply as before.

An entry `tailscaled` passes a process only when all its uids are this user and
its parent is the `MainPID` of `tailscaled.service`, with all uids 0. Tailscale
1.104 has a root process of the same name between the two, which may be there. An
SSH session that outlives a restart of tailscaled is therefore not proven until
it ends.

The command line of that process must also show a shell or a command:
`tailscaled be-child ssh` with `--shell` or `--cmd=`, and without `--sftp`. With
SELinux enforcing tailscaled serves SFTP, which `scp` uses, inside this process.
What it has open is then not known, so the inventory refuses until the copy ends.
The reason names the pid. A mounted `sshfs` or an open file manager on the client
counts as a copy for as long as it is connected. A command line that shows none of
these refuses too.

An entry `sshd-session` or `sshd` passes a process only on the
[parent proof](#ssh-sessions-and-the-process-inventory) of `bazel_bases`, in
every lane. The SFTP server that sshd runs in its own process (`internal-sftp`)
has the same name and does not pass.

### Whose processes count

On Linux an inventory counts a process as this user's by its real, effective or
saved uid. A setuid program such as `passwd` or `fusermount3` keeps the real uid
of the user who started it. The kernel refuses its links, so it makes the
inventory incomplete until it ends or a unit or name list has it. On a desktop
`fusermount3` runs as long as the session, in `xdg-document-portal.service`. A
process whose owner cannot be read makes the inventory incomplete too.

A `/proc` that is mounted with `hidepid=` other than `0` or `off` can leave such
a process out of its listing. Every inventory refuses there.

### Processes whose first thread has ended

A program can end its first thread while others run. The kernel then shows the
process as a zombie (state `Z`), with no `cwd`, no descriptors to read and an
empty command line. The threads that run still hold the working folder and the
open files. Up to 0.5.6 every lane took such a process for one that holds
nothing.

On Linux every inventory now reads `/proc/<pid>/task` of a process whose first
thread has ended:

- when all threads have ended, or the process is gone, it holds nothing. That is
  a true zombie, which waits for its parent only;
- when a thread still runs, the process counts as unreadable and the inventory
  is incomplete. The reason names the pid and the thread: `its first thread has
  ended and thread <tid> still runs`. The lists and proofs for unreadable
  processes apply to it as to any other;
- when the threads cannot be listed, or the state of one cannot be read, the
  inventory is incomplete too;
- when a thread ends during the read, the threads are listed again, up to three
  times, and the process is read again in the next round.

A process whose first thread ends while an inventory reads it is read again. A
container of any user is translated by the mount table of a thread that runs.

### Cycle refusals

A cycle in which any process inventory was incomplete ends with one warning,
`cleanup cycle refused removals: a process inventory was incomplete`. It names
the plugins and up to three reasons for each. The report carries the same in
`inventory_refusals`. When the user manager or its helper is not proven, that
pid and reason stand first in the refusal of every lane. The log throttle does
not fold this line.

### Processes that start during a pass

An inventory may be 30 seconds old when `retention` removes a tree. On Linux the
two `retention` passes read the processes that started since, right before each
removal. A tree one of them holds stays. One that cannot be read keeps the tree,
and the next tree gets a new inventory. A process that the inventory already
read, and that first uses an old folder in those 30 seconds, is not seen.

### SSH sessions and the process inventory

OpenSSH's session process turns itself non-dumpable. The kernel then refuses
its own user its `fd`, `cwd`, `root` and `maps` for the whole session, and an
unreadable process makes the inventory incomplete. On honey on November 7,
2026 that refused every apply cycle while anyone was logged in over SSH.

`uninspectable_ok_units` (default empty) lists systemd user units whose
processes may be unreadable, matched exactly on the cgroup v2 unit as
`dev_artifacts.temp_uninspectable_ok_units` is. An entry asserts that the unit
holds nothing in any output base under `roots`; the daemon cannot check it.
A listed unit removes only its own processes from the incomplete reasons. The
temp and `home_lanes` lists are not read here. The Bazel repository contents
dedupe, which shares `uninspectable_ok_comms`, does not read this list: it
works in the repository cache, not in output bases. `shm_scratch` and
`retention` keep their own comm lists only (TIN-8526).

`uninspectable_ok_comms` cannot carry this. Any process can set its own command
name and turn non-dumpable. So `bazel_bases` passes over such a process only
when `/proc/<pid>/status`, which any user can read, proves all of this:

- the process is named `sshd-session` or `sshd`, and all its uids are this user;
- its parent is named the same, and all that parent's uids are 0;
- every ancestor up to pid 1 is named the same with all uids 0, and pid 1 is root.

OpenSSH forks the session process from its root monitor, and every other process
of the session from the session process. So a shell, or anything a shell starts,
has a user-owned parent and fails. Anything else still refuses the cycle.

The `bazel_bases cycle` log line and `last-cycle.json` record
`inventory_skipped`, the count of distinct pids, and `inventory_skipped_pids`,
the first five. Both cover every inventory in the cycle: discovery, each leftover
aside check and both re-checks of each base and sibling.

The count includes sessions that passed on a name list, such as those of
tailscaled.

An eligible row names the sessions its own inventories could not read, every pid.
`inventory_skipped_pids` on the row holds them, and `reason` then says
`nothing open in any process read` and lists them. `removals.jsonl` stores both.

A live server and a held lock are read from the base itself, so each keeps its
base whatever the scan could see. A live build keeps its base through the lock.

A holder tied to a base only by a path now loses that base with a session open.
The inventory sees none of these:

- an SSH mux master with no child;
- an external `sftp-server` child between requests;
- `BAZEL_OUTPUT_BASE` in a process's environ and nowhere else;
- a write deep in the base, once the file is closed, with older last-use signals.

A base is rebuildable, so the cost is a rebuild. The old protection was
accidental: the refusal came from the session process and read nothing about the
base.

A session process can hold a forwarded agent socket, so a lane has to read
whether its roots can contain one. `retention` does: with a proven session open
it reads every path bound in `/proc/net/unix`, and a socket under a root holds
its tree. If that table cannot be read, every tree stays. An in-process SFTP
server is a child of the session process, fails the proof and keeps every tree.
`shm_scratch`, the temp lane and the Nix root listing use this rule only for a
name on their list.

## Settings that keep what 0.5.5 kept

0.5.6 removes two kinds of tree that 0.5.5 kept. A host that may take no new
kind of removal sets both:

```yaml
agent_session:
  keep_sandbox_package_links: true
retention:
  tmp_agents:
    keep_fixtures_without_config: true
```

- `agent_session.keep_sandbox_package_links` (default `false`) keeps an output
  base with an npm package's own `.claude` in a Bazel sandbox.
- `retention.tmp_agents.keep_fixtures_without_config` (default `false`) keeps a
  tree with a `.git` that has no config file, in the age pass and the pressure
  pass. Without it such a `.git` in a numbered pytest run counts as a fixture
  when it holds no more than a `HEAD` and an empty `objects/`.

`retention.tmp_agents.pressure.disk_used_percent` is a trigger that 0.5.5 did not
have. It is off at its default, `0`, and stays off there.

These settings are about what may go, not when. An inventory that made 0.5.5
refuse can be complete now, for example beside an unreadable pod process, an open
SSH session or after a failed `lsof`. The lanes then remove what 0.5.5 removed in
a cycle that did not refuse.

## Source of Truth

- Example config: [`config/default.yaml`](https://github.com/Jesssullivan/tinyland-cleanup/blob/main/config/default.yaml)
- Typed schema: [`config/config.go`](https://github.com/Jesssullivan/tinyland-cleanup/blob/main/config/config.go)
- Home Manager integration lives in the consuming `lab` repo; this upstream
  repo owns the runtime YAML contract.
