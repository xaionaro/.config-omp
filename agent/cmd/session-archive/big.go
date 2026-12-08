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
	"omp.local/archivepolicy"
	"omp.local/unmetrecord"
)

const (
	// bigLimit is the size above which `big` archives a session file.
	//
	// Example: a 150 MiB transcript exceeds bigLimit.
	bigLimit = archivepolicy.MaxJournalSize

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

// replaceOutcome is the result of trying to replace a transcript with a verified candidate.
//
// Example: replaceKept when the gate rejects the candidate.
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
	// replaceKept means the candidate was rejected (structure, gate verdict) or could not be verified; the
	// transcript stays in place, resumable, still over the limit, and is reported.
	//
	// Example: omp resumes the candidate differently.
	replaceKept
)

// bigTarget is one oversized file found by `big`: the observed entry and its classification (classifyEntry) as
// that version.
//
// Example: bigTarget{Entry: e, Class: c}, with c, err := classifyEntry(e).
type bigTarget struct {
	Entry groupEntry
	Class fileClass
	// Certified reports that Class rests on a stock certificate.
	Certified bool
}

// Big archives every session file above a.BigLimit below a project dir of each session root: a transcript that is
// not live is replaced by a verified tail-keep compaction (<10 MiB) with the original moved to the backup root, and
// is otherwise never moved: it stays in place, resumable, and is reported as still over the limit. Every other file
// is moved. An invalid config (Validate) is an error. A liveness failure returns at once; an unreadable subtree is
// skipped, and a file that changed while it was classified is logged and left for the next run.
//
// Example: err := a.Big(ctx).
func (a Archiver) Big(ctx context.Context) error {
	if err := a.Validate(); err != nil {
		return err
	}
	finder := bigTargetFinder{limit: a.BigLimit, store: a.Store}
	var errs []error
	for _, r := range a.Store.roots() {
		logger.Infof(ctx, "big: scanning %q", r.Dir)
		finder.root = r.Dir
		errs = append(errs, a.Store.walkRoot(r, finder.visit))
	}
	errs = append(errs, finder.entries.errs...)
	for _, p := range finder.changed {
		logSkip(ctx, p, reasonChanged)
	}
	for _, t := range finder.targets {
		err := keepItemError(ctx, t.Entry.Path, a.archiveBig(ctx, t))
		errs = append(errs, err)
		if errors.As(err, &LivenessError{}) {
			break
		}
	}
	return errors.Join(errs...)
}

// bigTargetFinder collects every regular file larger than limit below a project dir with its Store classification
// (classifyEntry) of the version it stat'ed; the archiver's candidate temps are no targets, and files directly in
// the sessions root are not session files. Files that changed while classified are recorded in changed, unreadable
// entries in entries.
//
// Example: filepath.WalkDir(root, f.visit).
type bigTargetFinder struct {
	store   Store
	root    string
	limit   int64
	targets []bigTarget
	changed []string
	entries entryErrors
}

// visit is the finder's WalkDir visitor; the cheap type, root and size exclusions come before any content read.
// Vanished paths are skipped silently, changed ones recorded for the next run, unreadable ones recorded and skipped.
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
	e := groupEntry{Path: path, Version: v}
	class, certified, err := f.store.classifyEntry(e)
	why, err := asChanged(err)
	switch {
	case err != nil:
		return f.entries.skip(path, d, err)
	case why != "":
		f.changed = append(f.changed, path)
		return nil
	}
	if class != roleCandidate {
		f.targets = append(f.targets, bigTarget{Entry: e, Class: class, Certified: certified})
	}
	return nil
}

// archiveBig handles one oversized file: skips it while in use or recently modified, otherwise replaces or moves it.
// The file must still be the version the finder classified; a replacement or rewrite since (for example a
// transcript where an ordinary file was) is left for the next run, which classifies it afresh. A transcript is
// compacted and replaced, or kept in place (never moved); a version whose refusal was deterministic is remembered
// and not gated again until it changes. A shrink backup or ordinary file (the change journal
// <stem>/changes.jsonl, <stem>/local/** artifacts, logs, lone project-dir files) is moved and never compacted: no
// omp interface can verify that omp reads a compaction as the original, and the commit tool rebuilds the change
// journal's agent attribution from every record against the git working tree.
//
// Example: err := a.archiveBig(ctx, bigTarget{Entry: e, Class: c}), with c from classifyEntry(e).
func (a Archiver) archiveBig(
	ctx context.Context,
	t bigTarget,
) error {
	now, err := statVersion(t.Entry.Path)
	if err != nil {
		return err
	}
	if now != t.Entry.Version {
		logSkip(ctx, t.Entry.Path, reasonChanged)
		return nil
	}
	if a.Now.Sub(t.Entry.Version.ModTime()) < activeWindow {
		logSkip(ctx, t.Entry.Path, Reason(fmt.Sprintf("active: modified within %v", activeWindow)))
		return nil
	}
	live, err := a.bigLive(ctx, t, false)
	if err != nil || live.Reason != "" {
		logSkip(ctx, t.Entry.Path, live.Reason)
		return err
	}
	backup, err := a.Store.SessionBackupPath(t.Entry.Path)
	if err != nil {
		return err
	}
	if a.DryRun {
		if _, transcript := t.Class.Transcript(); transcript {
			if why := a.rememberedRefusal(ctx, t); why != "" {
				logger.Infof(ctx, "would keep %s in place, still over %d bytes (unchanged since refused): %s",
					t.Entry.Path, a.BigLimit, why)
				return nil
			}
		}
		n, why, err := a.preserveTargetBlobs(ctx, t)
		if err != nil || why != "" {
			logSkip(ctx, t.Entry.Path, why)
			return err
		}
		a.logDryRun(ctx, t, backup, n)
		return nil
	}
	if _, transcript := t.Class.Transcript(); !transcript {
		return a.moveBig(ctx, t, backup)
	}
	if why := a.rememberedRefusal(ctx, t); why != "" {
		a.logKept(ctx, t, "unchanged since refused: "+why)
		return nil
	}
	outcome, err := a.tryReplace(ctx, t, backup)
	if err != nil {
		return err
	}
	switch outcome {
	case replaceDone, replaceSkipped, replaceKept:
		return nil
	default:
		return UnknownValueError{Kind: replaceOutcomeEnum, Value: int(outcome)}
	}
}

// preserveTargetBlobs preserves the blobs t references (preserveBlobs) and returns how many names it preserved, or
// reasonChanged when t is no longer the version the finder classified.
//
// Example: n, why, err := a.preserveTargetBlobs(ctx, t).
func (a Archiver) preserveTargetBlobs(
	ctx context.Context,
	t bigTarget,
) (int, Reason, error) {
	n, err := a.preserveBlobs(ctx, []groupEntry{t.Entry})
	if why, err := asChanged(err); err != nil || why != "" {
		return 0, why, err
	}
	return n, "", nil
}

// tryReplace builds the transcript's candidate, runs the omp gate on it and publishes it. A rejected candidate
// (structure that cannot be cut, or the gate's verdict) yields replaceKept and is remembered for its version; a
// verifier whose transport alone failed yields replaceKept, retried next run; a transcript that changed since the
// finder classified it yields replaceSkipped; any of the tool's own failures, also alongside a rejection, is an error
// and the item waits for the next run.
//
// Example: outcome, err := a.tryReplace(ctx, t, backup).
func (a Archiver) tryReplace(
	ctx context.Context,
	t bigTarget,
	backup string,
) (replaceOutcome, error) {
	candidate, rejection, err := buildCandidate(t.Entry, compactLimit)
	if why, err := asChanged(err); err != nil || why != "" {
		logSkip(ctx, t.Entry.Path, why)
		return replaceSkipped, err
	}
	if rejection == "" {
		rejection, err = a.Verifier.Verify(ctx, t.Entry.Path, candidate)
	}
	if err != nil || rejection != "" {
		removeJoin(&err, candidate)
		// A verifier whose RPC transport alone failed, cleanly, proves nothing about a candidate: kept, retried.
		// Any other error (liveness, identity, custody, cleanup) stops.
		if onlyTransport(err) {
			a.logKept(ctx, t, Reason("verification unavailable: "+err.Error()))
			return replaceKept, nil
		}
		if err != nil {
			return 0, err
		}
		a.logKept(ctx, t, rejection)
		if isContentRefusal(rejection) {
			a.rememberRefusal(ctx, t, rejection)
		}
		return replaceKept, nil
	}
	outcome, err := a.publishCandidate(ctx, t, candidate, backup)
	if err != nil || outcome != replaceDone {
		// After a rename that succeeded before a later error the temp path is gone; removeJoin treats that as
		// removed.
		removeJoin(&err, candidate)
	}
	return outcome, err
}

// moveBig preserves t's blobs, makes the final check and moves t, an oversized file that is not a transcript (big
// never moves a transcript), to backup at once.
//
// Example: err := a.moveBig(ctx, t, backup).
func (a Archiver) moveBig(
	ctx context.Context,
	t bigTarget,
	backup string,
) error {
	n, why, err := a.preserveTargetBlobs(ctx, t)
	if err != nil || why != "" {
		logSkip(ctx, t.Entry.Path, why)
		return err
	}
	live, err := a.targetBlocker(ctx, t, false)
	if err != nil || live.Reason != "" {
		logSkip(ctx, t.Entry.Path, live.Reason)
		return err
	}
	dst, err := a.Mover.Move(t.Entry.Path, backup)
	if err != nil {
		return err
	}
	logger.Infof(ctx, "moved %s -> %s, preserved %d blob names", t.Entry.Path, dst, n)
	return nil
}

// bigLive returns what of t is in use and why, or no blocker: only open descriptors for a shrink backup, which omp never opens or
// leases; its whole group for a transcript or ordinary file. An ordinary file needs the group's lease because omp
// appends the change journal from the process that holds the session and opens it per record, so open descriptors
// cannot show it in use, and moving it while the session runs orphans the change chain of every path the session
// already touched; the live session also reads its local:// artifacts back. includeAncestry adds every session that
// reaches t through parentSession (groupLive).
//
// Example: live, err := a.bigLive(ctx, t, false).
func (a Archiver) bigLive(
	ctx context.Context,
	t bigTarget,
	includeAncestry bool,
) (Liveness, error) {
	if _, transcript := t.Class.Transcript(); transcript {
		return a.groupLive(ctx, t.Entry.Path, includeAncestry)
	}
	role, ok := t.Class.(fileRole)
	if !ok {
		return Liveness{}, UnknownClassError{Path: t.Entry.Path}
	}
	return a.roleLive(ctx, t.Entry.Path, role, includeAncestry)
}

// roleLive is bigLive for a target without a session header: open descriptors only for a shrink backup, the whole
// group for an ordinary file; any other role is no `big` target.
//
// Example: live, err := a.roleLive(ctx, "/s/p/x.jsonl.shrink-1.bak", roleShrinkBackup, false).
func (a Archiver) roleLive(
	ctx context.Context,
	path string,
	role fileRole,
	includeAncestry bool,
) (Liveness, error) {
	switch role {
	case roleShrinkBackup:
		return a.Live.FileLive(path)
	case roleOrdinary:
		return a.groupLive(ctx, path, includeAncestry)
	default:
		return Liveness{}, UnknownValueError{Kind: fileRoleEnum, Value: int(role)}
	}
}

// groupLive returns what of the group holding path is in use and why, or no blocker. With includeAncestry, the sessions that reach path
// through parentSession are discovered first and checked in the same query, so the target's own scope is read and
// queried after their discovery. A group file that changed while it was classified is reasonChanged.
//
// Example: live, err := a.groupLive(ctx, "/s/p/x.jsonl", true).
func (a Archiver) groupLive(
	ctx context.Context,
	path string,
	includeAncestry bool,
) (Liveness, error) {
	var descendants liveScope
	if includeAncestry {
		d, err := a.descendantScope([]string{path})
		if err != nil {
			return Liveness{}, err
		}
		descendants = d
	}
	g, err := a.Store.GroupOf(path)
	if err != nil {
		return Liveness{}, err
	}
	entries, err := g.Entries()
	if err != nil {
		return Liveness{}, err
	}
	facts, err := a.Store.groupScope(entries)
	if err != nil {
		why, err := asChanged(err)
		return Liveness{Reason: why}, err
	}
	live, err := a.Live.ScopeLive(ctx, facts.Scope, descendants)
	live.Certified = facts.Certified || descendants.Certified
	return live, err
}

// targetBlocker is big's final check right before the archiver's own link or rename: why t may not be placed now
// (live, with what holds it, or no longer the version the finder classified, checked after the last liveness
// decision so a change during it counts), or no reason when it may. includeAncestry adds the parentSession descendants to the liveness check
// (bigLive). The caller logs the reason. Only omp's lease query and open descriptors are checked: a session that
// starts between this check and the move is not excluded.
//
// Example: live, err := a.targetBlocker(ctx, t, true).
func (a Archiver) targetBlocker(
	ctx context.Context,
	t bigTarget,
	includeAncestry bool,
) (Liveness, error) {
	live, err := a.bigLive(ctx, t, includeAncestry)
	if err != nil || live.Reason != "" {
		return live, err
	}
	now, err := statVersion(t.Entry.Path)
	if err != nil {
		return Liveness{}, err
	}
	if now != t.Entry.Version {
		return Liveness{Reason: reasonChanged}, nil
	}
	// Only a decision that rests on a stock certificate (the target's own class, its group or its ancestry)
	// rechecks the build, after the last lease query.
	if live.Certified || t.Certified {
		if err := a.Store.checkBinding(); err != nil {
			return Liveness{}, err
		}
	}
	return Liveness{}, nil
}

// buildCandidate writes the tail-keep compaction of the observed transcript e into a new temp file beside it, with
// the original's permission bits, fsynced; it keeps its creation mtime until publish so the stale sweep's age test
// protects it. The transcript is opened only if it is still its observed version at the open (openEntry), else a
// VersionChangedError; the content is not locked, and publish compares the version again before placement. A
// structure that cannot be cut, or a candidate that would reach limit bytes, is a rejection value, never an error;
// every I/O failure, a failed close or temp removal included, is an error. On any rejection or error the temp file
// is removed and "" returned.
//
// Example: candidate, rejection, err := buildCandidate(t.Entry, compactLimit).
func buildCandidate(
	e groupEntry,
	limit int64,
) (string, Reason, error) {
	src, err := openEntry(e)
	if err != nil {
		return "", "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(e.Path), candidatePattern(filepath.Base(e.Path)))
	if err != nil {
		closeJoin(&err, src)
		return "", "", err
	}
	var rejection Reason
	err = writeCandidate(src, tmp, limit)
	if errors.As(err, &NotCompactableError{}) {
		rejection, err = Reason(err.Error()), nil
	}
	if err == nil && rejection == "" {
		err = tmp.Chmod(fs.FileMode(e.Version.Mode).Perm())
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
	n, why, err := a.preserveTargetBlobs(ctx, t)
	if err != nil {
		return 0, err
	}
	episode := ""
	if why == "" {
		episode = a.captureEpisode(ctx, t.Entry.Path)
		var live Liveness
		live, err = a.targetBlocker(ctx, t, false)
		why = live.Reason
	}
	if err != nil {
		return 0, err
	}
	if why != "" {
		logSkip(ctx, t.Entry.Path, why)
		return replaceSkipped, nil
	}
	dst, err := a.Mover.Link(t.Entry.Path, backup)
	if err != nil {
		return 0, err
	}
	if err := os.Chtimes(candidate, time.Time{}, t.Entry.Version.ModTime()); err != nil {
		return 0, err
	}
	if err := os.Rename(candidate, t.Entry.Path); err != nil {
		return 0, err
	}
	if err := syncDir(filepath.Dir(t.Entry.Path)); err != nil {
		return replaceDone, err
	}
	info, err := os.Stat(t.Entry.Path)
	if err != nil {
		return replaceDone, err
	}
	logger.Infof(ctx, "replaced %s (%d -> %d bytes), original at %s, preserved %d blob names", t.Entry.Path,
		t.Entry.Version.Size, info.Size(), dst, n)
	if header, transcript := t.Class.Transcript(); transcript {
		a.reconcileUnmet(ctx, unmetrecord.ColdOutcome{Journal: t.Entry.Path, SessionID: string(header.ID),
			Version: recordVersion(t.Entry.Version), Archive: coldReplaced, Location: dst, Size: info.Size(), Episode: episode})
	}
	return replaceDone, nil
}

// onlyTransport reports whether err is a verifying resume's transport failure alone: a ResumeError, possibly in a
// join of that single error, with nothing else (no cleanup or custody failure) beside it, and no answer from stock in
// it: a refusal beside a failed exit is a response, not a lost transport.
//
// Example: if onlyTransport(err) { move only }.
func onlyTransport(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		errs := joined.Unwrap()
		return len(errs) == 1 && onlyTransport(errs[0])
	}
	resume, ok := err.(ResumeError)
	return ok && !errors.As(resume.Err, &RequestFailedError{})
}
