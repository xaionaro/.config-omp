package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// runLockName is the per-user lock file under $XDG_RUNTIME_DIR that serializes runs.
	//
	// Example: "/run/user/1000/session-archive.lock".
	runLockName = "session-archive.lock"
)

// errLockHeld reports that another session-archive run holds the run lock.
//
// Example: errors.Is(err, errLockHeld) makes main exit 0.
var errLockHeld = errors.New("another session-archive run holds the lock")

// Archiver moves omp session files from a Store's sessions root into its backup root.
//
// Example: Archiver{Store: s, Live: LiveCheck{Leases: OmpLeaseQuery{Binary: "omp"}}, Out: os.Stdout}.Unused(ctx, d).
type Archiver struct {
	Store    Store
	Live     LiveCheck
	Mover    Mover
	Verifier ResumeVerifier
	// Now is the run's reference time for age checks.
	Now time.Time
	// DryRun prints planned actions and changes nothing.
	DryRun bool
	// Out receives one line per action taken or planned.
	Out io.Writer
}

// report writes one action line to a.Out.
//
// Example: a.report("moved %s -> %s", src, dst).
func (a Archiver) report(
	format string,
	args ...any,
) {
	fmt.Fprintf(a.Out, format+"\n", args...)
}

// RunLock is the held per-user run lock; Release frees it.
//
// Example: lock, err := AcquireRunLock(os.Getenv("XDG_RUNTIME_DIR")); defer lock.Release().
type RunLock struct {
	file *os.File
}

// AcquireRunLock takes a non-blocking exclusive flock on runtimeDir/session-archive.lock; it returns errLockHeld when
// another run holds it, and an error when runtimeDir is empty.
//
// Example: lock, err := AcquireRunLock(os.Getenv("XDG_RUNTIME_DIR")).
func AcquireRunLock(runtimeDir string) (*RunLock, error) {
	if runtimeDir == "" {
		return nil, errors.New("XDG_RUNTIME_DIR is not set")
	}
	f, err := os.OpenFile(filepath.Join(runtimeDir, runLockName), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	switch {
	case err == nil:
		return &RunLock{file: f}, nil
	case errors.Is(err, unix.EWOULDBLOCK):
		return nil, errors.Join(errLockHeld, f.Close())
	default:
		return nil, errors.Join(err, f.Close())
	}
}

// Release unlocks and closes the run lock.
//
// Example: defer lock.Release().
func (l *RunLock) Release() error {
	return l.file.Close()
}
