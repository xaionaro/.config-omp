package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
	"golang.org/x/sys/unix"
)

const (
	// runLockName is the per-user lock file under $XDG_RUNTIME_DIR that serializes runs.
	//
	// Example: "/run/user/1000/session-archive.lock".
	runLockName = "session-archive.lock"

	// staleTempAge is how old an own temp (candidate beside a transcript, or scratch entry) must be before a run
	// removes it as abandoned by a killed run.
	//
	// Example: a ".x.jsonl.session-archive-1.tmp" from a crash two hours ago is removed.
	staleTempAge = time.Hour
)

// errLockHeld reports that another session-archive run holds the run lock.
//
// Example: errors.Is(err, errLockHeld) makes main exit 0.
var errLockHeld = errors.New("another session-archive run holds the lock")

// Archiver moves omp session files from a Store's sessions root into its backup root.
//
// Example: Archiver{Store: s, Live: LiveCheck{Leases: OmpLeaseQuery{Binary: "omp"}}, Mover: m, MinAge: d}.Unused(ctx).
type Archiver struct {
	Store    Store
	Live     LiveCheck
	Mover    Mover
	Verifier ResumeVerifier
	// MinAge is how long a group must be unmodified before `unused` moves it; must be positive.
	MinAge time.Duration
	// BigLimit is the size above which `big` archives a file: bigLimit in production; must be positive.
	BigLimit int64
	// Now is the run's reference time for age checks.
	Now time.Time
	// DryRun logs planned actions and changes nothing.
	DryRun bool
}

// All runs Unused then Big and joins their errors, so a failure in one duty never stops the other; only a liveness
// failure in Unused stops Big.
//
// Example: err := a.All(ctx).
func (a Archiver) All(ctx context.Context) error {
	unusedErr := a.Unused(ctx)
	if errors.Is(unusedErr, errLivenessUnknown) {
		return unusedErr
	}
	return errors.Join(unusedErr, a.Big(ctx))
}

// ItemError is a failure archiving one item (a group or a file); the run reports it once, at its end.
//
// Example: errors.As(err, &ItemError{}) names the item that failed.
type ItemError struct {
	Item string
	Err  error
}

// Error implements error.
//
// Example: "/s/p/x.jsonl: permission denied".
func (e ItemError) Error() string {
	return e.Item + ": " + e.Err.Error()
}

// Unwrap returns the item's cause, so errors.Is sees errLivenessUnknown through it.
//
// Example: errors.Is(ItemError{Err: errLivenessUnknown}, errLivenessUnknown) is true.
func (e ItemError) Unwrap() error {
	return e.Err
}

// keepItemError returns what a duty loop keeps of one item's error: nil for success or a path that vanished during
// the run (logged as a skip), an ItemError otherwise. It logs nothing else: the run's caller reports kept errors.
//
// Example: err := keepItemError(ctx, t.Path, a.archiveBig(ctx, t)); if errors.Is(err, errLivenessUnknown) { break }.
func keepItemError(
	ctx context.Context,
	item string,
	err error,
) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrNotExist):
		logSkip(ctx, item, Reason(fmt.Sprintf("%s: %v", reasonChanged, err)))
		return nil
	default:
		return ItemError{Item: item, Err: err}
	}
}

// entryErrors records per-entry failures of a walk or sweep (an unreadable entry, a failed stat or removal) so one
// bad entry never stops the rest; vanished entries are skipped silently.
//
// Example: if err != nil { return r.skip(path, d, err) }.
type entryErrors struct {
	errs []error
}

// skip records err for path (unless it vanished) and returns what makes WalkDir continue past it: SkipDir for a
// directory, nil otherwise.
//
// Example: return r.skip(path, d, err).
func (r *entryErrors) skip(
	path string,
	d fs.DirEntry,
	err error,
) error {
	if !errors.Is(err, fs.ErrNotExist) {
		r.errs = append(r.errs, ItemError{Item: path, Err: err})
	}
	if d != nil && d.IsDir() {
		return fs.SkipDir
	}
	return nil
}

// SweepStale removes own temps older than staleTempAge left by a killed run: candidate files beside transcripts and
// entries of the scratch dir.
//
// Example: err := a.SweepStale(ctx).
func (a Archiver) SweepStale(ctx context.Context) error {
	sweeper := staleSweeper{now: a.Now}
	walkErr := filepath.WalkDir(a.Store.Sessions, sweeper.visitCandidate)
	scratchErr := sweeper.sweepScratch(a.Store.Scratch())
	for _, path := range sweeper.removed {
		logger.Infof(ctx, "stale temp removed: %s", path)
	}
	return errors.Join(append(sweeper.entries.errs, walkErr, scratchErr)...)
}

// staleSweeper removes stale own temps and collects per-entry errors.
//
// Example: filepath.WalkDir(root, s.visitCandidate).
type staleSweeper struct {
	removed []string
	now     time.Time
	entries entryErrors
}

// visitCandidate removes a stale candidate temp beside a transcript.
//
// Example: filepath.WalkDir(root, s.visitCandidate).
func (s *staleSweeper) visitCandidate(
	path string,
	d fs.DirEntry,
	err error,
) error {
	if err != nil {
		return s.entries.skip(path, d, err)
	}
	if !d.Type().IsRegular() || !isCandidateName(d.Name()) {
		return nil
	}
	s.removeIfStale(path, d)
	return nil
}

// sweepScratch removes stale entries of the scratch dir.
//
// Example: err := s.sweepScratch(store.Scratch()).
func (s *staleSweeper) sweepScratch(scratch string) error {
	entries, err := os.ReadDir(scratch)
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return err
	}
	for _, e := range entries {
		s.removeIfStale(filepath.Join(scratch, e.Name()), e)
	}
	return nil
}

// removeIfStale removes path (file or tree) when its mtime is older than staleTempAge.
//
// Example: s.removeIfStale("/b/.session-archive-tmp/copy-1", d).
func (s *staleSweeper) removeIfStale(
	path string,
	d fs.DirEntry,
) {
	info, err := d.Info()
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		return
	default:
		s.entries.errs = append(s.entries.errs, err)
		return
	}
	if s.now.Sub(info.ModTime()) < staleTempAge {
		return
	}
	if err := os.RemoveAll(path); err != nil {
		s.entries.errs = append(s.entries.errs, err)
		return
	}
	s.removed = append(s.removed, path)
}

// RunLock is the held per-user run lock; Close frees it.
//
// Example: lock, err := AcquireRunLock(os.Getenv("XDG_RUNTIME_DIR")); defer closeJoin(&_err, lock).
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
	f, err := os.OpenFile(filepath.Join(runtimeDir, runLockName), os.O_RDWR|os.O_CREATE, privateFilePerm)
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

// Close unlocks and closes the run lock.
//
// Example: defer closeJoin(&_err, lock).
func (l *RunLock) Close() error {
	return l.file.Close()
}
