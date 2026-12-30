//go:build linux

package plugins

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

func nixProcessArgv(pid int) ([]string, error) {
	processDir := filepath.Join("/proc", strconv.Itoa(pid))
	raw, err := procCmdline(processDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read argv for process %d: %w", pid, os.ErrNotExist)
		}
		return nil, fmt.Errorf("read argv for process %d: %w", pid, err)
	}

	if len(raw) == 0 {
		if _, err := os.Stat(processDir); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("read argv for process %d: %w", pid, os.ErrNotExist)
			}
			return nil, fmt.Errorf("read argv for process %d: %w", pid, err)
		}
		return []string{}, nil
	}

	return decodeNixLinuxProcessArgv(raw), nil
}

// procCmdline reads the command line of the process in dir. The kernel gives an
// empty one when the first thread has ended, so it is then read through a thread
// that still runs. An error says that there is one and that it gave none.
func procCmdline(dir string) ([]byte, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "cmdline"))
	if err != nil || len(raw) > 0 {
		return raw, err
	}
	thread, why := procLiveThread(dir)
	if why == "" {
		return raw, nil
	}
	if thread != "" {
		if raw, _ = os.ReadFile(filepath.Join(thread, "cmdline")); len(raw) > 0 {
			return raw, nil
		}
	}
	return nil, errors.New(why)
}

func decodeNixLinuxProcessArgv(raw []byte) []string {
	if len(raw) == 0 {
		return []string{}
	}
	if raw[len(raw)-1] == 0 {
		raw = raw[:len(raw)-1]
	}

	parts := bytes.Split(raw, []byte{0})
	argv := make([]string, len(parts))
	for index, part := range parts {
		argv[index] = string(part)
	}
	return argv
}
