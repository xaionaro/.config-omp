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

// Big archives every file above a.BigLimit under the sessions root that is a transcript or shrink backup. A
// transcript that is not live is replaced by a verified tail-keep compaction (<10 MiB) with the original moved to
// the backup root; when its candidate is rejected it is only moved. A non-positive BigLimit is an error. A liveness
// failure returns at once; an unreadable subtree is skipped.
//
// Example: err := a.Big(ctx).
func (a Archiver) Big(ctx context.Context) error {
	if a.BigLimit <= 0 {
		return fmt.Errorf("size limit must be positive, got %d", a.BigLimit)
	}
	logger.Infof(ctx, "big: scanning %q", a.Store.Sessions)
	finder := bigTargetFinder{root: a.Store.Sessions, limit: a.BigLimit}
	errs := []error{filepath.WalkDir(a.Store.Sessions, finder.visit)}
	errs = append(errs, finder.entries.errs...)
	for _, t := range finder.targets {
		err := keepItemError(ctx, t.Path, a.archiveBig(ctx, t))
		errs = append(errs, err)
		if errors.Is(err, errLivenessUnknown) {
			break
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
	entries entryErrors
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
		return f.entries.skip(path, d, err)
	}
	if !d.Type().IsRegular() || filepath.Dir(path) == f.root {
		return nil
	}
	info, err := d.Info()
	if err != nil {
		return f.entries.skip(path, d, err)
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
		return f.entries.skip(path, d, err)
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
		logSkip(ctx, t.Path, Reason(fmt.Sprintf("active: modified within %v", activeWindow)))
		return nil
	}
	why, err := a.bigLive(ctx, t)
	if err != nil || why != "" {
		logSkip(ctx, t.Path, why)
		return err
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
// (structure that cannot be cut, or the gate's verdict) yields replaceMoveOnly; any of the tool's own failures, also
// alongside a rejection, is an error and the item waits for the next run.
//
// Example: outcome, err := a.tryReplace(ctx, t, s0, backup).
func (a Archiver) tryReplace(
	ctx context.Context,
	t bigTarget,
	s0 fileSnapshot,
	backup string,
) (replaceOutcome, error) {
	candidate, rejection, err := a.buildCandidate(t.Path)
	if err != nil {
		return 0, err
	}
	if rejection == "" {
		rejection, err = a.Verifier.Verify(ctx, t.Path, candidate)
	}
	if err != nil || rejection != "" {
		a.removeCandidate(&err, candidate)
		if err != nil {
			return 0, err
		}
		logger.Warnf(ctx, "no replacement for %s, moving it only: %s", t.Path, rejection)
		return replaceMoveOnly, nil
	}
	outcome, err := a.publishCandidate(ctx, t, s0, candidate, backup)
	if err != nil || outcome != replaceDone {
		a.removeCandidate(&err, candidate)
	}
	return outcome, err
}

// removeCandidate removes candidate (when there is one) and joins a removal failure into *errp, keeping its cause
// inspectable.
//
// Example: a.removeCandidate(&err, candidate).
func (a Archiver) removeCandidate(
	errp *error,
	candidate string,
) {
	if candidate == "" {
		return
	}
	err := a.Mover.FS.Remove(candidate)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return
	}
	*errp = errors.Join(*errp, fmt.Errorf("removing candidate %q: %w", candidate, err))
}

// moveBig preserves t's blobs, makes the final check and moves t to backup at once.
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
	why, err := a.targetBlocker(ctx, t, s0)
	if err != nil || why != "" {
		logSkip(ctx, t.Path, why)
		return err
	}
	dst, err := a.Mover.Move(t.Path, backup)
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
) (Reason, error) {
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

// targetBlocker is big's final check right before placement: why t may not be placed now (live, or changed since
// s0), or "" when it may. The caller logs the reason.
//
// Example: why, err := a.targetBlocker(ctx, t, s0).
func (a Archiver) targetBlocker(
	ctx context.Context,
	t bigTarget,
	s0 fileSnapshot,
) (Reason, error) {
	why, err := a.bigLive(ctx, t)
	if err != nil || why != "" {
		return why, err
	}
	s1, err := snapshotOf(t.Path)
	if err != nil {
		return "", err
	}
	if s1 != s0 {
		return reasonChanged, nil
	}
	return "", nil
}

// buildCandidate writes the tail-keep compaction of transcript path into a new temp file beside it, with the
// original's permission bits, fsynced; it keeps its creation mtime until publish so the stale sweep's age test
// protects it. A structure that cannot be cut is a rejection value, never an error; every I/O failure, a failed
// close or temp removal included, is an error. On any rejection or error the temp file is removed and "" returned.
//
// Example: candidate, rejection, err := a.buildCandidate("/s/p/x.jsonl").
func (a Archiver) buildCandidate(path string) (string, Reason, error) {
	src, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	info, err := src.Stat()
	if err != nil {
		return "", "", errors.Join(err, src.Close())
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), candidatePattern(filepath.Base(path)))
	if err != nil {
		return "", "", errors.Join(err, src.Close())
	}
	var rejection Reason
	err = writeCandidate(src, tmp)
	if errors.Is(err, errNotCompactable) {
		rejection, err = Reason(err.Error()), nil
	}
	if err == nil && rejection == "" {
		err = tmp.Chmod(info.Mode().Perm())
	}
	if err == nil && rejection == "" {
		err = tmp.Sync()
	}
	err = errors.Join(err, tmp.Close(), src.Close())
	if err == nil && rejection == "" {
		return tmp.Name(), "", nil
	}
	a.removeCandidate(&err, tmp.Name())
	return "", rejection, err
}

// publishCandidate replaces transcript t with verified candidate: preserve the original's blobs, make the final
// check, then link the original inode (no-clobber) at backup, give the candidate S0's mtime and rename it over the
// original path. The caller removes the candidate unless the outcome is replaceDone.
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
		return 0, err
	}
	why, err := a.targetBlocker(ctx, t, s0)
	if err != nil {
		return 0, err
	}
	if why != "" {
		logSkip(ctx, t.Path, why)
		return replaceSkipped, nil
	}
	dst, err := a.Mover.Link(t.Path, backup)
	if err != nil {
		return 0, err
	}
	if err := os.Chtimes(candidate, time.Time{}, s0.MTime); err != nil {
		return 0, err
	}
	if err := os.Rename(candidate, t.Path); err != nil {
		return 0, err
	}
	if err := syncDir(filepath.Dir(t.Path)); err != nil {
		return replaceDone, err
	}
	info, err := os.Stat(t.Path)
	if err != nil {
		return replaceDone, err
	}
	logger.Infof(ctx, "replaced %s (%d -> %d bytes), original at %s, preserved %d blob names", t.Path, s0.Size,
		info.Size(), dst, n)
	return replaceDone, nil
}
