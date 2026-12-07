package main

import (
	"context"
	"os"
	"path/filepath"

	"github.com/xaionaro-go/observability"
)

const (
	// sessionDirFlag is stock omp's session store flag; the host points it at the project's private hosted store.
	//
	// Example: --session-dir ~/.omp/agent/hosted-sessions/--home-u-proj--.
	sessionDirFlag = "--session-dir"

	// extensionFlag is stock omp's flag loading an extension file.
	//
	// Example: -e /run/user/1000/omp-hosted-1234/omp-hosted.ts.
	extensionFlag = "-e"

	// configFlag is stock omp's flag loading a config overlay for this run.
	//
	// Example: --config /run/user/1000/omp-hosted-1234/overlay.yml.
	configFlag = "--config"

	// overlayFileName is the enrolled generations' overlay in the runtime dir.
	//
	// Example: "/run/user/1000/omp-hosted-1234/overlay.yml".
	overlayFileName = "overlay.yml"

	// modeControlOverlay lets the host extension pause and resume the goal through stock's mode API, for hosted
	// generations only; the user's own config is never edited.
	//
	// Example: written to overlay.yml.
	modeControlOverlay = "extensionHandlers:\n  modeControl: true\n"

	// privateDirPerm is the mode of the host's runtime dir holding its extension file and control socket.
	//
	// Example: 0o700.
	privateDirPerm = 0o700
)

// Host runs one enrolled interactive session as successive stock omp generations on the outer terminal.
//
// Example: code, err := Host{Stock: stock, Archive: archive, CLI: cli, Args: args, SessionDir: dir}.Run(ctx).
type Host struct {
	// Stock is the resolved stock omp binary every generation and the verifier run.
	Stock string
	// Archive is the session-archive binary that places journals.
	Archive string
	CLI     StockCLI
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
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := os.MkdirAll(h.SessionDir, privateDirPerm); err != nil {
		return 1, err
	}
	runtime, err := os.MkdirTemp(os.Getenv("XDG_RUNTIME_DIR"), "omp-hosted-*")
	if err != nil {
		return 1, err
	}
	defer func() {
		if err := os.RemoveAll(runtime); err != nil && _err == nil {
			_err = err
		}
	}()
	extension := filepath.Join(runtime, extensionFileName)
	if err := os.WriteFile(extension, extensionSource, privateFilePerm); err != nil {
		return 1, err
	}
	overlay := filepath.Join(runtime, overlayFileName)
	if err := os.WriteFile(overlay, []byte(modeControlOverlay), privateFilePerm); err != nil {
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
	defer t.Restore()
	observability.Go(ctx, t.PumpInput)
	observability.Go(ctx, t.RelayResize)

	m := Maintainer{Host: h, Term: t, Control: control, Extension: extension, Overlay: overlay, UnmetDir: unmetDir}
	return m.Run(ctx)
}

// generationArgs returns the stock arguments of a generation: its own arguments, then the hosted store, the host's
// extension and the enrolled-only config overlay, which no user argument may displace.
//
// Example: h.generationArgs(ext, overlay, []string{"--restore", path}).
func (h Host) generationArgs(
	extension string,
	overlay string,
	args []string,
) []string {
	return append(append([]string(nil), args...),
		sessionDirFlag, h.SessionDir, extensionFlag, extension, configFlag, overlay)
}
