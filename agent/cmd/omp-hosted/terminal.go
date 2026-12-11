package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/facebookincubator/go-belt/tool/logger"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// The launcher owns the outer terminal for the whole run, across generations: it puts it in raw mode once, copies
// keystrokes to the current generation's pty only while ingress is open, and relays window size changes. While
// ingress is sealed, typed bytes are read and discarded, never buffered for later, so nothing typed during a handoff
// can reach a successor as input.

// Terminal is the outer terminal the launcher owns.
//
// Example: t, err := OwnTerminal(os.Stdin, os.Stdout); defer t.Restore().
type Terminal struct {
	in    *os.File
	out   *os.File
	saved *term.State
	// outputMu prevents buffered generation output from appearing over the shell while suspended.
	outputMu sync.Mutex
	// target is the pty keystrokes go to; nil while ingress is sealed.
	target atomic.Pointer[os.File]
	// mu guards inflight, the pty a keystroke write is in progress on; Seal waits on done for it to end.
	mu       sync.Mutex
	done     *sync.Cond
	inflight *os.File
}

// OwnTerminal puts in (a terminal) into raw mode; Restore undoes it.
//
// Example: t, err := OwnTerminal(os.Stdin, os.Stdout).
func OwnTerminal(
	in *os.File,
	out *os.File,
) (*Terminal, error) {
	saved, err := term.MakeRaw(int(in.Fd()))
	if err != nil {
		return nil, TerminalModeError{Err: err}
	}
	return &Terminal{in: in, out: out, saved: saved}, nil
}

// Restore returns the terminal to the mode it had before OwnTerminal.
//
// Example: defer t.Restore().
func (t *Terminal) Restore() error {
	return term.Restore(int(t.in.Fd()), t.saved)
}

// Size returns the outer terminal's window size, or nil when it cannot be read.
//
// Example: spec.Size = t.Size().
func (t *Terminal) Size() *pty.Winsize {
	size, err := pty.GetsizeFull(t.in)
	if err != nil {
		return nil
	}
	return size
}

// Open routes keystrokes to ptmx and gives it the outer terminal's size.
//
// Example: t.Open(g.PTY) once the successor is ready.
func (t *Terminal) Open(ptmx *os.File) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := inheritSize(t.in, ptmx); err != nil {
		logger.Warnf(context.Background(), "omp-hosted: sizing the session's terminal: %v", err)
	}
	// A Seal may have cut a write on this same pty short; writes block normally again.
	if err := ptmx.SetWriteDeadline(time.Time{}); err != nil {
		logger.Warnf(context.Background(), "omp-hosted: clearing the keystroke write deadline: %v", err)
	}
	t.target.Store(ptmx)
}

// Seal stops routing keystrokes. A keystroke write still in progress is cut short (its pty, kept pollable, gets
// a past write deadline) and Seal returns once that writer has returned, so no further byte reaches the sealed pty;
// only the bytes in flight at that moment, and bytes typed while sealed, are discarded. A deadline that cannot be set
// is a SealError: the fence does not hold, and no cut may rely on it.
//
// Example: t.Seal() before sampling the goal state for a handoff.
func (t *Terminal) Seal() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.target.Store(nil)
	if t.inflight == nil {
		return nil
	}
	// Without a deadline the write cannot be cut short: the fence does not hold, and Seal does not wait on it.
	if err := t.inflight.SetWriteDeadline(time.Unix(1, 0)); err != nil {
		return SealError{Err: err}
	}
	for t.inflight != nil {
		t.cond().Wait()
	}
	return nil
}

// SealError is a seal that could not fence a keystroke write in flight; no cut may rely on it.
//
// Example: SealError{Err: os.ErrNoDeadline}.
type SealError struct {
	Err error
}

// Error names the cause.
//
// Example: "sealing terminal input: file type does not support deadline".
func (e SealError) Error() string {
	return "sealing terminal input: " + e.Err.Error()
}

// Unwrap returns the cause.
//
// Example: errors.Is(err, os.ErrNoDeadline).
func (e SealError) Unwrap() error {
	return e.Err
}

// Output is the writer generations print to.
//
// Example: StartGeneration(ctx, spec, t.Output()).
func (t *Terminal) Output() io.Writer {
	return t
}

// Write forwards generation output only while the host owns the outer terminal.
//
// Example: io.Copy(t, generationPTY).
func (t *Terminal) Write(p []byte) (int, error) {
	t.outputMu.Lock()
	defer t.outputMu.Unlock()
	return t.out.Write(p)
}

// suspend takes a stopped generation's job to the outer shell and resumes the same group after foregrounding.
//
// Example: err := t.suspend(ctx, g) after g.takeStop reports a stop.
func (t *Terminal) suspend(
	ctx context.Context,
	g *Generation,
) error {
	fd := int(t.in.Fd())
	group := unix.Getpgrp()
	parent := os.Getppid()
	parentGroup, err := unix.Getpgid(parent)
	if err != nil {
		return jobControlError{Op: "finding the parent process group", Err: err}
	}
	parentSession, err := unix.Getsid(parent)
	if err != nil {
		return jobControlError{Op: "finding the parent terminal session", Err: err}
	}
	session, err := unix.Getsid(0)
	if err != nil {
		return jobControlError{Op: "finding the host terminal session", Err: err}
	}
	// With no separate same-session shell job there is nobody to foreground this host.
	if parentGroup == group || parentSession != session {
		return g.continueGroup()
	}

	t.outputMu.Lock()
	defer t.outputMu.Unlock()
	if err := t.Restore(); err != nil {
		return jobControlError{Op: "restoring the terminal before suspension", Err: err}
	}
	if err := waitUntilForeground(ctx, fd, group); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return g.continueGroup()
	}

	saved, err := term.MakeRaw(fd)
	if err != nil {
		return TerminalModeError{Err: err}
	}
	t.saved = saved
	if err := inheritSize(t.in, g.PTY); err != nil {
		logger.Warnf(ctx, "omp-hosted: resizing the resumed generation: %v", err)
	}
	return g.continueGroup()
}

// waitUntilForeground stops this host, then stops again if the shell resumed it in the background.
//
// Example: waitUntilForeground(ctx, int(os.Stdin.Fd()), unix.Getpgrp()) after restoring the tty.
func waitUntilForeground(
	ctx context.Context,
	fd int,
	group int,
) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for ctx.Err() == nil {
		// Target the calling thread so it cannot return to user space before entering the group stop.
		if err := unix.Tgkill(os.Getpid(), unix.Gettid(), unix.SIGSTOP); err != nil {
			return jobControlError{Op: "suspending the hosted job", Err: err}
		}
		foreground, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
		if err != nil {
			return jobControlError{Op: "checking terminal foreground ownership", Err: err}
		}
		if foreground == group {
			break
		}
	}
	return nil
}

// jobControlError reports a failed operation on the host's terminal job or stock generation.
//
// Example: jobControlError{Op: "suspending the hosted job", Err: unix.ESRCH}.
type jobControlError struct {
	Op  string
	Err error
}

// Error identifies the failed job-control operation.
//
// Example: "suspending the hosted job: no such process".
func (e jobControlError) Error() string {
	return e.Op + ": " + e.Err.Error()
}

// Unwrap exposes the operation's cause.
//
// Example: errors.Is(err, unix.ESRCH).
func (e jobControlError) Unwrap() error {
	return e.Err
}

// Notice prints a launcher message on its own lines without disturbing raw mode.
//
// Example: t.Notice("omp-hosted: journal compacted to 4 MiB; restoring the session").
func (t *Terminal) Notice(text string) {
	if _, err := io.WriteString(t.out, "\r\n["+text+"]\r\n"); err != nil {
		logger.Warnf(context.Background(), "omp-hosted: writing a notice: %v; it was: %s", err, text)
	}
}

// PumpInput copies keystrokes to the open pty until ctx ends or the terminal closes; while sealed it discards
// them.
//
// Example: observability.Go(ctx, t.PumpInput).
func (t *Terminal) PumpInput(ctx context.Context) {
	buf := make([]byte, 4096)
	for ctx.Err() == nil {
		n, err := t.in.Read(buf)
		if n > 0 {
			t.deliver(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// deliver writes keystrokes to the open pty, blocking as long as the pty takes to accept them; only Seal cuts it.
//
// Example: t.deliver(buf[:n]).
func (t *Terminal) deliver(p []byte) {
	target := t.claim()
	if target == nil {
		return
	}
	_, err := target.Write(p)
	t.release()
	if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
		logger.Warnf(context.Background(), "omp-hosted: keystrokes not delivered: %v", err)
	}
}

// cond returns the condition Seal waits on for the in-flight write; call it with mu held.
//
// Example: t.cond().Broadcast().
func (t *Terminal) cond() *sync.Cond {
	if t.done == nil {
		t.done = sync.NewCond(&t.mu)
	}
	return t.done
}

// RelayResize forwards every SIGWINCH to the open pty until ctx ends.
//
// Example: observability.Go(ctx, t.RelayResize).
func (t *Terminal) RelayResize(ctx context.Context) {
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	for {
		select {
		case <-ctx.Done():
			return
		case <-winch:
			if target := t.target.Load(); target != nil {
				if err := inheritSize(t.in, target); err != nil {
					logger.Warnf(ctx, "omp-hosted: resizing the session's terminal: %v", err)
				}
			}
		}
	}
}

// IsTerminal reports whether both f and g are terminals.
//
// Example: IsTerminal(os.Stdin, os.Stdout).
func IsTerminal(
	f *os.File,
	g *os.File,
) bool {
	return term.IsTerminal(int(f.Fd())) && term.IsTerminal(int(g.Fd()))
}

// TerminalModeError is a failure to put the outer terminal into raw mode.
//
// Example: TerminalModeError{Err: err}.
type TerminalModeError struct {
	Err error
}

// Error names the failure.
//
// Example: "raw terminal mode: inappropriate ioctl for device".
func (e TerminalModeError) Error() string {
	return "raw terminal mode: " + e.Err.Error()
}

// Unwrap returns the cause.
//
// Example: errors.Is(err, syscall.ENOTTY).
func (e TerminalModeError) Unwrap() error {
	return e.Err
}

// inheritSize gives ptmx the outer terminal's size through its raw descriptor, leaving the master in the
// nonblocking, deadline-capable mode File.Fd would switch off.
//
// Example: err := inheritSize(t.in, ptmx).
func inheritSize(
	in *os.File,
	ptmx *os.File,
) error {
	size, err := pty.GetsizeFull(in)
	if err != nil {
		return err
	}
	raw, err := ptmx.SyscallConn()
	if err != nil {
		return err
	}
	// The window size the outer terminal has, in rows and columns and in pixels.
	winsize := unix.Winsize{Row: size.Rows, Col: size.Cols, Xpixel: size.X, Ypixel: size.Y}
	var ioctlErr error
	if err := raw.Control(
		// set the window size through the raw descriptor, leaving the master's mode as it is.
		func(fd uintptr) { ioctlErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &winsize) },
	); err != nil {
		return err
	}
	return ioctlErr
}

// claim marks the routed pty, if any, as the one a keystroke write is in flight on and returns it.
//
// Example: target := t.claim().
func (t *Terminal) claim() *os.File {
	t.mu.Lock()
	defer t.mu.Unlock()
	target := t.target.Load()
	t.inflight = target
	return target
}

// release ends the in-flight keystroke write and wakes a Seal waiting on it.
//
// Example: t.release() after the write returns.
func (t *Terminal) release() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.inflight = nil
	t.cond().Broadcast()
}
