//go:build !linux

package plugins

import (
	"context"
	"errors"
	"time"
)

// procPodReach needs Linux cgroups and mount namespaces.
func procPodReach(string, string, []string) ([]string, error) {
	return nil, errors.New("not a pod process")
}

// procUserManager needs a Linux /proc and systemd.
type procUserManager struct{}

func newProcUserManager(context.Context, string, int) *procUserManager { return nil }

func (*procUserManager) lists(okComms map[string]bool, _ int, comm string) bool {
	return okComms[comm]
}
func (*procUserManager) passes(int, string) bool { return false }
func (*procUserManager) doubt(int) string        { return "" }
func (*procUserManager) count() int              { return 0 }
func (*procUserManager) pids() []int             { return nil }
func (*procUserManager) sessionPIDs() []int      { return nil }
func (*procUserManager) settle() []procUnread    { return nil }
func (*procUserManager) unproven() []procUnread  { return nil }
func (*procUserManager) rank(int) int            { return 0 }
func (*procUserManager) note() string            { return "" }

// procStartTime reads a Linux /proc.
func procStartTime(string, string) time.Time { return time.Time{} }

type procMount struct{}

// procNamespaces has no meaning without mount namespaces: every path is one of
// this host.
type procNamespaces struct{}

func newProcNamespaces(string, []string, func(path, why string)) *procNamespaces { return nil }

func (*procNamespaces) table(int, string) ([]procMount, error) { return nil, nil }
func (*procNamespaces) here(string) []string                   { return nil }
func (*procNamespaces) translate([]procMount, string) []string { return nil }

// procHidden asks about a Linux mount option.
func procHidden(string) error { return nil }
