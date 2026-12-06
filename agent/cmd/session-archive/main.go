// Command session-archive bounds the omp session store: it moves unused session groups and oversized transcripts
// from ~/.omp/agent/sessions to ~/tmp/backup/omp-sessions, leaving a verified compacted replacement (<10 MiB) for an
// oversized transcript when omp resumes it identically. It never moves anything a live omp leases or any process
// holds open, and never deletes or overwrites session data.
//
// Subcommands:
//
//	unused  move session groups idle for -min-age (default 168h)
//	big     archive transcripts and shrink backups over 100 MiB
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

	// sessionsRootInHome is the default omp sessions root relative to the home directory.
	//
	// Example: "~/.omp/agent/sessions".
	sessionsRootInHome = ".omp/agent/sessions"

	// backupRootInHome is the default backup root relative to the home directory.
	//
	// Example: "~/tmp/backup/omp-sessions".
	backupRootInHome = "tmp/backup/omp-sessions"
)

// main runs the requested subcommand and exits non-zero on error.
//
// Example: session-archive unused -dry-run.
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

// run parses the subcommand and its flags, takes the run lock and runs the subcommand; a held lock ends the run
// successfully.
//
// Example: err := run(ctx, []string{"big", "-dry-run"}).
func run(
	ctx context.Context,
	args []string,
) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: session-archive {unused|big} [flags]: %w", flag.ErrHelp)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	fset := flag.NewFlagSet(args[0], flag.ContinueOnError)
	root := fset.String("root", filepath.Join(home, sessionsRootInHome), "omp sessions root")
	backup := fset.String("backup", filepath.Join(home, backupRootInHome), "backup root mirroring -root")
	dryRun := fset.Bool("dry-run", false, "print planned actions and change nothing")
	var minAge *time.Duration
	switch args[0] {
	case "unused":
		minAge = fset.Duration("min-age", defaultMinAge, "minimum time since the newest modification in a session group")
	case "big":
	default:
		return fmt.Errorf("unknown subcommand %q: %w", args[0], flag.ErrHelp)
	}
	if err := fset.Parse(args[1:]); err != nil {
		return err
	}
	if fset.NArg() > 0 {
		return fmt.Errorf("unexpected arguments %v: %w", fset.Args(), flag.ErrHelp)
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
	defer lock.Release()

	store, err := NewStore(*root, *backup)
	if err != nil {
		return err
	}
	now := time.Now()
	a := Archiver{
		Store:    store,
		Live:     LiveCheck{Leases: OmpLeaseQuery{Binary: ompBinary}},
		Mover:    Mover{RunTime: now},
		Verifier: OmpResumeVerifier{Binary: ompBinary, ScratchParent: store.Backup},
		Now:      now,
		DryRun:   *dryRun,
		Out:      os.Stdout,
	}
	switch args[0] {
	case "unused":
		if *minAge <= 0 {
			return fmt.Errorf("-min-age must be positive, got %v", *minAge)
		}
		return a.Unused(ctx, *minAge)
	default:
		return a.Big(ctx)
	}
}
