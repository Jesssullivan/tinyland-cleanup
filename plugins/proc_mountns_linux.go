//go:build linux

package plugins

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// proc_mountns_linux.go finds the folders a container uses through a mount
// (TIN-7495).
//
// Why: the kernel prints /proc/<pid>/{cwd,root,fd,maps} as paths of that
// process's own mount namespace. A container with /srv/tmp/job mounted at /data
// shows cwd /data, and one rooted in /srv/tmp/job shows "/". Neither names the
// folder. Lab sting 2026-12-28: four nginx and java processes in bubblewrap ran
// from roots under the temp root, and an inventory held nothing for them.
//
// /proc/<pid>/mountinfo is readable for every process and names the device and
// directory behind each mount, so both questions have an answer: which folder a
// path of that process is, and which folders its namespace has mounted.

// procNamespaces maps paths of other mount namespaces to the trees of a scan.
type procNamespaces struct {
	trees []procSubtree
	self  []procMount
	// host holds the mount ids of this daemon's namespace. Ids are unique on
	// the host, so the first id of a table tells the namespaces apart.
	host map[string]bool
	// again are the mounts of this host that show a tree at another path, and
	// every mount below them. Empty on a host with no such mount.
	again  []procMount
	tables map[string][]procMount
	hold   func(path, why string)
}

// newProcNamespaces calls hold for every folder strictly inside a root that a
// mount shows elsewhere: at once for this daemon's own table, and in table for
// each other namespace. Without a table of its own it does nothing.
func newProcNamespaces(procRoot string, within []string, hold func(path, why string)) *procNamespaces {
	n := &procNamespaces{host: map[string]bool{}, tables: map[string][]procMount{}, hold: hold}
	self, err := procReadMounts(filepath.Join(procRoot, "self", "mountinfo"))
	if err != nil {
		return n
	}
	n.self = self
	for _, m := range self {
		n.host[m.id] = true
	}
	for _, w := range uniquePaths(within...) {
		if t, err := procTreesAt(self, resolvedOrSelf(w)); err == nil {
			n.trees = append(n.trees, t...)
		}
	}
	n.findAgain()
	n.holdMounts(self, "a mount of this host")
	return n
}

// findAgain fills again. A process of this namespace that uses a tree through a
// second mount shows the path of that mount.
func (n *procNamespaces) findAgain() {
	var points []string
	for _, t := range n.trees {
		serving, _ := procMountOf(n.self, t.host)
		for _, m := range n.self {
			if m.id != serving.id && t.shownBy(m.dev, m.root) != "" {
				points = append(points, m.point)
			}
		}
	}
	for _, m := range n.self {
		for _, p := range points {
			if bbUnder(m.point, p) {
				n.again = append(n.again, m)
				break
			}
		}
	}
}

// here returns the paths inside the trees that path names through a second mount
// on this host.
func (n *procNamespaces) here(path string) []string {
	if len(n.again) == 0 {
		return nil
	}
	return n.translate(n.again, path)
}

// holdMounts holds what the mounts of one table show of the trees. A mount of a
// whole tree, or of more, names no folder and holds nothing by itself.
func (n *procNamespaces) holdMounts(mounts []procMount, who string) {
	for _, m := range mounts {
		shown := n.inside(m.dev, m.root)
		if m.fstype == "overlay" {
			layers, _ := procOverlayLayers(m.options)
			for _, l := range layers {
				shown = append(shown, n.translate(n.self, l)...)
				shown = append(shown, n.translate(mounts, l)...)
			}
		}
		for _, p := range shown {
			n.hold(p, who+" has it at "+m.point)
		}
	}
}

// inside returns the paths of dir on dev that are strictly inside a tree.
func (n *procNamespaces) inside(dev, dir string) []string {
	var out []string
	for _, t := range n.trees {
		if p := t.shownBy(dev, dir); p != "" && p != t.host {
			out = append(out, p)
		}
	}
	return out
}

// translate returns the paths inside the trees that path names in a namespace
// with these mounts.
func (n *procNamespaces) translate(mounts []procMount, path string) []string {
	path = filepath.Clean(strings.TrimSuffix(path, " (deleted)"))
	m, ok := procMountOf(mounts, path)
	if !ok {
		return nil
	}
	return n.inside(m.dev, filepath.Join(m.root, strings.TrimPrefix(path, m.point)))
}

// table returns the mounts of the process in d (/proc/<pid>) that its paths must
// be translated by, or nil when it has none (exited, zombie, kernel thread). In
// this daemon's namespace those are the second mounts of a tree. A process whose
// first thread has ended is read through another one. An error means
// its table could not be read.
func (n *procNamespaces) table(pid int, d string) ([]procMount, error) {
	if len(n.trees) == 0 {
		return nil, nil
	}
	path := filepath.Join(d, "mountinfo")
	first, err := procFirstMountID(path)
	if err == nil && first == "" {
		// The first thread leaves the namespace when it ends. Another shows it.
		thread, why := procLiveThread(d)
		if thread != "" {
			path = filepath.Join(thread, "mountinfo")
			first, err = procFirstMountID(path)
		} else if why != "" {
			err = errors.New(why)
		}
	}
	if err != nil || first == "" {
		return nil, err
	}
	if n.host[first] {
		return n.again, nil
	}
	if t, ok := n.tables[first]; ok {
		return t, nil
	}
	t, err := procReadMounts(path)
	if procNoNamespace(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	n.tables[first] = t
	n.holdMounts(t, fmt.Sprintf("the mount namespace of pid %d", pid))
	return t, nil
}

// procNoNamespace reports an error the kernel gives for a process that is gone
// or has left its namespace while it exits.
func procNoNamespace(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EINVAL)
}

// procFirstMountID is the id on the first line of a mountinfo table. It reads
// one block, not the table: most processes share the daemon's namespace.
func procFirstMountID(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		if procNoNamespace(err) {
			err = nil
		}
		return "", err
	}
	defer f.Close()
	buf := make([]byte, 512)
	k, err := f.Read(buf)
	if k == 0 && (err == nil || errors.Is(err, io.EOF) || procNoNamespace(err)) {
		return "", nil // no mount below its root, or it exited since
	}
	if err != nil {
		return "", err
	}
	id, _, _ := strings.Cut(string(buf[:k]), " ")
	return id, nil
}

// procHidden returns why the /proc at procRoot may leave processes out, or nil.
// With hidepid=2 or 4 it does not list a process this user may not read, so an
// inventory that never saw it looks complete. With hidepid=1 it lists the process
// and refuses its files. The kernel shows the option in the mount table.
func procHidden(procRoot string) error {
	mounts, err := procReadMounts(filepath.Join(procRoot, "self", "mountinfo"))
	if err != nil {
		return fmt.Errorf("it is not known whether %s hides processes: %w", procRoot, err)
	}
	m, _ := procMountOf(mounts, procRoot)
	if m.fstype != "proc" {
		return nil
	}
	for _, o := range strings.Split(m.options, ",") {
		if v, ok := strings.CutPrefix(o, "hidepid="); ok && v != "0" && v != "off" {
			return fmt.Errorf("%s hides processes (hidepid=%s)", procRoot, v)
		}
	}
	return nil
}
