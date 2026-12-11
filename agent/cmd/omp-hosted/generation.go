package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/facebookincubator/go-belt/tool/logger"
	"github.com/xaionaro-go/observability"
	"golang.org/x/sys/unix"
	"omp.local/stockbuild"
)

// A generation is one stock omp process family on its own pty, born into its own leaf of the host's delegated
// cgroup: pty.Start makes the child a session leader with the pty as its controlling terminal, and the leaf holds
// every descendant, setsid or not. The family is settled once the main process was reaped and the kernel reports the
// leaf empty; the pty's EIO only ends the output copy and proves nothing about processes.

const (
	// retireGrace is how long a generation may take to exit after SIGTERM before its family is killed.
	//
	// Example: omp flushing its journal and exiting within 10 s.
	retireGrace = 10 * time.Second

	// settleGrace bounds the wait for the family's leaf to empty after the main process exited or was killed.
	//
	// Example: a detached child still running 5 s after its leaf was killed leaves the family unsettled.
	settleGrace = 5 * time.Second

	// generationEnv names the generation number in the child's environment; the extension tags reports with it.
	//
	// Example: OMP_HOSTED_GENERATION=2.
	generationEnv = "OMP_HOSTED_GENERATION"
)

// Generation is one running stock omp family on its own pty.
//
// Example: g, err := StartGeneration(ctx, spec); defer g.Close().
type Generation struct {
	// Number counts generations of this launcher run from 1.
	Number GenerationNumber
	// PTY is the pty master the launcher proxies.
	PTY *os.File
	cmd *exec.Cmd
	// statusMu excludes stop observation and group signals once Wait can release the group leader's PID.
	statusMu sync.Mutex
	reaping  bool
	stopped  bool
	// exited closes when the main process was reaped; err holds its wait result.
	exited chan struct{}
	err    error
	// released closes when the pty master read EIO or EOF: every family member closed the pty.
	released chan struct{}
	// outputErr is an output copy failure other than the pty's normal release; valid once released closes.
	outputErr error
	// leaf is the generation's own cgroup, which the generation owns.
	leaf *Leaf
	// retireGrace is how long Retire waits before it kills the leaf.
	retireGrace time.Duration
}

// GenerationSpec is what starting a generation needs.
//
// Example: GenerationSpec{Number: 1, Stock: sel, Args: args, Env: os.Environ()}.
type GenerationSpec struct {
	Number GenerationNumber
	// Stock is the pinned stock executable the generation execs; the caller keeps owning it.
	Stock *stockbuild.Binding
	Args  []string
	Env   []string
	// Size is the outer terminal size the pty starts with; nil keeps the default.
	Size *pty.Winsize
	// Leaf is the empty cgroup the generation is born into; the generation takes it over.
	Leaf *Leaf
	// RetireGrace overrides retireGrace for this generation; zero keeps it.
	RetireGrace time.Duration
}

// StartGeneration starts spec's stock build as a session leader on a new pty and begins reaping it; output reads
// from the pty go to out until the family releases the pty. A modified pinned file is a stockbuild.ModifiedError
// and nothing starts.
//
// Example: g, err := StartGeneration(ctx, spec, os.Stdout).
func StartGeneration(
	ctx context.Context,
	spec GenerationSpec,
	out io.Writer,
) (*Generation, error) {
	cmd, err := spec.Stock.Command(context.WithoutCancel(ctx), spec.Args...)
	if err != nil {
		return nil, GenerationStartError{Binary: spec.Stock.Path, Err: err}
	}
	cmd.Env = append(append([]string(nil), spec.Env...), generationEnv+"="+strconv.Itoa(int(spec.Number)))
	ptmx, err := pty.StartWithAttrs(cmd, spec.Size, spec.Leaf.Attach(&syscall.SysProcAttr{Setsid: true, Setctty: true}))
	if err != nil {
		return nil, GenerationStartError{Binary: spec.Stock.Path, Err: err}
	}
	// pty sized the master through File.Fd, which leaves it blocking: take a pollable descriptor, so a keystroke
	// write can be cut short by a deadline.
	if ptmx, err = pollable(ptmx); err != nil {
		return nil, errors.Join(GenerationStartError{Binary: spec.Stock.Path, Err: err}, cmd.Process.Kill())
	}
	g := &Generation{Number: spec.Number, PTY: ptmx, cmd: cmd, exited: make(chan struct{}), released: make(chan struct{}),
		leaf: spec.Leaf, retireGrace: retireGrace}
	if spec.RetireGrace != 0 {
		g.retireGrace = spec.RetireGrace
	}
	observability.Go(ctx, g.reap)
	observability.Go(ctx,
		// copy the generation's output to the outer terminal until the family releases the pty.
		func(context.Context) { g.pumpOutput(out) },
	)
	return g, nil
}

// reap waits until the main process exits before releasing its PID and recording its wait result.
//
// Example: observability.Go(ctx, g.reap).
func (g *Generation) reap(ctx context.Context) {
	var event unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, g.Pid(), &event, unix.WEXITED|unix.WNOWAIT, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			logger.Warnf(ctx, "omp-hosted: observing generation %d exit: %v", g.Number, err)
		}
		break
	}

	g.markReaping()
	g.err = g.cmd.Wait()
	close(g.exited)
}

// markReaping prevents numeric PID or process-group lookups from racing release of the group leader's PID.
//
// Example: g.markReaping() immediately before cmd.Wait.
func (g *Generation) markReaping() {
	g.statusMu.Lock()
	defer g.statusMu.Unlock()
	g.reaping = true
}

// takeStop observes and consumes a kernel stop without reaping; it stays pending until this owner continues it.
//
// Example: stopped, err := g.takeStop() after SIGCHLD.
func (g *Generation) takeStop() (bool, error) {
	g.statusMu.Lock()
	defer g.statusMu.Unlock()
	if g.reaping {
		return false, nil
	}
	if g.stopped {
		return true, nil
	}
	var event unix.Siginfo
	if err := unix.Waitid(unix.P_PID, g.Pid(), &event, unix.WSTOPPED|unix.WNOHANG, nil); err != nil {
		if errors.Is(err, unix.ECHILD) {
			// WSTOPPED excludes an already-exited leader even before Cmd.Wait can reap it.
			// Confirm that exact exit without consuming the reaper's status.
			var exit unix.Siginfo
			exitErr := unix.Waitid(unix.P_PID, g.Pid(), &exit, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil)
			if exitErr == nil && exit.Signo != 0 {
				return false, nil
			}
			err = errors.Join(err, exitErr)
		}
		return false, jobControlError{Op: "observing the stock stop", Err: err}
	}
	g.stopped = event.Signo != 0
	return g.stopped, nil
}

// continueGroup resumes stock and the processes it stopped in its group, if the leader is still owned.
//
// Example: err := g.continueGroup() after returning to the foreground.
func (g *Generation) continueGroup() error {
	g.statusMu.Lock()
	defer g.statusMu.Unlock()
	if g.reaping {
		return nil
	}
	if err := unix.Kill(-g.Pid(), unix.SIGCONT); err != nil && !errors.Is(err, unix.ESRCH) {
		return jobControlError{Op: "continuing the stock group", Err: err}
	}
	g.stopped = false
	return nil
}

// pumpOutput copies the pty to out until the family releases it (EIO) and then marks it released; the copy's
// ending error is that release, not a failure.
//
// Example: g.pumpOutput(os.Stdout).
func (g *Generation) pumpOutput(out io.Writer) {
	defer close(g.released)
	buf := make([]byte, 32<<10)
	for {
		n, readErr := g.PTY.Read(buf)
		if n > 0 {
			if _, err := out.Write(buf[:n]); err != nil {
				// The outer terminal failed; the master is still drained so the family never blocks on output.
				g.outputErr = errors.Join(g.outputErr, OutputError{Err: err})
				out = io.Discard
			}
		}
		switch {
		case readErr == nil:
		case errors.Is(readErr, syscall.EIO), errors.Is(readErr, os.ErrClosed), errors.Is(readErr, io.EOF):
			// The family released the pty, or Close closed the master: the normal end.
			return
		default:
			g.outputErr = errors.Join(g.outputErr, readErr)
			return
		}
	}
}

// Exited is closed once the main process exited.
//
// Example: <-g.Exited().
func (g *Generation) Exited() <-chan struct{} {
	return g.exited
}

// ExitCode returns the main process's exit status for the launcher's own; valid after Exited closes.
//
// Example: os.Exit(g.ExitCode()).
func (g *Generation) ExitCode() int {
	var exitErr *exec.ExitError
	switch {
	case g.err == nil:
		return 0
	case errors.As(g.err, &exitErr):
		return exitErr.ExitCode()
	default:
		return 1
	}
}

// Retire stops the family and waits until it settled: SIGTERM to the exact main process unless it already exited;
// when the main process has not exited and the leaf has not emptied within retireGrace, the leaf, and only the
// leaf, is killed. A family still alive settleGrace after the kill is a FamilyNotSettledError: the journal may still
// have a writer.
//
// Example: if err := g.Retire(ctx); err != nil { report and do not place }.
func (g *Generation) Retire(ctx context.Context) error {
	_, err := g.Terminate(ctx)
	return err
}

// Terminate is Retire that also reports whether the signal reached a live main process; false means the generation
// had already exited on its own and nothing was signaled, though its family is still settled.
//
// Example: signaled, err := g.Terminate(ctx).
func (g *Generation) Terminate(ctx context.Context) (bool, error) {
	return g.terminate(ctx, nil, false)
}

var errGenerationStopped = errors.New("generation suspended before termination")

// terminate checks for a stop at a reversible cut's commitment boundary, then owns retirement.
//
// Example: g.terminate(ctx, childState, true) before a maintenance handoff.
func (g *Generation) terminate(
	ctx context.Context,
	childState <-chan os.Signal,
	reversible bool,
) (bool, error) {
	if reversible {
		stopped, err := g.takeStop()
		if err != nil {
			return false, err
		}
		if stopped {
			return false, errGenerationStopped
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	signaled := false
	select {
	case <-g.exited:
	default:
		err := g.cmd.Process.Signal(syscall.SIGTERM)
		switch {
		case err == nil:
			signaled = true
		case !errors.Is(err, os.ErrProcessDone):
			return false, err
		}
	}
	grace, cancel := context.WithTimeout(ctx, g.retireGrace)
	defer cancel()
	err := g.awaitRetirementExit(grace, childState)
	if err == nil && g.settled(grace, g.retireGrace) == nil {
		return signaled, nil
	}
	if killErr := g.leaf.Kill(); killErr != nil {
		return signaled, errors.Join(err, killErr)
	}
	return signaled, errors.Join(err, g.settled(ctx, settleGrace))
}

// awaitRetirementExit continues a stopped inner group only after TERM, so cleanup can run within the same grace.
//
// Example: g.awaitRetirementExit(grace, childState) after signalling the leader.
func (g *Generation) awaitRetirementExit(
	ctx context.Context,
	childState <-chan os.Signal,
) error {
	for {
		stopped, err := g.takeStop()
		if err != nil {
			return err
		}
		if stopped {
			if err := g.continueGroup(); err != nil {
				return err
			}
		}
		select {
		case <-g.exited:
			return nil
		case <-ctx.Done():
			// The grace ran out; the caller checks settlement and uses the existing kill fallback.
			return nil
		case <-childState:
		}
	}
}

// Settle waits up to grace for a generation that is closing natively: its main process must exit and its leaf
// empty. It signals nothing; a family still alive is a FamilyNotSettledError.
//
// Example: err := g.Settle(ctx, settleGrace) after stock's native shutdown.
func (g *Generation) Settle(
	ctx context.Context,
	grace time.Duration,
) error {
	return g.settled(ctx, grace)
}

// settled waits up to d for the main process to be reaped and the leaf to report itself empty, then gives the
// output copy a moment to drain what the family wrote.
//
// Example: err := g.settled(ctx, retireGrace).
func (g *Generation) settled(
	ctx context.Context,
	d time.Duration,
) error {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	select {
	case <-g.exited:
	case <-ctx.Done():
		return FamilyNotSettledError{Leaf: g.leaf.Path, Err: ctx.Err()}
	}
	if err := g.leaf.WaitEmpty(ctx); err != nil {
		return FamilyNotSettledError{Leaf: g.leaf.Path, Err: err}
	}
	select {
	case <-g.released:
	case <-ctx.Done():
	}
	return nil
}

// Close releases the pty master and removes the generation's leaf, reporting an output copy failure too; call it
// after the generation settled.
//
// Example: defer g.Close().
func (g *Generation) Close() error {
	var outputErr error
	select {
	case <-g.released:
		outputErr = g.outputErr
	default:
	}
	return errors.Join(outputErr, g.PTY.Close(), g.leaf.Close())
}

// GenerationStartError is a failure to start the stock binary on a pty.
//
// Example: GenerationStartError{Binary: "/usr/bin/omp", Err: err}.
type GenerationStartError struct {
	Binary string
	Err    error
}

// Error names the binary and the cause.
//
// Example: `starting "/usr/bin/omp": fork/exec: permission denied`.
func (e GenerationStartError) Error() string {
	return "starting " + strconv.Quote(e.Binary) + ": " + e.Err.Error()
}

// Unwrap returns the cause.
//
// Example: errors.Is(err, fs.ErrPermission).
func (e GenerationStartError) Unwrap() error {
	return e.Err
}

// FamilyNotSettledError is a process family whose leaf did not empty in time: custody of a possible journal writer
// is not established.
//
// Example: FamilyNotSettledError{Leaf: "/sys/fs/cgroup/.../gen-2", Err: context.DeadlineExceeded}.
type FamilyNotSettledError struct {
	Leaf string
	Err  error
}

// Error names the leaf and the cause.
//
// Example: "the family in /sys/fs/cgroup/.../gen-2 did not settle: context deadline exceeded".
func (e FamilyNotSettledError) Error() string {
	return "the family in " + e.Leaf + " did not settle: " + e.Err.Error()
}

// Unwrap returns the cause.
//
// Example: errors.Is(err, context.DeadlineExceeded).
func (e FamilyNotSettledError) Unwrap() error {
	return e.Err
}

// pollable returns a nonblocking, runtime-polled duplicate of f and closes f.
//
// Example: ptmx, err = pollable(ptmx).
func pollable(f *os.File) (*os.File, error) {
	fd, err := unix.Dup(int(f.Fd()))
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		return nil, errors.Join(err, unix.Close(fd), f.Close())
	}
	dup := os.NewFile(uintptr(fd), f.Name())
	if err := f.Close(); err != nil {
		return nil, errors.Join(err, dup.Close())
	}
	return dup, nil
}

// OutputError is a failure writing a generation's output to the outer terminal, as opposed to the pty's release.
//
// Example: OutputError{Err: syscall.EPIPE}.
type OutputError struct {
	Err error
}

// Error names the cause.
//
// Example: "writing session output: broken pipe".
func (e OutputError) Error() string {
	return "writing session output: " + e.Err.Error()
}

// Unwrap returns the cause.
//
// Example: errors.Is(err, syscall.EPIPE).
func (e OutputError) Unwrap() error {
	return e.Err
}

// Pid returns the generation's stock process ID.
//
// Example: held, err := writerHolds(g.Pid(), id).
func (g *Generation) Pid() int {
	return g.cmd.Process.Pid
}
