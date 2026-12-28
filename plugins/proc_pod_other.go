//go:build !linux

package plugins

import "errors"

// procPodReach needs Linux cgroups and mount namespaces.
func procPodReach(string, string, []string) ([]string, error) {
	return nil, errors.New("not a pod process")
}
