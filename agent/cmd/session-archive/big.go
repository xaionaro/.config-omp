package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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

// bigTarget is one oversized file found by `big`, classified (classifyFile) as the version it records.
//
// Example: bigTarget{Path: "/s/p/x.jsonl", Class: c, Version: v}.
type bigTarget struct {
	Path    string
	Class   fileClass
	Version fileVersion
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
	finder := bigTargetFinder{ctx: ctx, root: a.Store.Sessions, limit: a.BigLimit}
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

// bigTargetFinder collects every regular file larger than limit below a project dir with its Store classification
// (classifyFile) of the version it stat'ed; the archiver's candidate temps are no targets, and files directly in the
// sessions root are not session files. Unreadable entries are recorded and skipped.
//
// Example: filepath.WalkDir(root, f.visit).
type bigTargetFinder struct {
	ctx     context.Context
	root    string
	limit   int64
	targets []bigTarget
	entries entryErrors
}

// visit is the finder's WalkDir visitor; the cheap type, root and size exclusions come before any content read.
// Vanished paths are skipped silently, a file that changed while it was classified is logged and left for the next
// run, and unreadable ones are recorded and skipped.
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
	v, err := versionOf(path, info)
	if err != nil {
		return f.entries.skip(path, d, err)
	}
	class, err := classifyFile(path, true, &v)
	why, err := asChanged(err)
	switch {
	case err != nil:
		return f.entries.skip(path, d, err)
	case why != "":
		logSkip(f.ctx, path, why)
		return nil
	}
	if class.role != roleCandidate {
		f.targets = append(f.targets, bigTarget{Path: path, Class: class, Version: v})
	}
	return nil
}

// archiveBig handles one oversized file: skips it while in use or recently modified, otherwise replaces or moves it.
// The file must still be the version the finder classified; a replacement or rewrite since (for example a
// transcript where an ordinary file was) is left for the next run, which classifies it afresh. A transcript is
// compacted and replaced, or moved; a shrink backup or ordinary file (the change journal <stem>/changes.jsonl,
// <stem>/local/** artifacts, logs, lone project-dir files) is moved and never compacted: no omp interface can verify
// that omp reads a compaction as the original, and the commit tool rebuilds the change journal's agent attribution
// from every record against the git working tree.
//
// Example: err := a.archiveBig(ctx, bigTarget{Path: p, Class: c, Version: v}).
func (a Archiver) archiveBig(
	ctx context.Context,
	t bigTarget,
) error {
	now, err := statVersion(t.Path)
	if err != nil {
		return err
	}
	if now != t.Version {
		logSkip(ctx, t.Path, reasonChanged)
		return nil
	}
	if a.Now.Sub(t.Version.ModTime()) < activeWindow {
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
		logger.Infof(ctx, "would archive %s (%d bytes) to %s, preserving %d blob names", t.Path, t.Version.Size,
			backup, n)
		return nil
	}
	if _, transcript := t.Class.Transcript(); !transcript {
		return a.moveBig(ctx, t, backup)
	}
	outcome, err := a.tryReplace(ctx, t, backup)
	if err != nil {
		return err
	}
	switch outcome {
	case replaceDone, replaceSkipped:
		return nil
	case replaceMoveOnly:
		return a.moveBig(ctx, t, backup)
	default:
		return UnknownValueError{Kind: replaceOutcomeEnum, Value: int(outcome)}
	}
}

// tryReplace builds the transcript's candidate, runs the omp gate on it and publishes it. A rejected candidate
// (structure that cannot be cut, or the gate's verdict) yields replaceMoveOnly; any of the tool's own failures, also
// alongside a rejection, is an error and the item waits for the next run.
//
// Example: outcome, err := a.tryReplace(ctx, t, backup).
func (a Archiver) tryReplace(
	ctx context.Context,
	t bigTarget,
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
	outcome, err := a.publishCandidate(ctx, t, candidate, backup)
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
// Example: err := a.moveBig(ctx, t, backup).
func (a Archiver) moveBig(
	ctx context.Context,
	t bigTarget,
	backup string,
) error {
	n, err := a.preserveBlobs(ctx, []string{t.Path})
	if err != nil {
		return err
	}
	_, transcript := t.Class.Transcript()
	why, err := a.targetBlocker(ctx, t, transcript)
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

// bigLive returns why t is in use, or "": only open descriptors for a shrink backup, which omp never opens or
// leases; its whole group for any other file. An ordinary file needs the group's lease because omp appends the
// change journal from the process that holds the session and opens it per record, so open descriptors cannot show
// it in use, and moving it while the session runs orphans the change chain of every path the session already
// touched; the live session also reads its local:// artifacts back. includeAncestry adds every session that reaches
// t through parentSession (groupLive).
//
// Example: why, err := a.bigLive(ctx, t, false).
func (a Archiver) bigLive(
	ctx context.Context,
	t bigTarget,
	includeAncestry bool,
) (Reason, error) {
	switch t.Class.role {
	case roleShrinkBackup:
		return a.Live.FileLive(t.Path)
	case roleEligible:
		return a.groupLive(ctx, t.Path, includeAncestry)
	default:
		return "", UnknownValueError{Kind: fileRoleEnum, Value: int(t.Class.role)}
	}
}

// groupLive returns why the group holding path is in use, or "". With includeAncestry, the sessions that reach path
// through parentSession are discovered first and checked in the same query, so the target's own scope is read and
// queried after their discovery. A group file that changed while it was classified is reasonChanged.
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
		return asChanged(err)
	}
	return a.Live.ScopeLive(ctx, target, descendants)
}

// targetBlocker is big's final check right before the archiver's own link or rename: why t may not be placed now
// (live, or no longer the version the finder classified, checked after the last liveness decision so a change
// during it counts), or "" when it may. includeAncestry adds the parentSession descendants to the liveness check
// (bigLive). The caller logs the reason. Only omp's lease query and open descriptors are checked: a session that
// starts between this check and the move is not excluded.
//
// Example: why, err := a.targetBlocker(ctx, t, true).
func (a Archiver) targetBlocker(
	ctx context.Context,
	t bigTarget,
	includeAncestry bool,
) (Reason, error) {
	why, err := a.bigLive(ctx, t, includeAncestry)
	if err != nil || why != "" {
		return why, err
	}
	now, err := statVersion(t.Path)
	if err != nil {
		return "", err
	}
	if now != t.Version {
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
// check, then link the original inode (no-clobber) at backup, give the candidate the found mtime and rename it over
// the original path. The caller removes the candidate unless the outcome is replaceDone.
//
// Example: outcome, err := a.publishCandidate(ctx, t, "/s/p/.x.jsonl.session-archive-1.tmp", "/b/sessions/p/x.jsonl").
func (a Archiver) publishCandidate(
	ctx context.Context,
	t bigTarget,
	candidate string,
	backup string,
) (replaceOutcome, error) {
	n, err := a.preserveBlobs(ctx, []string{t.Path})
	if err != nil {
		return 0, err
	}
	why, err := a.targetBlocker(ctx, t, false)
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
	if err := os.Chtimes(candidate, time.Time{}, t.Version.ModTime()); err != nil {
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
	logger.Infof(ctx, "replaced %s (%d -> %d bytes), original at %s, preserved %d blob names", t.Path, t.Version.Size,
		info.Size(), dst, n)
	return replaceDone, nil
}
