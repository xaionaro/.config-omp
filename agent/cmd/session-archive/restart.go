package main

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"

	"omp.local/stockbuild"
)

// restartSeedHelper is the stock extension that writes the seeded successor journal (restart_seed.ts).
//
// Example: os.WriteFile(helper, restartSeedHelper, privateFilePerm).
//
//go:embed restart_seed.ts
var restartSeedHelper []byte

const (
	// restartsDirName is the backup namespace of restart archives: version-unique complete groups, apart from the
	// sessions mirror that `unused` fills and the restore runbook moves back.
	//
	// Example: <backup>/restarts/<project>/<stem>@<16 hex digits of the whole-group version digest>/<stem>.jsonl.
	restartsDirName = "restarts"

	// restartSeedType is the custom message type of the handoff seed in a restarted successor.
	//
	// Example: {"type":"custom_message","customType":"session-archive.restart-handoff",...}.
	restartSeedType = "session-archive.restart-handoff"

	// restartSeedLimit bounds the handoff bytes a successor is seeded with.
	//
	// Example: a 70 KiB handoff file is refused.
	restartSeedLimit = 64 << 10

	// restartJournalLimit bounds the seeded successor journal: its header, the seed and stock's few bookkeeping lines.
	//
	// Example: a 300 KiB staged successor is refused.
	restartJournalLimit = 2 * restartSeedLimit

	// restartSeedTimeout bounds the seed helper's stock run.
	//
	// Example: exec.CommandContext with context.WithTimeout(ctx, restartSeedTimeout).
	restartSeedTimeout = 45 * time.Second

	// handoffCompactionMethod is the method of a stock handoff compaction entry (/handoff).
	//
	// Example: {"type":"compaction","method":"handoff","summary":"..."}.
	handoffCompactionMethod = "handoff"

	// linkedForkTrigger is the forkTrigger stock writes for newSession({parentSession}).
	//
	// Example: {"type":"session","forkTrigger":"linked",...}.
	linkedForkTrigger = "linked"

	// stockLockDotfileSuffix ends the lock dotfile stock writes beside a journal.
	//
	// Example: ".x.jsonl.lock.os".
	stockLockDotfileSuffix = transcriptSuffix + ".lock.os"
)

// RestartStep is the step of a restart that refused or failed.
//
// Example: restartStepSeed.
type RestartStep int

const (
	// restartStepGuard checks the stopped session: its place, cwd, liveness, version and seed input.
	//
	// Example: a held lease.
	restartStepGuard RestartStep = iota
	// restartStepArchive stages, verifies and publishes the complete group and its blobs.
	//
	// Example: a prior archive of the same version.
	restartStepArchive
	// restartStepSeed runs the seed helper and verifies its journal.
	//
	// Example: a journal with two seeds.
	restartStepSeed
	// restartStepPublish places the verified successor into the hosted store.
	//
	// Example: an existing hosted journal of that name.
	restartStepPublish
)

// String names the step as messages show it.
//
// Example: restartStepSeed.String() is "seed".
func (s RestartStep) String() string {
	switch s {
	case restartStepGuard:
		return "guard"
	case restartStepArchive:
		return "archive"
	case restartStepSeed:
		return "seed"
	case restartStepPublish:
		return "publish"
	default:
		return "RestartStep(" + strconv.Itoa(int(s)) + ")"
	}
}

// RestartError is why a restart stopped at Step; Reason says what was found and Err carries an underlying failure.
//
// Example: RestartError{Path: p, Step: restartStepGuard, Reason: "live: lease held [X]"}.
type RestartError struct {
	Path   string
	Step   RestartStep
	Reason Reason
	Err    error
}

// Error names the session, the step and the cause.
//
// Example: "restart /s/p/x.jsonl: guard: live: lease held [X]".
func (e RestartError) Error() string {
	msg := fmt.Sprintf("restart %s: %s: %s", e.Path, e.Step, e.Reason)
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

// Unwrap returns the underlying failure.
//
// Example: errors.Is(err, fs.ErrExist).
func (e RestartError) Unwrap() error {
	return e.Err
}

// PlacedError is a placement that committed (the rename happened) but whose durability step then failed: Path is
// placed and must be reported as such, never as unpublished.
//
// Example: PlacedError{Path: "/b/restarts/p/x@ab", Err: syncErr}.
type PlacedError struct {
	Path string
	Err  error
}

// Error names the placed path and the failure.
//
// Example: "placed /b/restarts/p/x@ab but not made durable: input/output error".
func (e PlacedError) Error() string {
	return "placed " + e.Path + " but not made durable: " + e.Err.Error()
}

// Unwrap returns the durability failure.
//
// Example: errors.Is(err, syscall.EIO).
func (e PlacedError) Unwrap() error {
	return e.Err
}

// RestartRequest names the stopped stock session to restart, the operator's cwd (the hosted dir key), the reviewed
// handoff file (empty: the archived version's latest handoff compaction) and the stock executable for the seed: a
// bare name resolves through PATH once, before anything is published. Build, when set, is that executable already
// pinned by the caller (who also queries leases with it); Restart then does not close it.
//
// Example: RestartRequest{Path: "/s/p/x.jsonl", Cwd: "/home/u/p", HandoffFile: "h.md", Stock: "omp"}.
type RestartRequest struct {
	Path        string
	Cwd         string
	HandoffFile string
	Stock       string
	Build       *stockbuild.Binding
}

// RestartResult is what a restart published: the archived main transcript, the old session's ID and checked
// version, the successor journal and ID, and stock's exit status during the seed (logged, never the success signal).
//
// Example: fmt.Print(restartReport(res, original)).
type RestartResult struct {
	Archive    string
	OldID      SessionID
	OldVersion string
	Successor  string
	NewID      SessionID
	StockExit  int
}

// resolveStock returns the executable a stock name means: a name without a slash through PATH, any other path
// made absolute.
//
// Example: path, err := resolveStock("omp").
func resolveStock(name string) (string, error) {
	if !strings.Contains(name, string(filepath.Separator)) {
		return exec.LookPath(name)
	}
	return filepath.Abs(name)
}

// Restart archives the stopped stock session req.Path as one verified, version-unique complete group in the
// restarts namespace (or reuses that exact archive after an earlier failed attempt), seeds a fresh stock session
// linked to it with the reviewed handoff, and publishes the verified successor into the hosted dir of req.Cwd
// without replacing anything. The stock original is left as it was. It refuses, publishing nothing, unless the
// stock executable resolves, the session's group is stopped (no live or unknown lease, no open file, itself or a
// descendant) and unchanged through the archive rename, every referenced blob is preserved and verified, and the
// seed input is valid; a seed or publication failure keeps the verified archive for a rerun and publishes no
// successor. A committed placement whose durability step fails is reported as placed.
//
// Example: res, err := a.Restart(ctx, RestartRequest{Path: p, Cwd: cwd, HandoffFile: h, Stock: "omp"}).
func (a Archiver) Restart(
	ctx context.Context,
	req RestartRequest,
) (_ RestartResult, _err error) {
	if err := a.Validate(); err != nil {
		return RestartResult{}, err
	}
	build := req.Build
	if build == nil {
		stock, err := resolveStock(req.Stock)
		if err == nil {
			build, err = stockbuild.Select(stock)
		}
		if err != nil {
			return RestartResult{}, RestartError{Path: req.Path, Step: restartStepGuard, Reason: "no stock omp", Err: err}
		}
		defer closeJoin(&_err, build)
	}
	path, err := filepath.EvalSymlinks(req.Path)
	if err != nil {
		return RestartResult{}, RestartError{Path: req.Path, Step: restartStepGuard, Reason: "unreadable path", Err: err}
	}
	g, err := a.restartGroup(path)
	if err != nil {
		return RestartResult{}, err
	}
	entries, err := g.Entries()
	if err != nil {
		return RestartResult{}, err
	}
	facts, err := groupScope(entries)
	if why, err := asChanged(err); err != nil || why != "" {
		return RestartResult{}, restartFailure(path, restartStepGuard, why, err)
	}
	mainEntry, oldID, ok := mainTranscript(facts, path)
	if !ok {
		return RestartResult{}, RestartError{Path: path, Step: restartStepGuard, Reason: "no session header"}
	}
	headerCwd, err := entryCwd(mainEntry)
	if err != nil {
		return RestartResult{}, restartFailure(path, restartStepGuard, "", err)
	}
	if !sameDir(headerCwd, req.Cwd) {
		return RestartResult{}, RestartError{Path: path, Step: restartStepGuard,
			Reason: Reason("session cwd " + headerCwd + " is not " + req.Cwd)}
	}
	seed, err := restartSeed(req.HandoffFile, mainEntry)
	if err != nil {
		return RestartResult{}, RestartError{Path: path, Step: restartStepGuard, Reason: "no valid handoff", Err: err}
	}
	unit, err := a.restartUnit(g, entries)
	if err != nil {
		return RestartResult{}, restartFailure(path, restartStepArchive, "", err)
	}
	why, err := a.groupBlocker(ctx, g, entries, facts)
	if err != nil || why != "" {
		return RestartResult{}, restartFailure(path, restartStepGuard, why, err)
	}
	scratch, err := a.backupDir(true, scratchDirName)
	if err != nil {
		return RestartResult{}, restartFailure(path, restartStepArchive, "", err)
	}
	work, err := os.MkdirTemp(scratch, "restart-*")
	if err != nil {
		return RestartResult{}, err
	}
	defer func() {
		if err := os.RemoveAll(work); err != nil {
			logger.Warnf(ctx, "removing restart scratch %s: %v", work, err)
		}
	}()

	res := RestartResult{OldID: oldID, OldVersion: versionWitness(mainEntry.Version)}
	archive, err := a.archiveOrReuse(ctx, g, entries, facts, work, unit)
	if archive != "" {
		res.Archive = filepath.Join(archive, filepath.Base(path))
	}
	if err != nil {
		return res, restartFailure(path, restartStepArchive, "", err)
	}
	if err := a.refuseRestarted(req.Cwd, res.Archive); err != nil {
		return res, restartFailure(path, restartStepArchive, "", err)
	}
	logger.Infof(ctx, "archived %s (version %s) at %s", path, res.OldVersion, res.Archive)

	seeded, err := a.seedSuccessor(ctx, build, work, headerCwd, res.Archive, oldID, seed, &res)
	if err != nil {
		return res, restartFailure(path, restartStepSeed, "", err)
	}
	res.Successor, err = a.publishSuccessor(seeded, req.Cwd)
	if err != nil {
		return res, restartFailure(path, restartStepPublish, "", err)
	}
	return res, nil
}

// restartFailure wraps a refusal reason or failure as the RestartError of step, keeping a RestartError as it is.
//
// Example: return restartFailure(path, restartStepGuard, why, err).
func restartFailure(
	path string,
	step RestartStep,
	why Reason,
	err error,
) error {
	if re := (RestartError{}); errors.As(err, &re) {
		return err
	}
	if placed := (PlacedError{}); errors.As(err, &placed) {
		why = Reason("placed " + placed.Path + "; not made durable")
	}
	if why == "" && err != nil {
		why = "failed"
	}
	return RestartError{Path: path, Step: step, Reason: why, Err: err}
}

// restartGroup resolves the stopped stock session's group: path must be a top-level main transcript of omp's
// sessions root, and hosting must be available.
//
// Example: g, err := a.restartGroup("/s/p/x.jsonl").
func (a Archiver) restartGroup(path string) (Group, error) {
	if _, err := a.Store.HostedRoot(); err != nil {
		return Group{}, RestartError{Path: path, Step: restartStepGuard, Reason: "hosting unavailable", Err: err}
	}
	if r, ok := a.Store.rootOf(path); !ok || r.Namespace != sessionsDirName {
		return Group{}, RestartError{Path: path, Step: restartStepGuard,
			Reason: "not in omp's sessions root " + Reason(a.Store.Sessions)}
	}
	g, err := a.Store.GroupOf(path)
	if err != nil {
		return Group{}, err
	}
	if g.Key.Kind != GroupSession || len(g.Members) == 0 || g.Members[0] != path {
		return Group{}, RestartError{Path: path, Step: restartStepGuard, Reason: "not a session's main transcript"}
	}
	return g, nil
}

// entryCwd returns the session header cwd of main's checked version: the header is read only while the file still
// is that version, so the cwd and every later decision describe the same journal.
//
// Example: cwd, err := entryCwd(mainEntry).
func entryCwd(main groupEntry) (_ string, _err error) {
	f, err := openEntry(main)
	if err != nil {
		return "", err
	}
	defer closeJoin(&_err, f)
	r := bufio.NewReaderSize(f, headerMaxPrefix)
	for range adoptHeaderLines {
		line, err := r.ReadSlice('\n')
		if err != nil {
			return "", RestartError{Path: main.Path, Step: restartStepGuard, Reason: "no session header", Err: err}
		}
		var h struct {
			Type EntryType `json:"type"`
			Cwd  string    `json:"cwd"`
		}
		if err := json.Unmarshal(line, &h); err != nil {
			return "", RestartError{Path: main.Path, Step: restartStepGuard, Reason: "unparsable header", Err: err}
		}
		if h.Type == entrySession && h.Cwd != "" {
			return h.Cwd, nil
		}
	}
	return "", RestartError{Path: main.Path, Step: restartStepGuard, Reason: "no session header with cwd"}
}

// mainTranscript returns the checked entry and header ID of the group's main transcript path.
//
// Example: e, id, ok := mainTranscript(facts, "/s/p/x.jsonl").
func mainTranscript(
	facts groupFacts,
	path string,
) (groupEntry, SessionID, bool) {
	for _, t := range facts.Transcripts {
		if t.Entry.Path == path && t.ID != "" {
			return t.Entry, t.ID, true
		}
	}
	return groupEntry{}, "", false
}

// versionWitness writes v as dev:ino:size:mtime-ns, the stopped-version form place takes.
//
// Example: "42:225668550:105908712:1796719486000000000".
func versionWitness(v fileVersion) string {
	return fmt.Sprintf("%d:%d:%d:%d", v.Dev, v.Ino, v.Size, v.ModTime().UnixNano())
}
