package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
	"omp.local/archivepolicy"

	"omp.local/unmetrecord"
)

// `place` is the live counterpart of `big` for omp-hosted: the launcher has stopped the generation that wrote a
// hosted journal and needs that journal bounded at the same path before it restores the session there. It shares
// big's size policy, liveness and version checks, blob preservation, compactor, verifier and publication; it differs
// where a journal the launcher must reopen differs from a cold file: the launcher's proof that the writer stopped
// replaces the recent-modification skip, a rejected candidate leaves the original in place instead of moving it,
// and the backup is an independent copy, so no later write through the journal's path can reach it.

const (
	// placeCopyPattern names the scratch dir in which a placement clones the journal before backing it up.
	//
	// Example: "<backup>/.session-archive-tmp/place-123".
	placeCopyPattern = "place-*"

	// lockRetryInterval is how often a bounded run-lock wait retries; flock(2) release raises no event to wait on.
	//
	// Example: a run releasing the lock is noticed within 100 ms.
	lockRetryInterval = 100 * time.Millisecond

	// projectSlugEdge frames a hosted project directory name, as omp frames its own project directories.
	//
	// Example: "--home-u-proj--".
	projectSlugEdge = "--"
)

// PlaceOutcome is how a placement ended when the tool itself did not fail.
//
// Example: placePlaced.
type PlaceOutcome int

const (
	// placePlaced means a verified candidate within the size bound now is the journal at the same path.
	//
	// Example: a 230 MiB journal became a 4 MiB one.
	placePlaced PlaceOutcome = iota
	// placeNotCompactable means no verified candidate within the bound exists; the original stays in place.
	//
	// Example: a journal without a summarized compaction.
	placeNotCompactable
	// placeConflict means the journal is held, open, changed or no transcript; nothing was changed.
	//
	// Example: another omp holds the session's lease.
	placeConflict
	// placeFailed means the placement stopped on an operational failure; Published says whether the original was
	// already replaced.
	//
	// Example: stock's resume timed out during verification.
	placeFailed
)

// placeOutcomeNames are the wire names of PlaceOutcome values, which omp-hosted reads.
//
// Example: placeOutcomeNames[placePlaced] is "placed".
var placeOutcomeNames = map[PlaceOutcome]string{
	placePlaced:         "placed",
	placeNotCompactable: "not_compactable",
	placeConflict:       "conflict",
	placeFailed:         "failed",
}

// MarshalText writes the outcome's wire name.
//
// Example: json.Marshal(placePlaced) is `"placed"`.
func (o PlaceOutcome) MarshalText() ([]byte, error) {
	name, ok := placeOutcomeNames[o]
	if !ok {
		return nil, UnknownValueError{Kind: placeOutcomeEnum, Value: int(o)}
	}
	return []byte(name), nil
}

// ExitCode is the process status main reports for the outcome: 0 placed, 3 not compactable, 4 conflict.
//
// Example: os.Exit(res.Outcome.ExitCode()).
func (o PlaceOutcome) ExitCode() int {
	switch o {
	case placePlaced:
		return 0
	case placeNotCompactable:
		return 3
	case placeConflict:
		return 4
	default:
		return 1
	}
}

// PlaceResult is a placement's outcome as omp-hosted reads it (one JSON line on stdout).
//
// Example: {"outcome":"placed","path":"/h/p/x.jsonl","backup":"/b/hosted-sessions/p/x.jsonl","size":4194304,
// "preferred":true}.
type PlaceResult struct {
	Outcome PlaceOutcome `json:"outcome"`
	Path    string       `json:"path"`
	// Backup is the independent byte-exact copy of the version that was placed or kept; empty on a conflict.
	Backup string `json:"backup,omitempty"`
	// Size is the journal's size at Path afterwards.
	Size int64 `json:"size"`
	// Preferred reports a placed candidate below compactLimit.
	Preferred bool `json:"preferred"`
	// Reason says why nothing was placed.
	Reason Reason `json:"reason,omitempty"`
	// Session is the stopped session the placement acted for.
	Session SessionID `json:"session"`
	// Unchanged is the positive receipt of a completed refusal (no candidate, or the verifier's verdict): with the
	// candidate removed and the backup kept, the final guards found the journal still exactly the stopped version,
	// unheld, with the selected stock. Errors never carry it.
	Unchanged bool `json:"unchanged"`
	// Checked is the stopped version this placement checked, dev:ino:size:mtime-ns.
	Checked string `json:"checked"`
	// Result is the placed journal's dev:ino:size:mtime-ns, for the successor to be anchored to.
	Result string `json:"result,omitempty"`
	// Published reports that the candidate was renamed over the journal: from then on the original is only in Backup.
	// A placed outcome also needs the directory sync; published without it is not proven durable.
	Published bool `json:"published"`
	// Refusal, on a not-compactable receipt only, tells a structurally irreducible journal from one whose candidate
	// the verifier refused.
	Refusal Refusal `json:"refusal,omitempty"`
	// Blocker, on a conflict that found the journal in use only, says what holds it: the journal's own session, a
	// session continuing it, or a lease omp could not attribute. Reason stays the display text.
	Blocker archivepolicy.Blocker `json:"blocker,omitempty"`
}

// Refusal is why a not-compactable placement kept the original: a closed set, written as its wire name; the zero
// Refusal is none and is omitted.
//
// Example: refusalRejected.
type Refusal uint8

const (
	// refusalNone is no refusal: the placement placed, conflicted or failed.
	//
	// Example: a placed receipt.
	refusalNone Refusal = iota
	// refusalIrreducible is a journal with no viable candidate within the bound.
	//
	// Example: a journal without a summarized compaction.
	refusalIrreducible
	// refusalRejected is a candidate the verifier's completed verdict refused.
	//
	// Example: stock resumes the candidate into a different state.
	refusalRejected
)

// refusalNames are the wire names of Refusal values, which omp-hosted reads.
//
// Example: refusalNames[refusalRejected] is "rejected".
var refusalNames = map[Refusal]string{refusalNone: "", refusalIrreducible: "irreducible", refusalRejected: "rejected"}

// MarshalText writes the refusal's wire name; a value outside the set is an UnknownValueError.
//
// Example: json.Marshal(refusalIrreducible) is `"irreducible"`.
func (r Refusal) MarshalText() ([]byte, error) {
	name, ok := refusalNames[r]
	if !ok {
		return nil, UnknownValueError{Kind: refusalEnum, Value: int(r)}
	}
	return []byte(name), nil
}

// StoppedVersion is the journal version a caller observed after stopping its writer: Place acts only on that
// version.
//
// Example: StoppedVersion{Dev: 2049, Ino: 1234, Size: 150 << 20, ModNs: 1765000000000000000}.
type StoppedVersion struct {
	Dev   uint64
	Ino   uint64
	Size  int64
	ModNs int64
}

// String writes s as dev:ino:size:mtime-ns.
//
// Example: "2049:1234:157286400:1765000000000000000".
func (s StoppedVersion) String() string {
	return unmetrecord.Version{Dev: s.Dev, Ino: s.Ino, Size: s.Size, ModNs: s.ModNs}.String()
}

// matches reports whether v is the stopped version.
//
// Example: if !expect.matches(v) { conflict }.
func (s StoppedVersion) matches(v fileVersion) bool {
	return s.Dev == v.Dev && s.Ino == v.Ino && s.Size == v.Size && s.ModNs == v.ModTime().UnixNano()
}

// Place bounds the hosted journal path, whose writer the caller has stopped at version expect: it records an
// independent byte-exact backup of that version, then publishes a verified tail-keep candidate of at most
// a.BigLimit bytes at the same path. A journal that is not expect, is held or open (its session ancestry included),
// changes, or is no transcript is a placeConflict and nothing changes; a journal without such a candidate stays in
// place, unchanged, as placeNotCompactable. A path that is not canonical (a symlink in any component) or below no
// hosted root is a NotHostedError and one within the bound a NotOversizedError; every other failure is an error and
// leaves the original in place.
//
// Example: res, err := a.Place(ctx, "/a/hosted-sessions/--p--/2026-12-07T10-00-00-000Z_01a2.jsonl", expect).
func (a Archiver) Place(
	ctx context.Context,
	path string,
	expect StoppedVersion,
	sessionID SessionID,
) (PlaceResult, error) {
	res, err := a.place(ctx, path, expect, sessionID)
	res.Path, res.Session, res.Checked = path, sessionID, expect.String()
	if err != nil {
		// An operational failure is never a placed, refused or conflicting receipt; Published, Backup and Result
		// still say what was observed.
		res.Outcome, res.Unchanged, res.Refusal, res.Blocker = placeFailed, false, refusalNone, archivepolicy.BlockerNone
	}
	return res, err
}

// place is Place before its receipt.
//
// Example: res, err := a.place(ctx, path, expect, sessionID).
func (a Archiver) place(
	ctx context.Context,
	path string,
	expect StoppedVersion,
	sessionID SessionID,
) (PlaceResult, error) {
	if err := a.Validate(); err != nil {
		return PlaceResult{}, err
	}
	if _, err := a.Store.HostedRoot(); err != nil {
		return PlaceResult{}, err
	}
	if r, ok := a.Store.rootOf(path); !ok || r.Dir != a.Store.Hosted || !canonical(path) {
		return PlaceResult{}, NotHostedError{Path: path, Hosted: a.Store.Hosted}
	}
	v, err := statVersion(path)
	if err != nil {
		return PlaceResult{}, err
	}
	if !expect.matches(v) {
		return PlaceResult{Outcome: placeConflict, Path: path, Size: v.Size, Reason: reasonChanged}, nil
	}
	if v.Size <= a.BigLimit {
		return PlaceResult{}, NotOversizedError{Path: path, Size: v.Size, Limit: a.BigLimit}
	}
	t, live, err := a.placeTarget(ctx, groupEntry{Path: path, Version: v}, sessionID)
	if err != nil || live.Reason != "" {
		return PlaceResult{Outcome: placeConflict, Path: path, Size: v.Size, Reason: live.Reason, Blocker: live.Blocker}, err
	}
	backup, why, err := a.keepIndependentCopy(t)
	if err != nil || why != "" {
		return PlaceResult{Outcome: placeConflict, Path: path, Size: v.Size, Reason: why}, err
	}
	if _, why, err := a.preserveTargetBlobs(ctx, t); err != nil || why != "" {
		return PlaceResult{Outcome: placeConflict, Path: path, Backup: backup, Size: v.Size, Reason: why}, err
	}
	return a.publishPlacement(ctx, t, backup)
}

// canonical reports whether path is absolute, clean and free of symlinks in every component.
//
// Example: canonical("/a/hosted-sessions/--p--/x.jsonl").
func canonical(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	return err == nil && resolved == path
}

// placeTarget classifies the observed hosted journal e and checks that nothing holds it: a reason when it changed,
// is no transcript, is another session's transcript than sessionID, or is live, and for a live one what holds it.
//
// Example: t, live, err := a.placeTarget(ctx, groupEntry{Path: p, Version: v}, "01a2").
func (a Archiver) placeTarget(
	ctx context.Context,
	e groupEntry,
	sessionID SessionID,
) (bigTarget, Liveness, error) {
	class, _, err := a.Store.classifyEntry(e)
	if why, err := asChanged(err); err != nil || why != "" {
		return bigTarget{}, Liveness{Reason: why}, err
	}
	t := bigTarget{Entry: e, Class: class}
	h, transcript := class.Transcript()
	switch {
	case !transcript:
		return t, Liveness{Reason: reasonNotTranscript}, nil
	case h.ID != sessionID:
		// The file must be the stopped session itself before anything is backed up or compacted.
		return t, Liveness{Reason: reasonOtherSession}, nil
	}
	live, err := a.bigLive(ctx, t, true)
	return t, live, err
}

// keepIndependentCopy clones t's journal (reflink, else a byte copy) into the scratch dir, confirms the journal is
// still t's version, and places the clone at its backup path without overwriting; it returns the backup path, or
// reasonChanged when the journal changed during the copy.
//
// Example: backup, why, err := a.keepIndependentCopy(t).
func (a Archiver) keepIndependentCopy(t bigTarget) (_ string, _ Reason, _err error) {
	dst, err := a.Store.SessionBackupPath(t.Entry.Path)
	if err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(a.Store.Scratch(), backupDirPerm); err != nil {
		return "", "", err
	}
	scratch, err := os.MkdirTemp(a.Store.Scratch(), placeCopyPattern)
	if err != nil {
		return "", "", err
	}
	defer removeJoin(&_err, scratch)

	clone := filepath.Join(scratch, filepath.Base(t.Entry.Path))
	if err := cloneFile(t.Entry.Path, clone); err != nil {
		return "", "", err
	}
	now, err := statVersion(t.Entry.Path)
	if err != nil {
		return "", "", err
	}
	if now != t.Entry.Version {
		return "", reasonChanged, nil
	}
	if err := os.Chtimes(clone, time.Time{}, t.Entry.Version.ModTime()); err != nil {
		return "", "", err
	}
	placed, err := a.Mover.Move(clone, dst)
	return placed, "", err
}

// publishPlacement builds t's candidate within a.BigLimit, verifies it against the original and renames it over
// the journal; a rejected candidate leaves the original in place.
//
// Example: res, err := a.publishPlacement(ctx, t, backup).
func (a Archiver) publishPlacement(
	ctx context.Context,
	t bigTarget,
	backup string,
) (PlaceResult, error) {
	res := PlaceResult{Outcome: placeFailed, Path: t.Entry.Path, Backup: backup, Size: t.Entry.Version.Size}
	candidate, rejection, err := buildCandidate(t.Entry, a.BigLimit+1)
	if why, err := asChanged(err); err != nil || why != "" {
		res.Outcome, res.Reason = placeConflict, why
		return res, err
	}
	if rejection != "" {
		return a.refusePlacement(ctx, t, candidate, res, rejection, refusalIrreducible)
	}
	// The candidate is prepared, and its identity taken, before verification: the verdict, the final guards and the
	// publication all concern that one staged file.
	if err := os.Chtimes(candidate, time.Time{}, t.Entry.Version.ModTime()); err != nil {
		removeJoin(&err, candidate)
		return res, err
	}
	staged, err := statVersion(candidate)
	if err != nil {
		removeJoin(&err, candidate)
		return res, err
	}
	rejection, err = a.Verifier.Verify(ctx, t.Entry.Path, candidate)
	if err != nil {
		// An operational failure (transport, wait, cleanup) proves nothing about the journal: no receipt.
		removeJoin(&err, candidate)
		return res, err
	}
	if rejection != "" {
		return a.refusePlacement(ctx, t, candidate, res, rejection, refusalRejected)
	}
	verified, err := statVersion(candidate)
	if err == nil && recordVersion(verified) != recordVersion(staged) {
		err = CandidateChangedError{Path: candidate}
	}
	if err != nil {
		removeJoin(&err, candidate)
		return res, err
	}
	if live, err := a.finalGuard(ctx, t); err != nil || live.Reason != "" {
		removeJoin(&err, candidate)
		res.Outcome, res.Reason, res.Blocker = placeConflict, live.Reason, live.Blocker
		return res, err
	}
	if err := os.Rename(candidate, t.Entry.Path); err != nil {
		removeJoin(&err, candidate)
		return res, err
	}
	// The rename moved the staged inode itself to the path: that is the observed result, durable or not.
	res.Published, res.Result, res.Size = true, recordVersion(staged).String(), staged.Size
	if err := a.Mover.FS.SyncDir(filepath.Dir(t.Entry.Path)); err != nil {
		return res, err
	}
	// The named result is the staged candidate itself, not whatever a later stat at the path finds.
	now, err := statVersion(t.Entry.Path)
	if err != nil {
		return res, err
	}
	// A rename changes ctime only; identity, size and mtime are the staged candidate's.
	if recordVersion(now) != recordVersion(staged) {
		return res, PlacedIdentityError{Path: t.Entry.Path}
	}
	res.Preferred = staged.Size < compactLimit
	res.Outcome = placePlaced
	logger.Infof(ctx, "placed %s (%d -> %d bytes), original at %s", t.Entry.Path, t.Entry.Version.Size, res.Size, backup)
	return res, nil
}

// HostedProjectDir returns the private session directory omp-hosted gives omp for project directory cwd: one
// directory per project below the hosted root, named as omp names its own project directories.
//
// Example: s.HostedProjectDir("/home/u/proj") is s.Hosted + "/--home-u-proj--".
func (s Store) HostedProjectDir(cwd string) string {
	slug := projectSlugEdge + strings.ReplaceAll(strings.Trim(filepath.Clean(cwd), "/"), "/", "-") + projectSlugEdge
	return filepath.Join(s.Hosted, slug)
}

// AcquireRunLockWait takes the run lock (AcquireRunLock), retrying until wait elapses or ctx ends; the lock still
// held then is a LockHeldError, so a caller that must act, unlike the timer, fails instead of skipping.
//
// Example: lock, err := AcquireRunLockWait(ctx, os.Getenv("XDG_RUNTIME_DIR"), 30*time.Second).
func AcquireRunLockWait(
	ctx context.Context,
	runtimeDir string,
	wait time.Duration,
) (*RunLock, error) {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	retry := time.NewTicker(lockRetryInterval)
	defer retry.Stop()
	for {
		lock, err := AcquireRunLock(runtimeDir)
		if !errors.As(err, &LockHeldError{}) {
			return lock, err
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(err, ctx.Err())
		case <-deadline.C:
			return nil, err
		case <-retry.C:
		}
	}
}

// NotHostedError is a placement of a path below no hosted project directory: `place` bounds only journals that
// omp-hosted owns.
//
// Example: NotHostedError{Path: "/s/p/x.jsonl", Hosted: "/a/hosted-sessions"}.
type NotHostedError struct {
	Path   string
	Hosted string
}

// Error names the path and the hosted root.
//
// Example: `"/s/p/x.jsonl" is not below the hosted sessions root "/a/hosted-sessions"`.
func (e NotHostedError) Error() string {
	return strconv.Quote(e.Path) + " is not below the hosted sessions root " + strconv.Quote(e.Hosted)
}

// NotOversizedError is a placement of a journal of Size bytes, within Limit: there is nothing to bound.
//
// Example: NotOversizedError{Path: "/h/p/x.jsonl", Size: 10, Limit: 104857600}.
type NotOversizedError struct {
	Path  string
	Size  int64
	Limit int64
}

// Error names the path, its size and the limit.
//
// Example: `"/h/p/x.jsonl" is 10 bytes, within the 104857600-byte limit`.
func (e NotOversizedError) Error() string {
	return strconv.Quote(e.Path) + " is " + strconv.FormatInt(e.Size, 10) + " bytes, within the " +
		strconv.FormatInt(e.Limit, 10) + "-byte limit"
}

// refusePlacement ends a placement whose candidate was refused, structurally (no viable candidate) or by the
// verifier's completed verdict: the candidate is removed, then the final guards run, and only when they all hold is
// the original receipted Unchanged.
//
// Example: return a.refusePlacement(ctx, t, candidate, res, rejection, false).
func (a Archiver) refusePlacement(
	ctx context.Context,
	t bigTarget,
	candidate string,
	res PlaceResult,
	rejection Reason,
	refusal Refusal,
) (PlaceResult, error) {
	res.Outcome, res.Reason = placeNotCompactable, rejection
	if refusal == refusalRejected {
		res.Reason = Reason("the verifier refused the candidate: " + string(rejection))
	}
	if err := os.Remove(candidate); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return res, err
	}
	live, err := a.finalGuard(ctx, t)
	if err != nil {
		return res, err
	}
	if live.Reason != "" {
		res.Outcome, res.Reason, res.Blocker = placeConflict, live.Reason, live.Blocker
		return res, nil
	}
	res.Unchanged, res.Refusal = true, refusal
	return res, nil
}

// finalGuard is the last check before a placement acts or receipts: nothing holds t (liveness and ancestry), the
// journal is still t's version, and the selected stock is still the build the verdict came from; a hold carries
// what holds t.
//
// Example: live, err := a.finalGuard(ctx, t).
func (a Archiver) finalGuard(
	ctx context.Context,
	t bigTarget,
) (Liveness, error) {
	live, err := a.targetBlocker(ctx, t, true)
	if err != nil || live.Reason != "" {
		return live, err
	}
	if a.Stock != nil {
		if err := a.Stock.Check(); err != nil {
			return Liveness{}, err
		}
	}
	now, err := statVersion(t.Entry.Path)
	if err != nil {
		return Liveness{}, err
	}
	if now != t.Entry.Version {
		return Liveness{Reason: reasonChanged}, nil
	}
	return Liveness{}, nil
}

// PlacedIdentityError is a published placement whose path, after the rename and sync, is not the staged candidate.
//
// Example: PlacedIdentityError{Path: "/h/p/x.jsonl"}.
type PlacedIdentityError struct {
	Path string
}

// Error names the path.
//
// Example: `"/h/p/x.jsonl" is not the candidate placed there`.
func (e PlacedIdentityError) Error() string {
	return strconv.Quote(e.Path) + " is not the candidate placed there"
}

// CandidateChangedError is a staged placement candidate whose identity changed while it was verified: the verdict
// concerned another file, so nothing is published.
//
// Example: CandidateChangedError{Path: "/h/p/.x.jsonl.session-archive-1.tmp"}.
type CandidateChangedError struct {
	Path string
}

// Error names the candidate.
//
// Example: `the candidate "/h/p/.x.tmp" changed during verification`.
func (e CandidateChangedError) Error() string {
	return "the candidate " + strconv.Quote(e.Path) + " changed during verification"
}
