package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
)

const (
	// bigLimit is the size above which `big` archives a session file.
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

// isShrinkBackupName reports whether name is an omp-shrinker backup name.
//
// Example: isShrinkBackupName("x.jsonl.shrink-1.bak") is true.
func isShrinkBackupName(name string) bool {
	return strings.Contains(name, shrinkBackupMarker) && strings.HasSuffix(name, shrinkBackupSuffix)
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
	// bigOtherFile is any other session file: the change journal <stem>/changes.jsonl, <stem>/local/** artifacts,
	// logs, lone project-dir files. It is moved and never compacted: no omp interface can verify that omp reads a
	// compaction as the original, and the commit tool rebuilds the change journal's agent attribution from every
	// record against the git working tree.
	//
	// Example: "<project>/<stem>/changes.jsonl" of 115 MB.
	bigOtherFile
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

// bigTarget is one oversized file found by `big`: its kind was decided from the version Found records.
//
// Example: bigTarget{Path: "/s/p/x.jsonl", Kind: bigTranscript, Found: s}.
type bigTarget struct {
	Path  string
	Kind  bigKind
	Found fileSnapshot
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
	return snapshotFromInfo(path, info)
}

// snapshotFromInfo turns path's Lstat info into a fileSnapshot.
//
// Example: s, err := snapshotFromInfo(path, info).
func snapshotFromInfo(
	path string,
	info fs.FileInfo,
) (fileSnapshot, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileSnapshot{}, StatTypeError{Path: path}
	}
	return fileSnapshot{Dev: st.Dev, Inode: st.Ino, Size: info.Size(), MTime: info.ModTime()}, nil
}

// Big archives every session file above a.BigLimit below a project dir of the sessions root: a transcript that is
// not live is replaced by a verified tail-keep compaction (<10 MiB) with the original moved to the backup root, or
// only moved when its candidate is rejected; every other file is moved. An invalid config (Validate) is an error. A
// liveness failure returns at once; an unreadable subtree is skipped.
//
// Example: err := a.Big(ctx).
func (a Archiver) Big(ctx context.Context) error {
	if err := a.Validate(); err != nil {
		return err
	}
	logger.Infof(ctx, "big: scanning %q", a.Store.Sessions)
	finder := bigTargetFinder{root: a.Store.Sessions, limit: a.BigLimit}
	errs := []error{filepath.WalkDir(a.Store.Sessions, finder.visit)}
	errs = append(errs, finder.entries.errs...)
	for _, t := range finder.targets {
		err := keepItemError(ctx, t.Path, a.archiveBig(ctx, t))
		errs = append(errs, err)
		if errors.As(err, &LivenessError{}) {
			break
		}
	}
	return errors.Join(errs...)
}

// bigTargetFinder collects every regular file larger than limit below a project dir, classified shrink backup,
// then transcript, then other file; files directly in the sessions root are not session files. Unreadable entries
// are recorded and skipped.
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
	if info.Size() <= f.limit || isCandidateName(d.Name()) {
		return nil
	}
	found, err := snapshotFromInfo(path, info)
	if err != nil {
		return f.entries.skip(path, d, err)
	}
	if isShrinkBackupName(d.Name()) {
		f.targets = append(f.targets, bigTarget{Path: path, Kind: bigShrinkBackup, Found: found})
		return nil
	}
	h, err := readTranscriptHeader(path)
	if err != nil {
		return f.entries.skip(path, d, err)
	}
	if h.ID != "" {
		f.targets = append(f.targets, bigTarget{Path: path, Kind: bigTranscript, Found: found})
		return nil
	}
	f.targets = append(f.targets, bigTarget{Path: path, Kind: bigOtherFile, Found: found})
	return nil
}

// archiveBig handles one oversized file: skips it while in use or recently modified, otherwise replaces or moves it.
// The file must still be the version the finder classified; a replacement since (for example a transcript where an
// other file was) is left for the next run, which classifies it afresh.
//
// Example: err := a.archiveBig(ctx, bigTarget{Path: p, Kind: bigTranscript, Found: s}).
func (a Archiver) archiveBig(
	ctx context.Context,
	t bigTarget,
) error {
	s0, err := snapshotOf(t.Path)
	if err != nil {
		return err
	}
	if s0 != t.Found {
		logSkip(ctx, t.Path, reasonChanged)
		return nil
	}
	if a.Now.Sub(s0.MTime) < activeWindow {
		logSkip(ctx, t.Path, Reason(fmt.Sprintf("active: modified within %v", activeWindow)))
		return nil
	}
	why, err := a.bigLive(ctx, t, false)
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
	case bigShrinkBackup, bigOtherFile:
		return a.moveBig(ctx, t, s0, backup)
	case bigTranscript:
	default:
		return UnknownValueError{Kind: bigKindEnum, Value: int(t.Kind)}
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
		return UnknownValueError{Kind: replaceOutcomeEnum, Value: int(outcome)}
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
	candidate, rejection, err := buildCandidate(t.Path)
	if err != nil {
		return 0, err
	}
	if rejection == "" {
		rejection, err = a.Verifier.Verify(ctx, t.Path, candidate)
	}
	if err != nil || rejection != "" {
		removeJoin(&err, candidate)
		if err != nil {
			return 0, err
		}
		logger.Warnf(ctx, "no replacement for %s, moving it only: %s", t.Path, rejection)
		return replaceMoveOnly, nil
	}
	outcome, err := a.publishCandidate(ctx, t, s0, candidate, backup)
	if err != nil || outcome != replaceDone {
		// After a rename that succeeded before a later error the temp path is gone; removeJoin treats that as
		// removed.
		removeJoin(&err, candidate)
	}
	return outcome, err
}

// moveBig preserves t's blobs, makes the final check and moves t to backup at once. Moving a transcript removes its
// path, so its final check also keeps a transcript that a live session reaches through parentSession; a verified
// replacement keeps the path and id, so tryReplace's publish needs no such check.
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
	why, err := a.targetBlocker(ctx, t, s0, t.Kind == bigTranscript)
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

// bigLive returns why t is in use, or "": its whole group for a transcript or other file, only open descriptors
// for a shrink backup, which omp never opens or leases. An other file needs the group's lease because omp appends
// the change journal from the process that holds the session and opens it per record, so open descriptors cannot
// show it in use, and moving it while the session runs orphans the change chain of every path the session already
// touched; the live session also reads its local:// artifacts back. includeAncestry adds every session that reaches
// t through parentSession (groupLive).
//
// Example: why, err := a.bigLive(ctx, t, false).
func (a Archiver) bigLive(
	ctx context.Context,
	t bigTarget,
	includeAncestry bool,
) (Reason, error) {
	switch t.Kind {
	case bigTranscript, bigOtherFile:
		return a.groupLive(ctx, t.Path, includeAncestry)
	case bigShrinkBackup:
		return a.Live.FileLive(t.Path)
	default:
		return "", UnknownValueError{Kind: bigKindEnum, Value: int(t.Kind)}
	}
}

// groupLive returns why the group holding path is in use, or "". With includeAncestry, the sessions that reach path
// through parentSession are discovered first and checked in the same query, so the target's own scope is read and
// queried after their discovery.
//
// Example: why, err := a.groupLive(ctx, "/s/p/x.jsonl", true).
func (a Archiver) groupLive(
	ctx context.Context,
	path string,
	includeAncestry bool,
) (Reason, error) {
	var descendants liveScope
	if includeAncestry {
		d, err := a.descendantScope([]string{path})
		if err != nil {
			return "", err
		}
		descendants = d
	}
	g, err := a.Store.GroupOf(path)
	if err != nil {
		return "", err
	}
	entries, err := g.Entries()
	if err != nil {
		return "", err
	}
	target, _, err := groupScope(entries)
	if err != nil {
		return "", err
	}
	return a.Live.ScopeLive(ctx, target, descendants)
}

// targetBlocker is big's final check right before placement: why t may not be placed now (live, or changed since
// s0, checked last so a change during the liveness query counts), or "" when it may. includeAncestry adds the
// parentSession descendants to the liveness check (bigLive). The caller logs the reason. Only omp's lease query and
// open descriptors are checked: a session that starts between this check and the move is not excluded.
//
// Example: why, err := a.targetBlocker(ctx, t, s0, true).
func (a Archiver) targetBlocker(
	ctx context.Context,
	t bigTarget,
	s0 fileSnapshot,
	includeAncestry bool,
) (Reason, error) {
	why, err := a.bigLive(ctx, t, includeAncestry)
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
// Example: candidate, rejection, err := buildCandidate("/s/p/x.jsonl").
func buildCandidate(path string) (string, Reason, error) {
	src, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	info, err := src.Stat()
	if err != nil {
		closeJoin(&err, src)
		return "", "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), candidatePattern(filepath.Base(path)))
	if err != nil {
		closeJoin(&err, src)
		return "", "", err
	}
	var rejection Reason
	err = writeCandidate(src, tmp)
	if errors.As(err, &NotCompactableError{}) {
		rejection, err = Reason(err.Error()), nil
	}
	if err == nil && rejection == "" {
		err = tmp.Chmod(info.Mode().Perm())
	}
	if err == nil && rejection == "" {
		err = tmp.Sync()
	}
	closeJoin(&err, tmp)
	closeJoin(&err, src)
	if err == nil && rejection == "" {
		return tmp.Name(), "", nil
	}
	removeJoin(&err, tmp.Name())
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
	why, err := a.targetBlocker(ctx, t, s0, false)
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

// StatTypeError is a file whose stat result carries no syscall.Stat_t, so its inode cannot be compared.
//
// Example: StatTypeError{Path: "/s/p/x.jsonl"}.
type StatTypeError struct {
	Path string
}

// Error names the path.
//
// Example: `stat "/s/p/x.jsonl": no syscall.Stat_t`.
func (e StatTypeError) Error() string {
	return "stat " + strconv.Quote(e.Path) + ": no syscall.Stat_t"
}
