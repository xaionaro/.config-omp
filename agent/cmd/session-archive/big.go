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

	// candidateInfix and candidateSuffix frame the random part of a candidate temp file name.
	//
	// Example: ".x.jsonl.session-archive-123.tmp".
	candidateInfix = ".session-archive-"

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

// candidatePattern is the one owner of candidate temp names: os.CreateTemp pattern for transcript base, and the
// filepath.Match pattern (base "*") that the stale sweep recognizes.
//
// Example: candidatePattern("x.jsonl") is ".x.jsonl.session-archive-*.tmp".
func candidatePattern(base string) string {
	return "." + base + candidateInfix + "*" + candidateSuffix
}

// isCandidateName reports whether name is a candidate temp file name.
//
// Example: isCandidateName(".x.jsonl.session-archive-1.tmp") is true.
func isCandidateName(name string) bool {
	ok, err := filepath.Match(candidatePattern("*"), name)
	return err == nil && ok
}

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

// replaceOutcome is the result of trying to replace a transcript with a verified candidate.
//
// Example: replaceMoveOnly when the gate rejects the candidate.
type replaceOutcome int

const (
	// replaceDone means the candidate replaced the transcript.
	//
	// Example: the original now lies in the backup.
	replaceDone replaceOutcome = iota
	// replaceSkipped means the transcript turned live or changed; it is left for the next run.
	//
	// Example: a resume started during the gate.
	replaceSkipped
	// replaceMoveOnly means the candidate was rejected (structure or gate verdict); the transcript is moved instead.
	//
	// Example: omp resumes the candidate differently.
	replaceMoveOnly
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
// is replaced by a verified tail-keep compaction (<10 MiB) with the original moved to the backup root; when its
// candidate is rejected it is only moved. A liveness failure returns at once; an unreadable subtree is skipped.
//
// Example: err := a.Big(ctx).
func (a Archiver) Big(ctx context.Context) error {
	logger.Infof(ctx, "big: scanning %q", a.Store.Sessions)
	finder := bigTargetFinder{root: a.Store.Sessions, limit: a.BigLimit}
	errs := []error{filepath.WalkDir(a.Store.Sessions, finder.visit)}
	errs = append(errs, finder.errs...)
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

// bigTargetFinder collects regular files larger than limit inside project dirs that are transcripts or shrink
// backups; other files, such as a large non-transcript .jsonl, are ignored. Unreadable entries are recorded and
// skipped.
//
// Example: filepath.WalkDir(root, f.visit).
type bigTargetFinder struct {
	root    string
	limit   int64
	targets []bigTarget
	errs    []error
}

// visit is the finder's WalkDir visitor; vanished paths are skipped silently, unreadable ones recorded and skipped.
//
// Example: filepath.WalkDir(root, f.visit).
func (f *bigTargetFinder) visit(
	path string,
	d fs.DirEntry,
	err error,
) error {
	if err != nil {
		return f.skip(path, d, err)
	}
	if !d.Type().IsRegular() || filepath.Dir(path) == f.root {
		return nil
	}
	info, err := d.Info()
	if err != nil {
		return f.skip(path, d, err)
	}
	if info.Size() <= f.limit {
		return nil
	}
	if name := d.Name(); strings.Contains(name, shrinkBackupMarker) && strings.HasSuffix(name, shrinkBackupSuffix) {
		f.targets = append(f.targets, bigTarget{Path: path, Kind: bigShrinkBackup})
		return nil
	}
	id, err := readTranscriptID(path)
	if err != nil {
		return f.skip(path, d, err)
	}
	if id != "" {
		f.targets = append(f.targets, bigTarget{Path: path, Kind: bigTranscript})
	}
	return nil
}

// skip records err for path (unless it vanished) and tells WalkDir to continue past it.
//
// Example: return f.skip(path, d, err).
func (f *bigTargetFinder) skip(
	path string,
	d fs.DirEntry,
	err error,
) error {
	if !errors.Is(err, fs.ErrNotExist) {
		f.errs = append(f.errs, fmt.Errorf("scanning %q: %w", path, err))
	}
	return skipEntry(d)
}

// skipEntry is the WalkDir result that skips d and continues: SkipDir for a directory, nil otherwise.
//
// Example: return skipEntry(d).
func skipEntry(d fs.DirEntry) error {
	if d != nil && d.IsDir() {
		return fs.SkipDir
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
		return a.moveBig(ctx, t, s0, backup)
	case bigTranscript:
	default:
		return fmt.Errorf("unknown big target kind %d", t.Kind)
	}
	outcome, err := a.tryReplace(ctx, t, s0, backup)
	if err != nil {
		return err
	}
	switch outcome {
	case replaceDone, replaceSkipped:
		return nil
	case replaceMoveOnly:
		return a.moveBig(ctx, t, s0, backup)
	default:
		return fmt.Errorf("unknown replace outcome %d", outcome)
	}
}

// tryReplace builds the transcript's candidate, runs the omp gate on it and publishes it. A rejected candidate
// (errNotCompactable or the gate's verdict) yields replaceMoveOnly; any other failure is an error and the item waits
// for the next run.
//
// Example: outcome, err := a.tryReplace(ctx, t, s0, backup).
func (a Archiver) tryReplace(
	ctx context.Context,
	t bigTarget,
	s0 fileSnapshot,
	backup string,
) (replaceOutcome, error) {
	candidate, err := buildCandidate(t.Path)
	switch {
	case err == nil:
	case errors.Is(err, errNotCompactable):
		logger.Warnf(ctx, "no replacement for %s, moving it only: %v", t.Path, err)
		return replaceMoveOnly, nil
	default:
		return 0, err
	}
	err = a.Verifier.Verify(ctx, t.Path, candidate)
	switch {
	case err == nil:
		return a.publishCandidate(ctx, t, s0, candidate, backup)
	case errors.Is(err, errGateRejected):
		logger.Warnf(ctx, "no replacement for %s, moving it only: %v", t.Path, err)
		return replaceMoveOnly, removeCandidateOn(nil, candidate)
	default:
		return 0, removeCandidateOn(err, candidate)
	}
}

// removeCandidateOn removes candidate and joins any removal error to err.
//
// Example: return 0, removeCandidateOn(err, candidate).
func removeCandidateOn(
	err error,
	candidate string,
) error {
	return errors.Join(err, os.Remove(candidate))
}

// moveBig preserves t's blobs, makes the final liveness/unchanged check and moves t to backup at once.
//
// Example: err := a.moveBig(ctx, t, s0, backup).
func (a Archiver) moveBig(
	ctx context.Context,
	t bigTarget,
	s0 fileSnapshot,
	backup string,
) error {
	n, err := a.preserveBlobs(ctx, []string{t.Path})
	if err != nil {
		return err
	}
	ok, err := a.unchangedAndNotLive(ctx, t, s0)
	if err != nil || !ok {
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

// unchangedAndNotLive is the final check right before placement: t still matches s0 and is not live; when it does
// not hold, the file is skipped this run.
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
// original's permission bits, fsynced; it keeps its creation mtime until publish so the stale sweep's age test
// protects it. It returns the temp path and removes the temp file on failure.
//
// Example: candidate, err := buildCandidate("/s/p/x.jsonl").
func buildCandidate(path string) (_ string, _err error) {
	src, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer closeJoin(&_err, src)
	info, err := src.Stat()
	if err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), candidatePattern(filepath.Base(path)))
	if err != nil {
		return "", err
	}
	err = writeCandidate(src, tmp)
	if err == nil {
		err = tmp.Chmod(info.Mode().Perm())
	}
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return "", removeCandidateOn(err, tmp.Name())
	}
	return tmp.Name(), nil
}

// publishCandidate replaces transcript t with verified candidate: preserve the original's blobs, make the final
// check, then link the original inode (no-clobber) at backup, give the candidate S0's mtime and rename it over the
// original path. The candidate is removed when the publish does not happen.
//
// Example: outcome, err := a.publishCandidate(ctx, t, s0, "/s/p/.x.jsonl.session-archive-1.tmp", "/b/sessions/p/x.jsonl").
func (a Archiver) publishCandidate(
	ctx context.Context,
	t bigTarget,
	s0 fileSnapshot,
	candidate string,
	backup string,
) (replaceOutcome, error) {
	n, err := a.preserveBlobs(ctx, []string{t.Path})
	if err != nil {
		return 0, removeCandidateOn(err, candidate)
	}
	ok, err := a.unchangedAndNotLive(ctx, t, s0)
	if err != nil {
		return 0, removeCandidateOn(err, candidate)
	}
	if !ok {
		return replaceSkipped, removeCandidateOn(nil, candidate)
	}
	dst, err := a.Mover.Link(t.Path, backup, collisionSuffix)
	if err != nil {
		return 0, removeCandidateOn(err, candidate)
	}
	if err := os.Chtimes(candidate, time.Time{}, s0.MTime); err != nil {
		return 0, removeCandidateOn(err, candidate)
	}
	if err := os.Rename(candidate, t.Path); err != nil {
		return 0, removeCandidateOn(err, candidate)
	}
	if err := syncDir(filepath.Dir(t.Path)); err != nil {
		return 0, err
	}
	info, err := os.Stat(t.Path)
	if err != nil {
		return 0, err
	}
	logger.Infof(ctx, "replaced %s (%d -> %d bytes), original at %s, preserved %d blob names", t.Path, s0.Size,
		info.Size(), dst, n)
	return replaceDone, nil
}
