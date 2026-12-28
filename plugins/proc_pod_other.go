//go:build !linux

package plugins

import (
	"errors"
	"time"
)

// procPodReach needs Linux cgroups and mount namespaces.
func procPodReach(string, string, []string) ([]string, error) {
	return nil, errors.New("not a pod process")
}

// procStartTime reads a Linux /proc.
func procStartTime(string, string) time.Time { return time.Time{} }

type procMount struct{}

// procNamespaces has no meaning without mount namespaces: every path is one of
// this host.
type procNamespaces struct{}

func newProcNamespaces(string, []string, func(path, why string)) *procNamespaces { return nil }

func (*procNamespaces) table(int, string) ([]procMount, error) { return nil, nil }
func (*procNamespaces) translate([]procMount, string) []string { return nil }
