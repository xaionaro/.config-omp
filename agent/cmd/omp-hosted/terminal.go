package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"

	"github.com/creack/pty"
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
	// target is the pty keystrokes go to; nil while ingress is sealed.
	target atomic.Pointer[os.File]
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
	_ = pty.InheritSize(t.in, ptmx)
	t.target.Store(ptmx)
}

// Seal stops routing keystrokes; bytes typed from now on are discarded.
//
// Example: t.Seal() before sampling the goal state for a handoff.
func (t *Terminal) Seal() {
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
	_, _ = io.WriteString(t.out, "\r\n["+text+"]\r\n")
}

// PumpInput copies keystrokes to the open pty until ctx ends or the terminal closes; while sealed it discards
// them.
//
// Example: observability.Go(ctx, t.PumpInput).
func (t *Terminal) PumpInput(ctx context.Context) {
	buf := make([]byte, 4096)
	for ctx.Err() == nil {
		n, err := t.in.Read(buf)
		if target := t.target.Load(); target != nil && n > 0 {
			_, _ = target.Write(buf[:n])
		}
		if err != nil {
			return
		}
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
