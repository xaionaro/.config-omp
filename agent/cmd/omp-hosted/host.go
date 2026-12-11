package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/xaionaro-go/observability"
)

const (
	// sessionDirFlag is stock omp's session store flag; the host points it at the project's private hosted store.
	//
	// Example: --session-dir ~/.omp/agent/hosted-sessions/--home-u-proj--.
	sessionDirFlag = "--session-dir"

	// autoResumeKey is stock's effective setting for continuing the previous session on a plain launch.
	//
	// Example: `omp config get autoResume --json`.
	autoResumeKey = "autoResume"

	// continueFlag asks stock to select and continue the last session in the store.
	//
	// Example: `omp --continue --session-dir /path/to/hosted/store`.
	continueFlag = "--continue"

	// extensionFlag is stock omp's flag loading an extension file.
	//
	// Example: -e /run/user/1000/omp-hosted-1234/omp-hosted.ts.
	extensionFlag = "-e"

	// privateDirPerm is the mode of the host's runtime dir holding its extension file and control socket.
	//
	// Example: 0o700.
	privateDirPerm = 0o700
)

// Host runs one enrolled interactive session as successive stock omp generations on the outer terminal.
//
// Example: code, err := Host{Stock: stock, ResolveStock: resolveStock, Archive: archive, Args: args}.Run(ctx).
type Host struct {
	// Stock is the stock omp path; each cut selects and pins its current executable afresh.
	Stock string
	// ResolveStock, when set, re-resolves the stock entry with the launcher's checks at each selection.
	ResolveStock func() (string, error)
	// Scope is the private delegated cgroup every generation and placement attempt runs in its own leaf of.
	Scope *Scope
	// Archive is the session-archive binary that places journals.
	Archive string
	// Runtime are the user's runtime options a successor repeats, normalized by Enroll.
	Runtime []string
	// Args are the user's omp arguments for the first generation.
	Args []string
	// SessionDir is the project's private hosted session store.
	SessionDir string
}

// Run owns the terminal, starts the first generation with the user's arguments in the hosted store and keeps the
// session bounded until a generation exits on its own, whose status it returns; an ordinary exit is never
// restarted.
//
// Example: code, err := h.Run(ctx).
func (h Host) Run(ctx context.Context) (_ int, _err error) {
	// An external termination of the hosted launcher ends maintenance through Run's own retirement of the generation.
	ctx, cancel := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGHUP)
	defer cancel()
	if err := os.MkdirAll(h.SessionDir, privateDirPerm); err != nil {
		return 1, err
	}
	runtime, err := os.MkdirTemp(os.Getenv("XDG_RUNTIME_DIR"), "omp-hosted-*")
	if err != nil {
		return 1, err
	}
	defer func() { _err = errors.Join(_err, os.RemoveAll(runtime)) }()
	extension := filepath.Join(runtime, extensionFileName)
	if err := os.WriteFile(extension, extensionSource, privateFilePerm); err != nil {
		return 1, err
	}
	unmetDir, err := UnmetDir()
	if err != nil {
		return 1, err
	}
	control, err := ListenControl(ctx, filepath.Join(runtime, controlSocketName))
	if err != nil {
		return 1, err
	}
	defer control.Close()

	t, err := OwnTerminal(os.Stdin, os.Stdout)
	if err != nil {
		return 1, err
	}
	defer func() {
		if err := t.Restore(); err != nil {
			_err = errors.Join(_err, err)
		}
	}()
	observability.Go(ctx, t.PumpInput)
	observability.Go(ctx, t.RelayResize)

	m := Maintainer{Host: h, Term: t, Control: control, Extension: extension, UnmetDir: unmetDir}
	return m.Run(ctx)
}

// generationArgs returns the stock arguments of a generation: its own arguments, then the hosted store and the
// host's extension, which no user argument may displace. Stock's own effective settings stay in force.
//
// Example: h.generationArgs(ext, []string{"--restore", path}).
func (h Host) generationArgs(
	extension string,
	args []string,
) []string {
	return append(append([]string(nil), args...), sessionDirFlag, h.SessionDir, extensionFlag, extension)
}
