package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/facebookincubator/go-belt/tool/logger"
	"github.com/xaionaro-go/observability"
	"golang.org/x/sys/unix"
	"omp.local/stockbuild"
)

// A generation is one stock omp process family on its own pty: pty.Start makes the child a session leader with the
// pty as its controlling terminal, so its process group is the family and the pty is the family's only terminal.
// When every family member has closed the pty, reads from its master end fail with EIO: that is the observable
// event the launcher waits on to know the family settled, before it checks the group is gone.

const (
	// retireGrace is how long a generation may take to exit after SIGTERM before its family is killed.
	//
	// Example: omp flushing its journal and exiting within 10 s.
	retireGrace = 10 * time.Second

	// settleGrace bounds the wait for the family to release the pty after the main process exited or was killed.
	//
	// Example: a detached child holding the pty slave is killed after 5 s.
	settleGrace = 5 * time.Second

	// generationEnv names the generation number in the child's environment; the extension tags reports with it.
	//
	// Example: OMP_HOSTED_GENERATION=2.
	generationEnv = "OMP_HOSTED_GENERATION"

	// procRoot is the procfs mount read for process groups.
	//
	// Example: "/proc/<pid>/stat".
	procRoot = "/proc"

	// procZombie is the /proc state of an exited, unreaped process.
	//
	// Example: "Z".
	procZombie = "Z"
)

// Generation is one running stock omp family on its own pty.
//
// Example: g, err := StartGeneration(ctx, spec); defer g.Close().
type Generation struct {
	// Number counts generations of this launcher run from 1.
	Number int
	// PTY is the pty master the launcher proxies.
	PTY *os.File
	cmd *exec.Cmd
	// exited closes when the main process was reaped; err holds its wait result.
	exited chan struct{}
	err    error
	// released closes when the pty master read EIO or EOF: every family member closed the pty.
	released chan struct{}
}

// GenerationSpec is what starting a generation needs.
//
// Example: GenerationSpec{Number: 1, Stock: build, Args: args, Env: os.Environ()}.
type GenerationSpec struct {
	Number int
	// Stock is the bound stock build the generation runs, exactly that file version.
	Stock stockbuild.Build
	Args  []string
	Env   []string
	// Size is the outer terminal size the pty starts with; nil keeps the default.
	Size *pty.Winsize
}

// StartGeneration starts spec's stock build as a session leader on a new pty and begins reaping it; output reads
// from the pty go to out until the family releases the pty. A stock file that is no longer the bound build is a
// stockbuild.ChangedError and nothing starts.
//
// Example: g, err := StartGeneration(ctx, spec, os.Stdout).
func StartGeneration(
	ctx context.Context,
	spec GenerationSpec,
	out io.Writer,
) (*Generation, error) {
	cmd, release, err := spec.Stock.Command(context.WithoutCancel(ctx), spec.Args...)
	if err != nil {
		return nil, GenerationStartError{Binary: spec.Stock.Path, Err: err}
	}
	cmd.Env = append(append([]string(nil), spec.Env...), generationEnv+"="+strconv.Itoa(spec.Number))
	ptmx, err := pty.StartWithSize(cmd, spec.Size)
	// The child holds its own copy of the checked descriptor once started; ours is no longer needed either way.
	if releaseErr := release(); releaseErr != nil {
		logger.Warnf(ctx, "omp-hosted: closing the checked stock descriptor: %v", releaseErr)
	}
	if err != nil {
		return nil, GenerationStartError{Binary: spec.Stock.Path, Err: err}
	}
	g := &Generation{Number: spec.Number, PTY: ptmx, cmd: cmd, exited: make(chan struct{}), released: make(chan struct{})}
	observability.Go(ctx, g.reap)
	observability.Go(ctx,
		// copy the generation's output to the outer terminal until the family releases the pty.
		func(context.Context) { g.pumpOutput(out) },
	)
	return g, nil
}

// reap waits for the main process and records its result.
//
// Example: observability.Go(ctx, g.reap).
func (g *Generation) reap(context.Context) {
	g.err = g.cmd.Wait()
	close(g.exited)
}

// pumpOutput copies the pty to out until the family releases it (EIO) and then marks it released; the copy's
// ending error is that release, not a failure.
//
// Example: g.pumpOutput(os.Stdout).
func (g *Generation) pumpOutput(out io.Writer) {
	defer close(g.released)
	_, _ = io.Copy(out, g.PTY)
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

// Retire stops the family and waits until it settled: SIGTERM to the main process unless it already exited, then
// after retireGrace SIGKILL to the whole group; settled means the main process was reaped, the pty was released
// by every member and the process group is gone. A family that does not settle within settleGrace after the kill is
// a FamilyNotSettledError: the journal may still have a writer.
//
// Example: if err := g.Retire(ctx); err != nil { report and do not place }.
func (g *Generation) Retire(ctx context.Context) error {
	select {
	case <-g.exited:
	default:
		if err := g.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return err
		}
	}
	return g.Settle(ctx, retireGrace)
}

// Settle waits up to grace for the main process to exit and the pty to be released, then kills the group and waits
// up to settleGrace more; it ends with the group checked gone.
//
// Example: err := g.Settle(ctx, retireGrace) after the extension asked omp to shut down.
func (g *Generation) Settle(
	ctx context.Context,
	grace time.Duration,
) error {
	if g.waitSettled(ctx, grace) {
		return g.groupGone()
	}
	pgid := g.cmd.Process.Pid
	if err := unix.Kill(-pgid, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	if !g.waitSettled(ctx, settleGrace) {
		return FamilyNotSettledError{PGID: pgid}
	}
	return g.groupGone()
}

// waitSettled reports whether the main process exited and the pty was released within d.
//
// Example: if g.waitSettled(ctx, retireGrace) { ... }.
func (g *Generation) waitSettled(
	ctx context.Context,
	d time.Duration,
) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for _, ch := range []<-chan struct{}{g.exited, g.released} {
		select {
		case <-ch:
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
	return true
}

// groupGone checks that no process of the family's group remains; a member that released the pty but kept running
// (it may still write the journal) is killed and reported.
//
// Example: err := g.groupGone().
func (g *Generation) groupGone() error {
	pgid := g.cmd.Process.Pid
	alive, err := liveGroupMembers(pgid)
	if err != nil || alive == 0 {
		return err
	}
	if err := unix.Kill(-pgid, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	return FamilyNotSettledError{PGID: pgid}
}

// liveGroupMembers counts the processes of group pgid that can still run, from /proc: a killed member that its new
// parent has not reaped yet is a zombie, holds no files and writes nothing, so it does not count; kill(-pgid, 0)
// would still report it.
//
// Example: n, err := liveGroupMembers(4242).
func liveGroupMembers(pgid int) (int, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return 0, err
	}
	alive := 0
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		stat, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "stat"))
		if err != nil {
			// The process ended between the listing and the read.
			continue
		}
		state, group, ok := procStateAndGroup(string(stat))
		if ok && group == pgid && state != procZombie {
			alive++
		}
	}
	return alive, nil
}

// procStateAndGroup reads the state and process group from a /proc/<pid>/stat line, whose command field may hold
// spaces and parentheses: the fields after the last ')' are state, ppid, pgrp.
//
// Example: procStateAndGroup("42 (sh) S 1 42 ...") is ("S", 42, true).
func procStateAndGroup(stat string) (string, int, bool) {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return "", 0, false
	}
	fields := strings.Fields(stat[end+1:])
	if len(fields) < 3 {
		return "", 0, false
	}
	group, err := strconv.Atoi(fields[2])
	return fields[0], group, err == nil
}

// Close releases the pty master; call it after the generation settled.
//
// Example: defer g.Close().
func (g *Generation) Close() error {
	return g.PTY.Close()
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

// FamilyNotSettledError is a generation whose process group was still alive after it was killed.
//
// Example: FamilyNotSettledError{PGID: 4242}.
type FamilyNotSettledError struct {
	PGID int
}

// Error names the group.
//
// Example: "process group 4242 did not settle".
func (e FamilyNotSettledError) Error() string {
	return "process group " + strconv.Itoa(e.PGID) + " did not settle"
}
