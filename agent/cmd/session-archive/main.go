// Command session-archive bounds the omp session store: it moves unused session groups and oversized transcripts
// from ~/.omp/agent/sessions to ~/tmp/backup/omp-agent, leaving a verified compacted replacement (<10 MiB) for an
// oversized transcript when omp resumes it identically, and preserving the blobs moved sessions reference. It never
// moves anything a live omp leases or any process holds open, and never deletes or overwrites session data.
//
// Subcommands:
//
//	unused  move session groups idle for -min-age (default 168h)
//	big     archive transcripts and shrink backups over 100 MiB
//	all     unused, then big, under one run lock (what the timer runs)
//
// Backup layout: a session path <agent-dir>/sessions/<rel> goes to <backup>/sessions/<rel>, a blob name N to
// <backup>/blobs/N; the tool's own temps live in <backup>/.session-archive-tmp/.
//
// # Runbook
//
// Build (rebuild after any change in this directory; the timer runs this binary):
//
//	cd ~/.omp/agent/cmd/session-archive && go build -o ~/.local/bin/session-archive .
//
// Install:
//
//	systemctl --user link ~/.omp/agent/cmd/session-archive/systemd/session-archive.{service,timer}
//	systemctl --user daemon-reload
//	systemctl --user enable --now session-archive.timer
//
// Logs (this host has no per-user journal file; the system journal holds user-unit output):
//
//	journalctl --user-unit=session-archive.service
//
// Restore, while no omp uses that session, never overwriting:
//   - a moved group: move each member from ~/tmp/backup/omp-agent/sessions/<rel> back to ~/.omp/agent/sessions/<rel>;
//   - a compacted transcript's original: move the replacement into the backup, then the original back;
//   - blobs: copy ~/tmp/backup/omp-agent/blobs/* into ~/.omp/agent/blobs/ without overwriting, keeping mtimes.
//
// Collision suffixes: under ~/tmp/backup/omp-agent/sessions/<rel>, a name <name>.<UTC yyyymmddThhmmssZ> is a later
// archived version of the same path. For a compacted transcript the unsuffixed file is the full original and the
// suffixed one its compacted replacement (moved later by unused): restore the unsuffixed original to <rel> and leave
// the replacement in the backup.
//
// Dependencies: ~/.local/bin/cleanup-tmp must exclude ~/tmp/backup (moves keep old atimes, so its hourly -newerat
// delete would remove every archive); blob preservation exists because `omp gc` sweeps blobs that nothing under the
// sessions root references.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
	logrusimpl "github.com/facebookincubator/go-belt/tool/logger/implementation/logrus"
)

const (
	// ompBinary is the omp CLI used for lease queries and resume verification; it is looked up in PATH.
	//
	// Example: "omp session lease --json -- <id>".
	ompBinary = "omp"

	// agentDirInHome is the default omp agent dir relative to the home directory.
	//
	// Example: "~/.omp/agent".
	agentDirInHome = ".omp/agent"

	// backupRootInHome is the default backup root relative to the home directory.
	//
	// Example: "~/tmp/backup/omp-agent".
	backupRootInHome = "tmp/backup/omp-agent"
)

// main runs the requested subcommand and exits non-zero on error.
//
// TODO: SIGTERM/SIGINT end the process without cancelling ctx; every publish is atomic and the stale sweep removes
// leftovers, so convert them with signal.NotifyContext only if stop latency starts to matter.
//
// Example: session-archive all -dry-run.
func main() {
	ctx := logger.CtxWithLogger(context.Background(), logrusimpl.Default().WithLevel(logger.LevelInfo))
	err := run(ctx, os.Args[1:])
	switch {
	case err == nil:
	case errors.Is(err, flag.ErrHelp):
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	default:
		logger.Errorf(ctx, "session-archive: %v", err)
		os.Exit(1)
	}
}

// subcommand is one of the tool's duties.
//
// Example: subcommandAll runs on the timer.
type subcommand int

const (
	// subcommandUnused moves idle session groups.
	//
	// Example: session-archive unused.
	subcommandUnused subcommand = iota
	// subcommandBig archives oversized transcripts.
	//
	// Example: session-archive big.
	subcommandBig
	// subcommandAll runs unused then big.
	//
	// Example: session-archive all.
	subcommandAll
)

// parseSubcommand maps a subcommand name to its value.
//
// Example: parseSubcommand("all") is subcommandAll.
func parseSubcommand(name string) (subcommand, error) {
	switch name {
	case "unused":
		return subcommandUnused, nil
	case "big":
		return subcommandBig, nil
	case "all":
		return subcommandAll, nil
	default:
		return 0, fmt.Errorf("unknown subcommand %q, want unused, big or all: %w", name, flag.ErrHelp)
	}
}

// run parses the subcommand and its flags, takes the run lock, sweeps stale temps and runs the subcommand; a held
// lock ends the run successfully.
//
// Example: err := run(ctx, []string{"all", "-dry-run"}).
func run(
	ctx context.Context,
	args []string,
) (_err error) {
	if len(args) < 1 {
		return fmt.Errorf("usage: session-archive {unused|big|all} [flags]: %w", flag.ErrHelp)
	}
	cmd, err := parseSubcommand(args[0])
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	fset := flag.NewFlagSet(args[0], flag.ContinueOnError)
	agentDir := fset.String("agent-dir", filepath.Join(home, agentDirInHome), "omp agent dir holding sessions/ and blobs/")
	backup := fset.String("backup", filepath.Join(home, backupRootInHome), "backup root mirroring the agent dir")
	dryRun := fset.Bool("dry-run", false, "log planned actions and change nothing")
	minAge := fset.Duration("min-age", defaultMinAge, "unused, all: minimum time since a group's newest modification")
	if err := fset.Parse(args[1:]); err != nil {
		return err
	}
	if fset.NArg() > 0 {
		return fmt.Errorf("unexpected arguments %v: %w", fset.Args(), flag.ErrHelp)
	}
	if *minAge <= 0 {
		return fmt.Errorf("-min-age must be positive, got %v", *minAge)
	}

	lock, err := AcquireRunLock(os.Getenv("XDG_RUNTIME_DIR"))
	switch {
	case err == nil:
	case errors.Is(err, errLockHeld):
		logger.Infof(ctx, "%v; exiting", err)
		return nil
	default:
		return err
	}
	// releaseLock frees the run lock and joins its error into the result.
	//
	// Example: deferred right after AcquireRunLock succeeds.
	defer func() {
		_err = errors.Join(_err, lock.Release())
	}()

	store, err := NewStore(*agentDir, *backup)
	if err != nil {
		return err
	}
	now := time.Now()
	a := Archiver{
		Store:    store,
		Live:     LiveCheck{Leases: OmpLeaseQuery{Binary: ompBinary}},
		Mover:    Mover{FS: osFileSystem{}, RunTime: now, Scratch: store.Scratch()},
		Verifier: OmpResumeVerifier{Binary: ompBinary, Scratch: store.Scratch()},
		Now:      now,
		DryRun:   *dryRun,
		BigLimit: bigLimit,
	}
	return a.Run(ctx, cmd, *minAge)
}

// Run sweeps stale own temps (non-dry runs only) and runs the subcommand's duty; sweep errors join the duty's and
// never stop it.
//
// Example: err := a.Run(ctx, subcommandAll, defaultMinAge).
func (a Archiver) Run(
	ctx context.Context,
	cmd subcommand,
	minAge time.Duration,
) error {
	var sweepErr error
	if !a.DryRun {
		sweepErr = a.SweepStale(ctx)
	}
	return errors.Join(sweepErr, a.runDuty(ctx, cmd, minAge))
}

// runDuty runs the subcommand's duty.
//
// Example: err := a.runDuty(ctx, subcommandAll, defaultMinAge).
func (a Archiver) runDuty(
	ctx context.Context,
	cmd subcommand,
	minAge time.Duration,
) error {
	switch cmd {
	case subcommandUnused:
		return a.Unused(ctx, minAge)
	case subcommandBig:
		return a.Big(ctx)
	case subcommandAll:
		return a.All(ctx, minAge)
	default:
		return fmt.Errorf("unknown subcommand %d", cmd)
	}
}
