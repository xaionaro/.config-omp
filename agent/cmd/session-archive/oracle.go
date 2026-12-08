package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"

	"omp.local/stockbuild"
)

// Stock header adjudication. A file whose header the Store's classifier cannot decide from its bytes (a genuine
// content HeaderUncertainError, never an I/O, extent or version failure) is asked of the installed stock omp itself:
// a private, read-only snapshot of the exact observed version is opened by the pinned stock build over its RPC
// protocol with switch_session (stock's exact-target load, no continuation search) in a sandbox that sees only the
// runtime, its private state and that snapshot. Only stock's complete, correlated invalid-header refusal of exactly
// that snapshot certifies the file ordinary; anything else keeps it protected.

const (
	// oracleTimeout bounds one stock adjudication.
	//
	// Example: a stock that hangs is killed after 30 s and the file stays protected.
	oracleTimeout = 30 * time.Second

	// oracleMaxAttempts bounds the stock adjudication attempts of one archive run, controls included; an attempt is
	// charged before its snapshot copy, whether or not the copy or launch succeeds.
	//
	// Example: the 65th attempt of a run stays protected without a copy.
	oracleMaxAttempts = 64

	// oracleMaxFileBytes bounds the snapshot of one file.
	//
	// Example: a 20 MiB undecidable spill stays protected without a copy.
	oracleMaxFileBytes = 16 << 20

	// oracleMaxTotalBytes bounds the snapshot bytes written in one archive run, partial copies included.
	//
	// Example: snapshots stop once 64 MiB were written in the run.
	oracleMaxTotalBytes = 64 << 20

	// oracleOutputLimit bounds what one stock run may print on each stream before its verdict is void.
	//
	// Example: 1 MiB of stdout.
	oracleOutputLimit = 1 << 20

	// oracleSwitchID and oracleStateID correlate the two RPC requests of an adjudication with their responses.
	//
	// Example: {"id":"session-archive-switch","type":"switch_session","sessionPath":"/o/snap-1/s/snapshot.log"}.
	oracleSwitchID = "session-archive-switch"
	oracleStateID  = "session-archive-state"

	// oracleControlID is the session id of the valid control.
	//
	// Example: {"type":"session","id":"00000000-0000-7000-8000-0000000000c1",...}.
	oracleControlID = "00000000-0000-7000-8000-0000000000c1"

	// oracleDummyKey is the non-secret API key placeholder stock needs to start a session.
	//
	// Example: OPENAI_API_KEY=session-archive-no-network.
	oracleDummyKey = "session-archive-no-network"
)

// oracleRuntimeMounts are the host paths the sandbox shows read-only: the runtime stock's pinned build needs (its
// loader, libraries and system configuration). Nothing else of the host is mounted.
//
// Example: /usr, /lib, /etc.
var oracleRuntimeMounts = []string{"/usr", "/lib", "/lib64", "/bin", "/sbin", "/etc"}

// oracleNoticeFrames are the RPC frame types stock may print besides the two correlated responses; any other line
// voids a verdict.
//
// Example: {"type":"ready",...}.
var oracleNoticeFrames = []string{"ready", "extension_ui_request", "available_commands_update", "advisor_cost_changed"}

// oracleVerdict is what stock said about one snapshot.
//
// Example: verdictRefused.
type oracleVerdict int

const (
	// verdictProtected is anything but a recognised answer: the file stays a possible transcript.
	//
	// Example: an unknown frame type.
	verdictProtected oracleVerdict = iota
	// verdictRefused is stock's exact invalid-header refusal of the snapshot: the file is ordinary.
	//
	// Example: switch_session failed with Cannot resume session "<snapshot>": the session header is missing ...
	verdictRefused
	// verdictLoaded is a switch to exactly the snapshot, confirmed by get_state (the valid control's answer).
	//
	// Example: get_state names the snapshot and the control id.
	verdictLoaded
)

// HeaderOracle asks the pinned stock build to adjudicate undecidable headers, once per file version within one
// archive run; one oracle is shared by every Store consumer of the run.
//
// Example: o, err := NewHeaderOracle(build, "/usr/bin/bwrap", roots); store.Headers = o; defer o.Close().
type HeaderOracle struct {
	build   *stockbuild.Binding
	bwrap   string
	root    string
	timeout time.Duration

	mu       sync.Mutex
	verdicts map[string]bool
	checked  bool
	disabled error
	stats    OracleStats
}

// OracleStats is the cost of one run's adjudications.
//
// Example: OracleStats{Attempts: 3, Versions: 1, Bytes: 227638, Elapsed: 7 * time.Second}.
type OracleStats struct {
	Attempts int
	Versions int
	Bytes    int64
	Elapsed  time.Duration
	// Disabled is why the oracle certifies nothing this run (a failed control), or nil.
	Disabled error
}

// OracleError is why one adjudication certified nothing; the file stays protected and this is its diagnostic.
//
// Example: OracleError{Path: p, Err: OracleBudgetError{}}.
type OracleError struct {
	Path string
	Err  error
}

// Error names the file and the reason.
//
// Example: "stock header oracle for /s/p/x/local/1.log: ...".
func (e OracleError) Error() string {
	return "stock header oracle for " + e.Path + ": " + e.Err.Error()
}

// Unwrap returns the reason.
//
// Example: errors.As(err, &OracleControlError{}).
func (e OracleError) Unwrap() error {
	return e.Err
}

// OracleBudgetError is an adjudication the run's bounds do not allow.
//
// Example: OracleBudgetError{Limit: "attempts"}.
type OracleBudgetError struct {
	Limit string
}

// Error names the exhausted bound.
//
// Example: "run budget exhausted: attempts".
func (e OracleBudgetError) Error() string {
	return "run budget exhausted: " + e.Limit
}

// OracleVerdictError is a stock run that gave no certifying answer.
//
// Example: OracleVerdictError{Reason: "stderr was not empty"}.
type OracleVerdictError struct {
	Reason string
}

// Error names why the run certifies nothing.
//
// Example: "stock gave no certifying answer: stderr was not empty".
func (e OracleVerdictError) Error() string {
	return "stock gave no certifying answer: " + e.Reason
}

// OracleOverlapError is a private oracle root that overlaps a configured store root or a runtime mount.
//
// Example: OracleOverlapError{Root: "/tmp/o", Store: "/tmp"}.
type OracleOverlapError struct {
	Root  string
	Store string
}

// Error names both paths.
//
// Example: "oracle root /tmp/s/o overlaps /tmp/s".
func (e OracleOverlapError) Error() string {
	return "oracle root " + e.Root + " overlaps " + e.Store
}

// NewHeaderOracle returns an oracle for the pinned stock build, sandboxed by the bwrap executable. Its private root
// is made in the first of the runtime dir and the system temp dir that lies outside every store root, and is refused
// when it still overlaps a store root or a runtime mount; Close removes it.
//
// Example: o, err := NewHeaderOracle(build, bwrap, []string{store.Sessions, store.Backup}).
func NewHeaderOracle(
	build *stockbuild.Binding,
	bwrap string,
	stores []string,
) (*HeaderOracle, error) {
	resolved := make([]string, 0, len(stores))
	for _, s := range stores {
		if s != "" {
			resolved = append(resolved, resolvedOrClean(s))
		}
	}
	var root string
	var errs []error
	for _, base := range []string{os.Getenv("XDG_RUNTIME_DIR"), "/tmp"} {
		if base == "" {
			continue
		}
		base = resolvedOrClean(base)
		if err := overlapsAny(base, resolved); err != nil {
			errs = append(errs, err)
			continue
		}
		dir, err := os.MkdirTemp(base, "session-archive-oracle-")
		if err != nil {
			errs = append(errs, err)
			continue
		}
		root = dir
		break
	}
	if root == "" {
		return nil, errors.Join(append(errs, OracleOverlapError{Root: "(none)", Store: "every candidate base"})...)
	}
	if err := errors.Join(overlapsAny(root, resolved), overlapsAny(root, oracleRuntimeMounts)); err != nil {
		return nil, errors.Join(err, os.RemoveAll(root))
	}
	return &HeaderOracle{build: build, bwrap: bwrap, root: root, timeout: oracleTimeout, verdicts: map[string]bool{}}, nil
}

// overlapsAny reports an OracleOverlapError when path is one of others, inside one, or contains one.
//
// Example: err := overlapsAny("/tmp/o", []string{"/tmp"}).
func overlapsAny(
	path string,
	others []string,
) error {
	for _, o := range others {
		if within(path, o) || within(o, path) {
			return OracleOverlapError{Root: path, Store: o}
		}
	}
	return nil
}

// within reports whether path is dir or below it.
//
// Example: within("/a/b", "/a") is true.
func within(
	path string,
	dir string,
) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// Close removes the oracle's private root and releases its build.
//
// Example: defer o.Close().
func (o *HeaderOracle) Close() error {
	return errors.Join(os.RemoveAll(o.root), o.build.Close())
}

// Stats returns the adjudication cost so far.
//
// Example: s := o.Stats().
func (o *HeaderOracle) Stats() OracleStats {
	o.mu.Lock()
	defer o.mu.Unlock()
	s := o.stats
	s.Disabled = o.disabled
	return s
}

// ordinary reports whether stock certifies the uncertain file of u as ordinary, or why not: a cached certificate
// of this run counts only while the pinned build and the file are still exactly what was adjudicated.
//
// Example: ok, why := o.ordinary(u).
func (o *HeaderOracle) ordinary(u HeaderUncertainError) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	key := u.Path + "\x00" + refusalVersion(u.Version)
	if refused, ok := o.verdicts[key]; ok {
		if !refused {
			return false, OracleVerdictError{Reason: "earlier in this run"}
		}
		if err := o.build.Check(); err != nil {
			return false, err
		}
		if !stillVersion(u.Path, u.Version) {
			return false, VersionChangedError{Path: u.Path}
		}
		return true, nil
	}
	o.stats.Versions++
	err := o.adjudicate(context.Background(), u)
	o.verdicts[key] = err == nil
	return err == nil, err
}

// adjudicate runs the controls once per binding, then one bounded snapshot attempt; nil means certified ordinary.
// The caller holds mu.
//
// Example: err := o.adjudicate(ctx, u).
func (o *HeaderOracle) adjudicate(
	ctx context.Context,
	u HeaderUncertainError,
) error {
	if !o.checked {
		o.checked = true
		o.disabled = o.runControls(ctx)
	}
	if o.disabled != nil {
		return o.disabled
	}
	if u.Version.Size > oracleMaxFileBytes {
		return OracleBudgetError{Limit: "file size"}
	}
	dir, err := o.attempt(u.Version.Size)
	if err != nil {
		return err
	}
	// The attempt's private dir, snapshot included, goes at the attempt boundary, also after a partial copy.
	defer func() { _ = os.RemoveAll(dir) }()
	snap, sum, err := o.snapshot(u, dir)
	if err != nil {
		return err
	}
	verdict, err := o.run(ctx, snap, "")
	if err != nil {
		return err
	}
	if verdict != verdictRefused {
		return OracleVerdictError{Reason: "stock did not refuse the snapshot"}
	}
	if err := errors.Join(o.build.Check(), unchangedSnapshot(snap, sum)); err != nil {
		return err
	}
	if !stillVersion(u.Path, u.Version) {
		return VersionChangedError{Path: u.Path}
	}
	return nil
}

// attempt charges one attempt against the run's bounds and makes its private dir.
//
// Example: dir, err := o.attempt(v.Size).
func (o *HeaderOracle) attempt(size int64) (string, error) {
	switch {
	case o.stats.Attempts >= oracleMaxAttempts:
		return "", OracleBudgetError{Limit: "attempts"}
	case o.stats.Bytes+size > oracleMaxTotalBytes:
		return "", OracleBudgetError{Limit: "snapshot bytes"}
	}
	o.stats.Attempts++
	return os.MkdirTemp(o.root, "attempt-")
}

// OracleControlError is a stock build whose valid or invalid control did not answer as the oracle expects; the
// oracle then certifies nothing this run.
//
// Example: OracleControlError{Control: "invalid", Err: OracleVerdictError{Reason: "..."}}.
type OracleControlError struct {
	Control string
	Err     error
}

// Error names the failed control and why.
//
// Example: "stock header oracle: the invalid control failed: ...".
func (e OracleControlError) Error() string {
	msg := "stock header oracle: the " + e.Control + " control failed"
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

// Unwrap returns the cause.
//
// Example: errors.As(err, &OracleVerdictError{}).
func (e OracleControlError) Unwrap() error {
	return e.Err
}

// runControls checks the pinned build on a valid header (it must load exactly that file as that session) and on an
// invalid one (it must give the exact refusal) before any negative is certified.
//
// Example: err := o.runControls(ctx).
func (o *HeaderOracle) runControls(ctx context.Context) error {
	cwd := filepath.Join(o.root, "cwd")
	for _, c := range []struct {
		name    string
		content string
		want    oracleVerdict
	}{
		{"valid", `{"type":"session","version":3,"id":"` + oracleControlID + `","timestamp":"2026-01-01T00:00:00.000Z",` +
			`"cwd":` + strconv.Quote(cwd) + `}` + "\n", verdictLoaded},
		{"invalid", "----\n" + `"session"` + "\n", verdictRefused},
	} {
		if err := o.runControl(ctx, c.name, c.content, c.want); err != nil {
			return OracleControlError{Control: c.name, Err: err}
		}
	}
	return nil
}

// runControl runs one control in its own charged attempt dir.
//
// Example: err := o.runControl(ctx, "valid", content, verdictLoaded).
func (o *HeaderOracle) runControl(
	ctx context.Context,
	name string,
	content string,
	want oracleVerdict,
) (_err error) {
	dir, err := o.attempt(int64(len(content)))
	if err != nil {
		return err
	}
	defer func() { _err = errors.Join(_err, os.RemoveAll(dir)) }()
	snap := filepath.Join(dir, "control-"+name, "snapshot.log")
	if err := os.Mkdir(filepath.Dir(snap), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(snap, []byte(content), privateFilePerm); err != nil {
		return err
	}
	o.stats.Bytes += int64(len(content))
	got, err := o.run(ctx, snap, oracleControlID)
	if err != nil {
		return err
	}
	if got != want {
		return OracleVerdictError{Reason: "unexpected control answer"}
	}
	return nil
}

// snapshot copies exactly the observed version of u into a read-only private file in dir and returns it with its
// sha256: the source is opened without following a symlink, must be that version, must end exactly at its size,
// and is rechecked after the copy. Every byte written is charged, also when the copy fails.
//
// Example: snap, sum, err := o.snapshot(u, dir).
func (o *HeaderOracle) snapshot(
	u HeaderUncertainError,
	dir string,
) (_ string, _ string, _err error) {
	src, v, err := openRegular(u.Path)
	if err != nil {
		return "", "", err
	}
	defer closeJoin(&_err, src)
	if v != u.Version {
		return "", "", VersionChangedError{Path: u.Path}
	}
	snap := filepath.Join(dir, "snapshot", "snapshot.log")
	if err := os.Mkdir(filepath.Dir(snap), 0o700); err != nil {
		return "", "", err
	}
	dst, err := os.OpenFile(snap, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o400)
	if err != nil {
		return "", "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(src, v.Size+1))
	o.stats.Bytes += n
	if err := errors.Join(err, dst.Close()); err != nil {
		return "", "", err
	}
	if n != v.Size || !stillVersion(u.Path, u.Version) {
		return "", "", ExtentMismatchError{Path: u.Path}
	}
	return snap, hex.EncodeToString(h.Sum(nil)), nil
}

// unchangedSnapshot checks that stock left the snapshot's bytes as copied.
//
// Example: err := unchangedSnapshot(snap, sum).
func unchangedSnapshot(
	snap string,
	sum string,
) error {
	got, err := noFollowSHA256(snap)
	if err != nil {
		return err
	}
	if string(got) != sum {
		return OracleVerdictError{Reason: "the snapshot changed while stock read it"}
	}
	return nil
}

// stillVersion reports whether path is still exactly version v.
//
// Example: if !stillVersion(p, v) { keep it protected }.
func stillVersion(
	path string,
	v fileVersion,
) bool {
	now, err := statVersion(path)
	return err == nil && now == v
}

// run asks the pinned build, in the sandbox, to switch to snap and report its state, and classifies the answer
// (classifyStockRun); controlID is the session id a loaded control must report ("" for a candidate).
//
// Example: v, err := o.run(ctx, snap, "").
func (o *HeaderOracle) run(
	ctx context.Context,
	snap string,
	controlID string,
) (oracleVerdict, error) {
	start := time.Now()
	// The elapsed time of every launch, also a failed one, is charged to the run.
	defer func() { o.stats.Elapsed += time.Since(start) }()
	runCtx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	cmd, err := o.command(runCtx, snap, controlID != "")
	if err != nil {
		return verdictProtected, err
	}
	stdout, stderr := &limitedBuffer{max: oracleOutputLimit}, &limitedBuffer{max: oracleOutputLimit}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err = cmd.Run()
	switch {
	case runCtx.Err() != nil:
		return verdictProtected, errors.Join(OracleVerdictError{Reason: "timed out or cancelled"}, runCtx.Err())
	case err != nil:
		return verdictProtected, errors.Join(OracleVerdictError{Reason: "stock did not exit cleanly"}, err)
	case stdout.over || stderr.over:
		return verdictProtected, OracleVerdictError{Reason: "output over the limit"}
	case stderr.Len() > 0:
		return verdictProtected, OracleVerdictError{Reason: "stderr was not empty"}
	}
	if err := o.build.Check(); err != nil {
		return verdictProtected, err
	}
	return classifyStockRun(snap, controlID, stdout.Bytes())
}

// oracleFrame is the part of a stock RPC output line the oracle reads.
//
// Example: {"id":"session-archive-switch","type":"response","command":"switch_session","success":false,"error":"..."}.
type oracleFrame struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Command string          `json:"command"`
	Success *bool           `json:"success"`
	Error   *string         `json:"error"`
	Data    json.RawMessage `json:"data"`
}

// classifyStockRun maps stock's stdout to a verdict: every line must be a JSON frame, either a notice frame
// (oracleNoticeFrames) or one of the two correlated responses, each exactly once. verdictRefused needs the switch
// to fail with exactly stockRefusal(snap) and the state not to be the snapshot; verdictLoaded needs the switch to
// succeed uncancelled and the state to name exactly snap and controlID. Anything else is an OracleVerdictError.
//
// Example: v, err := classifyStockRun(snap, "", stdout).
func classifyStockRun(
	snap string,
	controlID string,
	stdout []byte,
) (oracleVerdict, error) {
	var sw, st *oracleFrame
	s := bufio.NewScanner(bytes.NewReader(stdout))
	s.Buffer(nil, oracleOutputLimit)
	for s.Scan() {
		var f oracleFrame
		if err := json.Unmarshal(s.Bytes(), &f); err != nil {
			return verdictProtected, OracleVerdictError{Reason: "a stdout line is no RPC frame"}
		}
		switch {
		case f.Type == "response" && f.ID == oracleSwitchID && f.Command == "switch_session" && sw == nil:
			sw = &f
		case f.Type == "response" && f.ID == oracleStateID && f.Command == "get_state" && st == nil:
			st = &f
		case f.ID == "" && slices.Contains(oracleNoticeFrames, f.Type) || f.Type == "extension_ui_request":
		default:
			return verdictProtected, OracleVerdictError{Reason: "unexpected frame " + strconv.Quote(f.Type)}
		}
	}
	if err := s.Err(); err != nil {
		return verdictProtected, err
	}
	if sw == nil || st == nil || sw.Success == nil || st.Success == nil || !*st.Success {
		return verdictProtected, OracleVerdictError{Reason: "the correlated responses are incomplete"}
	}
	var state struct {
		SessionFile *string `json:"sessionFile"`
		SessionID   string  `json:"sessionId"`
	}
	if err := json.Unmarshal(st.Data, &state); err != nil {
		return verdictProtected, OracleVerdictError{Reason: "unreadable state"}
	}
	loadedSnap := state.SessionFile != nil && *state.SessionFile == snap
	if !*sw.Success {
		if sw.Error == nil || *sw.Error != stockRefusal(snap) || len(sw.Data) != 0 || loadedSnap {
			return verdictProtected, OracleVerdictError{Reason: "the switch failed without the exact refusal"}
		}
		return verdictRefused, nil
	}
	var switched struct {
		Cancelled *bool `json:"cancelled"`
	}
	if json.Unmarshal(sw.Data, &switched) != nil || switched.Cancelled == nil || *switched.Cancelled || !loadedSnap ||
		controlID == "" || state.SessionID != controlID {
		return verdictProtected, OracleVerdictError{Reason: "stock loaded or kept another session"}
	}
	return verdictLoaded, nil
}

// stockRefusal is stock's invalid-header refusal for path, as session-manager.ts builds it (no escaping).
//
// Example: stockRefusal("/tmp/s.log").
func stockRefusal(path string) string {
	return `Cannot resume session "` + path + `": the session header is missing or malformed. The file was not modified.`
}

// command builds the sandboxed RPC run for snap: bwrap with no network, ipc or pid sharing and a fresh root that
// holds only the runtime mounts (read-only), the oracle's private home/state/cwd (writable) and snap's dir
// (read-only); the pinned build is passed in as descriptor AnchoredFD and executed through it. Its stdin holds
// the switch_session and get_state requests. A candidate snapshot is mounted read-only; only a control (writable),
// which stock loads and appends to, gets a writable dir.
//
// Example: cmd, err := o.command(ctx, snap, false).
func (o *HeaderOracle) command(
	ctx context.Context,
	snap string,
	writable bool,
) (*exec.Cmd, error) {
	if err := o.build.Check(); err != nil {
		return nil, err
	}
	private := []string{"home", "run", "agent", "tmp", "cwd", "sessions"}
	for _, d := range private {
		if err := os.MkdirAll(filepath.Join(o.root, d), 0o700); err != nil {
			return nil, err
		}
	}
	args := []string{"--unshare-net", "--unshare-ipc", "--unshare-pid", "--die-with-parent", "--new-session",
		"--tmpfs", "/"}
	for _, m := range oracleRuntimeMounts {
		args = append(args, "--ro-bind-try", m, m)
	}
	for _, d := range private {
		args = append(args, "--bind", filepath.Join(o.root, d), filepath.Join(o.root, d))
	}
	snapMount := "--ro-bind"
	if writable {
		snapMount = "--bind"
	}
	args = append(args, snapMount, filepath.Dir(snap), filepath.Dir(snap), "--dev", "/dev", "--proc", "/proc",
		"--chdir", filepath.Join(o.root, "cwd"), "--",
		"/proc/self/fd/"+strconv.Itoa(stockbuild.AnchoredFD), "--mode", "rpc", "--no-extensions",
		"--provider", "openai", "--model", "gpt-4o-mini", "--session-dir", filepath.Join(o.root, "sessions"))
	cmd := exec.CommandContext(ctx, o.bwrap, args...)
	requests, err := oracleRequests(snap)
	if err != nil {
		return nil, err
	}
	cmd.Stdin = bytes.NewReader(requests)
	cmd.ExtraFiles = []*os.File{o.build.File()}
	home := filepath.Join(o.root, "home")
	cmd.Env = []string{
		"HOME=" + home,
		"PI_CODING_AGENT_DIR=" + filepath.Join(o.root, "agent"),
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"XDG_RUNTIME_DIR=" + filepath.Join(o.root, "run"),
		"TMPDIR=" + filepath.Join(o.root, "tmp"),
		"PATH=/usr/bin:/bin",
		// Not a credential: stock only needs some key to start a session. It grants no access, the sandbox has no
		// network, and none of the user's files are mounted.
		"OPENAI_API_KEY=" + oracleDummyKey,
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	// Cancel kills the whole process group bwrap leads, so no stock child outlives the timeout.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = childWaitDelay
	return cmd, nil
}

// oracleRequests is the RPC input of one adjudication: switch to snap, then report the state.
//
// Example: in, err := oracleRequests(snap).
func oracleRequests(snap string) ([]byte, error) {
	sw, err := json.Marshal(map[string]string{"id": oracleSwitchID, "type": "switch_session", "sessionPath": snap})
	if err != nil {
		return nil, err
	}
	st, err := json.Marshal(map[string]string{"id": oracleStateID, "type": "get_state"})
	if err != nil {
		return nil, err
	}
	return append(append(append(sw, '\n'), st...), '\n'), nil
}

// limitedBuffer keeps at most max bytes and records that more were written.
//
// Example: b := &limitedBuffer{max: 64 << 10}.
type limitedBuffer struct {
	bytes.Buffer
	max  int
	over bool
}

// Write keeps p while under max and marks overflow otherwise; it never fails, so the child is not blocked.
//
// Example: cmd.Stdout = b.
func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.max {
		b.over = true
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

// newRunOracle pins the installed stock omp afresh for this run and returns its header oracle for the store, or
// why there is none; the run then still classifies, and every uncertain header stays protected with that reason.
// The oracle owns the binding.
//
// Example: o, err := newRunOracle(ctx, store).
func newRunOracle(
	ctx context.Context,
	store Store,
) (*HeaderOracle, error) {
	stock, err := resolveStock(ompBinary)
	if err != nil {
		return nil, err
	}
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return nil, err
	}
	build, err := stockbuild.Select(stock)
	if err != nil {
		return nil, err
	}
	o, err := NewHeaderOracle(build, bwrap,
		[]string{store.AgentDir, store.Sessions, store.Hosted, store.Blobs, store.Backup})
	if err != nil {
		return nil, errors.Join(err, build.Close())
	}
	logger.Debugf(ctx, "stock header oracle: %s pinned as %s", stock, build.Witness())
	return o, nil
}
