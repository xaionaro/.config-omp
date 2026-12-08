package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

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
	// Example: <backup>/restarts/<project>/<stem>@<dev>-<ino>-<size>-<mtime-ns>/<stem>.jsonl.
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

// RestartRequest names the stopped stock session to restart, the operator's cwd (the hosted dir key), the reviewed
// handoff file (empty: the archived version's latest handoff compaction) and the stock executable for the seed.
//
// Example: RestartRequest{Path: "/s/p/x.jsonl", Cwd: "/home/u/p", HandoffFile: "h.md", Stock: "/u/.local/bin/omp"}.
type RestartRequest struct {
	Path        string
	Cwd         string
	HandoffFile string
	Stock       string
}

// RestartResult is what a restart published: the archived main transcript, the old session's ID and checked
// version, the successor journal and ID, and stock's exit status during the seed (logged, never the success signal).
//
// Example: fmt.Println("omp-hosted run --resume " + res.Successor).
type RestartResult struct {
	Archive    string
	OldID      SessionID
	OldVersion string
	Successor  string
	NewID      SessionID
	StockExit  int
}

// Restart archives the stopped stock session req.Path as one verified, version-unique complete group in the
// restarts namespace, seeds a fresh stock session linked to that archive with the reviewed handoff, and publishes
// the verified successor into the hosted dir of req.Cwd without replacing anything. The stock original is left as
// it was. It refuses, publishing nothing, unless the session's group is stopped (no live or unknown lease, no open
// file, itself or a descendant), unchanged since it was checked, its blobs are all present and the seed input is
// valid; a seed or publication failure keeps the verified archive and publishes no successor.
//
// Example: res, err := a.Restart(ctx, RestartRequest{Path: p, Cwd: cwd, HandoffFile: h, Stock: ompBinary}).
func (a Archiver) Restart(
	ctx context.Context,
	req RestartRequest,
) (RestartResult, error) {
	if err := a.Validate(); err != nil {
		return RestartResult{}, err
	}
	path, err := filepath.EvalSymlinks(req.Path)
	if err != nil {
		return RestartResult{}, RestartError{Path: req.Path, Step: restartStepGuard, Reason: "unreadable path", Err: err}
	}
	g, headerCwd, err := a.restartGroup(path, req.Cwd)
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
	seed, err := restartSeed(req.HandoffFile, mainEntry)
	if err != nil {
		return RestartResult{}, RestartError{Path: path, Step: restartStepGuard, Reason: "no valid handoff", Err: err}
	}
	if missing, err := a.missingBlobs(entries); err != nil || len(missing) > 0 {
		return RestartResult{}, RestartError{Path: path, Step: restartStepArchive,
			Reason: Reason("referenced blobs missing from the blob store: " + strings.Join(missing, ", ")), Err: err}
	}
	unit := a.restartUnit(g, mainEntry)
	if _, err := os.Lstat(unit); !errors.Is(err, fs.ErrNotExist) {
		return RestartResult{}, RestartError{Path: path, Step: restartStepArchive,
			Reason: Reason("this version is already archived at " + unit), Err: err}
	}
	why, err := a.groupBlocker(ctx, g, entries, facts)
	if err != nil || why != "" {
		return RestartResult{}, restartFailure(path, restartStepGuard, why, err)
	}

	if err := os.MkdirAll(a.Store.Scratch(), backupDirPerm); err != nil {
		return RestartResult{}, err
	}
	work, err := os.MkdirTemp(a.Store.Scratch(), "restart-*")
	if err != nil {
		return RestartResult{}, err
	}
	defer func() {
		if err := os.RemoveAll(work); err != nil {
			logger.Warnf(ctx, "removing restart scratch %s: %v", work, err)
		}
	}()
	archive, err := a.archiveGroup(ctx, g, entries, work, unit)
	if err != nil {
		return RestartResult{}, restartFailure(path, restartStepArchive, "", err)
	}
	res := RestartResult{Archive: filepath.Join(archive, filepath.Base(path)), OldID: oldID,
		OldVersion: versionWitness(mainEntry.Version)}
	logger.Infof(ctx, "archived %s (version %s) at %s", path, res.OldVersion, res.Archive)

	seeded, err := a.seedSuccessor(ctx, req.Stock, work, headerCwd, res.Archive, oldID, seed, &res)
	if err != nil {
		return res, restartFailure(path, restartStepSeed, "", err)
	}
	if res.Successor, err = a.publishSuccessor(seeded, req.Cwd); err != nil {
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
	if why == "" && err != nil {
		why = "failed"
	}
	return RestartError{Path: path, Step: step, Reason: why, Err: err}
}

// restartGroup resolves the stopped stock session's group: path must be a top-level main transcript of omp's
// sessions root whose header cwd is cwd's directory. It returns the group and the header cwd.
//
// Example: g, headerCwd, err := a.restartGroup("/s/p/x.jsonl", "/home/u/p").
func (a Archiver) restartGroup(
	path string,
	cwd string,
) (Group, string, error) {
	if _, err := a.Store.HostedRoot(); err != nil {
		return Group{}, "", RestartError{Path: path, Step: restartStepGuard, Reason: "hosting unavailable", Err: err}
	}
	if r, ok := a.Store.rootOf(path); !ok || r.Namespace != sessionsDirName {
		return Group{}, "", RestartError{Path: path, Step: restartStepGuard,
			Reason: "not in omp's sessions root " + Reason(a.Store.Sessions)}
	}
	g, err := a.Store.GroupOf(path)
	if err != nil {
		return Group{}, "", err
	}
	if g.Key.Kind != GroupSession || len(g.Members) == 0 || g.Members[0] != path {
		return Group{}, "", RestartError{Path: path, Step: restartStepGuard, Reason: "not a session's main transcript"}
	}
	headerCwd, err := journalCwd(path)
	if err != nil {
		return Group{}, "", err
	}
	if !sameDir(headerCwd, cwd) {
		return Group{}, "", RestartError{Path: path, Step: restartStepGuard,
			Reason: Reason("session cwd " + headerCwd + " is not " + cwd)}
	}
	return g, headerCwd, nil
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

// restartUnit returns the version-unique archive unit of group g whose main transcript is main.
//
// Example: "<backup>/restarts/--x--/x@42-1-100-1796719486000000000".
func (a Archiver) restartUnit(
	g Group,
	main groupEntry,
) string {
	v := main.Version
	name := fmt.Sprintf("%s@%d-%d-%d-%d", strings.TrimSuffix(g.Key.Name, transcriptSuffix), v.Dev, v.Ino, v.Size,
		v.ModTime().UnixNano())
	return filepath.Join(a.Store.Backup, restartsDirName, filepath.Base(g.Key.Project), name)
}

// missingBlobs returns the referenced blob hashes of entries that the blob store does not hold.
//
// Example: missing, err := a.missingBlobs(entries).
func (a Archiver) missingBlobs(entries []groupEntry) ([]string, error) {
	refs, err := blobRefs(entries)
	if err != nil || len(refs) == 0 {
		return nil, err
	}
	names, err := blobStoreNames(a.Store.Blobs)
	if err != nil {
		return nil, BlobError{Step: listingBlobsStep, Err: err}
	}
	var missing []string
	for h := range refs {
		if len(names[h]) == 0 {
			missing = append(missing, string(h))
		}
	}
	slices.Sort(missing)
	return missing, nil
}

// archiveGroup stages a byte-verified copy of the whole checked group under work, rechecks that the group still is
// its snapshot, preserves the referenced blobs and publishes the staged unit at unit as one version-unique rename.
//
// Example: dir, err := a.archiveGroup(ctx, g, entries, work, unit).
func (a Archiver) archiveGroup(
	ctx context.Context,
	g Group,
	entries []groupEntry,
	work string,
	unit string,
) (string, error) {
	staged := filepath.Join(work, "unit")
	if err := os.Mkdir(staged, backupDirPerm); err != nil {
		return "", err
	}
	var dirs []string
	for _, e := range entries {
		rel, err := filepath.Rel(g.Key.Project, e.Path)
		if err != nil {
			return "", err
		}
		dst := filepath.Join(staged, rel)
		switch {
		case e.Version.Mode&syscall.S_IFMT == syscall.S_IFDIR:
			if err := os.MkdirAll(dst, backupDirPerm); err != nil {
				return "", err
			}
			dirs = append(dirs, dst)
		case e.Version.IsRegular():
			if err := stageVerified(e, dst); err != nil {
				return "", err
			}
		default:
			return "", RestartError{Path: e.Path, Step: restartStepArchive, Reason: "not a regular file or directory"}
		}
	}
	now, err := a.Store.RelistGroup(g.Key)
	if err != nil {
		return "", err
	}
	nowEntries, err := now.Entries()
	if err != nil {
		return "", err
	}
	if !slices.Equal(g.Members, now.Members) || !slices.Equal(entries, nowEntries) {
		return "", RestartError{Path: g.Members[0], Step: restartStepGuard, Reason: reasonChanged}
	}
	for _, d := range append(dirs, staged) {
		if err := syncDir(d); err != nil {
			return "", err
		}
	}
	if _, err := a.preserveBlobs(ctx, entries); err != nil {
		return "", err
	}
	published, err := a.Mover.PublishUnit(staged, unit)
	if err != nil {
		return "", errors.Join(err, RestartError{Path: g.Members[0], Step: restartStepArchive,
			Reason: Reason("not published at " + unit)})
	}
	return published, nil
}

// stageVerified copies e's file to dst and verifies the copy: the source is still e's checked inode, size and
// mtime afterwards (backupCopy's identity check), and dst read back hashes like the bytes copied.
//
// Example: err := stageVerified(e, "/b/.session-archive-tmp/restart-1/unit/x.jsonl").
func stageVerified(
	e groupEntry,
	dst string,
) (_err error) {
	if err := os.MkdirAll(filepath.Dir(dst), backupDirPerm); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, privateFilePerm)
	if err != nil {
		return err
	}
	sum, err := copyFile(e.Path, out)
	if err := errors.Join(err, out.Close()); err != nil {
		return err
	}
	after, err := os.Lstat(e.Path)
	if err != nil {
		return err
	}
	st, ok := after.Sys().(*syscall.Stat_t)
	if !ok || st.Ino != e.Version.Ino || uint64(st.Dev) != e.Version.Dev ||
		after.Size() != e.Version.Size || !after.ModTime().Equal(e.Version.ModTime()) {
		return RestartError{Path: e.Path, Step: restartStepGuard, Reason: reasonChanged}
	}
	staged, err := fileSHA256(dst)
	if err != nil {
		return err
	}
	if staged != sum {
		return RestartError{Path: e.Path, Step: restartStepArchive, Reason: Reason("staged copy " + dst + " differs")}
	}
	return nil
}

// fileSHA256 returns path's sha256.
//
// Example: sum, err := fileSHA256("/b/x.jsonl").
func fileSHA256(path string) (_ BlobHash, _err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer closeJoin(&_err, f)
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return BlobHash(hex.EncodeToString(h.Sum(nil))), nil
}

// restartSeed returns the handoff bytes: the reviewed file, or, without one, the summary of the latest handoff
// compaction in main's checked version. The bytes must be non-empty UTF-8 within restartSeedLimit.
//
// Example: seed, err := restartSeed("", mainEntry).
func restartSeed(
	file string,
	main groupEntry,
) ([]byte, error) {
	var seed []byte
	var err error
	switch file {
	case "":
		seed, err = latestHandoff(main)
	default:
		seed, err = readLimited(file, restartSeedLimit)
	}
	switch {
	case err != nil:
		return nil, err
	case len(seed) == 0:
		return nil, HandoffError{Problem: "no handoff: pass -handoff or run /handoff in the session first"}
	case len(seed) > restartSeedLimit:
		return nil, HandoffError{Problem: "handoff exceeds " + strconv.Itoa(restartSeedLimit) + " bytes"}
	case !utf8.Valid(seed):
		return nil, HandoffError{Problem: "handoff is not UTF-8 text"}
	}
	return seed, nil
}

// HandoffError is a handoff input the restart cannot seed.
//
// Example: HandoffError{Problem: "handoff is not UTF-8 text"}.
type HandoffError struct {
	Problem string
}

// Error returns the problem.
//
// Example: "handoff is not UTF-8 text".
func (e HandoffError) Error() string {
	return e.Problem
}

// readLimited reads path, at most limit+1 bytes, so an oversized file is detected without reading it whole.
//
// Example: b, err := readLimited("h.md", restartSeedLimit).
func readLimited(
	path string,
	limit int,
) (_ []byte, _err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer closeJoin(&_err, f)
	return io.ReadAll(io.LimitReader(f, int64(limit)+1))
}

// latestHandoff returns the summary of the last handoff compaction in main's checked version, or nothing.
//
// Example: seed, err := latestHandoff(mainEntry).
func latestHandoff(main groupEntry) (_ []byte, _err error) {
	f, err := openEntry(main)
	if err != nil {
		return nil, err
	}
	defer closeJoin(&_err, f)
	var seed []byte
	dec := json.NewDecoder(io.LimitReader(f, main.Version.Size))
	for {
		var e struct {
			Type    EntryType `json:"type"`
			Method  string    `json:"method"`
			Summary *string   `json:"summary"`
		}
		switch err := dec.Decode(&e); {
		case errors.Is(err, io.EOF):
			return seed, nil
		case err != nil:
			return nil, err
		}
		if e.Type == entryCompaction && e.Method == handoffCompactionMethod && e.Summary != nil {
			seed = []byte(*e.Summary)
		}
	}
}

// seedSuccessor runs the embedded seed helper on the pinned stock build in an isolated private home under work
// (no credentials, offline, no session of its own, stdin /dev/null), then verifies the one journal it staged:
// verifySeed decides success, stock's exit status is only logged into res.StockExit. It returns the staged journal.
//
// Example: staged, err := a.seedSuccessor(ctx, ompBinary, work, "/home/u/p", archive, "X", seed, &res).
func (a Archiver) seedSuccessor(
	ctx context.Context,
	stock string,
	work string,
	cwd string,
	parent string,
	oldID SessionID,
	seed []byte,
	res *RestartResult,
) (_ string, _err error) {
	home := filepath.Join(work, "home")
	stage := filepath.Join(work, "stage")
	for _, d := range []string{home, stage, filepath.Join(work, "tmp"), filepath.Join(work, "run")} {
		if err := os.MkdirAll(d, backupDirPerm); err != nil {
			return "", err
		}
	}
	helper := filepath.Join(work, "restart_seed.ts")
	seedFile := filepath.Join(work, "seed")
	if err := errors.Join(os.WriteFile(helper, restartSeedHelper, privateFilePerm),
		os.WriteFile(seedFile, seed, privateFilePerm)); err != nil {
		return "", err
	}
	build, err := stockbuild.Select(stock)
	if err != nil {
		return "", err
	}
	defer closeJoin(&_err, build)
	runCtx, cancel := context.WithTimeout(ctx, restartSeedTimeout)
	defer cancel()
	cmd, err := build.Command(runCtx, "--offline", "--no-session", "--print", "--trusted-extension", helper)
	if err != nil {
		return "", err
	}
	cmd.Dir = work
	cmd.Env = restartHelperEnv(work, home, cwd, stage, parent, seedFile)
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = io.Discard, &stderr
	cmd.WaitDelay = childWaitDelay
	err = cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exit) && runCtx.Err() == nil:
		res.StockExit = exit.ExitCode()
	default:
		return "", errors.Join(err, runCtx.Err())
	}
	logger.Infof(ctx, "seed helper on %s exited %d; stderr: %s", stock, res.StockExit, bytes.TrimSpace(stderr.Bytes()))
	staged, id, err := verifySeed(stage, parent, oldID, cwd, seed)
	if err != nil {
		return "", err
	}
	res.NewID = id
	return staged, nil
}

// restartHelperEnv is the seed helper's whole environment: a private HOME, agent dir, XDG dirs, runtime and temp
// dir under work, the inherited PATH, and the helper's own inputs; nothing else, so no credential, provider endpoint
// or user state reaches stock.
//
// Example: cmd.Env = restartHelperEnv(work, home, cwd, stage, parent, seedFile).
func restartHelperEnv(
	work string,
	home string,
	cwd string,
	stage string,
	parent string,
	seedFile string,
) []string {
	return []string{
		"HOME=" + home,
		"PI_CODING_AGENT_DIR=" + filepath.Join(home, agentDirInHome),
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"XDG_RUNTIME_DIR=" + filepath.Join(work, "run"),
		"TMPDIR=" + filepath.Join(work, "tmp"),
		"PATH=" + os.Getenv("PATH"),
		"RESTART_WORKSPACE=" + cwd,
		"RESTART_STAGE=" + stage,
		"RESTART_PARENT=" + parent,
		"RESTART_SEED_FILE=" + seedFile,
		"RESTART_SEED_TYPE=" + restartSeedType,
	}
}

// SeedError is a staged successor that fails verification.
//
// Example: SeedError{Journal: j, Problem: "2 seed entries"}.
type SeedError struct {
	Journal string
	Problem string
}

// Error names the journal and the problem.
//
// Example: "seeded journal /w/stage/y.jsonl: 2 seed entries".
func (e SeedError) Error() string {
	return "seeded journal " + e.Journal + ": " + e.Problem
}

// verifySeed checks that stage holds exactly one journal (beside its stock lock dotfile) within
// restartJournalLimit, whose single session header has a new ID, parentSession exactly parent, forkTrigger linked
// and cwd, and which holds exactly one restartSeedType message whose content is exactly seed. It returns the
// journal and its ID.
//
// Example: staged, id, err := verifySeed(stage, archive, "X", "/home/u/p", seed).
func verifySeed(
	stage string,
	parent string,
	oldID SessionID,
	cwd string,
	seed []byte,
) (string, SessionID, error) {
	names, err := os.ReadDir(stage)
	if err != nil {
		return "", "", err
	}
	var journals, others []string
	for _, n := range names {
		switch name := n.Name(); {
		case strings.HasSuffix(name, transcriptSuffix) && !strings.HasPrefix(name, ".") && n.Type().IsRegular():
			journals = append(journals, name)
		case strings.HasPrefix(name, ".") && strings.HasSuffix(name, stockLockDotfileSuffix):
		default:
			others = append(others, name)
		}
	}
	if len(journals) != 1 || len(others) > 0 {
		return "", "", SeedError{Journal: stage, Problem: fmt.Sprintf("journals %v and other entries %v", journals, others)}
	}
	journal := filepath.Join(stage, journals[0])
	data, err := readLimited(journal, restartJournalLimit)
	if err != nil {
		return "", "", err
	}
	if len(data) > restartJournalLimit {
		return "", "", SeedError{Journal: journal, Problem: "exceeds " + strconv.Itoa(restartJournalLimit) + " bytes"}
	}
	id, err := checkSeedEntries(journal, data, parent, oldID, cwd, seed)
	return journal, id, err
}

// seedEntry is the part of a staged successor line verifySeed reads.
//
// Example: {"type":"session","id":"01b0","parentSession":"/b/x.jsonl","forkTrigger":"linked","cwd":"/p"}.
type seedEntry struct {
	Type          EntryType `json:"type"`
	ID            SessionID `json:"id"`
	ParentSession string    `json:"parentSession"`
	ForkTrigger   string    `json:"forkTrigger"`
	Cwd           string    `json:"cwd"`
	CustomType    string    `json:"customType"`
	Content       *string   `json:"content"`
}

// checkSeedEntries checks every line of the staged journal data is an entry and that header and seed are exactly as
// verifySeed requires; it returns the new session ID.
//
// Example: id, err := checkSeedEntries(journal, data, parent, "X", cwd, seed).
func checkSeedEntries(
	journal string,
	data []byte,
	parent string,
	oldID SessionID,
	cwd string,
	seed []byte,
) (SessionID, error) {
	var headers, seeds []seedEntry
	for _, line := range bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n")) {
		var e seedEntry
		if err := json.Unmarshal(line, &e); err != nil || e.Type == "" {
			return "", SeedError{Journal: journal, Problem: "malformed line " + strconv.Quote(string(line))}
		}
		switch {
		case e.Type == entrySession:
			headers = append(headers, e)
		case e.Type == entryCustomMessage && e.CustomType == restartSeedType:
			seeds = append(seeds, e)
		}
	}
	switch {
	case len(headers) != 1:
		return "", SeedError{Journal: journal, Problem: strconv.Itoa(len(headers)) + " session headers"}
	case headers[0].ID == "" || headers[0].ID == oldID:
		return "", SeedError{Journal: journal, Problem: "session ID " + string(headers[0].ID) + " is not new"}
	case headers[0].ParentSession != parent || headers[0].ForkTrigger != linkedForkTrigger:
		return "", SeedError{Journal: journal, Problem: "not linked to " + parent}
	case headers[0].Cwd != cwd:
		return "", SeedError{Journal: journal, Problem: "cwd " + headers[0].Cwd + " is not " + cwd}
	case len(seeds) != 1:
		return "", SeedError{Journal: journal, Problem: strconv.Itoa(len(seeds)) + " seed entries"}
	case seeds[0].Content == nil || *seeds[0].Content != string(seed):
		return "", SeedError{Journal: journal, Problem: "seed content differs from the handoff"}
	}
	return headers[0].ID, nil
}

// publishSuccessor moves the verified staged journal into cwd's hosted dir by rename without replacing anything and
// checks the result is what omp-hosted accepts for --resume: a canonical regular file directly in that dir.
//
// Example: successor, err := a.publishSuccessor(staged, "/home/u/p").
func (a Archiver) publishSuccessor(
	staged string,
	cwd string,
) (string, error) {
	project := a.Store.HostedProjectDir(cwd)
	if err := os.MkdirAll(project, hostedDirPerm); err != nil {
		return "", err
	}
	target := filepath.Join(project, filepath.Base(staged))
	if err := a.Mover.FS.RenameNoReplace(staged, target); err != nil {
		return "", PlacementError{Step: placingStep, Src: staged, Dst: target, Err: err}
	}
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(target)
	if err != nil {
		return "", err
	}
	if resolved != target || !info.Mode().IsRegular() {
		return "", SeedError{Journal: target, Problem: "not a canonical regular file in " + project}
	}
	return target, a.Mover.FS.SyncDir(project)
}

// runRestart waits a bounded time for the run lock, restarts the stopped stock session and prints what it
// published, the start command and the original's unchanged, unhosted state.
//
// Example: err := runRestart(ctx, roots, req, time.Minute, os.Stdout).
func runRestart(
	ctx context.Context,
	roots storeFlags,
	req RestartRequest,
	lockWait time.Duration,
	out io.Writer,
) (_err error) {
	lock, err := AcquireRunLockWait(ctx, os.Getenv("XDG_RUNTIME_DIR"), lockWait)
	if err != nil {
		return err
	}
	defer closeJoin(&_err, lock)

	store, err := NewStore(*roots.AgentDir, *roots.Backup)
	if err != nil {
		return err
	}
	res, err := newArchiver(store, req.Stock, false, defaultMinAge).Restart(ctx, req)
	if res.Archive != "" {
		_, werr := fmt.Fprintf(out, "archived: %s\nold session: %s version %s\n", res.Archive, res.OldID, res.OldVersion)
		err = errors.Join(err, werr)
	}
	if res.Successor == "" {
		return err
	}
	_, werr := fmt.Fprintf(out, "successor: %s\nnew session: %s\nstart: omp-hosted run --resume %s\n"+
		"note: the original %s is unchanged; it stays in omp's sessions store, unhosted and not bounded by this "+
		"restart, until the archive timer's big duty handles it. Bounding starts only when omp-hosted attaches the "+
		"successor; omp-hosted reports any unhosted start itself.\n",
		res.Successor, res.NewID, res.Successor, req.Path)
	return errors.Join(err, werr)
}
