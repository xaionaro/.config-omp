package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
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
	in     *os.File
	out    *os.File
	saved  *term.State
	cooked bool
	// Input and output have private descriptions so deadlines cannot change the shell's descriptors.
	reader    *os.File
	transport sync.Mutex
	admitted  sync.WaitGroup
	paused    chan struct{}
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
	reader, err := openTerminalTransport(in, os.O_RDONLY)
	if err != nil {
		return nil, TerminalModeError{Err: err}
	}
	writer, err := openTerminalTransport(out, os.O_WRONLY)
	if err != nil {
		return nil, TerminalModeError{Err: errors.Join(err, reader.Close())}
	}
	saved, err := term.MakeRaw(int(in.Fd()))
	if err != nil {
		return nil, TerminalModeError{Err: errors.Join(err, reader.Close(), writer.Close())}
	}
	return &Terminal{in: in, out: writer, saved: saved, reader: reader}, nil
}

// Restore returns the terminal to the mode it had before OwnTerminal.
//
// Example: defer t.Restore().
func (t *Terminal) Restore() error {
	var err error
	if !t.cooked {
		err = term.Restore(int(t.in.Fd()), t.saved)
	}
	return errors.Join(err, t.reader.Close(), t.out.Close())
}

// openTerminalTransport opens a pollable description without setting O_NONBLOCK on an inherited descriptor.
//
// Example: openTerminalTransport(os.Stdin, os.O_RDONLY).
func openTerminalTransport(tty *os.File, mode int) (*os.File, error) {
	return os.OpenFile("/proc/self/fd/"+strconv.FormatUint(uint64(tty.Fd()), 10), mode|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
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
	t.transport.Lock()
	if t.paused != nil {
		t.transport.Unlock()
		return len(p), nil
	}
	t.admitted.Add(1)
	t.transport.Unlock()
	defer t.admitted.Done()
	n, err := t.out.Write(p)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		// Once handback fences this write, never replay its bytes over the shell or a future screen.
		return len(p), nil
	}
	return n, err
}

// suspend takes a stopped generation's job to the outer shell and resumes the same group after foregrounding.
//
// Example: err := t.suspend(ctx, g, true) after g.takeStop reports a stop in an attached generation.
func (t *Terminal) suspend(
	ctx context.Context,
	g *Generation,
	openInput bool,
) error {
	fd := int(t.in.Fd())
	group := unix.Getpgrp()
	foreground, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if errors.Is(err, unix.ENOTTY) {
		if openInput {
			t.Open(g.PTY)
		}
		return g.continueGroup()
	}
	if err != nil {
		return jobControlError{Op: "checking terminal foreground ownership", Err: err}
	}
	supervised, err := supervisingJob(group)
	if err != nil {
		return jobControlError{Op: "identifying the supervising terminal job", Err: err}
	}
	if foreground != group || !supervised {
		if openInput {
			t.Open(g.PTY)
		}
		return g.continueGroup()
	}
	if err := t.pauseTransport(); err != nil {
		return jobControlError{Op: "fencing terminal transport", Err: err}
	}
	if err := term.Restore(fd, t.saved); err != nil {
		return jobControlError{Op: "restoring the terminal before suspension", Err: err}
	}
	t.cooked = true
	if err := ctx.Err(); err != nil {
		return err
	}
	// A process-directed group stop can reach a waiting shim before this thread stops. Do not
	// reclaim the still-foreground tty until the shell actually continues its stopped job.
	continued := make(chan os.Signal, 1)
	signal.Notify(continued, unix.SIGCONT)
	defer signal.Stop(continued)
	if err := unix.Kill(-group, unix.SIGSTOP); err != nil {
		return jobControlError{Op: "suspending the hosted job", Err: err}
	}
	select {
	case <-continued:
	case <-ctx.Done():
		return ctx.Err()
	case <-g.Exited():
		return nil
	}
	if err := waitUntilForeground(ctx, g.Exited(), fd, group); err != nil || ctx.Err() != nil {
		return err
	}
	select {
	case <-g.Exited():
		return nil
	default:
	}
	saved, err := term.MakeRaw(fd)
	if err != nil {
		return TerminalModeError{Err: err}
	}
	t.saved = saved
	t.cooked = false
	if openInput {
		t.Open(g.PTY)
	} else if err := inheritSize(t.in, g.PTY); err != nil {
		logger.Warnf(ctx, "omp-hosted: resizing the resumed generation: %v", err)
	}
	if err := t.resumeTransport(); err != nil {
		return jobControlError{Op: "resuming terminal transport", Err: err}
	}
	return g.continueGroup()
}

// supervisingJob looks through same-group waiting shims for an ancestor in a separate group of this session.
//
// Example: supervisingJob(unix.Getpgrp()) in a job launched by an interactive shell.
func supervisingJob(group int) (bool, error) {
	session, err := unix.Getsid(0)
	if err != nil {
		return false, err
	}
	for pid := os.Getppid(); pid > 1; {
		status, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		// comm is parenthesized and can itself contain spaces and closing parentheses.
		fields := strings.Fields(string(status[strings.LastIndexByte(string(status), ')')+1:]))
		if len(fields) < 4 {
			return false, fmt.Errorf("incomplete /proc/%d/stat", pid)
		}
		if fields[3] != strconv.Itoa(session) {
			return false, nil
		}
		if fields[2] != strconv.Itoa(group) {
			return true, nil
		}
		pid, err = strconv.Atoi(fields[1])
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

// waitUntilForeground samples only while the host is backgrounded; Bash can hand off the tty without SIGCONT.
//
// Example: waitUntilForeground(ctx, g.Exited(), fd, group) after the job's single stop.
func waitUntilForeground(ctx context.Context, exited <-chan struct{}, fd int, group int) error {
	foreground, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if err == nil && foreground == group {
		return nil
	}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for err == nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-exited:
			return nil
		case <-tick.C:
			foreground, err = unix.IoctlGetInt(fd, unix.TIOCGPGRP)
			if err == nil && foreground == group {
				return nil
			}
		}
	}
	return jobControlError{Op: "checking terminal foreground ownership", Err: err}
}

// pauseTransport fences the actual outer descriptor operations before handing the tty to the shell.
//
// Example: t.pauseTransport() before restoring cooked mode and suspending.
func (t *Terminal) pauseTransport() error {
	t.transport.Lock()
	t.paused = make(chan struct{})
	t.transport.Unlock()
	now := time.Now()
	if err := errors.Join(t.reader.SetReadDeadline(now), t.out.SetWriteDeadline(now), t.Seal()); err != nil {
		return err
	}
	t.admitted.Wait()
	return nil
}

// resumeTransport re-enables outer tty operations after raw mode and foreground ownership are restored.
//
// Example: t.resumeTransport() after the shell's fg.
func (t *Terminal) resumeTransport() error {
	if err := errors.Join(t.reader.SetReadDeadline(time.Time{}), t.out.SetWriteDeadline(time.Time{})); err != nil {
		return err
	}
	t.transport.Lock()
	close(t.paused)
	t.paused = nil
	t.transport.Unlock()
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
	if _, err := io.WriteString(t, "\r\n["+text+"]\r\n"); err != nil {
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
		t.transport.Lock()
		if paused := t.paused; paused != nil {
			t.transport.Unlock()
			select {
			case <-paused:
			case <-ctx.Done():
			}
			continue
		}
		t.admitted.Add(1)
		t.transport.Unlock()
		n, err := t.reader.Read(buf)
		if n > 0 {
			t.deliver(buf[:n])
		}
		t.admitted.Done()
		if errors.Is(err, os.ErrDeadlineExceeded) {
			continue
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
