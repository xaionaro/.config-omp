package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"

	"omp.local/stockbuild"
)

// Stock header adjudication. A file whose header the Store's classifier cannot decide from its bytes (a genuine
// content HeaderUncertainError, never an I/O, extent or version failure) is asked of the installed stock omp itself:
// a private snapshot of the exact observed version is resumed by the pinned stock build in an isolated sandbox (no
// network, no credentials, none of the live stores mounted), and only stock's full invalid-header refusal for that
// exact snapshot certifies the file ordinary. Success, any other output, a timeout, a signal, a changed build or
// changed bytes keep it protected.

const (
	// oracleTimeout bounds one stock adjudication.
	//
	// Example: a stock that hangs is killed after 30 s and the file stays protected.
	oracleTimeout = 30 * time.Second

	// oracleMaxRuns bounds the stock launches of one archive run, controls included.
	//
	// Example: the 65th uncertain version of a run stays protected without a launch.
	oracleMaxRuns = 64

	// oracleMaxFileBytes bounds the snapshot of one file.
	//
	// Example: a 20 MiB undecidable spill stays protected without a copy.
	oracleMaxFileBytes = 16 << 20

	// oracleMaxTotalBytes bounds the snapshot bytes of one archive run.
	//
	// Example: snapshots stop once 64 MiB were copied in the run.
	oracleMaxTotalBytes = 64 << 20

	// oracleOutputLimit bounds what one stock run may print on each stream before its verdict is void.
	//
	// Example: 64 KiB of stderr.
	oracleOutputLimit = 64 << 10

	// oracleProbeRequest is the one RPC request a resumed session answers.
	//
	// Example: {"id":"1","type":"get_state"}.
	oracleProbeRequest = `{"id":"1","type":"get_state"}` + "\n"

	// oracleRefusalExit is stock's exit status for the invalid-header refusal.
	//
	// Example: exit 1.
	oracleRefusalExit = 1

	// oracleDummyKey is the non-secret API key placeholder stock needs to start a session; the sandbox has no network,
	// so no request can leave it.
	//
	// Example: OPENAI_API_KEY=session-archive-no-network.
	oracleDummyKey = "session-archive-no-network"
)

// oracleVerdict is what stock said about one snapshot.
//
// Example: verdictRefused.
type oracleVerdict int

const (
	// verdictProtected is anything but the exact refusal: the file stays a possible transcript.
	//
	// Example: stock resumed it.
	verdictProtected oracleVerdict = iota
	// verdictRefused is stock's exact invalid-header refusal of the snapshot: the file is ordinary.
	//
	// Example: Cannot resume session "/tmp/o/1.snap": the session header is missing or malformed. ...
	verdictRefused
	// verdictResumed is a clean resume of the snapshot (the valid control's expected result).
	//
	// Example: exit 0 with a ready frame.
	verdictResumed
)

// HeaderOracle asks the pinned stock build to adjudicate undecidable headers, once per file version within one
// archive run; one oracle is shared by every Store consumer of the run.
//
// Example: o, err := NewHeaderOracle(build, "/usr/bin/bwrap"); store.Headers = o; defer o.Close().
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
// Example: OracleStats{Launches: 3, Versions: 1, Bytes: 227638, Elapsed: 7 * time.Second}.
type OracleStats struct {
	Launches int
	Versions int
	Bytes    int64
	Elapsed  time.Duration
	// Disabled is why the oracle certifies nothing this run (a failed control), or nil.
	Disabled error
}

// NewHeaderOracle returns an oracle for the pinned stock build, sandboxed by the bwrap executable; its private
// scratch root lives outside every store and is removed by Close.
//
// Example: o, err := NewHeaderOracle(build, bwrap).
func NewHeaderOracle(
	build *stockbuild.Binding,
	bwrap string,
) (*HeaderOracle, error) {
	root, err := os.MkdirTemp("", "session-archive-oracle-")
	if err != nil {
		return nil, err
	}
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return nil, err
	}
	return &HeaderOracle{build: build, bwrap: bwrap, root: root, timeout: oracleTimeout, verdicts: map[string]bool{}}, nil
}

// Close removes the oracle's private scratch root and releases its build.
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

// ordinary reports whether stock certifies the uncertain file of u as ordinary: its exact observed version is
// snapshotted and refused by stock with the full invalid-header diagnostic, the build is unchanged and the source
// is still that version. Every other outcome, including an exhausted budget or a failed control, is false.
//
// Example: if o.ordinary(u) { class = roleOrdinary }.
func (o *HeaderOracle) ordinary(u HeaderUncertainError) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	key := u.Path + "\x00" + refusalVersion(u.Version)
	if v, ok := o.verdicts[key]; ok {
		return v
	}
	refused := o.adjudicate(context.Background(), u)
	o.verdicts[key] = refused
	o.stats.Versions++
	return refused
}

// adjudicate runs the controls once, then the snapshot verdict; the caller holds mu.
//
// Example: refused := o.adjudicate(ctx, u).
func (o *HeaderOracle) adjudicate(
	ctx context.Context,
	u HeaderUncertainError,
) bool {
	if !o.checked {
		o.checked = true
		o.disabled = o.runControls(ctx)
	}
	if o.disabled != nil || u.Version.Size > oracleMaxFileBytes ||
		o.stats.Bytes+u.Version.Size > oracleMaxTotalBytes || o.stats.Launches >= oracleMaxRuns {
		return false
	}
	snap, err := o.snapshot(u)
	if err != nil {
		return false
	}
	defer func() { _ = os.RemoveAll(filepath.Dir(snap)) }()
	verdict := o.run(ctx, snap)
	return verdict == verdictRefused && o.build.Check() == nil && stillVersion(u.Path, u.Version)
}

// OracleControlError is a stock build whose valid or invalid control did not answer as the oracle expects; the
// oracle then certifies nothing.
//
// Example: OracleControlError{Control: "invalid"}.
type OracleControlError struct {
	Control string
}

// Error names the failed control.
//
// Example: "stock header oracle: the invalid control did not answer as expected".
func (e OracleControlError) Error() string {
	return "stock header oracle: the " + e.Control + " control did not answer as expected"
}

// runControls checks the pinned build on a valid and an invalid header before any negative is certified.
//
// Example: err := o.runControls(ctx).
func (o *HeaderOracle) runControls(ctx context.Context) error {
	for _, c := range []struct {
		name    string
		content string
		want    oracleVerdict
	}{
		{"valid", `{"type":"session","version":3,"id":"00000000-0000-7000-8000-0000000000c1",` +
			`"timestamp":"2026-01-01T00:00:00.000Z","cwd":"/tmp"}` + "\n", verdictResumed},
		{"invalid", "----\n" + `"session"` + "\n", verdictRefused},
	} {
		dir, err := os.MkdirTemp(o.root, "control-")
		if err != nil {
			return err
		}
		snap := filepath.Join(dir, "control.log")
		err = os.WriteFile(snap, []byte(c.content), privateFilePerm)
		if err == nil && o.run(ctx, snap) != c.want {
			err = OracleControlError{Control: c.name}
		}
		if err := errors.Join(err, os.RemoveAll(dir)); err != nil {
			return err
		}
	}
	return nil
}

// snapshot copies exactly the observed version of u into a private file: the source is opened without following a
// symlink, must be that version, must end exactly at its size, and is rechecked after the copy.
//
// Example: snap, err := o.snapshot(u).
func (o *HeaderOracle) snapshot(u HeaderUncertainError) (_ string, _err error) {
	src, v, err := openRegular(u.Path)
	if err != nil {
		return "", err
	}
	defer closeJoin(&_err, src)
	if v != u.Version {
		return "", VersionChangedError{Path: u.Path}
	}
	dir, err := os.MkdirTemp(o.root, "snap-")
	if err != nil {
		return "", err
	}
	snap := filepath.Join(dir, "snapshot.log")
	dst, err := os.OpenFile(snap, os.O_WRONLY|os.O_CREATE|os.O_EXCL, privateFilePerm)
	if err != nil {
		return "", err
	}
	n, err := io.Copy(dst, io.LimitReader(src, v.Size+1))
	if err := errors.Join(err, dst.Close()); err != nil {
		return "", err
	}
	o.stats.Bytes += n
	if n != v.Size || !stillVersion(u.Path, u.Version) {
		return "", ExtentMismatchError{Path: u.Path}
	}
	return snap, nil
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

// run resumes snap with the pinned build in the sandbox and returns stock's verdict: verdictRefused only for exit
// oracleRefusalExit, no stdout and stderr holding the full refusal for exactly snap and no other error line;
// verdictResumed for exit 0 with a ready frame and no refusal; verdictProtected otherwise.
//
// Example: v := o.run(ctx, "/tmp/o/snap-1/snapshot.log").
func (o *HeaderOracle) run(
	ctx context.Context,
	snap string,
) oracleVerdict {
	start := time.Now()
	o.stats.Launches++
	defer func() { o.stats.Elapsed += time.Since(start) }()
	runCtx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	cmd, err := o.command(runCtx, snap)
	if err != nil {
		return verdictProtected
	}
	stdout, stderr := &limitedBuffer{max: oracleOutputLimit}, &limitedBuffer{max: oracleOutputLimit}
	cmd.Stdin = bytes.NewReader([]byte(oracleProbeRequest))
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err = cmd.Run()
	if runCtx.Err() != nil || stdout.over || stderr.over || o.build.Check() != nil {
		return verdictProtected
	}
	return classifyStockRun(err, snap, stdout.Bytes(), stderr.Bytes())
}

// classifyStockRun maps a finished stock run to a verdict.
//
// Example: v := classifyStockRun(err, snap, stdout, stderr).
func classifyStockRun(
	runErr error,
	snap string,
	stdout []byte,
	stderr []byte,
) oracleVerdict {
	refusal := []byte("error: " + stockRefusal(snap))
	var errorLines, refusals int
	for _, line := range bytes.Split(stderr, []byte("\n")) {
		if bytes.HasPrefix(line, []byte("error:")) {
			errorLines++
		}
		if bytes.Equal(line, refusal) {
			refusals++
		}
	}
	var exit *exec.ExitError
	switch {
	case runErr == nil:
		if errorLines == 0 && bytes.Contains(stdout, []byte(`{"type":"ready"`)) {
			return verdictResumed
		}
	case errors.As(runErr, &exit) && exit.ExitCode() == oracleRefusalExit:
		if len(stdout) == 0 && refusals == 1 && errorLines == 1 {
			return verdictRefused
		}
	}
	return verdictProtected
}

// stockRefusal is stock's invalid-header refusal for path, as session-manager.ts writes it.
//
// Example: stockRefusal("/tmp/s.log").
func stockRefusal(path string) string {
	return fmt.Sprintf("Cannot resume session %s: the session header is missing or malformed. The file was not "+
		"modified.", strconv.Quote(path))
}

// command builds the sandboxed stock resume of snap: bwrap with no network and no shared namespaces it does not
// need, the whole filesystem read-only, /home and /mnt (the live stores) replaced by empty tmpfs, only the oracle
// root writable, and a private environment; the pinned build is passed in as descriptor AnchoredFD and executed
// through it.
//
// Example: cmd, err := o.command(ctx, snap).
func (o *HeaderOracle) command(
	ctx context.Context,
	snap string,
) (*exec.Cmd, error) {
	if err := o.build.Check(); err != nil {
		return nil, err
	}
	home := filepath.Join(o.root, "home")
	for _, d := range []string{home, filepath.Join(o.root, "run"), filepath.Join(o.root, "agent"),
		filepath.Join(o.root, "tmp")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	fd := "/proc/self/fd/" + strconv.Itoa(stockbuild.AnchoredFD)
	cmd := exec.CommandContext(ctx, o.bwrap, "--unshare-net", "--unshare-ipc", "--unshare-pid", "--die-with-parent",
		"--ro-bind", "/", "/", "--tmpfs", "/home", "--tmpfs", "/mnt", "--bind", o.root, o.root,
		"--dev", "/dev", "--proc", "/proc", "--",
		fd, "--mode", "rpc", "--no-extensions", "--provider", "openai", "--model", "gpt-4o-mini", "--resume", snap)
	cmd.ExtraFiles = []*os.File{o.build.File()}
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
		// network, and the user's real keys stay hidden under the tmpfs over /home.
		"OPENAI_API_KEY=" + oracleDummyKey,
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = childWaitDelay
	return cmd, nil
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

// newRunOracle pins the installed stock omp afresh for this run and returns its header oracle; without a stock omp
// or bwrap it returns nil (every uncertain header stays protected) after logging why. The oracle owns the binding.
//
// Example: o, err := newRunOracle(ctx); if o != nil { defer o.Close() }.
func newRunOracle(ctx context.Context) (*HeaderOracle, error) {
	stock, err := resolveStock(ompBinary)
	if err != nil {
		logger.Warnf(ctx, "stock header oracle off, uncertain headers stay protected: %v", err)
		return nil, nil
	}
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		logger.Warnf(ctx, "stock header oracle off, uncertain headers stay protected: %v", err)
		return nil, nil
	}
	build, err := stockbuild.Select(stock)
	if err != nil {
		logger.Warnf(ctx, "stock header oracle off, uncertain headers stay protected: %v", err)
		return nil, nil
	}
	o, err := NewHeaderOracle(build, bwrap)
	if err != nil {
		return nil, errors.Join(err, build.Close())
	}
	return o, nil
}
