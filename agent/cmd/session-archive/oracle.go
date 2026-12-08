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

	// oracleSwitchID correlates the switch_session request of an adjudication with its response.
	//
	// Example: {"id":"session-archive-switch","type":"switch_session","sessionPath":"/o/snap-1/s/snapshot.log"}.
	oracleSwitchID = "session-archive-switch"

	// oracleStateID correlates the get_state request of an adjudication with its response.
	//
	// Example: {"id":"session-archive-state","type":"get_state"}.
	oracleStateID = "session-archive-state"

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
	// files, when set, replaces snapshot and control file creation (tests inject write failures through it).
	files oracleFiles

	mu       sync.Mutex
	verdicts map[string]error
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

// OracleLimit names one of the oracle's per-run bounds.
//
// Example: limitAttempts.
type OracleLimit int

const (
	// limitAttempts is oracleMaxAttempts.
	//
	// Example: the 65th attempt.
	limitAttempts OracleLimit = iota
	// limitFileSize is oracleMaxFileBytes.
	//
	// Example: a 20 MiB spill.
	limitFileSize
	// limitSnapshotBytes is oracleMaxTotalBytes.
	//
	// Example: the run already copied 64 MiB.
	limitSnapshotBytes
)

// String names the bound.
//
// Example: limitAttempts.String() is "attempts".
func (l OracleLimit) String() string {
	switch l {
	case limitAttempts:
		return "attempts"
	case limitFileSize:
		return "file size"
	case limitSnapshotBytes:
		return "snapshot bytes"
	default:
		return "OracleLimit(" + strconv.Itoa(int(l)) + ")"
	}
}

// OracleBudgetError is an adjudication the run's bounds do not allow.
//
// Example: OracleBudgetError{Limit: limitAttempts}.
type OracleBudgetError struct {
	Limit OracleLimit
}

// Error names the exhausted bound.
//
// Example: "run budget exhausted: attempts".
func (e OracleBudgetError) Error() string {
	return "run budget exhausted: " + e.Limit.String()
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

// NewHeaderOracle returns an oracle for the pinned stock build, sandboxed by the bwrap executable. A store root (as
// configured or resolved) that intersects a runtime mount the sandbox shows is refused. The private root is made in
// the first of the runtime dir and /tmp that is neither a store root nor inside one (a store below the base is fine:
// the root is its sibling), and the made child is refused when it still overlaps a store root or a runtime mount;
// Close removes it.
//
// Example: o, err := NewHeaderOracle(build, bwrap, []string{store.Sessions, store.Backup}).
func NewHeaderOracle(
	build *stockbuild.Binding,
	bwrap string,
	stores []string,
) (*HeaderOracle, error) {
	var resolved []string
	for _, s := range stores {
		if s == "" {
			continue
		}
		for _, p := range []string{filepath.Clean(s), resolvedOrClean(s)} {
			if err := overlapsAny(p, oracleRuntimeMounts); err != nil {
				return nil, err
			}
			resolved = append(resolved, p)
		}
	}
	var root string
	var errs []error
	for _, base := range []string{os.Getenv("XDG_RUNTIME_DIR"), "/tmp"} {
		if base == "" {
			continue
		}
		base = resolvedOrClean(base)
		if err := insideAny(base, resolved); err != nil {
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
	return &HeaderOracle{build: build, bwrap: bwrap, root: root, timeout: oracleTimeout, verdicts: map[string]error{}}, nil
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
	if why, ok := o.verdicts[key]; ok {
		if why != nil {
			return false, why
		}
		if err := o.build.Check(); err != nil {
			return false, err
		}
		if err := checkVersion(u.Path, u.Version); err != nil {
			return false, err
		}
		return true, nil
	}
	o.stats.Versions++
	err := o.adjudicate(context.Background(), u)
	o.verdicts[key] = err
	return err == nil, err
}

// adjudicate runs the controls once per binding, then one bounded snapshot attempt; nil means certified ordinary.
// The caller holds mu.
//
// Example: err := o.adjudicate(ctx, u).
func (o *HeaderOracle) adjudicate(
	ctx context.Context,
	u HeaderUncertainError,
) (_err error) {
	if !o.checked {
		o.checked = true
		o.disabled = o.runControls(ctx)
	}
	if o.disabled != nil {
		return o.disabled
	}
	if u.Version.Size > oracleMaxFileBytes {
		return OracleBudgetError{Limit: limitFileSize}
	}
	dir, err := o.attempt(u.Version.Size)
	if err != nil {
		return err
	}
	// The attempt's private dir, snapshot included, goes at the attempt boundary, also after a partial copy; a
	// failed removal voids the certificate.
	//
	// Example: a snapshot left behind turns a refusal into a protected uncertainty with the removal error.
	defer func() { _err = errors.Join(_err, os.RemoveAll(dir)) }()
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
	if err := checkVersion(u.Path, u.Version); err != nil {
		return err
	}
	return nil
}

// attempt charges one attempt against the run's bounds and makes its private dir.
//
// Example: dir, err := o.attempt(v.Size).
func (o *HeaderOracle) attempt(size int64) (string, error) {
	switch {
	case o.stats.Attempts >= oracleMaxAttempts:
		return "", OracleBudgetError{Limit: limitAttempts}
	case o.stats.Bytes+size > oracleMaxTotalBytes:
		return "", OracleBudgetError{Limit: limitSnapshotBytes}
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
	cwd := newOracleLayout(o.root).Cwd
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
	// The control's attempt dir goes when the control ends; a failed removal fails the control.
	//
	// Example: an undeletable control dir disables the oracle for the run.
	defer func() { _err = errors.Join(_err, os.RemoveAll(dir)) }()
	snap := filepath.Join(dir, "control-"+name, "snapshot.log")
	if err := os.Mkdir(filepath.Dir(snap), 0o700); err != nil {
		return err
	}
	f, err := o.createFile(snap, privateFilePerm)
	if err != nil {
		return err
	}
	written, err := io.WriteString(f, content)
	o.stats.Bytes += int64(written)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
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
	dst, err := o.createFile(snap, 0o400)
	if err != nil {
		return "", "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(src, v.Size))
	o.stats.Bytes += n
	if err := errors.Join(err, dst.Close()); err != nil {
		return "", "", err
	}
	// One byte of lookahead, kept in memory, tells the observed end from growth.
	var extra [1]byte
	grown, err := src.Read(extra[:])
	if err != nil && !errors.Is(err, io.EOF) {
		return "", "", err
	}
	if n != v.Size || grown != 0 {
		return "", "", ExtentMismatchError{Path: u.Path}
	}
	if err := checkVersion(u.Path, u.Version); err != nil {
		return "", "", err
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

// checkVersion returns nil when path is still exactly version v, the stat failure when it cannot be read, and a
// VersionChangedError when it is another version.
//
// Example: if err := checkVersion(p, v); err != nil { keep it protected }.
func checkVersion(
	path string,
	v fileVersion,
) error {
	now, err := statVersion(path)
	switch {
	case err != nil:
		return err
	case now != v:
		return VersionChangedError{Path: path}
	}
	return nil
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
	//
	// Example: a 30 s timeout adds 30 s to Stats().Elapsed.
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

// classifyStockRun maps stock's stdout to a verdict: every line must be a well-formed JSON frame (wellFormedFrame),
// either a notice frame (oracleNoticeFrames) or one of the two correlated responses, each exactly once.
// verdictRefused needs the switch to fail with exactly stockRefusal(snap) and a coherent state that is not the
// snapshot; verdictLoaded needs the switch to succeed uncancelled and the state to name exactly snap and controlID.
// Anything else is an OracleVerdictError.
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
			return verdictProtected, errors.Join(OracleVerdictError{Reason: "a stdout line is no RPC frame"}, err)
		}
		if err := wellFormedFrame(s.Bytes(), f); err != nil {
			return verdictProtected, err
		}
		switch {
		case f.Type == "response" && f.ID == oracleSwitchID && f.Command == "switch_session" && sw == nil:
			sw = &f
		case f.Type == "response" && f.ID == oracleStateID && f.Command == "get_state" && st == nil:
			st = &f
		case f.Type != "response" && slices.Contains(oracleNoticeFrames, f.Type):
		default:
			return verdictProtected, OracleVerdictError{Reason: "unexpected frame " + strconv.Quote(f.Type)}
		}
	}
	if err := s.Err(); err != nil {
		return verdictProtected, err
	}
	if sw == nil || st == nil || !*st.Success {
		return verdictProtected, OracleVerdictError{Reason: "the correlated responses are incomplete"}
	}
	state, err := sessionState(st.Data)
	if err != nil {
		return verdictProtected, err
	}
	loadedSnap := state.SessionFile != nil && *state.SessionFile == snap
	if !*sw.Success {
		if *sw.Error != stockRefusal(snap) || loadedSnap {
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

// rpcSessionState is the part of stock's RpcSessionState (rpc-types.ts) the oracle requires: a session id and the
// two activity flags every state carries; sessionFile is absent for a session without a file.
//
// Example: {"sessionId":"01a2...","sessionFile":"/o/snap/snapshot.log","isStreaming":false,"isCompacting":false}.
type rpcSessionState struct {
	SessionFile  *string `json:"sessionFile"`
	SessionID    string  `json:"sessionId"`
	IsStreaming  *bool   `json:"isStreaming"`
	IsCompacting *bool   `json:"isCompacting"`
}

// sessionState decodes a successful get_state payload and requires it to be a coherent state object.
//
// Example: state, err := sessionState(st.Data).
func sessionState(data json.RawMessage) (rpcSessionState, error) {
	var state rpcSessionState
	if err := json.Unmarshal(data, &state); err != nil {
		return rpcSessionState{}, errors.Join(OracleVerdictError{Reason: "get_state returned no session state"}, err)
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) || state.SessionID == "" || state.IsStreaming == nil ||
		state.IsCompacting == nil {
		return rpcSessionState{}, OracleVerdictError{Reason: "get_state returned no coherent session state"}
	}
	return state, nil
}

// wellFormedFrame checks the fields stock's frame types require (rpc-types.ts): a ready frame its protocol version,
// a command list update its commands, an extension UI request its id and method, and a response its command,
// success, and either data (success) or an error (failure), never both.
//
// Example: err := wellFormedFrame(line, f).
func wellFormedFrame(
	line []byte,
	f oracleFrame,
) error {
	var fields frameFields
	if err := json.Unmarshal(line, &fields); err != nil {
		return errors.Join(OracleVerdictError{Reason: "a stdout line is no JSON object"}, err)
	}
	present := fields.present
	var ok bool
	switch f.Type {
	case "ready":
		ok = present("protocolVersion")
	case "available_commands_update":
		ok = present("commands") && bytes.HasPrefix(bytes.TrimSpace(fields["commands"]), []byte("["))
	case "extension_ui_request":
		ok = f.ID != "" && present("method")
	case "advisor_cost_changed":
		ok = true
	case "response":
		_, hasErr := fields["error"]
		switch {
		case f.Command == "" || f.Success == nil:
		case *f.Success:
			ok = present("data") && !hasErr
		default:
			ok = f.Error != nil && !present("data")
		}
	default:
		ok = true
	}
	if !ok {
		return OracleVerdictError{Reason: "malformed " + strconv.Quote(f.Type) + " frame"}
	}
	return nil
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
	l := newOracleLayout(o.root)
	for _, d := range l.dirs() {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	args := []string{"--unshare-net", "--unshare-ipc", "--unshare-pid", "--die-with-parent", "--new-session",
		"--tmpfs", "/"}
	for _, m := range oracleRuntimeMounts {
		args = append(args, "--ro-bind-try", m, m)
	}
	for _, d := range l.dirs() {
		args = append(args, "--bind", d, d)
	}
	snapMount := "--ro-bind"
	if writable {
		snapMount = "--bind"
	}
	args = append(args, snapMount, filepath.Dir(snap), filepath.Dir(snap), "--dev", "/dev", "--proc", "/proc",
		"--chdir", l.Cwd, "--",
		"/proc/self/fd/"+strconv.Itoa(stockbuild.AnchoredFD), "--mode", "rpc", "--no-extensions",
		"--provider", "openai", "--model", "gpt-4o-mini", "--session-dir", l.Sessions)
	cmd := exec.CommandContext(ctx, o.bwrap, args...)
	requests, err := oracleRequests(snap)
	if err != nil {
		return nil, err
	}
	cmd.Stdin = bytes.NewReader(requests)
	cmd.ExtraFiles = []*os.File{o.build.File()}
	cmd.Env = []string{
		"HOME=" + l.Home,
		"PI_CODING_AGENT_DIR=" + l.Agent,
		"XDG_CONFIG_HOME=" + filepath.Join(l.Home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(l.Home, ".local", "share"),
		"XDG_STATE_HOME=" + filepath.Join(l.Home, ".local", "state"),
		"XDG_CACHE_HOME=" + filepath.Join(l.Home, ".cache"),
		"XDG_RUNTIME_DIR=" + l.Run,
		"TMPDIR=" + l.Tmp,
		"PATH=/usr/bin:/bin",
		// Not a credential: stock only needs some key to start a session. It grants no access, the sandbox has no
		// network, and none of the user's files are mounted.
		"OPENAI_API_KEY=" + oracleDummyKey,
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	// Cancel kills the whole process group bwrap leads, so no stock child outlives the timeout.
	//
	// Example: a hung stock is killed with SIGKILL to -pgid at the deadline.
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

// insideAny reports an OracleOverlapError when path is one of others or inside one.
//
// Example: err := insideAny("/tmp", []string{"/tmp"}).
func insideAny(
	path string,
	others []string,
) error {
	for _, o := range others {
		if within(path, o) {
			return OracleOverlapError{Root: path, Store: o}
		}
	}
	return nil
}

// createFile creates a new private file for a snapshot or control, exclusively.
//
// Example: f, err := o.createFile(snap, 0o400).
func (o *HeaderOracle) createFile(
	path string,
	perm os.FileMode,
) (io.WriteCloser, error) {
	if o.files != nil {
		return o.files.Create(path, perm)
	}
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
}

// oracleLayout is the oracle's private sandbox layout under its root: every dir is created, bound writable into
// the sandbox, and named in stock's environment and flags from this one value.
//
// Example: l := newOracleLayout(o.root); cmd.Env = append(cmd.Env, "HOME="+l.Home).
type oracleLayout struct {
	Home     string
	Run      string
	Agent    string
	Tmp      string
	Cwd      string
	Sessions string
}

// newOracleLayout returns the layout under root.
//
// Example: l := newOracleLayout("/run/user/1000/session-archive-oracle-1").
func newOracleLayout(root string) oracleLayout {
	return oracleLayout{
		Home:     filepath.Join(root, "home"),
		Run:      filepath.Join(root, "run"),
		Agent:    filepath.Join(root, "agent"),
		Tmp:      filepath.Join(root, "tmp"),
		Cwd:      filepath.Join(root, "cwd"),
		Sessions: filepath.Join(root, "sessions"),
	}
}

// dirs lists every private dir of the layout.
//
// Example: for _, d := range l.dirs() { args = append(args, "--bind", d, d) }.
func (l oracleLayout) dirs() []string {
	return []string{l.Home, l.Run, l.Agent, l.Tmp, l.Cwd, l.Sessions}
}

// checkBinding rechecks the pinned build for a decision that consumed a certificate; without an oracle there is
// nothing to recheck.
//
// Example: if certified { if err := a.Store.checkBinding(); err != nil { return err } }.
func (s Store) checkBinding() error {
	if s.Headers == nil {
		return nil
	}
	return s.Headers.build.Check()
}

// oracleFiles creates the oracle's snapshot and control files; the default creates them exclusively on disk.
//
// Example: o.files = partialFiles{limit: 10} in a test.
type oracleFiles interface {
	// Create makes a new file at path with perm.
	//
	// Example: w, err := files.Create("/o/attempt-1/snapshot/snapshot.log", 0o400).
	Create(
		path string,
		perm os.FileMode,
	) (io.WriteCloser, error)
}

// frameFields is one RPC frame's top-level fields.
//
// Example: frameFields{"type": []byte(`"ready"`), "protocolVersion": []byte("1")}.
type frameFields map[string]json.RawMessage

// present reports whether every key is in the frame with a non-null value.
//
// Example: frameFields{"type": []byte(`"ready"`)}.present("protocolVersion") is false.
func (f frameFields) present(keys ...string) bool {
	for _, k := range keys {
		if v, ok := f[k]; !ok || bytes.Equal(v, []byte("null")) {
			return false
		}
	}
	return true
}
