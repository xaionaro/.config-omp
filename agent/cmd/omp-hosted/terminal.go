package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/facebookincubator/go-belt/tool/logger"
	"golang.org/x/term"
)

// The launcher owns the outer terminal for the whole run, across generations: it puts it in raw mode once, copies
// keystrokes to the current generation's pty only while ingress is open, and relays window size changes. While
// ingress is sealed, typed bytes are read and discarded, never buffered for later, so nothing typed during a handoff
// can reach a successor as input.

// inputWriteGrace bounds one keystroke write to the pty, and so how long Seal can wait for it.
//
// Example: a pasted block the session does not read within 200 ms is dropped.
const inputWriteGrace = 200 * time.Millisecond

// Terminal is the outer terminal the launcher owns.
//
// Example: t, err := OwnTerminal(os.Stdin, os.Stdout); defer t.Restore().
type Terminal struct {
	in    *os.File
	out   *os.File
	saved *term.State
	// target is the pty keystrokes go to; nil while ingress is sealed.
	target atomic.Pointer[os.File]
	// writing is held while a keystroke write to target is in flight and by Open and Seal, so a returned Seal means
	// no further byte reaches the sealed pty.
	writing sync.Mutex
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
	t.writing.Lock()
	defer t.writing.Unlock()
	_ = pty.InheritSize(t.in, ptmx)
	t.target.Store(ptmx)
}

// Seal stops routing keystrokes and waits for an admitted write to finish, at most inputWriteGrace; bytes typed
// from now on, and the unsent rest of a write that timed out, are discarded.
//
// Example: t.Seal() before sampling the goal state for a handoff.
func (t *Terminal) Seal() {
	t.writing.Lock()
	defer t.writing.Unlock()
	t.target.Store(nil)
}

// Output is the writer generations print to.
//
// Example: StartGeneration(ctx, spec, t.Output()).
func (t *Terminal) Output() io.Writer {
	return t.out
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

// deliver writes keystrokes to the open pty within inputWriteGrace; a write the pty does not take in time is dropped,
// never kept for later.
//
// Example: t.deliver(buf[:n]).
func (t *Terminal) deliver(p []byte) {
	t.writing.Lock()
	defer t.writing.Unlock()
	target := t.target.Load()
	if target == nil {
		return
	}
	if err := target.SetWriteDeadline(time.Now().Add(inputWriteGrace)); err != nil {
		logger.Warnf(context.Background(), "omp-hosted: keystroke write deadline: %v", err)
	}
	if _, err := target.Write(p); err != nil {
		logger.Warnf(context.Background(), "omp-hosted: keystrokes not delivered: %v", err)
	}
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
				_ = pty.InheritSize(t.in, target)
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
