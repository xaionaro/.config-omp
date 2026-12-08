package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"

	"omp.local/stockbuild"
)

// uuidPattern is the canonical lowercase UUID text stock writes as a session ID.
//
// Example: uuidPattern.MatchString("01b00000-0000-7000-8000-000000000001").
var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// seedSuccessor runs the embedded seed helper on the pinned stock build in an isolated private home under work
// (no credentials, offline, no session of its own, stdin /dev/null), then verifies the one journal it staged
// against the helper's receipt: verifySeed decides success, stock's exit status is only logged into res.StockExit.
// It returns the staged journal.
//
// Example: staged, err := a.seedSuccessor(ctx, build, work, "/home/u/p", archive, "X", seed, &res).
func (a Archiver) seedSuccessor(
	ctx context.Context,
	build *stockbuild.Binding,
	work string,
	cwd string,
	parent string,
	oldID SessionID,
	seed []byte,
	res *RestartResult,
) (string, error) {
	in := restartHelperInputs{Work: work, Cwd: cwd, Parent: parent}
	in.Home = filepath.Join(work, "home")
	in.Stage = filepath.Join(work, "stage")
	in.SeedFile = filepath.Join(work, "seed")
	in.Receipt = filepath.Join(work, "receipt.json")
	for _, d := range []string{in.Home, in.Stage, filepath.Join(work, "tmp"), filepath.Join(work, "run")} {
		if err := os.MkdirAll(d, backupDirPerm); err != nil {
			return "", err
		}
	}
	helper := filepath.Join(work, "restart_seed.ts")
	if err := errors.Join(os.WriteFile(helper, restartSeedHelper, privateFilePerm),
		os.WriteFile(in.SeedFile, seed, privateFilePerm)); err != nil {
		return "", err
	}
	runCtx, cancel := context.WithTimeout(ctx, restartSeedTimeout)
	defer cancel()
	cmd, err := build.Command(runCtx, "--offline", "--no-session", "--print", "--trusted-extension", helper)
	if err != nil {
		return "", err
	}
	cmd.Dir = work
	cmd.Env = restartHelperEnv(in)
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
	logger.Infof(ctx, "seed helper exited %d; stderr: %s", res.StockExit, bytes.TrimSpace(stderr.Bytes()))
	staged, id, err := verifySeed(in.Stage, parent, oldID, cwd, seed)
	if err != nil {
		return "", err
	}
	if err := checkReceipt(in.Receipt, staged, id); err != nil {
		return "", err
	}
	res.NewID = id
	return staged, nil
}

// restartHelperInputs are the seed helper's private dirs and inputs.
//
// Example: restartHelperInputs{Work: w, Home: w + "/home", Stage: w + "/stage", Cwd: "/p", Parent: archive}.
type restartHelperInputs struct {
	Work     string
	Home     string
	Stage    string
	Cwd      string
	Parent   string
	SeedFile string
	Receipt  string
}

// restartHelperEnv is the seed helper's whole environment: a private HOME, agent dir, XDG dirs, runtime and temp
// dir under work, the inherited PATH, and the helper's own inputs; nothing else, so no credential, provider endpoint
// or user state reaches stock.
//
// Example: cmd.Env = restartHelperEnv(in).
func restartHelperEnv(in restartHelperInputs) []string {
	return []string{
		"HOME=" + in.Home,
		"PI_CODING_AGENT_DIR=" + filepath.Join(in.Home, agentDirInHome),
		"XDG_CONFIG_HOME=" + filepath.Join(in.Home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(in.Home, ".local", "share"),
		"XDG_STATE_HOME=" + filepath.Join(in.Home, ".local", "state"),
		"XDG_CACHE_HOME=" + filepath.Join(in.Home, ".cache"),
		"XDG_RUNTIME_DIR=" + filepath.Join(in.Work, "run"),
		"TMPDIR=" + filepath.Join(in.Work, "tmp"),
		"PATH=" + os.Getenv("PATH"),
		"RESTART_WORKSPACE=" + in.Cwd,
		"RESTART_STAGE=" + in.Stage,
		"RESTART_PARENT=" + in.Parent,
		"RESTART_SEED_FILE=" + in.SeedFile,
		"RESTART_SEED_TYPE=" + restartSeedType,
		"RESTART_RECEIPT=" + in.Receipt,
	}
}

// SeedError is a staged successor that fails verification; Line is the 1-based physical line at fault (0: the
// journal as a whole) and Err a decode failure.
//
// Example: SeedError{Journal: j, Line: 2, Problem: "malformed JSON", Err: syntaxErr}.
type SeedError struct {
	Journal string
	Line    int
	Problem string
	Err     error
}

// Error names the journal, the line and the problem.
//
// Example: "seeded journal /w/stage/y.jsonl: line 2: malformed JSON: invalid character".
func (e SeedError) Error() string {
	msg := "seeded journal " + e.Journal + ": "
	if e.Line > 0 {
		msg += "line " + strconv.Itoa(e.Line) + ": "
	}
	msg += e.Problem
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

// Unwrap returns the decode failure.
//
// Example: errors.As(err, new(*json.SyntaxError)).
func (e SeedError) Unwrap() error {
	return e.Err
}

// checkReceipt checks the helper's receipt names exactly the verified staged journal and its header ID; a missing
// or unparsable receipt fails.
//
// Example: err := checkReceipt("/w/receipt.json", staged, id).
func checkReceipt(
	receipt string,
	staged string,
	id SessionID,
) error {
	data, err := readLimited(receipt, headerMaxPrefix)
	if err != nil {
		return SeedError{Journal: staged, Problem: "no helper receipt", Err: err}
	}
	var r struct {
		Path string    `json:"path"`
		ID   SessionID `json:"id"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return SeedError{Journal: staged, Problem: "unparsable helper receipt", Err: err}
	}
	if filepath.Clean(r.Path) != staged || r.ID != id {
		return SeedError{Journal: staged, Problem: "helper receipt names " + r.Path + " " + string(r.ID)}
	}
	return nil
}

// verifySeed checks that stage holds exactly one journal (beside its stock lock dotfile) within
// restartJournalLimit, whose logical first entry is its single session header (after at most a physical title slot
// line), with a new UUID ID, parentSession exactly parent, forkTrigger linked and cwd, and which holds exactly one
// restartSeedType message whose content is exactly seed. It returns the journal and its ID.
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
// Example: {"type":"session","id":"01b0…","parentSession":"/b/x.jsonl","forkTrigger":"linked","cwd":"/p"}.
type seedEntry struct {
	Type          EntryType `json:"type"`
	ID            SessionID `json:"id"`
	ParentSession string    `json:"parentSession"`
	ForkTrigger   string    `json:"forkTrigger"`
	Cwd           string    `json:"cwd"`
	CustomType    string    `json:"customType"`
	Content       *string   `json:"content"`
}

// checkSeedEntries decodes every line of the staged journal data and checks header and seed are exactly as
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
	logical := 0
	s := bufio.NewScanner(bytes.NewReader(data))
	s.Buffer(nil, restartJournalLimit+1)
	for n := 1; s.Scan(); n++ {
		var e seedEntry
		if err := json.Unmarshal(s.Bytes(), &e); err != nil {
			return "", SeedError{Journal: journal, Line: n, Problem: "malformed JSON", Err: err}
		}
		if e.Type == "" {
			return "", SeedError{Journal: journal, Line: n, Problem: "entry without a type"}
		}
		if n == 1 && e.Type == entryTitle {
			continue
		}
		if logical++; logical == 1 && e.Type != entrySession {
			return "", SeedError{Journal: journal, Line: n, Problem: "first entry is " + string(e.Type) + ", not the session header"}
		}
		switch {
		case e.Type == entrySession:
			headers = append(headers, e)
		case e.Type == entryCustomMessage && e.CustomType == restartSeedType:
			seeds = append(seeds, e)
		}
	}
	if err := s.Err(); err != nil {
		return "", SeedError{Journal: journal, Problem: "unreadable", Err: err}
	}
	switch {
	case len(headers) != 1:
		return "", SeedError{Journal: journal, Problem: strconv.Itoa(len(headers)) + " session headers"}
	case headers[0].ID == oldID || !uuidPattern.MatchString(string(headers[0].ID)):
		return "", SeedError{Journal: journal, Problem: "session ID " + string(headers[0].ID) + " is not a new UUID"}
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

// RestartedError is an archive that already has a successor: a stopped version is restarted once.
//
// Example: RestartedError{Archive: a, Successor: s}.
type RestartedError struct {
	Archive   string
	Successor string
}

// Error names the archive and its successor.
//
// Example: "/b/restarts/p/x@ab/x.jsonl was already restarted as /h/--p--/y.jsonl".
func (e RestartedError) Error() string {
	return e.Archive + " was already restarted as " + e.Successor
}

// refuseRestarted refuses when cwd's hosted dir already holds a journal whose session header names archive as its
// parentSession.
//
// Example: err := a.refuseRestarted("/home/u/p", archive).
func (a Archiver) refuseRestarted(
	cwd string,
	archive string,
) error {
	project := a.Store.HostedProjectDir(cwd)
	names, err := os.ReadDir(project)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, n := range names {
		if !n.Type().IsRegular() || !strings.HasSuffix(n.Name(), transcriptSuffix) {
			continue
		}
		path := filepath.Join(project, n.Name())
		parent, err := headerParent(path)
		if err != nil {
			return err
		}
		if parent == archive {
			return RestartedError{Archive: archive, Successor: path}
		}
	}
	return nil
}

// headerParent returns the parentSession of path's session header among its first lines ("" without one).
//
// Example: parent, err := headerParent("/h/--p--/y.jsonl").
func headerParent(path string) (_ string, _err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer closeJoin(&_err, f)
	r := bufio.NewReaderSize(f, headerMaxPrefix)
	for range adoptHeaderLines {
		line, err := r.ReadSlice('\n')
		if len(line) == 0 {
			return "", nil
		}
		var e seedEntry
		if json.Unmarshal(line, &e) == nil && e.Type == entrySession {
			return e.ParentSession, nil
		}
		if err != nil {
			return "", nil
		}
	}
	return "", nil
}

// HostedDirError is a hosted project dir that is not a canonical real directory: a symlinked bucket could make the
// successor land outside the hosted store.
//
// Example: HostedDirError{Dir: "/h/--p--"}.
type HostedDirError struct {
	Dir string
}

// Error names the dir.
//
// Example: "hosted dir /h/--p-- is not a canonical directory".
func (e HostedDirError) Error() string {
	return "hosted dir " + e.Dir + " is not a canonical directory"
}

// publishSuccessor checks cwd's hosted dir is a canonical real directory (no symlink anywhere on its path), moves
// the verified staged journal into it by rename without replacing anything, and checks the result is what
// omp-hosted accepts for --resume: a canonical regular file directly in that dir. After the rename commits, any
// failure returns the target with a PlacedError.
//
// Example: successor, err := a.publishSuccessor(staged, "/home/u/p").
func (a Archiver) publishSuccessor(
	staged string,
	cwd string,
) (string, error) {
	project := a.Store.HostedProjectDir(cwd)
	if err := os.MkdirAll(filepath.Dir(project), hostedDirPerm); err != nil {
		return "", err
	}
	if err := os.Mkdir(project, hostedDirPerm); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	info, err := os.Lstat(project)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(project); err != nil || resolved != project || !info.IsDir() {
		return "", errors.Join(err, HostedDirError{Dir: project})
	}
	target := filepath.Join(project, filepath.Base(staged))
	if err := a.Mover.FS.RenameNoReplace(staged, target); err != nil {
		return "", PlacementError{Step: placingStep, Src: staged, Dst: target, Err: err}
	}
	if err := a.Mover.FS.SyncDir(project); err != nil {
		return target, PlacedError{Path: target, Err: err}
	}
	resolved, err := filepath.EvalSymlinks(target)
	if err == nil {
		info, err = os.Lstat(target)
	}
	if err != nil || resolved != target || !info.Mode().IsRegular() {
		return target, PlacedError{Path: target, Err: errors.Join(err, HostedDirError{Dir: project})}
	}
	return target, nil
}

// shellQuote quotes s as one POSIX shell word.
//
// Example: shellQuote("a b") is "'a b'"; each quote inside becomes quote, backslash-quote, quote, quote.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// restartReport is what restart prints: the archive and old version once archived, and once a successor is placed
// its ID, a shell-ready start command and the original's state.
//
// Example: fmt.Fprint(out, restartReport(res, "/s/p/x.jsonl")).
func restartReport(
	res RestartResult,
	original string,
) string {
	var b strings.Builder
	if res.Archive != "" {
		fmt.Fprintf(&b, "archived: %s\nold session: %s version %s\n", res.Archive, res.OldID, res.OldVersion)
	}
	if res.Successor != "" {
		fmt.Fprintf(&b, "successor: %s\nnew session: %s\nstart: omp-hosted run --resume %s\n"+
			"note: the original %s is unchanged; it stays in omp's sessions store, unhosted and not bounded by this "+
			"restart; the archive timer may later archive or compact it under its own rules. Bounding starts only "+
			"when omp-hosted attaches the successor; omp-hosted reports any unhosted start itself.\n",
			res.Successor, res.NewID, shellQuote(res.Successor), original)
	}
	return b.String()
}

// runRestart waits a bounded time for the run lock, resolves and pins the stock executable once (the same build
// queries leases and runs the seed helper), restarts the stopped stock session and prints restartReport.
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
	if req.Stock, err = resolveStock(req.Stock); err != nil {
		return RestartError{Path: req.Path, Step: restartStepGuard, Reason: "no stock omp", Err: err}
	}
	if req.Build, err = stockbuild.Select(req.Stock); err != nil {
		return RestartError{Path: req.Path, Step: restartStepGuard, Reason: "no stock omp", Err: err}
	}
	defer closeJoin(&_err, req.Build)
	a := newArchiver(store, req.Stock, false, defaultMinAge)
	a.Live.Leases = OmpLeaseQuery{Binary: req.Stock, Build: req.Build}
	res, err := a.Restart(ctx, req)
	_, werr := io.WriteString(out, restartReport(res, req.Path))
	return errors.Join(err, werr)
}
