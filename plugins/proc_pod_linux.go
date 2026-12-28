//go:build linux

package plugins

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// proc_pod_linux.go decides what an unreadable process of a Kubernetes pod
// could be using (TIN-7495).
//
// Why: a pod may run under the same numeric user as this daemon. Lab sting
// 2026-12-26 18:45 EST: the pause process of a Keycloak pod, uid 1000 and gid
// 0, refused every read of its cwd, fds and environment. Every lane that needs
// a full inventory then kept everything for a day and a half while the disk
// filled.
//
// The kernel refuses /proc/<pid>/{cwd,fd,environ,maps,ns} to a reader that
// could not ptrace the process, but it serves /proc/<pid>/mountinfo and
// /proc/<pid>/cgroup to everyone. mountinfo lists every mount the process can
// reach from its root, each with the device of its file system and the
// directory of that file system the mount shows. So the question "could it hold
// a file under this tree" has an answer for a process in its own mount
// namespace, without reading what it does hold.

// procVirtualFS are file systems with no files of another file system behind
// them. Their own device is still compared, so a shared /dev/shm counts.
var procVirtualFS = map[string]bool{
	"tmpfs": true, "ramfs": true, "devtmpfs": true, "devpts": true, "proc": true, "sysfs": true,
	"cgroup": true, "cgroup2": true, "mqueue": true, "hugetlbfs": true, "securityfs": true,
	"debugfs": true, "tracefs": true, "bpf": true, "pstore": true, "configfs": true,
	"selinuxfs": true, "binfmt_misc": true, "efivarfs": true, "fusectl": true, "nsfs": true,
	"rpc_pipefs": true,
}

// procDiskFS are file systems on a block device, which mountinfo's device
// number names.
var procDiskFS = map[string]bool{
	"xfs": true, "ext2": true, "ext3": true, "ext4": true, "btrfs": true, "zfs": true, "vfat": true,
}

// procKnownBacking reports whether a mount's device number names all there is
// behind it. A loop device (major 7) has a file behind it.
func procKnownBacking(m procMount) bool {
	return procVirtualFS[m.fstype] || (procDiskFS[m.fstype] && !strings.HasPrefix(m.dev, "7:"))
}

// procMount is one line of a mountinfo table.
type procMount struct {
	id, dev, root, point, fstype, options string
}

// procSubtree is a tree this daemon may delete from, as its file system sees
// it: device, directory inside that file system, and the path here.
type procSubtree struct {
	dev, root, host string
}

// shownBy returns the part of the tree a mount of root on dev shows, or "".
func (s procSubtree) shownBy(dev, root string) string {
	switch {
	case dev != s.dev:
		return ""
	case bbUnder(s.root, root):
		return s.host
	case bbUnder(root, s.root):
		return filepath.Join(s.host, strings.TrimPrefix(root, s.root))
	}
	return ""
}

// procPodReach returns the trees under within that the pod process in dir
// (/proc/<pid>) could be using. No tree means it can use none of them. An error
// means there is no proof about this process, and the caller must treat it as
// using anything.
//
// The proof needs all of these, read from the kernel:
//
//   - its cgroup v2 path starts at the kubelet's root slice (/kubepods.slice or
//     /kubepods), which only root can write to;
//   - its mount table shares no mount with this daemon's or with pid 1's, so it
//     is in a mount namespace of its own. Mount ids are unique on the host;
//   - it is in a pid namespace of its own, and no proc mount in its table is the
//     host's, so it cannot reach a host process's files through /proc;
//   - its table has a mount at "/", so its root is a mount and no part of the
//     table is hidden by a chroot to a plain directory;
//   - every mount is of a known kind. A virtual or disk file system is compared
//     by device and directory with the trees. An overlay is also compared by
//     its lower, upper and work directories, which must be on a virtual or disk
//     file system themselves. Any other kind (fuse, nfs, 9p, a loop device, an
//     overlay with a relative or missing layer) proves nothing;
//   - it is the same process, in the same cgroup, at the end as at the start.
//
// What it cannot see: a descriptor that another process opened outside the pod
// and handed in. The container runtime opens nothing under a temp or build
// root, and the pod has no path to a host process that could.
func procPodReach(procRoot, dir string, within []string) ([]string, error) {
	if !procInPod(dir) {
		return nil, errors.New("not a pod process")
	}
	if len(within) == 0 {
		return nil, errors.New("no roots to compare its mounts with")
	}
	if !procOwnPIDNamespace(dir) {
		return nil, errors.New("it is not in a pid namespace of its own")
	}
	started := procStartTicks(dir)
	if started == "" {
		return nil, errors.New("its start time is unreadable")
	}
	mounts, err := procReadMounts(filepath.Join(dir, "mountinfo"))
	if err != nil {
		return nil, fmt.Errorf("its mount table is unreadable: %w", err)
	}
	self, err := procReadMounts(filepath.Join(procRoot, "self", "mountinfo"))
	if err != nil {
		return nil, fmt.Errorf("this daemon's mount table is unreadable: %w", err)
	}
	init, err := procReadMounts(filepath.Join(procRoot, "1", "mountinfo"))
	if err != nil {
		return nil, fmt.Errorf("pid 1's mount table is unreadable: %w", err)
	}
	host, hostProc := map[string]bool{}, map[string]bool{}
	for _, m := range append(append([]procMount{}, self...), init...) {
		host[m.id] = true
		if m.fstype == "proc" {
			hostProc[m.dev] = true
		}
	}
	rooted := false
	for _, m := range mounts {
		if host[m.id] {
			return nil, errors.New("it shares a mount namespace with the host")
		}
		if m.fstype == "proc" && hostProc[m.dev] {
			return nil, errors.New("it has the host's /proc mounted")
		}
		rooted = rooted || m.point == "/"
	}
	if !rooted {
		return nil, errors.New("its mount table has no root mount")
	}
	trees, err := procSubtrees(self, within)
	if err != nil {
		return nil, err
	}
	var reach []string
	add := func(dev, root string) {
		for _, t := range trees {
			if p := t.shownBy(dev, root); p != "" {
				reach = append(reach, p)
			}
		}
	}
	for _, m := range mounts {
		add(m.dev, m.root)
		switch {
		case procKnownBacking(m):
		case m.fstype == "overlay":
			layers, err := procOverlayLayers(m.options)
			if err != nil {
				return nil, fmt.Errorf("its overlay at %s: %w", m.point, err)
			}
			for _, l := range layers {
				hm, ok := procMountOf(self, l)
				if !ok || !procKnownBacking(hm) {
					return nil, fmt.Errorf("its overlay layer %s is on no mount of a known kind", l)
				}
				add(hm.dev, filepath.Join(hm.root, strings.TrimPrefix(l, hm.point)))
			}
		default:
			return nil, fmt.Errorf("its %s mount at %s has an unknown backing", m.fstype, m.point)
		}
	}
	if !procInPod(dir) || procStartTicks(dir) != started {
		return nil, errors.New("it changed while it was read")
	}
	return uniquePaths(reach...), nil
}

// procInPod reports whether the process in dir is in a cgroup the kubelet
// made. A hybrid or v1 hierarchy is not recognised.
func procInPod(dir string) bool {
	raw, err := os.ReadFile(filepath.Join(dir, "cgroup"))
	if err != nil {
		return false
	}
	line := strings.TrimSuffix(string(raw), "\n")
	if strings.Contains(line, "\n") {
		return false
	}
	return strings.HasPrefix(line, "0::/kubepods.slice/") || strings.HasPrefix(line, "0::/kubepods/")
}

// procOwnPIDNamespace reports whether the process in dir has a pid in a
// namespace below the reader's: its NSpid line lists more than one pid.
func procOwnPIDNamespace(dir string) bool {
	raw, err := os.ReadFile(filepath.Join(dir, "status"))
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if value, ok := strings.CutPrefix(line, "NSpid:"); ok {
			return len(strings.Fields(value)) > 1
		}
	}
	return false
}

// procStartTicks is field 22 of <dir>/stat as text, or "".
func procStartTicks(dir string) string {
	raw, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(raw)[strings.LastIndexByte(string(raw), ')')+1:])
	if len(fields) < 20 {
		return ""
	}
	return fields[19]
}

// procReadMounts parses a mountinfo table. An empty table or a line it does
// not understand is an error.
func procReadMounts(path string) ([]procMount, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []procMount
	for _, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		f := strings.Split(line, " ")
		sep := -1
		for i := 6; i < len(f); i++ {
			if f[i] == "-" {
				sep = i
				break
			}
		}
		if sep < 0 || len(f) < sep+4 {
			return nil, fmt.Errorf("%s: malformed line %q", path, line)
		}
		root := strings.TrimSuffix(procUnescape(f[3]), "//deleted")
		if root == "" {
			root = "/"
		}
		out = append(out, procMount{
			id: f[0], dev: f[2], root: root, point: procUnescape(f[4]),
			fstype: f[sep+1], options: strings.Join(f[sep+3:], " "),
		})
	}
	return out, nil
}

// procUnescape decodes the \ooo escapes the kernel writes for space, tab,
// newline, backslash and comma.
func procUnescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// procMountOf is the mount that serves path: the longest mount point above it,
// and of several on one point the last, which covers the others.
func procMountOf(mounts []procMount, path string) (procMount, bool) {
	best, ok := procMount{}, false
	for _, m := range mounts {
		if bbUnder(path, m.point) && (!ok || len(m.point) >= len(best.point)) {
			best, ok = m, true
		}
	}
	return best, ok
}

// procSubtrees maps the roots, and every mount below them, to device and
// directory. A root that does not exist has nothing to protect. A root whose
// device disagrees with the mount table (a mount changed in between, or btrfs)
// is an error.
func procSubtrees(mounts []procMount, within []string) ([]procSubtree, error) {
	var out []procSubtree
	for _, w := range within {
		p := resolvedOrSelf(w)
		var st syscall.Stat_t
		if err := syscall.Stat(p, &st); err != nil {
			if errors.Is(err, syscall.ENOENT) {
				continue
			}
			return nil, fmt.Errorf("root %s unreadable: %w", p, err)
		}
		m, ok := procMountOf(mounts, p)
		if dev := fmt.Sprintf("%d:%d", bbDevMajor(st.Dev), bbDevMinor(st.Dev)); !ok || m.dev != dev {
			return nil, fmt.Errorf("root %s is on device %s, which the mount table does not confirm", p, dev)
		}
		trees, err := procTreesAt(mounts, p)
		if err != nil {
			return nil, err
		}
		out = append(out, trees...)
	}
	return out, nil
}

// procTreesAt maps the resolved path p, and every mount below it, to device and
// directory by the mount table alone.
func procTreesAt(mounts []procMount, p string) ([]procSubtree, error) {
	m, ok := procMountOf(mounts, p)
	if !ok {
		return nil, fmt.Errorf("%s is on no known mount", p)
	}
	out := []procSubtree{{dev: m.dev, root: filepath.Join(m.root, strings.TrimPrefix(p, m.point)), host: p}}
	for _, sub := range mounts {
		if sub.point != p && bbUnder(sub.point, p) {
			out = append(out, procSubtree{dev: sub.dev, root: sub.root, host: sub.point})
		}
	}
	return out, nil
}

// procOverlayLayers lists the layer directories in an overlay's options, with
// links resolved. Options split on a comma outside double quotes (SELinux
// contexts hold commas), and layer lists on a colon with no backslash. An error
// means the list, which holds the absolute layers, is not all of them.
func procOverlayLayers(options string) ([]string, error) {
	var out []string
	var bad error
	lower := false
	quoted, start := false, 0
	var opts []string
	for i := 0; i <= len(options); i++ {
		if i == len(options) || (options[i] == ',' && !quoted) {
			opts = append(opts, options[start:i])
			start = i + 1
			continue
		}
		if options[i] == '"' {
			quoted = !quoted
		}
	}
	for _, o := range opts {
		key, value, _ := strings.Cut(o, "=")
		switch key {
		case "lowerdir", "lowerdir+", "datadir+":
			lower = true
		case "upperdir", "workdir":
		default:
			continue
		}
		value = procUnescape(value)
		from := 0
		for i := 0; i <= len(value); i++ {
			if i < len(value) && (value[i] != ':' || (i > 0 && value[i-1] == '\\')) {
				continue
			}
			layer := strings.NewReplacer(`\:`, ":", `\\`, `\`).Replace(value[from:i])
			from = i + 1
			if layer == "" {
				continue // "::" introduces a data-only layer
			}
			if !filepath.IsAbs(layer) {
				bad = fmt.Errorf("layer %q is not an absolute path", layer)
				continue
			}
			out = append(out, procResolveUpper(filepath.Clean(layer)))
		}
	}
	if !lower {
		bad = errors.New("no lower layer listed")
	}
	return out, bad
}

// procResolveUpper resolves the links in the longest part of path this user
// may read. The container store below it is root's and closed.
func procResolveUpper(path string) string {
	for q := path; q != "/"; q = filepath.Dir(q) {
		if real, err := filepath.EvalSymlinks(q); err == nil {
			return filepath.Join(real, strings.TrimPrefix(path, q))
		}
	}
	return path
}
