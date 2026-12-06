package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
)

// procRoot is the procfs mount scanned for open file descriptors.
//
// Example: openPaths reads procRoot/<pid>/fd/<n> links.
const procRoot = "/proc"

// openPaths returns the set of cleaned absolute paths currently open by any
// process visible in procfs. Processes that exit or deny access mid-scan are
// skipped because their descriptors cannot be inspected anyway.
//
// Example: open, err := openPaths(); _, busy := open["/x/s.jsonl"].
func openPaths() (map[string]struct{}, error) {
	pids, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, err
	}

	open := map[string]struct{}{}
	for _, pid := range pids {
		if _, err := strconv.Atoi(pid.Name()); err != nil {
			continue // not a process entry
		}
		fdDir := filepath.Join(procRoot, pid.Name(), "fd")
		fds, err := os.ReadDir(fdDir)
		switch {
		case err == nil:
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, fs.ErrPermission):
			continue // process exited or belongs to another user
		default:
			return nil, err
		}
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(fdDir, fd.Name()))
			switch {
			case err == nil:
			case errors.Is(err, fs.ErrNotExist), errors.Is(err, fs.ErrPermission):
				continue // descriptor closed or process exited mid-scan
			default:
				return nil, err
			}
			if filepath.IsAbs(target) {
				open[filepath.Clean(target)] = struct{}{}
			}
		}
	}
	return open, nil
}
