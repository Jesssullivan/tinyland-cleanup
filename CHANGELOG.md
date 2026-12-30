# Changelog

All notable changes to this project will be documented in this file.

## [Unreleased]

## [0.5.7] - 2026-12-30

### Fixed

- **The systemd user manager no longer refuses every Linux inventory
  (TIN-7495).** 0.5.6 counts a refused descriptor link as an unreadable process.
  The user manager holds `CAP_WAKE_ALARM`, so the kernel refuses its links to
  its own user for good, and `bazel_bases`, the Bazel repository contents dedupe
  and Nix pin expiry removed nothing. Honey's first 0.5.6 cycle refused on
  December 28, 2026. The manager and its `(sd-pam)` helper now pass in every
  lane when the system manager's own record of `user@<uid>.service` proves them.
  A name, a control group or a pid alone proves nothing, and any other
  unreadable process still refuses. See
  [Configuration](docs/configuration.md#user-manager-proof).

- **The names `systemd`, `(sd-pam)` and `sd-pam` pass no process by themselves
  (TIN-7495).** A name list passed any process that took one of them, in every
  lane. Where the proof cannot be made, the cycle now refuses and names the pid
  and the reason: `systemctl` is missing, slow twice or fails, its answer is not
  accepted, systemd is older than 256 or the host has been suspended since it
  booted. A laptop that sleeps gets nothing from these lanes until it boots
  again. Two processes that both fit the one helper refuse too.

- **An entry `tailscaled` passes only a process that tailscaled started
  (TIN-7495).** Its parents must be root processes up to the main process of
  `tailscaled.service`.

- **A copy over SSH no longer goes unseen (TIN-7495).** With SELinux enforcing,
  tailscaled serves SFTP, which `scp` uses, inside the session process that an
  entry `tailscaled` passes unread. A Bazel output base in the middle of a copy
  looked free and could be removed. The process now passes only when its command
  line shows a shell or a command. A copy refuses the cycle in every lane that
  reads the process inventory until it ends, and the reason names the pid. The
  older `dev_artifacts` checks outside the temp lane (`node_modules`, Rust
  targets, virtual environments) use `ps` and `lsof` and see no copy. An entry
  `sshd-session` or `sshd` passed any process of that name, so sshd's own SFTP
  server (`internal-sftp`) too. It now needs a root sshd as its parent. An
  eligible `bazel_bases` row says `nothing open in any process read` and names
  the pids of all SSH sessions that passed unread. Before, it named sshd's only.

- **A process whose first thread has ended is no longer taken for a zombie
  (TIN-7495).** The kernel shows it as one (state `Z`, no cwd, descriptors
  refused) while its other threads run, and a Bazel output base that such a
  program worked in was removed. Every lane that reads `/proc` now looks at the
  other threads. When one runs, or cannot be read, the inventory is incomplete
  and names the pid and the reason. A true zombie still passes. The Nix
  collector's session check reads the command line through such a thread, and
  the older Bazel plugin takes such a server for a live one. See
  [Configuration](docs/configuration.md#processes-whose-first-thread-has-ended).

- **A refusal names the user manager first (TIN-7495).** When the manager or its
  helper was not proven, other unreadable processes with lower pids could fill
  the few reasons a refusal shows, and the temp lane and the Nix GC-root check
  showed one only. That pid and reason now come first in every lane, also when
  the proof fails after the scan or the scan runs out of time.

- **A setuid program of this user counts as this user's process (TIN-7495).**
  The inventories read the effective uid only, so `passwd` or `fusermount3` with
  its cwd in a tree was not seen. The real and saved uid count now, on Linux and
  for pin expiry and session start times on Darwin. **A desktop needs a
  list entry first:** `fusermount3` of `xdg-document-portal.service` runs as
  long as the session and refuses reads. Add the unit to the unit list of each
  enabled lane (`bazel_bases.uninspectable_ok_units`,
  `dev_artifacts.temp_uninspectable_ok_units`). The Nix GC-root check reads names
  only, from `dev_artifacts.temp_uninspectable_ok_comms`.

- **A `/proc` that hides processes refuses (TIN-7495).** With `hidepid` 1, 2 or
  4 an inventory missed processes of this user or could not read them.

- **A second mount of a root on the host itself is translated (TIN-7495).** A
  process that used the root through the other mount held nothing.

- **A mount table that opens and then fails a read refuses (TIN-7495).** It
  counted as a process with no mounts, so a folder that a container had mounted
  could look idle.

- **A `bazel_bases` dry run and report say when the process inventory was
  incomplete (TIN-7495).** They listed bases as `delete_output_base` in a state
  in which an apply cycle refuses and removes nothing. They now keep each base
  with that reason, and a refused cycle counts no base or byte as eligible.

### Added

- **`agent_session.keep_sandbox_package_links` (TIN-7495).** 0.5.6 no longer
  counts an npm package's own `.claude` in a Bazel sandbox as session data, so
  idle output bases that 0.5.5 kept can go. A host that may take no new kind of
  removal sets this to `true` and keeps them. The default is `false`.
- **`retention.tmp_agents.keep_fixtures_without_config` (TIN-7495).** 0.5.6
  lets `retention` remove a stale tree with a `.git` that has no config file, in
  a numbered pytest run. 0.5.5 kept it. A host that may take no new kind of
  removal sets this to `true`, and both passes keep it. The default is `false`.
  See [Configuration](docs/configuration.md#settings-that-keep-what-055-kept).
- **A refusal shows at the end of its cycle.** One warning,
  `cleanup cycle refused removals: a process inventory was incomplete`, names
  each plugin and the pid and reason. The cycle report carries the same in
  `inventory_refusals`, and `user_manager` says how the manager passed.

### Known gaps

- **A program that hands over from thread to thread can still look like a true
  zombie (TIN-7495).** Its first thread has ended, and its only other thread
  keeps starting a successor and ending. When a handover falls between two
  reads, the scan can miss the thread that runs. A folder the program uses then
  counts as idle and could be removed. A program built for this passed as a
  zombie in 1 of 144 whole scans, and 648 apply cycles against it removed no
  folder. 0.5.6 and older take every process whose first thread has ended for a
  zombie.
- **Tailscale's SFTP process is root for some 100 milliseconds at its start
  (TIN-7495).** A scan in that moment takes it for a process of root and does
  not look at it again. This matters for `retention` only, whose inventory may be
  30 seconds old at a removal. `bazel_bases` renames a base and scans again
  before it removes it.

### Upgrade notes

- **A host that may only do what 0.5.5 did** sets both new keys to `true` in the
  same change as the version. 0.5.6 and older refuse a config with either key.
  It also leaves `retention.tmp_agents.pressure.disk_used_percent` unset. Lanes
  can still remove what 0.5.5 removed in cycles that 0.5.5 refused.
- **A desktop with `xdg-document-portal.service`** needs the list entries for
  `fusermount3`, named above, before this version. Without them those lanes
  refuse.
- **A standing SFTP connection** (`sshfs`, a file manager) stops the lanes that
  read the process inventory while it is open. The refusal names the pid.
- **A host that has been suspended since it booted** gets no removal from any
  lane that needs the process inventory until it boots again.

## [0.5.6] - 2026-12-28

### Fixed

- **One unreadable pod process no longer stops every deleting lane
  (TIN-7495).** On sting a pause process of a pod with the daemon's uid refused
  every read from December 26, 2026 18:45 EST, and `retention` removed nothing
  after that while the disk went to 95 percent. A pod process now blocks only
  the trees its mount table reaches, and only when the kernel's own records
  prove it is in a pod. Any other unreadable process of the user still blocks.
  See [Configuration](docs/configuration.md#pod-processes-and-the-process-inventory).
- **A process that is starting or exiting no longer refuses a cycle.** An
  unreadable process is read five times over three seconds before it counts.
- **A refused descriptor link counts as an unreadable process.** The kernel
  lists the `fd` directory of a pod process with the daemon's uid and refuses
  the links in it. `bazel_bases` and the other lanes that read no environment
  skipped those links and took the process for one with nothing open.
- **An open SSH session no longer stops `retention`.** The proof that
  `bazel_bases` uses applies, and `retention` also reads the kernel's socket
  table: a forwarded agent socket under a root holds its tree. Any other
  unreadable sshd process still blocks. The temp lane and `shm_scratch` keep
  their rule.
- **A failed `lsof` listing no longer refuses a Bazel cycle on Linux.** `/proc`
  has given every process of the user by then. The unix socket table replaces
  what `lsof` adds, and an unreadable table still refuses. Pin expiry and
  Darwin still need the listing.
- **An npm package's own `.claude` in a Bazel sandbox is not session data.** The
  sandbox mirrors a package as links, so `package.json` was no regular file and
  the package test failed. That kept 18 idle bases on sting. A folder there
  counts as a package copy only when everything in it is a link to the same
  file in the same base's execroot. One regular file keeps the base.
- **The `dev_artifacts` temp lane reads the environment of live processes.** It
  looked at the cwd and open files only, so an empty `nix-shell.*` or
  `nix-develop-*` folder that was the `TMPDIR` of a live process could go after
  24 hours. That folder now stays, and so does a `nix-develop-<pid>-<n>` folder
  while that pid runs.
- **A folder that a container uses through a mount is held.** The kernel prints
  a container's `cwd` and open files as paths of its own mount namespace, so no
  inventory named the folder behind them. Every lane that reads `/proc` now
  holds a folder of a root that any mount namespace shows, and translates the
  paths of a process that sees the whole root. See
  [Configuration](docs/configuration.md#containers-and-the-process-inventory).
- **A process that starts during a `retention` pass keeps its folder.** The
  inventory may be 30 seconds old at a removal. The passes now read the
  processes that started since, before each one.
- **A `TMPDIR` that reaches a root through a symbolic link holds its folder.**
- **The `dev_artifacts` temp lane keeps the folder of an idle interactive
  `nix develop` shell**, as `retention` does, and a Nix temp root with an
  agent-session directory inside.
- **`pressure.keep_if_contains` also keeps a top-level file with such a name.**
  It read only what is inside a folder, so with `include_files` on a loose
  `render.mp4` in the root could go while a folder that held one stayed.
- **`retention` keeps a tree with a bare Git repository, a `.hg` or a `.jj`.**
  It looked for `.git` only, so commits that were nowhere else could go.
- **A `retention` pass that can remove nothing says so** in one warning a pass.
  It was a debug line per tree.

### Changed

- **`retention` reads the Nix GC roots and the agent-session stores once per
  process inventory, not once per tree.**
- **A pytest fixture `.git` with no config file no longer keeps its stale
  `nix-shell.*` tree (TIN-5770, under the TIN-7495 ruling for remote-less
  fixtures).** The check called a missing config "unreadable" and kept the
  tree. On petting-zoo-mini on December 26, 2026 that alone held 158 stale
  trees, 3.45 GiB. All 8,046 such folders there sat in numbered runs, and
  every one was empty or held only a `HEAD`, one with an empty `objects/`. A
  missing config now counts as remote-less inside
  `pytest-of-<user>/pytest-<N>/` when the `.git` holds no more than that. A
  repository that lost its config keeps its tree. The pressure pass uses the
  same rule. A tree that also holds a repository with a remote still stays
  unless `fixture_repos_with_remote` is set. That is 155 more trees there,
  14.73 GiB.
- **A fixture config that is a symlink or a directory keeps the tree.** A
  symlinked config was followed before. A permission or I/O error keeps the
  tree, as before.

### Added

- **`nix-develop-*` can join `retention.tmp_agents.name_globs` (TIN-7495).** It
  is opt-in. Every check of a `nix-shell.*` tree applies, and the folder also
  stays while the shell named by the pid in its name runs. `NIX_ATTRS_SH_FILE`
  and `NIX_ATTRS_JSON_FILE` now hold a tree as `TMPDIR` does.
- **`retention.tmp_agents.pressure.disk_used_percent` and `disk_stop_percent`
  start the pressure pass on the disk itself (TIN-7495).** Off by default. A
  root with a project quota reported 79 percent on a disk that was 95 percent
  full. Ages, guards and the interval are unchanged.
- **One info line a pass says why Git custody kept trees (TIN-5770).** It
  gives a count per reason. Each tree's own reason stays at debug level.

## [0.5.5] - 2026-12-17

### Added

- **`retention.tmp_agents.fixture_repos_with_remote` (default false) lets a
  pytest fixture repository go with its stale `nix-shell.*` tree when its
  config names a remote (operator ruling TIN-5770 2026-12-17).** It amends the
  TIN-7495 rule for that class only. A repository outside
  `fixture_repo_parents`, a `.git` file, linked work trees, an `[include]`, a
  recent change and a live reference still keep the tree. The config refuses
  to load with `max_age` under 24h, and the pressure pass ignores the setting.
  With the setting on, every fixture repository, with a remote or not, must
  sit in a numbered run (`pytest-of-*/pytest-N/`).

### Fixed

- **The `tmp_agents` pass keeps trees only the pressure pass kept (TIN-5770).**
  A tree that may be the TMPDIR of an idle interactive `nix develop` shell, one
  that holds a Nix GC root link and one that holds `.tinyland-keep` now stay,
  with the new setting on or off.
- **A fixture repository with `core.worktree`, a `config.worktree` file or an
  `[include]` placed after another section on one line is kept.** A work tree
  made elsewhere with `git init --separate-git-dir` leaves no trace in the
  config and is not detected.

## [0.5.4] - 2026-11-20

### Changed

- **Lane pin expiry spares pins in active use (TIN-5770, "Spare pins in
  active use").** 0.5.3 removed
  `/srv/fast-local/jess/gcroots/kitpip-0.1.0-x86_64-linux` on sting, a
  22-day-old link a running lane still used. Before a pass removes an
  expired link it now takes one process inventory (the bazel_bases one:
  `/proc` on Linux, `lsof` on Darwin). A link is spared when a process
  holds its target or a path under it as exe, cwd, root, open fd or
  mapping, or names the link or the target on its command line. A failed
  or partial inventory spares every expired link for that pass. Each link
  seen in use is stamped in `nix.pin_expiry_state_file`, and a link seen in
  use within `nix.pin_expiry_after` is spared too. Store atime is not used,
  because `/nix` is mounted `noatime` on sting and PZM. The `.keep` rule
  stands. The first time a link is spared for a reason, one receipt line
  records it with `"action": "spared"` and the reason; removal lines now
  carry `"action": "removed"`. An unreadable state file stops removals.
- **First window after upgrade.** When the state file is absent, the pass
  writes `observed_since` and spares every expired link until
  `nix.pin_expiry_after` has passed since then, with an `observing` receipt
  line. Upgrading from 0.5.3 removes nothing for 14 days.
- **Stamps every poll on Linux.** A `/proc`-only inventory stamps links in
  use on every poll, not only on GC passes. lsof runs only on the removal
  pass. Darwin stamps on GC passes only, because its only inventory is a
  full lsof listing.
- **Re-check before removal.** Each link is read again just before it is
  removed and kept if its target or mtime changed since the walk.
- **lsof listings (all lanes).** A listing killed by a signal, or with no
  final newline, is a partial inventory even when it printed output. This
  also applies to bazel_bases and the Bazel repository contents dedupe. On
  Darwin, pin expiry also counts a live process of this user that the
  listing does not name as a partial inventory.

## [0.5.3] - 2026-11-19

### Upgrade notes

- **Every new key in this release is inert by default (#186, TIN-5770).**
  With `nix.pin_expiry_roots` empty and `nix.critical_max_freed_per_pass`
  empty, no pass removes anything it did not remove in 0.5.2. The only
  default change is the state file, which gains the beside-active-work
  record (below).
- **`TestPropertyZeroYieldSoak` is deterministic (#186).** It drew four
  random polls, and the 0.5.2 Nix build failed it on two hosts on one draw.
  It now walks all 26 polls, 5 to 30 minutes, as subtests. Tests changed,
  product code did not.

### Added

- **Lane pin expiry (TIN-5770).** Set `nix.pin_expiry_roots` to lane
  directories (globs and `~` allowed) and a symlink there whose own mtime is
  older than `nix.pin_expiry_after` (default 14d) is removed before a due GC
  pass, so the pass can collect the closure the pin held. Only the link goes.
  A link is skipped when it is not a symlink, belongs to another user, does
  not point into the Nix store, is a profile generation link, sits under a
  `profiles` directory or the hook-pin directory, or is covered by a
  `.keep` file (beside it as `<link>.keep`, or in its directory or any
  directory above it inside the root). Each removal is one JSON line, with
  link and target, in `nix.pin_expiry_receipt_file`. `--dry-run` lists the
  links as `nix_pin_expiry` targets. `pin_expiry_max_depth` (6) and
  `pin_expiry_max_per_pass` (500) bound a pass. With no roots set it does
  nothing.
- `nix.critical_max_freed_per_pass` replaces `max_freed_per_pass` for a
  critical pass. The GC state file records `last_beside_active_work` and
  `last_beside_active_work_by` when a pass ran while Nix work was active.

## [0.5.2] - 2026-11-18

### Upgrade notes

- **The Nix package build passes its own tests on Darwin again (#183,
  TIN-5770).** The 0.5.1 package failed its test phase on Darwin, so every
  Home Manager switch that built it there failed. On petting-zoo-mini that
  was every switch from 2026-11-17T10:03Z. Tests changed, product code did
  not. The 13 podman prune-by-use tests skip off Linux, because the pass
  runs only on Linux. A new test pins the Darwin result: the pass reports
  `prune_by_use_linux_only` and asks podman nothing. Five Bazel repository
  contents tests skip their `gc_lock` part off Linux.
- **Every new key in this release is inert by default.** With none set, no
  rule removes anything it did not remove in 0.5.1. The one default change
  is how `retention.free_space_floor` logs and records a breach (below).
- **`retention.free_space_floor` logs once per breach (#184).** It logged an
  alert line every pass. It now logs once when a volume goes under
  `floor_gib` and once when it recovers. The state goes to the cycle report
  as `free_space_floors` and to the state file as `floors`. The floor
  removes nothing by itself. With `retention.tmp_agents.pressure` on, a
  breach on a `tmp_agents` root's volume runs the pressure pass at once.

### Added

- **`darwin_dev_caches.<family>.paths` (#184, TIN-5770).** Default empty.
  Darwin only, for the `pip`, `npm`, `uv`, `bun` and `opencode` families.
  It names a cache root moved off the compiled paths, for example by
  `UV_CACHE_DIR`. A listed root is trimmed entry by entry, oldest first, at
  moderate pressure or above: stale entries first, then down to `max_gb`.
  What it can remove: entries inside a listed cache root, never the root
  itself and never a top-level file. It removes only with
  `darwin_dev_caches.enforce: true`. An entry a live process holds stays, a
  held top-level file such as the cache's `.lock` keeps the whole root, an
  entry changed within the last hour stays, and an incomplete activity
  inventory keeps everything. A removed entry costs a re-download.
- **`retention.tmp_agents.pressure` (#184, TIN-5770).** Off by default
  (`enabled: false`, `delete: false`). While the volume holding a
  `tmp_agents` root is at or over `used_percent` (90), or under the
  free-space floor, it removes unheld top-level entries of that root,
  oldest first, until the volume is under `stop_percent` and over the
  floor. `stop_percent` 0 means `used_percent`. An entry is eligible when
  nothing inside changed within the pass's own `max_age` (6h, floor 1h).
  What it can remove: temp trees under a `tmp_agents` root that match
  `name_globs`, or every top-level entry with `all_names`, and top-level
  files with `include_files`. Every `tmp_agents` guard still applies. These
  also keep an entry: a Nix GC root in `/nix/var/nix/gcroots/auto` that
  points inside it, a `.tinyland-keep` marker or a `keep_if_contains` name,
  a mount point (an entry on another device than the root), a live
  `NIX_BUILD_TOP` inside it, and a `nix-shell.*` tree that may belong to a
  live interactive `nix develop` shell. A person's tree with no keep marker
  that has sat unchanged for `max_age` is not protected.

## [0.5.1] - 2026-11-17

### Upgrade notes

- **Stale Nix temp roots are now aged by their content and Git state (#180).**
  On by default, with no key, and it deletes less than 0.5.0. Before,
  `dev_artifacts.nix_temp_roots` aged a root by its own mtime only. Now a
  root is kept when any entry inside was modified within
  `nix_temp_root_stale_after`, or when a Git checkout inside has uncommitted
  or untracked changes, a stash, linked work trees or commits missing from
  every remote-tracking ref. A bare repository, a `.hg` or `.jj`, more than
  64 checkouts, a git probe that fails or runs past its timeout, an
  unreadable entry, or a walk over 100,000 entries or 5 seconds also keeps
  it. Such a root is kept for as long as that holds. A checkout with no
  remote and at least one commit keeps its root until something else
  removes it. A removal that fails part way touches the directories it
  emptied, so the content rule then keeps that root for
  `nix_temp_root_stale_after`.
- **Each Nix temp root removal now takes a fresh holder inventory (#180).**
  On by default. Immediately before each removal the lane checks the root's
  identity, protect paths, its own age, content and Git state, and then a
  process inventory. With no new key the inventory is fresh for every root.
  On a busy host that limits how many roots one temp scan path's share
  removes. On sting one inventory took 0.85 to 1.33 seconds, and the #181
  review measured about 5 roots in one 5 second share.
  `dev_artifacts.nix_temp_root_holder_max_age` (#181) trades that for a
  stated window: an inventory that started at most that long ago stands in,
  and a process that starts using a root inside the window is not seen. The
  key has no upper bound. A value such as `7d` lets one inventory serve the
  whole pass. A value that does not parse, or a negative one, means a fresh
  inventory.
- **`dev_artifacts.nix_temp_root_make_writable` changes directory modes
  (#181).** Off by default. With it on, the lane adds owner read, write and
  search permission to the root and to each directory in it that lacks one,
  in a root already chosen for removal. The repair runs after the holder
  check, so it widens the time between that check and the removal by up to
  100,000 directories. It checks the directory's device, not its mount, so
  a bind mount of the same filesystem inside a root is entered. It is Linux
  only and does nothing on other systems.
- **The three unit allowlists are assertions the daemon cannot check.**
  `dev_artifacts.temp_uninspectable_ok_units` (0.5.0),
  `home_lanes.uninspectable_ok_units` (#180) and
  `bazel_bases.uninspectable_ok_units` (#181) each name systemd user units
  whose unreadable processes no longer make the inventory incomplete. Each
  entry asserts that the unit holds nothing under that rule's roots. A
  process of the same user can join the listed unit's cgroup, and the
  assertion then covers that process too. The lists are separate: a unit
  listed for temp paths is not passed over by `home_lanes` or
  `bazel_bases`.
- **New keys and their defaults.** `home_lanes.uninspectable_ok_units` (`[]`),
  `bazel_bases.uninspectable_ok_units` (`[]`),
  `dev_artifacts.nix_temp_root_holder_max_age` (`""`, a fresh inventory per
  root) and `dev_artifacts.nix_temp_root_make_writable` (`false`). With all
  four left unset, the content and Git keeps and the fresh inventory per
  removal above still apply.

### Added

- **`home_lanes.uninspectable_ok_units` (#180, TIN-8526).** Default empty.
  On sting `home_lanes` removed nothing: the process inventory met the
  unreadable process of `cade-annotation-page.service` and kept every tree.
  A listed systemd user unit no longer makes the inventory incomplete. It is
  matched exactly on the last segment of the process's cgroup v2 path under
  this user's manager, as `dev_artifacts.temp_uninspectable_ok_units` is. The
  temp list is not read here. An unlisted unit is named in the keep reason.
  Linux only.
- **`bazel_bases.uninspectable_ok_units` (#181, TIN-8526).** Default empty.
  On sting `bazel_bases` removed nothing: "activity inventory incomplete: pid
  36521 (python3) fd unreadable", the process of
  `cade-annotation-page.service`. A listed unit, matched as the
  `home_lanes` list is, no longer makes the inventory incomplete. It removes
  only its own processes from the reasons. The temp and `home_lanes` lists
  are not read here, and the Bazel repository contents dedupe does not read
  this one. Linux only.
- **`dev_artifacts.nix_temp_root_make_writable` (#181, TIN-8526).** Default
  off. On sting all 34 roots the first 0.5.0 cycle tried failed with
  "unlinkat ...: permission denied" inside directories without owner write
  permission. With the key on, a root that passed its final check gets
  owner read, write and search permission on each such directory before
  removal. Only directories this uid owns on the root's device change. Each
  is opened relative to its parent without following a symlink, at most
  100,000 a root. Files keep their modes. A root whose path no longer names
  the checked directory is kept. A repair cut by the scan budget leaves the
  root for a later cycle. Any other repair error still tries the removal.
  A removal that fails does not end the pass: the lane goes on to the next
  root. A root that fails with permission denied is logged once at Warn as
  not deletable and skipped for the rest of the daemon's life.
- **`dev_artifacts.nix_temp_root_holder_max_age` (#181, TIN-8526).** Default
  empty: the final holder check takes a fresh inventory for every root. A
  duration lets an inventory that started at most that long ago stand in.
- **Per-path Info lines for stale Nix root and rebuildable directory
  removals (#180, TIN-8526).** `removed stale Nix temporary root` and
  `removed rebuildable directory in idle temporary root` each give `path`,
  `bytes` and `rule`. The Nix root line was at Debug, and the rebuildable
  directory rule logged nothing.

### Changed

- **Nix temp roots are checked again immediately before removal (#180,
  TIN-8526).** In 0.5.0 the holder inventory was taken once per cycle.
  Before each removal the lane now checks identity, protect paths, age,
  content, Git and a holder inventory, in that order.
- **The removal pass reads a Nix temp root's content before sizing it
  (#181, TIN-8526).** A root kept for recent content or Git state is not
  walked in full first, as the plan already did.
- **The temp process inventory resolves each scan path once per inventory,
  and each open file path once (#181, TIN-8526).** It maps the same paths to
  the same roots as before.

## [0.5.0] - 2026-11-17

### Upgrade notes

- **A host with an image pin no longer prunes dangling images (#178).**
  While `podman.protected_images` names an image or
  `podman.protected_images_file` is set, the warning and moderate passes skip
  `podman image prune -f`. The aggressive pass runs the moderate one and skips
  it too. That prune takes no reference exclusion, and a tag moved to a newer
  pull leaves the pinned image dangling. Hosts with no image pin prune as
  before.
- **`podman.prune_by_use: apply` replaces two prunes (#178).** On Linux
  rootless podman it skips the moderate age prune and the aggressive volume
  prune. The by-use pass removes old dangling volumes instead, and aggressive
  still prunes networks no container uses. `report` logs what the pass would
  remove and leaves both prunes in place. The default is `off`.
- **A missing keep file skips the by-use pass (#178).** A configured
  `podman.protected_images_file` that does not exist skips the pass with
  `protected_images_file_missing`, logged at WARN. In `apply` mode the age
  prune it replaces does not run either, so no image is removed by age. The
  older keep rule still reads a missing file as no pins.
- **Two keys change behaviour by default.** `bazel.repo_contents_dedupe`
  defaults to `true`, so an upgraded host removes unreferenced repository
  contents copies at moderate or higher (#176). Mount pressure now lifts
  zero-yield backoff once `policy.zero_yield_pressure_min_interval` has passed
  since the plugin's last run. It defaults to `1h` and is never under `5m`.
- Five more keys that are new since 0.4.3 act by default:
  `nix.max_busy_deferrals` (72) and `nix.max_busy_deferral_duration` (6h)
  release a Nix collection that 0.4.3 deferred without bound,
  `nix.min_gc_interval` (30m) blocks a collection within 30 minutes of the
  last one, `nix.max_freed_per_pass` (50G) caps each pass, and
  `policy.stalled_alert_cycles` (6) adds the stalled-mount warning.
- Four more changes apply when their keys are left unset.
  `dev_artifacts.temp_uninspectable_ok_comms` defaults to tailscaled,
  `(sd-pam)`, sd-pam and systemd, so the temp inventory no longer stops at
  those processes it cannot read. With `nix_temp_roots` on, a Linux host that
  0.4.3 left alone can now remove stale Nix temp roots at aggressive or
  critical. Under `monitored_mounts`, a mount with its own warning or
  critical threshold that leaves `threshold_moderate` and
  `threshold_aggressive` unset now takes its critical threshold for a global
  moderate or aggressive step that falls outside the mount's warning to
  critical band, where 0.4.3 applied the global step as it was.
  `bazel.disk_cache_max_age` (14d) makes the
  bazel plugin walk each disk cache and plan report targets, and it removes
  nothing. Where `bazel_bases` is enabled,
  `bazel_bases.early_walk_min_yield_mb` (256) and
  `bazel_bases.early_walk_max_duty_percent` (20) space early pressure walks
  further apart.

### Added

- **Podman prune by use, `podman.prune_by_use` (#178, TIN-8526).** On sting
  the podman plugin freed 0 bytes on every run and reached `zero_yield_count`
  414: at critical with `critical_system_prune: false` no image prune ran.
  The key takes `off` (default), `report` or `apply`. Any other value refuses
  to load the config. On Linux rootless podman the pass removes each image no
  container uses and each dangling volume once older than
  `podman.prune_images_age` (default 24h). An age under 1h skips the pass.
  Images go by ID and volumes by name, without `--force`. Image age is the
  later of build time and the time the image entered the local store. The
  pass runs at moderate and aggressive, and at critical whenever the broad
  system prune does not. Pins, protected labels and an unknown answer keep an
  item. Each removal is checked again with `podman inspect`, and a keep file
  that changed during the pass keeps everything left. A digest pin, bare
  64-hex or after `@`, keeps its image under any name or none: the pass asks
  `podman images --all --no-trunc --quiet --filter digest=<digest>` and
  compares the listed digests. A digest it cannot compare, or a listing with
  an error or an unexpected line, skips the pass and the older age prune.
  Darwin, a podman machine and the critical system prune are unchanged.

- **Stale home tree reaper, `home_lanes` (#174, lab A-082, TIN-5770,
  TIN-8526).** Off by default (`enable.home_lanes: false`) and report-only
  until `home_lanes.mode` is `apply`. Linux only. On sting on 2026-11-05
  `/home` sat at 93 percent and the daemon would have collected nothing
  there. Apply removes at moderate level or higher, at most
  `max_removals_per_cycle` (8) trees a cycle, largest first. It renames a
  tree aside first, and the next cycle finishes an interrupted removal.
  - Cache lanes: direct children of `cache_root` (`~/.cache`) that match
    `cache_lane_globs` (empty) and are idle for `cache_idle_after` (7d,
    floor 72h). Access times count.
  - Hermes installs: direct children of `hermes_installs_root` (empty) whose
    recorded checkout is gone from under a `hermes_checkout_roots` directory
    that exists, idle for `hermes_idle_after` (72h, floor 24h).
  - Stale work: direct entries of `stale_work_roots` (empty, for example
    `~/build`) with nothing modified within `stale_work_idle_after` (14d,
    floor 7d). Every Git checkout inside is asked about status, stash, linked
    work trees and commits missing from every remote-tracking ref. Any yes,
    a failed or timed-out `git`, a bare repository, `.hg` or `.jj` keeps the
    entry. A deleted remote still reads as pushed.
  - `free_target_gb` (0, no target): apply reads the root's free space
    before each removal and stops on that mount at the target, or when free
    space cannot be read.

  Cache lanes and Hermes installs keep a tree with `.git`. Every class keeps
  a tree with agent-session data, a live holder or a kernel file lock on any
  file. An incomplete process inventory (`uninspectable_ok_comms`: tailscaled,
  `(sd-pam)`, sd-pam, systemd) or an unreadable lock table keeps every tree.

- **Bazel repository contents dedupe and a stall alert (#176, TIN-5770).** On honey
  on 2026-11-14 `/home` reached 99 percent. One repository contents cache key
  held 287 UUID copies (98 GB) of one rules_python repository, and the plugin
  measured the 101 GB tier as 96 KiB from its top level. It now measures
  repository caches by entry within the existing 30 second bound. It removes
  unreferenced copies of a key at moderate or higher levels, also while a
  Bazel server runs. `bazel.repo_contents_dedupe` (default `true`) turns this
  off. It keeps every copy an output base's `external/` symlink
  resolves to, the newest `bazel.repo_contents_keep_recent` (3) unreferenced
  copies, copies used within `bazel.repo_contents_min_age` (72h) and copies a
  process holds. It takes Bazel's `contents/gc_lock` exclusively only to rename
  a batch of at most 8 copies into `contents/_trash/`, removes them after
  releasing it, and skips while a Bazel command holds the lock. A mount that stays critical for `policy.stalled_alert_cycles`
  (6) cycles while every plugin reclaims nothing gets a warning and a
  `stalled_mounts` report entry.
  The over-budget whole-tier rule no longer deletes a repository cache that
  holds a referenced copy or duplicate copies; the dedupe class reclaims it
  instead. Discovery follows a top-level `_bazel_*` symlink in a root by one
  hop, so sting's `~/.cache/bazel/_bazel_jess` cache is measured.

- **Podman keep rule: `podman.protected_labels` and
  `podman.protected_images_file` (TIN-5770).** On sting on 2026-10-28 the
  plugin pruned the mail-lacein harness's pinned rspamd and postfix images and
  a live run's networks and volumes. No prune now removes a resource that
  carries a protected label, an image named in the keep file (re-read every
  cycle) or an image, network or volume any container uses. The aggressive
  level prunes volumes and networks before stopped containers and no longer
  runs `system prune -f --build`. An unreadable keep file skips the age prune.

- **`retention.tmp_agents.fixture_repo_parents` lets remote-less pytest
  fixture repositories go with their stale `nix-shell.*` tree (operator
  ruling TIN-7495 2026-10-29, "Allow removing remote-less fixture repos").**
  The 2026-10-29 sting dry run kept 77 stale roots (2.57 GiB) only for the
  `git init` fixtures pytest leaves under `pytest-of-jess/pytest-N/`. A `.git`
  directory below a `pytest-of-*` element whose config has no remote and no
  include, and that has no linked work trees, no longer keeps the tree. A
  fixture repository with a remote, a `.git` file, and any repository
  elsewhere still keep it.

- **`retention` plugin: age retention for stale temp roots and Cargo build
  directories, a free-space floor alert and Darwin leftovers (TIN-7495,
  TIN-3082).** On 2026-10-27 sting's 64 GiB `/srv/fast-local/tmp-agents`
  quota had 2.1 GB free with 2409 `nix-shell.*` roots; their
  `pytest-of-jess` subtrees allocated about 13.3 GB (the staged 16.8 GB
  gguf files are sparse and allocate nothing). `tmp_agents` removes a
  `nix-shell.*` root once nothing inside changed for 24h and no process holds
  it by cwd, open file, mapping, command line or `TMPDIR`; `cargo_targets`
  removes Cargo build dirs under `/srv/cache/{user}/cargo/build` older than
  7d while no cargo or rustc runs; `free_space_floor` alerts on any volume
  under 10 GiB (`/System/Volumes/Data` on Darwin); `darwin_leftovers`
  reports superseded Fusion webdeploy builds and the Claude `vm_bundles`
  directory. Off by default, and every deleting rule reports only until its
  own `delete` flag is true. Sizes are allocated blocks, so sparse files
  count what they occupy.
- **`bazel.disk_cache_max_age` expires individual disk cache entries
  (TIN-3082).** `ac/` and `cas/` entries whose later of atime and mtime is
  older than 14d are reported, and removed only with
  `bazel.disk_cache_age_delete: true`, never while a Bazel client runs.
- The process inventory can read environment variables (`EnvVars`): a
  `nix-shell` holds its temp root only through `TMPDIR`, with no descriptor
  there.

- **`podman.protected_images` keeps pinned images through the moderate age
  prune (xlr_gangbox TIN-7255).** On honey `/home` sat above the 80 % moderate
  level, so `podman image prune -af --filter until=24h` ran about hourly and
  deleted the 2.6 GB `docker.io/kicad/kicad:10.0.7` image between KiCad runs
  (`until` keys on the image creation date). Podman's prune has no reference
  exclusion, so with a non-empty list the plugin lists the age-eligible images
  and removes each with `podman rmi` by name, skipping protected, in-use and
  read-only images. An empty list (the default) keeps the old command.

### Fixed

- **A non-dumpable user service no longer stops the temp lane (#177,
  TIN-8526).** On sting the temp inventory stopped at a python3 process of
  `cade-annotation-page.service`, whose server makes itself non-dumpable. The
  kernel refused its own user that process's cwd and open files, so it kept
  every temp root of every temp scan path. The new
  `dev_artifacts.temp_uninspectable_ok_units` (default empty) lists systemd
  user units whose unreadable processes leave the inventory complete. The
  unit comes from `/proc/<pid>/cgroup` and counts only for a single cgroup v2
  line under this user's manager, with slices and then a `.service` or
  `.scope` as the last segment. An entry is the operator's assertion that the
  unit holds nothing in a temp root: the daemon cannot check it. An unlisted
  unit is named in the reason so the operator can review it. Linux only.
- **The temp lane's inventory deadline is a key (#177, TIN-8526).**
  `dev_artifacts.temp_activity_probe_timeout` (default 10s, the value that
  was fixed in code) bounds one process inventory. On sting a full inventory
  took 7 to 12 seconds, and a cut inventory keeps every temp root that cycle.
- **A critical Nix GC pass can have a lower busy bound (#177, TIN-8526).**
  `nix.critical_max_busy_deferrals` (default 0, off) releases a pass at
  critical level after that many consecutive busy deferrals, sooner than
  `max_busy_deferrals` and `max_busy_deferral_duration`. The released pass
  runs behind the same hook-path pins and serialization lock. Plans carry the
  value in `critical_max_busy_deferrals` metadata.
- **An SSH session no longer stops the Bazel output-base reaper (TIN-5770,
  R-C645).** OpenSSH's session process is non-dumpable, so the kernel refuses
  its own user its `/proc` links for the whole session. The inventory read that
  as incomplete and refused the cycle. On honey on November 7, 2026 every apply
  cycle logged `removed=0` with 51 bases eligible, while `/home` was at 96
  percent. The inventory now passes over such a process only when its parent
  chain in `/proc/<pid>/status` proves it: a root `sshd` or `sshd-session`
  parent, and root sshd ancestors up to pid 1. A process that renames itself
  fails that check, and any other unreadable process still refuses the cycle.
  The cycle line and `last-cycle.json` carry `inventory_skipped`, the distinct
  pids across every inventory in the cycle, and the first five
  `inventory_skipped_pids`. An eligible row and its `removals.jsonl` line name
  the sessions its own inventories could not read. Only `bazel_bases` opts in.
  The docs no longer claim `sshd-session` is unreadable only during session
  setup. A base held only by a path now goes with a session open, and
  `docs/configuration.md` lists those holders. A live build keeps its base
  through the lock.

- **A due Nix GC pass with `nix-collect-garbage` off PATH is no longer
  silent (issue #163, lab TIN-5770).** On petting-zoo-mini the launchd agent's
  PATH missed `/nix/var/nix/profiles/default/bin`. Every due pass returned at
  DEBUG without counting anything, while the cycle report said `nix: ran` and
  `/nix` fell from 18.1 to 9.8 GiB free; a manual `--once` from a login shell
  freed 15.8 GiB. Now the pass is a counted deferral (`last_deferral:
  nix_unavailable`) logged at WARN with the PATH searched, and at ERROR past
  `max_busy_deferrals` / `max_busy_deferral_duration`. It is never counted as
  an attempt, so the next poll retries it.
- **Darwin process inspection no longer holds Nix GC off without bound
  (issue #160, lab TIN-5770).** On petting-zoo-mini every due pass, periodic
  and pressure alike, deferred while `/nix` filled to 99%: `kern.procargs2`
  returns EINVAL for another user's process and for a zombie, so a root
  LaunchDaemon `/bin/bash` watchdog failed the whole active-Nix-process
  inspection, and a failed inspection was never released. Now a zombie or
  exited PID is skipped; an interpreter whose argv is unreadable is judged by
  the setuid `ps` command line (naming a Nix client anywhere keeps it busy,
  naming none skips it at DEBUG); a comm that names a Nix client stays busy
  as before. A failed inspection falls under `max_busy_deferrals` /
  `max_busy_deferral_duration` like active work. Hook-pin, serialization
  marker and GC-lock deferrals are now counted in the GC state
  (`last_deferral` names the cause) and logged at ERROR past the bound, but
  are never bypassed. The inspection error names the process UID.
- **Mount pressure lifts zero-yield backoff, at most hourly (lab sting,
  2026-10-19; operator ruling 2026-10-19, "Quota pressure retries").** The
  bazel, cache, dev-artifacts, archive-lifecycle and podman plugins sat in
  `zero_yield_backoff` for 6h while sting's dev-seat project quota
  (`sting-devseat-177`, `/srv/fast-local/jess`) was at moderate or
  critical: only a higher level, a config change, the host's
  `emergency_free_gb` floor or cleared pressure lifted it. Now any monitored
  mount at moderate or higher lifts it too (`zero_yield_lifted:
  mount_pressure`), but only once `policy.zero_yield_pressure_min_interval`
  (default `1h`, never under `5m`) has passed since the plugin's last run, so
  a plugin that keeps reclaiming nothing under pressure cannot run every
  poll. The default lives in code, so hosts whose rendered config omits the
  key get it.
- **Package and Bazel-generated `.claude` copies no longer pin output bases
  (lab sting, 2026-10-19).** The TIN-5268 per-repository name rule counted a
  `.claude` (or `.codex`, `.pi`, ...) directory as session data wherever it
  appeared, so `bazel_bases` kept nine bases idle 55-93 h (134 GiB) for the
  `.claude` directories that npm packages ship (`cytoscape@3.34.1`,
  `nanoid@3.3.12`, `resolve@1.22.12`, `dockerode@4.0.10` under
  `execroot/_main/bazel-out/.../node_modules/`) and that a fetched
  repository carries (`external/spear_resumes+/.claude`). A session-named
  directory now counts as such a copy in exactly two shapes:
  - an npm package's own directory, `node_modules/<pkg>/` or
    `node_modules/@<scope>/<pkg>/`, where `<pkg>` has a `package.json` and
    no `.git` (the four packages publish `.claude/settings.local.json`);
  - a fetched repository's own `.claude` at `<base>/external/<repo>/` in an
    output base whose `execroot`, `external` and `server` are directories
    and whose `lock` and `DO_NOT_BUILD_HERE` or `javalog.properties` are
    regular files, with no `.git` in `external/` or `<repo>`.

  Either way it must hold no session signature: `worktrees`, `projects`,
  `sessions`, `file-history`, `todos`, `plans`, `shell-snapshots`,
  `qa-reports`, `memory`, `resurrect`, `*.jsonl`, `*.sqlite*` or `*.db`. The
  external shape also rejects `settings.local.json`, `agents` and
  `commands`. Every other place in an execroot, `bazel-out` or sandbox,
  every clone, and every session name other than `.claude` outside the npm
  package shape stay denied. The symlink-resolved path is still judged, so a
  `node_modules` link into a real working tree stays denied. The
  home-relative stores, uid and absolute stores, temp names and a working
  tree's own `.claude` are denied as before. The same rule applies in the
  `deny` checks, the `bazel_bases` measuring walk, `shm_scratch` and the
  shared temp sweeps (operator ruling 2026-10-19, "Approve narrowing").
- **bazel_bases keeps a base candidate holding a nested git root.** Beside
  the top-level `.git` check, a `.git` anywhere under a candidate's
  non-generated directories, or at the top of `execroot/`, `external/` or
  `sandbox/` (a repository merely named so), keeps it whole.
- **Early bazel_bases walks keep a duty share (lab sting, 2026-10-17).** One
  removal of any size reset the wait before the next early pressure walk to
  5 minutes, so on sting walks of 90 s to 25 min ran back to back, each
  removing one 45 MiB-3 GiB base. An early walk now counts as empty unless
  it removes `early_walk_min_yield_mb` (default 256), and the next one waits
  at least the last walk's duration times `(100 - duty) / duty`
  (`early_walk_max_duty_percent`, default 20).
- **dev_artifacts deleting lanes skip protected trees.** The node_modules,
  `.venv`, Rust `target` and Zig lanes no longer walk or size directories
  under `protect_paths`, which they never delete from. On sting they walked
  and sized the protected git checkouts on every run.
- **Byte backoff measures the gated plugins only (lab sting, 2026-10-17).**
  Bytes from a level-independent plugin (the nix plugin's GC of `/nix`,
  `bazel_bases`) no longer count as byte progress, and a cycle in which only
  level-independent plugins ran no longer counts as a cleanup attempt. A
  host free-space delta counts only in a cycle where a ladder plugin ran.
  On sting every hourly Nix GC released byte backoff on a full
  `/srv/fast-local` and re-armed a critical cycle of every plugin. Reports
  carry `ladder_bytes_freed` and each plugin's `level_independent`.
- **A mount's band keeps global steps out of it.** A global moderate or
  aggressive threshold applies to a monitored mount only when it lies inside
  the mount's own warning-to-critical band. A mount with warning 92 read as
  moderate from the global 85, below its own warning line.
- **The gcroot-unregister foreign-owner test reads the owner instead of
  assuming uid 0.** `TestGCRootUnregisterRefusesAnotherUsersLink` uses
  root's profile links as the foreign out-link and expected `owned by uid
  0`. GloriousFlywheel runner images install Nix as uid 1001, so root's
  profiles belong to uid 1001. Their unsandboxed `nix build` ran the test as
  `nixbld1`. The helper refused the link correctly (`owned by uid 1001, not
  the list owner 60801`), but the literal check failed the package's check
  phase. Every `Nix package` CI run since #149 failed this way, as did lab's
  x86_64 build. The test now asserts the owner it reads and exactly one
  refusal. The refusal logic is unchanged.
- **Active Nix work is an exact shape, not a "nix" prefix (lab R-C744,
  R-C797).** Only an exact client name with a store-writing argv shape
  defers a GC pass. `nixd`, `nixd-attrset-eval`, `nil`, `nix repl`, queries
  and nix-direnv hooks no longer do: on sting a 22-hour emacs nixd LSP
  deferred every pass.
- **Busy deferral is bounded.** `nix.max_busy_deferrals` (default 72) and
  `nix.max_busy_deferral_duration` (default 6h) release the next due pass
  after that many consecutive deferrals or that long, still behind the
  hook-path pins and the serialization lock, logged at ERROR. The run is
  the `deferred_passes` gauge in `nix.gc_state_file` and the plan metadata.

### Added

- **RAM-backed scratch reaper, `shm_scratch` (lab R-C856).** Off by
  default. A level-independent Linux plugin that removes top-level
  directories of tmpfs roots (default `/dev/shm`) whose newest change is
  older than `shm_scratch.idle_after` (floor 24h) and that no process holds
  through its cwd, root, an open file, a memory mapping or its command line.
  An incomplete process inventory keeps everything; files, symlinks, other
  users' trees, Git trees and agent-session data (TIN-5268) are never
  touched; every check runs again just before removal; `mode: report` plans
  only. On sting, 12 GiB of agent scratch in `/dev/shm` pinned 7.1 GiB of
  RAM and kept the zram swap full.

- **bazel_bases walk scope.** `skip_paths` (trees never walked) and
  `root_pressure` (per-root pressure start and stop lines).
- **Escalating byte backoff.** While byte backoff is engaged, every ladder
  attempt that frees less than `byte_progress_min_mb` doubles the interval,
  up to `policy.byte_backoff_max`; progress resets it. With the defaults
  (30m cooldown, 30m maximum) the interval is unchanged.
- **Per-mount ladder and target.** `monitored_mounts[].threshold_moderate`,
  `threshold_aggressive` and `target_used_percent`. A mount's set thresholds
  must ascend; `--target-used-percent` replaces every mount's target.
- **Darwin Nix GC readiness (lab R-C815).** `nix.gc_lock_file` serializes a
  GC pass with a fallback collector through a shared flock(2) file, and
  `nix.gc_defer_paths` defers a pass while a switch or delivery marker
  exists. On Darwin, hook-pin session start times now come from `sysctl
  kern.proc.uid` and `kern.procargs2`, so pins are released there as on
  Linux instead of being kept forever.
- **Nix GC cadence.** The nix plugin is level-independent: it collects under
  pressure and at least every `nix.periodic_gc_interval`, and never twice
  within `nix.min_gc_interval` (default 30m), even at critical.
  `nix.max_freed_per_pass` (default 50G, `--max-freed`) bounds each pass.
- **Hook-path safety.** `nix.hook_pin_files` (Claude `settings.json`, Codex
  config): every store path they reference is rooted under
  `nix.hook_pin_dir` on every poll and released only once no session that
  started while it was referenced is alive. `nix.hook_pin_required` refuses a
  GC pass whose pins could not be established.
- **Root jobs, no sudo.** `tinyland-cleanup gcroot-unregister` (with
  `--report-only`, stale-list and recreated-root refusal, link age re-check,
  non-blocking list open and bounded receipts) and `tinyland-cleanup
  profile-prune --keep-previous 0|1`, with hardened systemd units shipped in
  `share/tinyland-cleanup/systemd/`.
- **Agent-session trees.** Stale out-links under `claude-*`, `codex*` and
  `.tmp*` temp entries are listed only after `nix.agent_tree_idle_after`
  (7d) and while no live process works in the tree.
- **nix-direnv checkouts** are found by walking up for `.git` or `.jj`, a
  stat error keeps the roots, and the 7-day rule applies to every `.direnv`.
- **Stale indirect GC roots are listed for a root unregister job.** With
  `nix.reap_stale_gc_roots: true` the nix plugin, before its dry-run
  preflight, finds nix-direnv roots of a checkout not loaded within
  `nix.direnv_gc_root_stale_after` (default 7d) or no longer a git checkout,
  and store out-links under `nix.temp_gc_root_paths` (default
  `dev_artifacts.temp_scan_paths`) older than `nix.temp_gc_root_stale_after`
  (default 72h), and writes them to `nix.gc_root_candidates_file`, one
  `<auto entry name>\t<out-link>` line each. A root job on the host
  re-checks each line and removes only the `/nix/var/nix/gcroots/auto`
  entry. The reaper holds no privilege and never deletes the out-link, so
  agent-session trees and `.direnv` directories keep every file. Roots under
  a `gcroots` or `profiles` path component and Bazel rules_nixpkgs out-links
  are never listed. Off by default, and report-only without a file. The
  nix-direnv flake-input roots pin flake sources, which a host that keeps
  only outputs should not retain.

### Fixed

- **The temp lane no longer stops for good on a non-dumpable helper.** On
  Linux the temp lane reads every same-user process's cwd and open files, and
  one it could not read made the activity inventory incomplete, which
  preserves every temp scan path. The kernel does not let a user read those
  links for some of its own processes: the tailscaled SSH incubator
  (`tailscaled be-child ssh`), the `systemd --user` manager and `(sd-pam)`.
  On sting that skipped every temp scan path on every cycle from 2026-10-06,
  while `/srv/fast-local/tmp-agents` filled with stale `nix-shell.*` and
  `nix-develop-*` roots. The new `dev_artifacts.temp_uninspectable_ok_comms`
  (default `tailscaled`, `(sd-pam)`, `sd-pam`, `systemd`) lists command names
  whose unreadable cwd or open files leave the inventory complete, the rule
  `bazel_bases.uninspectable_ok_comms` already applies to its own lane.
  Zombies are always ignored. Any other unreadable same-user process still
  preserves every temp root, and the warning now names its pid and command.
- **Temp roots are taken oldest first.** `temp_scan_max_roots` bounds the
  roots one cycle inspects per temp scan path. The lanes took roots in name
  order, so a path with more roots than the budget spent it on the same
  lexically first roots every cycle. They now take the oldest first: the
  stale roots most likely to be reclaimed go first, a reclaimed root leaves
  the list and the next cycle reaches further. The cut is still reported in
  `temp_scan_paths_truncated` and `scan_truncated_paths`.
- **`nix_temp_root_min_mb: 0` reaps empty stale Nix roots.** Zero used to
  mean the 1 MB default, so an empty stale `nix-develop-*` root, which costs
  an inode and no bytes, was never reaped. Zero now sets no floor; a negative
  value means the default. The default stays 1.

## [0.4.3] - 2026-10-13

A hotfix for a daemon that could stop for good. On one host the cache plugin
waited sixteen hours on a `go env GOCACHE` child that never returned; plugins
ran one after another with no deadline, so nothing else ran, and the service
manager saw a live process and reported it healthy. Ending that child by hand
moved the wedge to the next command with no deadline, `limactl list`.

### Fixed

- **Every external command has a deadline.** All commands a plugin starts go
  through `commandContext`, `reclaimCommandContext`, `offlineCommandContext`
  or `restartCommandContext` (`plugins/exec_deadline.go`). A command whose
  caller set no deadline gets one by class: 60s for probes and listings
  (`policy.exec_timeout`, per plugin in `policy.exec_timeouts`), 15m for
  commands that delete or prune (`policy.exec_reclaim_timeout`), 2h for a VM
  stop or a disk image conversion, 10m for a VM start. At the deadline the
  child gets SIGTERM, then SIGKILL after 5s, and a grandchild left holding
  the output pipe no longer keeps the caller waiting. The kill is logged and
  reported as `wedged:<command>` in the plugin's `wedged_commands`. Once a
  program has hung in a plugin run, that run does not start it again (a VM
  start is always attempted). A deadline the caller chose is used as given.
  A test fails the build if a bare `exec.Command` or `exec.CommandContext`
  returns to the plugins package.
- **Plugin watchdog.** Each plugin runs under a deadline
  (`policy.plugin_timeout`, default 45m; per plugin in
  `policy.plugin_timeouts`). At the deadline its context ends, which
  terminates its commands, and the report carries
  `wedged: deadline_cancelled`. A plugin that still does not return within
  30s is left behind: the cycle goes on to the next plugin and reports
  `wedged: deadline_abandoned`. Until that run returns the plugin is skipped
  with `skip_reason: plugin_wedged`, so it never runs twice at once. Dry-run
  planning is covered the same way.
- **The Go build cache is located without starting `go`.** `GOCACHE` comes
  from the environment, then the go/env file (`go env -w`, `GOENV`), then the
  default `go-build` directory under the user cache directory, which is the
  rule `go` applies itself. `go env` is no longer run anywhere.
- A VM start that follows a stop by this daemon now runs even when the
  plugin's context has ended, so a compaction cut short does not leave the
  VM down.
- Agent-session temp trees are kept by every lane (TIN-5268, R-W17 item 4).
  The compiled deny set now names `claude-*`, `codex*`, `.tmp*` and `pi-*`
  directly under `/tmp`, `/private/tmp`, `/var/tmp`, `/private/var/tmp` and
  `$TMPDIR`; before, it named `claude-<uid>` and `tmux-<uid>` only, and the
  cache plugin's temp sweep aged out files in the others at every level.
  `dev_artifacts` did not consult the set at all: at aggressive or critical
  its harness-scratch lane deleted an idle `claude-<uid>/<project>/<session>`
  directory, and its generated-artifact lanes deleted `node_modules`,
  `.venv`, `target` and zig trees inside a session tree. It now adds the same
  names under every temp scan path to `protect_paths` for the cycle, so the
  default `harness_scratch` pattern (`claude-*`) no longer deletes anything.
- `bazel_bases`: in apply mode a root whose mount stayed at or above the
  pressure line was walked again five minutes after every walk, even when the
  plugin could relieve nothing there: a data volume full of other things, or
  a mount whose only bases are live or kept for what is inside them. The
  early pressure walk now needs a reason to expect a removal on that mount:
  the last cycle deferred a base there, or a base it kept as recently used
  has since passed its pressure window. Otherwise the discovery interval
  applies. A walk that was cut short keeps the early walk, and every
  consecutive apply cycle that removes nothing doubles the wait before the
  next early walk, up to the discovery interval.

### Changed

- **Bounded memory.** The daemon sets a Go soft memory limit of 256 MiB
  (`policy.memory_limit_mb`; `GOMEMLIMIT` wins; negative for none) and
  returns freed heap to the OS after each cycle. Directory sizing reads a
  directory in batches of 1024 entries instead of all at once, unsorted
  (`plugins/streamwalk.go`): sizing 40,000 entries holds about 150 KiB live
  where `filepath.Walk` held 2.6 MiB, and the gap grows with the directory.
  Walks that delete as they go, or resume from a cursor, are unchanged.
  `git ls-files` output is read as a stream, and dev-artifacts keeps the
  tracked-file lists of the 8 most recent repositories instead of every
  repository a scan visits.
- These are bounds, not a measured saving on the host they were tested on.
  Run side by side on one host with its live config, a full dry-run cycle
  peaked at 68 MiB resident on 0.4.2 and 70 MiB on 0.4.3; single runs of
  either ranged from 56 to 112 MiB with host activity. That host's service
  was pinned at a 512M cap, and the process was never the cause: the rest
  was reclaimable kernel directory-entry and inode cache charged to the
  service's cgroup by the scans, which the kernel drops under pressure. A
  service memory cap on this daemon measures that cache, not its heap.

### Added

- `bazel_bases`: structural Bazel/omux output-base reaper (R-C644, R-C645;
  a port of the lab R-C622/R-C632 seat reaper). Finds output bases by
  structure under its roots, keeps any base with a live server, a process
  naming or holding anything under it, a held lock (Linux `/proc/locks`;
  Darwin `F_GETLK` plus an `flock` probe), a `.git` entry, a git-tracked
  file or a mount point inside, and removes the rest by fresh re-check,
  Bazel's own lock, rename aside, re-check and delete. Eligible after 12h
  idle; on a mount at or above 70% bytes or inodes after 2h, largest first,
  until both are below 60%. Level independent: it runs at every cleanup
  level and is never held back by cooldown, byte backoff, zero yield or a
  met free-space target. `mode: report` writes `last-cycle.json` and
  `candidates.tsv` and removes nothing. In `apply` mode the `bazel` plugin
  keeps every output base it finds, so there is one owner. A base is also
  kept when its measuring walk finds an agent-session directory, cannot read
  a directory, or cannot finish, including a base first measured at removal
  time. A server or client that names the base through a symlinked
  `--output_base` spelling still keeps it.
- TIN-5268 agent-session deny set, compiled in (`plugins/agentsession.go`):
  Claude, Codex, gstack, Pi, Kimi, Junie, OpenCode, crush, fuzzybot, cmux
  and tmux stores, per-repository session directories, and the host
  harness/tmux temp stores (including `/run/user/<uid>/tmux-<uid>`). Symlinked stores are denied at their physical
  path too, and removing an ancestor of a store is refused.
  `agent_session.extra_paths` only adds; `agent_session.bazel_base_carveouts`
  lets `bazel_bases` alone remove structural bases under a named carve-out
  (the oauth-mux output roots under CODEX_HOME). The bazel plugin and the
  shared temp sweeps (`deleteOldFilesSameDevice`,
  `deleteOldFilesOwnedByUserSameDevice`) now honour the set.
- `LevelIndependent` plugin interface: the daemon runs such plugins at
  cleanup level none and outside the cooldown, zero-yield and target-free
  gates.

## [0.4.2] - 2026-10-04

### Added

- daemon: bounded repeated logs (TIN-3342). In daemon mode a log line is
  emitted when its content changes and otherwise at most once per
  `policy.log_repeat_window` (default 1h; Error lines at least every 15m),
  carrying `repeats_suppressed`. Drifting measurements (`free_gb`,
  `used_percent`, free-space deltas) are not a change, so `disk status` is
  logged on level changes rather than every poll; a new `reason` or
  `retry_at` is logged at once. An unchanged cycle report is written as one
  `cycle unchanged` line (JSON: `{"report":"unchanged",...}`) with `reason`,
  `next_retry_at` and `next_cycle_at`. `0s` disables it; operator runs are
  never throttled.
- `tinyland_sim` build tag and `packages.sim` flake output (TIN-3342): a
  consumer-test build that reads disk statistics from
  `TINYLAND_CLEANUP_SIM_DISKSTATS` instead of statfs, so a consumer can hold
  the daemon under byte pressure without filling a disk. Never compiled into
  a release or the default package; `--version` reports `SIMULATION BUILD`.

### Fixed

- dev-artifacts: per-root scan budgets (TIN-3342, #129). A workspace root
  that uses its whole share of the scan budget is now truncated on its own:
  it is reported as partial evidence (`workspace_roots_truncated`,
  `scan_truncated_paths`) and the pass continues with the next root, the
  remaining artifact families and the next scan path, instead of ending the
  whole dev-artifacts pass. Each artifact family (node_modules, venv, Rust,
  Zig) walks each scan path against its own pool of `scan_max_entries` and
  `scan_max_duration`, as in v0.4.1; root truncations no longer stop the
  later families, so a cycle can now spend every family's pool. The shared
  deadline bounds the temp, transcript and agent-worktree lanes, and the
  shared entry count (which family entries fold into) bounds the
  post-workspace lanes; when the shared budget is exhausted the remaining
  walks stop and the global cache lanes (Go build cache, pnpm, Haskell,
  LM Studio) still run, because they do not depend on walk evidence.
- dev-artifacts: per-root shares carry over. Each workspace root and temp scan
  path gets what its lane has left divided by the roots still to come, so
  roots that use less than their share leave the rest to later roots instead
  of an even split that truncated large roots while small ones left budget
  unused.
- daemon: the next cycle is scheduled a full `poll_interval` after the previous
  cycle completes, replacing the fixed ticker. A cycle that outlasts the
  interval is no longer followed by an immediate catch-up cycle; one warning is
  logged per overrun streak (TIN-3342).
- state: `state.json` is written atomically (temp file, fsync, rename). An
  undecodable state file is renamed to `state.json.corrupt-<timestamp>` and the
  cycle continues with fresh state, instead of disabling cooldown accounting
  for every later cycle (TIN-3342).

### Added

- JSON report: `cycle_duration_ms`, `next_cycle_at` (daemon mode) and
  `state_quarantined`.
- daemon: byte backoff (TIN-3342). After `policy.byte_no_progress_limit`
  (default 3) consecutive cleanup cycles under byte pressure that reclaim less
  than `policy.byte_progress_min_mb` (default 256 MiB), plugins stop bypassing
  cooldown and run at most once per `min(cooldown, policy.byte_backoff_max)`
  (default cap 30m), including at critical level. It never engages below
  `policy.emergency_free_gb` (default 20 GiB free), for `--level` or
  `--dry-run` runs, or right after the byte level rises. The counter persists
  in `state.json` (state version 2).
- daemon: zero-yield suppression (TIN-3342). After `policy.zero_yield_limit`
  (default 2) consecutive runs of a plugin that each reclaim less than
  `policy.byte_progress_min_mb`, that plugin is skipped for
  `policy.zero_yield_backoff_base` (default 30m), doubling per further
  zero-yield run up to `policy.zero_yield_backoff_max` (default 6h). It runs
  early when the level rises above its last run, when the config or binary
  version changes, after pressure clears, or below `policy.emergency_free_gb`,
  and never applies to `--level`, `--dry-run` or `--plugins` runs,
  `policy.zero_yield_exempt_plugins` or `apfs-snapshots`. In a 24-hour simulation pinned at 95% used with nothing
  reclaimable, a plugin runs 8 times instead of 288.
- JSON report: `next_retry_at`, and per-plugin `zero_yield_count`,
  `suppressed_until` and `zero_yield_lifted`; `skip_reason` gains
  `zero_yield_backoff`.
- JSON report: dev-artifacts plan metadata `workspace_roots_truncated`,
  `scan_budget_shared_exhausted`, `scan_root_share` (`carry_over`) and
  `scan_sizing_entries_visited` (entries visited while sizing artifact
  directories; counted and reported, not enforced against the entry budget).
- JSON report: `byte_no_progress_count`, `byte_backoff`,
  `byte_backoff_reason`, `byte_backoff_seconds`, `emergency_free_bytes`,
  `host_byte_level_after`, and per-plugin `retry_at`.

## [0.4.1] - 2026-10-02

### Fixed

- dev-artifacts: `temp_scan_max_roots` is now enforced per temp scan path, as
  documented, instead of as one budget shared across all `temp_scan_paths`; a
  crowded `/tmp` no longer starves later temp paths. Entry and duration budgets
  are split evenly across temp paths so total work stays bounded.
- dev-artifacts: paths that fail removal with `EACCES`/`EPERM`/`EBUSY` are
  remembered for the daemon's lifetime and logged once, instead of being sized
  and retried every cycle.

## [0.4.0] - 2026-10-02

### Removed

- The `gitlab-runner` plugin and its `enable.gitlab_runner` key. No GitLab
  runners remain in the estate. Config decoding is strict, so a config that
  still sets `enable.gitlab_runner` is rejected (exit 2); delete the key.
- The Darwin release tarballs. They were unsigned, undocumented and
  unconsumed; Darwin hosts build from source through Nix. Releases now carry
  the Linux amd64/arm64 tarballs and RPMs.

### Added

- Bazel orphan reaper: output bases whose `DO_NOT_BUILD_HERE` workspace no
  longer exists are reaped after `orphan_stale_after` (default 7d), bypassing
  `keep_recent_output_bases` but never active-use evidence or
  `protect_workspaces`. Ambiguous readings (unreadable marker, unmounted
  volume) fail closed (#124).
- `archive-lifecycle` plugin: retires archive staging pre-images only after
  proving every file is already in the archive target at the same
  uncompressed size (exact copy, gzip ISIZE, or zstd Frame_Content_Size),
  re-verified immediately before deletion. Inert until `sources` are
  configured (#125).
- `agent_transcript_codec`: transcript compression writes zstd by default
  (`.jsonl.zst`, vendored klauspost/compress); gzip stays selectable and an
  unknown codec is refused. Existing `.jsonl.gz` files are never re-encoded
  (#126).
- `inode_free_floor`, global and per mount: an absolute free-inode floor that
  replaces the percentage inode ladder. Dynamic-inode filesystems (XFS, APFS,
  ZFS, Btrfs) no longer escalate on inode percentage at all.
- `debris-report`, a report-only plugin (off by default) that logs stale
  incident and agent debris (YYYYMMDD-stamped names, bulkload scratch,
  rollback and carry trees, reclaim markers) with sizes. It never deletes.
- Cycle reports carry `ran` per plugin and `fstype`, `inodes_dynamic`,
  `inode_free_floor` and `inode_ladder_skipped` per mount.

### Fixed

- Age checks fall back to ctime when a file's mtime is more than five minutes
  in the future, so output bases stamped decades ahead (2036) age out.
- `github-runner` and `yum` report honest item and byte counts.

### Changed

- PR/merge-group Go, Bazel, and docs checks now use only public lock-pinned Nix tools plus
  the checked-in unprivileged GloriousFlywheel consumer wrapper. The private
  infrastructure flake and auth-capable front-door package are no longer in
  the devshell closure; PR jobs receive no cache publication credential,
  request read-only cache operation, and do not persist checkout credentials.
  Pages publication permissions are protected-main deploy-job-only.

## [0.3.0] - 2026-06-24

### Added

- Documentation site: MkDocs Material built through a pure-Bazel flow
  (`//docs:site` via `rules_python` + a sha256-pinned `pip.parse` lock, with a
  hermetic `//docs:site_smoke_test`), a Nix parity build (`nix build .#docs`),
  and a GitHub Pages deploy workflow.
- Single version source: `VERSION` is the human-edit point; `flake.nix` reads it
  and a CI step checks `main.go` and `MODULE.bazel` agree.

### Changed

- Streamlined the documentation set and rewrote the README into a reductive
  quickstart (install, run modes, byte/inode behavior, configuration). Added
  `installation`, `usage`, `configuration`, `plugins`, and `json-report-schema`
  pages plus `llms.txt`; removed dated/ephemeral docs (productionization plan,
  superseded validation snapshots, the CONTRIBUTING stub).

### Inode-awareness (TIN-2170/TIN-2165)

- Inode-aware disk-pressure handling (TIN-2170/TIN-2165). `DiskStats` now carries
  inode totals/used/free/percent from statfs, and `DiskMonitor` evaluates byte
  and inode thresholds in parallel: the cleanup level is the higher of the two,
  so a filesystem with ample free bytes but exhausted inodes (the honey
  nix-store small-file crunch) now escalates cleanup and fires nix-GC.
  Configurable via `inode_thresholds` and per-mount `threshold_inode_warning` /
  `threshold_inode_critical`. Filesystems that report no inode totals (APFS/ZFS
  report large dynamic counts; some report zero) never falsely escalate.
- Inode-pressure circuit breaker. The cleanup stop condition requires inode
  pressure to clear across all monitored mounts (not just the byte-pressure
  primary), and daemon state records consecutive inode "no-progress" cycles so
  inode-only critical escalation that nothing can relieve backs off to the
  cooldown cadence instead of running every plugin every poll interval. Tunable
  via `policy.inode_no_progress_limit` (default 3).
- JSON and text reports surface host and per-mount inode evidence
  (`host_inode_level`, `host_byte_level`, `max_inode_level`, `inode_backoff`,
  per-mount `byte_level`/`inode_level`/`inodes_*`).
- Repository authority, contribution, security, and productionization docs.
- Bazel/Bzlmod surface for the Go build and test graph.
- GitHub CI and release workflow scaffolding.
- Shared-cache Bazel wrapper for GloriousFlywheel runner attachment.
- JSON cleanup cycle reports with dry-run plugin plans and host free-space
  accounting.
- Podman offline compaction preflight for Darwin VM disks, including physical
  allocation accounting and active-container safety gates.
- Podman BuildKit cache planning and critical cleanup with retention guards,
  command-byte reporting, and Darwin host free-space delta accounting after
  advisory VM trim.
- Structured dry-run targets for Darwin developer caches such as JetBrains,
  Playwright, Bazelisk, and pip.
- Nix cleanup preflight plans with dry-run reclaim estimates, generation
  retention targets, daemon-contention detection, and opt-in store optimization.
- Nix real-cleanup host free-space delta accounting around GC and optional store
  optimization, separate from command-reported reclaimed bytes.
- Opt-in Home Manager generation cleanup via `home-manager remove-generations`,
  with separate minimum-retention and age-policy settings.
- Bazel cache and output-base dry-run planning with active-use detection,
  protected workspace symlink detection, and budget metadata.
- Bazel reclaim candidates now refine byte estimates with a bounded recursive
  allocation walk so stale output-base dry-runs do not understate large nested
  `execroot` and `bazel-out` trees.
- Bazel protected, recent, active, and reclaimable output-base candidates now
  share the same bounded recursive allocation walk before policy planning, so
  dry-runs and budget metadata do not understate large protected `execroot` and
  `bazel-out` trees.
- Top-level dry-run summary fields for planned estimated reclaim, required free
  space, and cleanup target count.
- Target-free report fields and real-cleanup stop behavior once the configured
  target is reached.
- Bazel real-cleanup deletion for stale inactive output bases, guarded by
  active-process inspection and permission normalization.
- Linux RPM packaging configuration, systemd unit, packaged config defaults,
  and release workflow RPM artifacts.
- Persistent daemon cleanup state with per-plugin cooldowns for non-critical
  daemon-triggered cleanup cycles.
- Structured dry-run targets for development artifacts such as stale
  `node_modules`, Python virtualenvs, Rust `target/` directories, Zig
  `.zig-cache` and `zig-out` directories, Go build cache, Haskell caches, and
  opt-in LM Studio model caches.
- Review-only large local artifact targets for disk images and VM bundles such
  as `.dmg`, `.img`, `.qcow2`, `.raw`, `.iso`, `.sparsebundle`, `.utm`, `.pvm`,
  and `.vmwarevm` paths.
- Opt-in Darwin developer-cache enforcement for typed JetBrains, Playwright,
  Bazelisk, and pip cache targets.
- Nix low-reclaim dry-runs now emit protected GC-root attribution targets so
  operators can see what is pinning the store before taking action.
- Nix GC-root attribution now classifies Darwin `{lsof}` roots as active open
  store paths, `{nix-process:<pid>}` roots as active Nix work, direnv flake
  roots as warm review targets, and Nix cache roots separately, reducing
  generic `unknown_root` noise on developer machines.
- Nix GC-root attribution now classifies Home Manager current/new generation
  gcroots separately from generic unknown roots.
- Nix GC-root attribution now ignores `nix-store --gc --print-roots` status
  messages such as stale-root removal lines instead of reporting them as
  generic unknown roots.
- Nix GC-root attribution dry-runs now collapse repeated roots such as
  `{lsof}` and `{nix-process:<pid>}` into one protected target per root while
  retaining raw and unique root-class counts in metadata.
- Human-readable `--output text` reports now explain dry-run and cleanup cycles
  with mount status, host free-space accounting, plugin plans, warnings, and
  representative targets.
- CLI `--target-used-percent` override for one-off cleanup runs without editing
  config.
- Bazel cache-tier budget enforcement for stale repository cache, disk cache,
  and Bazelisk download targets when total Bazel footprint exceeds the
  configured budget.
- Repo-local Bazel symlink cleanup after successful stale output-base deletion.
- Active-process protection for development artifact cleanup families such as
  Node.js, Python, Rust, Zig, Go, Haskell, and LM Studio.
- Typed Darwin developer-cache targets for VS Code and Cursor cache-only
  directories, with active-editor protection.
- CLI `--plugins` filter for bounded dry-run evidence collection and targeted
  cleanup cycles.
- CLI `--list-plugins` discovery output for plugin names, enabled state, and
  platform support.
- Dry-run cleanup targets now carry policy tier, logical byte, reclaim kind,
  and host-space reclaim expectation metadata where planner evidence is
  available.
- Darwin developer-cache and development-artifact dry-runs now summarize
  target bytes by host-reclaim candidate, deferred reclaim, protected, active
  protected, and review-only disposition.
- Review-only sparsebundle targets now report logical size from `Info.plist`
  when available, making APFS bundle physical-vs-logical accounting visible in
  dry-run plans.
- Darwin JetBrains cache planning now uses the configured `max_gb` budget to
  mark oldest inactive cache versions as opt-in aggressive cleanup candidates.
- Nix dry-run GC lock and SQLite contention now surfaces as
  `nix_daemon_contention` deferral when daemon-busy skipping is enabled.
- Nix generation deletion and GC commands now treat the same contention
  signatures as skipped cleanup rather than hard failures when daemon-busy
  skipping is enabled.
- Human-readable text reports now include target paths when a target has both a
  label and filesystem path, making review-only Nix GC roots and large artifact
  targets actionable without switching to JSON.
- Bazel cleanup now distinguishes active client output bases from idle
  server-only output bases, and aggressive/critical cleanup can stop stale idle
  servers before deleting their output bases when `allow_stop_idle_servers` is
  enabled.
- Dev-artifact cleanup now scans stale inactive temporary roots for narrower
  generated-output targets, allowing Rust `target/`, `node_modules`, Python
  virtualenv, and Zig output pruning without deleting the top-level temp root.
- Dev-artifact active-process protection for `node_modules`, Python
  virtualenvs, Rust `target/`, and Zig outputs is now path-scoped when process
  cwd or command-line evidence proves the active project root; missing cwd
  evidence keeps the conservative family-wide protection fallback.
- Dev-artifact dry-runs now skip expensive workspace scans for generated-output
  families that are already protected by conservative family-wide active-use
  evidence, matching real cleanup behavior and preserving scan budget for
  reclaimable surfaces.
- Dev-artifact dry-run and cleanup filesystem walkers now observe cancellation,
  and active temporary roots are protected without expensive size walks so
  operator probes do not compete with active lab or Bazel scratch work.
- Darwin cache cleanup now treats the typed `darwin_dev_caches` plan as the
  real-cleanup authority when enabled, so `enforce: false` prevents legacy
  generic cache deletion paths from mutating developer machines.
- Nix real cleanup now dry-run preflights garbage collection and skips the
  actual GC command when there are zero reclaimable store paths and no user
  generation deletion happened, or fails closed when that preflight fails,
  avoiding pointless store-lock contention and unsafe fallback GC.
- Dev-artifacts dry-runs now surface large top-level temporary proof/output
  directories as protected review-only targets with active process path
  evidence.
- Dev-artifacts planning now has explicit scan budgets for duration, recursive
  entry count, and top-level temporary roots, with dry-run warnings and metadata
  when evidence is partial.
- APFS snapshot dry-runs now recognize `com.apple.os.update-*` local snapshots
  as protected review evidence instead of silently ignoring them.

### Changed

- Go module path moved to `github.com/Jesssullivan/tinyland-cleanup`.
- Nix package builds now pass version, source revision, and flake timestamp
  into `--version` output for provenance.
- Clarified that the legacy `target_free` config key represents the target
  maximum used-space percentage after cleanup.
- Critical Darwin cache cleanup now prefers typed developer-cache targets when
  `darwin_dev_caches.enabled` is true, avoiding broad `~/Library/Caches`
  sweeps unless the typed policy is disabled.
- Critical Podman cleanup now keeps broad `podman system prune -af --volumes`
  behind `podman.critical_system_prune`, while targeted BuildKit cache pruning
  remains enabled by default.

### Fixed

- APFS snapshot dry-run estimates now exclude protected OS-update snapshots
  from the aggregate thinning reclaim target when no date-form Time Machine
  local snapshots are present.
- Active Bazel client processes no longer globally protect unrelated stale
  output bases; active clients still protect their own output base, and shared
  cache-tier cleanup remains deferred while Bazel client work is visible.
- Pass BuildKit `--keep-storage` as the numeric MB value expected by `buildctl`
  during targeted Podman cache pruning.
- Filesystem allocation walks now account for symlink entries with `lstat`, so
  temporary symlink forests such as Nix shell roots are not reported as
  multi-GiB reclaim candidates by charging their `/nix/store` targets to the
  containing temp directory.

## [0.2.0]

### Added

- Darwin Podman fstrim accounting fix.
- Nix flake package for `tinyland-cleanup`.
