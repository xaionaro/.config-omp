package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
)

const (
	// bigLimit is the size above which `big` archives a transcript or shrink backup.
	//
	// Example: a 150 MiB transcript exceeds bigLimit.
	bigLimit = 100 << 20

	// activeWindow skips files modified this recently; it matches omp gc's own active-session window.
	//
	// Example: a transcript written 2 minutes ago is left alone.
	activeWindow = 5 * time.Minute

	// candidateMarker is in the name of every candidate temp file `big` writes beside a transcript.
	//
	// Example: ".x.jsonl.session-archive-123.tmp".
	candidateMarker = ".session-archive-"

	// candidateSuffix ends every candidate temp file name.
	//
	// Example: ".x.jsonl.session-archive-123.tmp".
	candidateSuffix = ".tmp"

	// shrinkBackupMarker is in every omp-shrinker backup name `<transcript>.shrink-<n>.bak`; omp never opens those.
	//
	// Example: "x.jsonl.shrink-1764000000.bak".
	shrinkBackupMarker = ".shrink-"

	// shrinkBackupSuffix ends every omp-shrinker backup name.
	//
	// Example: "x.jsonl.shrink-1764000000.bak".
	shrinkBackupSuffix = ".bak"
)

// bigKind is what `big` does with an oversized file.
//
// Example: bigTranscript files get a compacted replacement when possible.
type bigKind int

const (
	// bigTranscript is a session transcript: compact and replace it, or move it.
	//
	// Example: "<project>/<stem>.jsonl" of 400 MiB.
	bigTranscript bigKind = iota
	// bigShrinkBackup is an omp-shrinker backup: always move it, never compact it.
	//
	// Example: "<project>/<stem>.jsonl.shrink-1.bak".
	bigShrinkBackup
)

// bigTarget is one oversized file found by `big`.
//
// Example: bigTarget{Path: "/s/p/x.jsonl", Kind: bigTranscript}.
type bigTarget struct {
	Path string
	Kind bigKind
}

// fileSnapshot identifies a file version; any change between planning and publishing aborts the publish.
//
// Example: s0 != s1 means the transcript was appended to.
type fileSnapshot struct {
	Dev   uint64
	Inode uint64
	Size  int64
	MTime time.Time
}

// snapshotOf stats path into a fileSnapshot.
//
// Example: s0, err := snapshotOf("/s/p/x.jsonl").
func snapshotOf(path string) (fileSnapshot, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return fileSnapshot{}, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileSnapshot{}, fmt.Errorf("stat %q: no syscall.Stat_t", path)
	}
	return fileSnapshot{Dev: st.Dev, Inode: st.Ino, Size: info.Size(), MTime: info.ModTime()}, nil
}

// Big archives every oversized transcript and shrink backup under the sessions root. A transcript that is not live
// is replaced by a verified tail-keep compaction (<10 MiB) with the original moved to the backup root; when no
// verified candidate exists it is only moved. A liveness failure returns at once.
//
// Example: err := a.Big(ctx).
func (a Archiver) Big(ctx context.Context) error {
	logger.Debugf(ctx, "big: scanning %q", a.Store.Sessions)
	finder := bigTargetFinder{root: a.Store.Sessions}
	errs := []error{filepath.WalkDir(a.Store.Sessions, finder.visit)}
	for _, t := range finder.targets {
		err := a.archiveBig(ctx, t)
		switch {
		case err == nil:
		case errors.Is(err, errLivenessUnknown):
			return errors.Join(append(errs, err)...)
		case errors.Is(err, fs.ErrNotExist):
			logger.Infof(ctx, "disappeared during the run, skipped %s: %v", t.Path, err)
		default:
			logger.Errorf(ctx, "archiving %s: %v", t.Path, err)
			errs = append(errs, fmt.Errorf("%q: %w", t.Path, err))
		}
	}
	return errors.Join(errs...)
}

// bigTargetFinder collects regular files larger than bigLimit inside project dirs that are transcripts or shrink
// backups; other files, such as a large non-transcript .jsonl, are ignored.
//
// Example: filepath.WalkDir(root, f.visit).
type bigTargetFinder struct {
	root    string
	targets []bigTarget
}

// visit is the finder's WalkDir visitor; paths vanishing mid-walk are skipped.
//
// Example: filepath.WalkDir(root, f.visit).
func (f *bigTargetFinder) visit(
	path string,
	d fs.DirEntry,
	err error,
) error {
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return err
	}
	if !d.Type().IsRegular() || filepath.Dir(path) == f.root {
		return nil
	}
	info, err := d.Info()
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return err
	}
	if info.Size() <= bigLimit {
		return nil
	}
	if name := d.Name(); strings.Contains(name, shrinkBackupMarker) && strings.HasSuffix(name, shrinkBackupSuffix) {
		f.targets = append(f.targets, bigTarget{Path: path, Kind: bigShrinkBackup})
		return nil
	}
	id, err := readTranscriptID(path)
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return err
	}
	if id != "" {
		f.targets = append(f.targets, bigTarget{Path: path, Kind: bigTranscript})
	}
	return nil
}

// archiveBig handles one oversized file: skips it while in use or recently modified, otherwise replaces or moves it.
//
// Example: err := a.archiveBig(ctx, bigTarget{Path: p, Kind: bigTranscript}).
func (a Archiver) archiveBig(
	ctx context.Context,
	t bigTarget,
) error {
	s0, err := snapshotOf(t.Path)
	if err != nil {
		return err
	}
	if a.Now.Sub(s0.MTime) < activeWindow {
		logger.Infof(ctx, "skip active %s: modified within %v", t.Path, activeWindow)
		return nil
	}
	why, err := a.bigLive(ctx, t)
	if err != nil {
		return err
	}
	if why != "" {
		logger.Infof(ctx, "skip live %s: %s", t.Path, why)
		return nil
	}
	backup, err := a.Store.SessionBackupPath(t.Path)
	if err != nil {
		return err
	}
	if a.DryRun {
		n, err := a.preserveBlobs(ctx, []string{t.Path})
		if err != nil {
			return err
		}
		logger.Infof(ctx, "would archive %s (%d bytes) to %s, preserving %d blob names", t.Path, s0.Size, backup, n)
		return nil
	}

	switch t.Kind {
	case bigShrinkBackup:
	case bigTranscript:
		replaced, err := a.tryReplace(ctx, t, s0, backup)
		if err != nil || replaced {
			return err
		}
	default:
		return fmt.Errorf("unknown big target kind %d", t.Kind)
	}
	return a.moveBig(ctx, t, s0, backup)
}

// tryReplace builds the transcript's candidate, runs the omp gate on it and publishes it; it reports false with no
// error when there is no verified candidate, so the caller moves the file instead.
//
// Example: replaced, err := a.tryReplace(ctx, t, s0, backup).
func (a Archiver) tryReplace(
	ctx context.Context,
	t bigTarget,
	s0 fileSnapshot,
	backup string,
) (bool, error) {
	candidate, err := buildCandidate(t.Path)
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		return false, err
	default:
		logger.Warnf(ctx, "no replacement for %s, moving it only: %v", t.Path, err)
		return false, nil
	}
	if err := a.Verifier.Verify(ctx, t.Path, candidate); err != nil {
		logger.Warnf(ctx, "no replacement for %s, moving it only: resume verification: %v", t.Path, err)
		return false, os.Remove(candidate)
	}
	return true, a.publishCandidate(ctx, t, s0, candidate, backup)
}

// moveBig moves t to backup after re-checking it and preserving its blobs.
//
// Example: err := a.moveBig(ctx, t, s0, backup).
func (a Archiver) moveBig(
	ctx context.Context,
	t bigTarget,
	s0 fileSnapshot,
	backup string,
) error {
	ok, err := a.unchangedAndNotLive(ctx, t, s0)
	if err != nil || !ok {
		return err
	}
	n, err := a.preserveBlobs(ctx, []string{t.Path})
	if err != nil {
		return err
	}
	dst, err := a.Mover.Move(t.Path, backup, collisionSuffix)
	if err != nil {
		return err
	}
	logger.Infof(ctx, "moved %s -> %s, preserved %d blob names", t.Path, dst, n)
	return nil
}

// bigLive returns why t is in use, or "": its whole group for a transcript, only open descriptors for a shrink
// backup, which omp never opens or leases.
//
// Example: why, err := a.bigLive(ctx, t).
func (a Archiver) bigLive(
	ctx context.Context,
	t bigTarget,
) (string, error) {
	switch t.Kind {
	case bigTranscript:
		g, err := a.Store.GroupOf(t.Path)
		if err != nil {
			return "", err
		}
		entries, err := g.Entries()
		if err != nil {
			return "", err
		}
		return a.Live.GroupLive(ctx, entries)
	case bigShrinkBackup:
		return a.Live.FileLive(t.Path)
	default:
		return "", fmt.Errorf("unknown big target kind %d", t.Kind)
	}
}

// unchangedAndNotLive re-checks, right before publishing, that t still matches s0 and is not live; when it does not
// hold, the file is skipped this run.
//
// Example: ok, err := a.unchangedAndNotLive(ctx, t, s0).
func (a Archiver) unchangedAndNotLive(
	ctx context.Context,
	t bigTarget,
	s0 fileSnapshot,
) (bool, error) {
	why, err := a.bigLive(ctx, t)
	if err != nil {
		return false, err
	}
	if why != "" {
		logger.Infof(ctx, "skip live %s: %s", t.Path, why)
		return false, nil
	}
	s1, err := snapshotOf(t.Path)
	if err != nil {
		return false, err
	}
	if s1 != s0 {
		logger.Infof(ctx, "changed during the run, skipped %s", t.Path)
		return false, nil
	}
	return true, nil
}

// buildCandidate writes the tail-keep compaction of transcript path into a new temp file beside it, with the
// original's permission bits and mtime, fsynced; it returns the temp path and removes the temp file on failure.
//
// Example: candidate, err := buildCandidate("/s/p/x.jsonl").
func buildCandidate(path string) (_ string, _err error) {
	src, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() {
		_err = errors.Join(_err, src.Close())
	}()
	info, err := src.Stat()
	if err != nil {
		return "", err
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+candidateMarker+"*"+candidateSuffix)
	if err != nil {
		return "", err
	}
	defer func() {
		if _err != nil {
			_err = errors.Join(_err, os.Remove(tmp.Name()))
		}
	}()
	err = writeCandidate(src, tmp)
	if err == nil {
		err = tmp.Chmod(info.Mode().Perm())
	}
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return "", err
	}
	if err := os.Chtimes(tmp.Name(), time.Time{}, info.ModTime()); err != nil {
		return "", err
	}
	return tmp.Name(), nil
}

// publishCandidate replaces transcript t with verified candidate after re-checking it: the original's blobs are
// preserved, the original inode is linked (no-clobber) at backup, then candidate is renamed over the original path.
// The candidate is removed when the publish does not happen.
//
// Example: err := a.publishCandidate(ctx, t, s0, "/s/p/.x.jsonl.session-archive-1.tmp", "/b/sessions/p/x.jsonl").
func (a Archiver) publishCandidate(
	ctx context.Context,
	t bigTarget,
	s0 fileSnapshot,
	candidate string,
	backup string,
) (_err error) {
	published := false
	defer func() {
		if !published {
			_err = errors.Join(_err, os.Remove(candidate))
		}
	}()

	ok, err := a.unchangedAndNotLive(ctx, t, s0)
	if err != nil || !ok {
		return err
	}
	n, err := a.preserveBlobs(ctx, []string{t.Path})
	if err != nil {
		return err
	}
	dst, err := a.Mover.Link(t.Path, backup, collisionSuffix)
	if err != nil {
		return err
	}
	if err := os.Rename(candidate, t.Path); err != nil {
		return err
	}
	published = true
	if err := syncDir(filepath.Dir(t.Path)); err != nil {
		return err
	}
	info, err := os.Stat(t.Path)
	if err != nil {
		return err
	}
	logger.Infof(ctx, "replaced %s (%d -> %d bytes), original at %s, preserved %d blob names", t.Path, s0.Size,
		info.Size(), dst, n)
	return nil
}
