// Command session-archive bounds the omp session store: it moves unused session groups and oversized session files
// from ~/.omp/agent/sessions to ~/tmp/backup/omp-agent, leaving a verified compacted replacement (<10 MiB) for an
// oversized transcript when omp resumes it identically, and preserving the blobs moved sessions reference. It never
// moves anything a live omp leases or any process holds open, and never deletes or overwrites session data.
//
// Subcommands:
//
//	unused  move session groups idle for -min-age (default 168h)
//	big     archive every session file over 100 MiB: a transcript is replaced by a verified compaction when omp
//	        resumes it identically; every other file is moved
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
//   - blobs: copy ~/tmp/backup/omp-agent/blobs/* into ~/.omp/agent/blobs/ without overwriting, keeping mtimes;
//   - a moved file that is not a transcript leaves no replacement: move it back to <rel>. The change journal
//     <stem>/changes.jsonl is append-only, and omp starts a new one at the old path on the session's next edit,
//     each new process's first record of a path carrying its base; so the archived versions and any current file
//     are consecutive segments in this order: the unsuffixed name, each suffix in timestamp order, then the live
//     file. To restore the whole journal, concatenate them in that order into <rel>. The journal's gzip edit blobs
//     stay in <stem>/blobs/ and move with the session.
//
// Collision suffixes: under ~/tmp/backup/omp-agent/sessions/<rel>, the unsuffixed name is the oldest archived
// version of that path and each <name>.<UTC yyyymmddThhmmssZ> a later one, in timestamp order. To resume a
// transcript, restore its newest archived version (the latest suffix, else the unsuffixed name), compacted or not:
// a compacted replacement resumes to the same state as its original. Earlier full-size versions hold the
// pre-compaction history. For the change journal, see its restore bullet above.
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
	"strconv"
	"strings"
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
	switch line, isUsage := usageLine(err); {
	case err == nil:
	case isUsage:
		if line != "" {
			fmt.Fprintln(os.Stderr, line)
		}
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
	// subcommandBig archives every oversized session file: a transcript by verified compaction when possible, every
	// other file by a move.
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
		return 0, UsageError{Problem: unknownSubcommandProblem, Name: name}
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
		return UsageError{Problem: missingSubcommandProblem}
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
		return UsageError{Problem: flagsProblem, Err: err}
	}
	if fset.NArg() > 0 {
		return UsageError{Problem: extraArgumentsProblem, Args: fset.Args()}
	}

	lock, err := AcquireRunLock(os.Getenv("XDG_RUNTIME_DIR"))
	switch {
	case err == nil:
	case errors.As(err, &LockHeldError{}):
		logger.Infof(ctx, "%v; exiting", err)
		return nil
	default:
		return err
	}
	defer closeJoin(&_err, lock)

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
		MinAge:   *minAge,
		BigLimit: bigLimit,
		Now:      now,
		DryRun:   *dryRun,
	}
	return a.Run(ctx, cmd)
}

// Run sweeps stale own temps (non-dry runs only) and runs the subcommand's duty; sweep errors join the duty's and
// never stop it.
//
// Example: err := a.Run(ctx, subcommandAll).
func (a Archiver) Run(
	ctx context.Context,
	cmd subcommand,
) error {
	if err := a.Validate(); err != nil {
		return err
	}
	var sweepErr error
	if !a.DryRun {
		sweepErr = a.SweepStale(ctx)
	}
	return errors.Join(sweepErr, a.runDuty(ctx, cmd))
}

// runDuty runs the subcommand's duty.
//
// Example: err := a.runDuty(ctx, subcommandAll).
func (a Archiver) runDuty(
	ctx context.Context,
	cmd subcommand,
) error {
	switch cmd {
	case subcommandUnused:
		return a.Unused(ctx)
	case subcommandBig:
		return a.Big(ctx)
	case subcommandAll:
		return a.All(ctx)
	default:
		return UnknownValueError{Kind: subcommandEnum, Value: int(cmd)}
	}
}

// UsageProblem names how the command line is wrong.
//
// Example: unknownSubcommandProblem.
type UsageProblem int

const (
	// missingSubcommandProblem is a command line without a subcommand.
	//
	// Example: UsageError{Problem: missingSubcommandProblem}.
	missingSubcommandProblem UsageProblem = iota
	// unknownSubcommandProblem is subcommand Name, which is not unused, big or all.
	//
	// Example: UsageError{Problem: unknownSubcommandProblem, Name: "gc"}.
	unknownSubcommandProblem
	// extraArgumentsProblem is positional Args after the flags.
	//
	// Example: UsageError{Problem: extraArgumentsProblem, Args: []string{"x"}}.
	extraArgumentsProblem
	// flagsProblem is the flag package rejecting the flags or answering -h; Err is its error.
	//
	// Example: UsageError{Problem: flagsProblem, Err: flag.ErrHelp}.
	flagsProblem
)

// UsageError is a wrong command line: Problem names it, Name and Args carry the offending input, Err the flag
// package's error for flagsProblem. main reports it with exit status 2.
//
// Example: UsageError{Problem: unknownSubcommandProblem, Name: "gc"}.
type UsageError struct {
	Problem UsageProblem
	Name    string
	Args    []string
	Err     error
}

// Error names the problem and the input.
//
// Example: `unknown subcommand "gc", want unused, big or all`.
func (e UsageError) Error() string {
	switch e.Problem {
	case missingSubcommandProblem:
		return "usage: session-archive {unused|big|all} [flags]"
	case unknownSubcommandProblem:
		return "unknown subcommand " + strconv.Quote(e.Name) + ", want unused, big or all"
	case extraArgumentsProblem:
		return "unexpected arguments [" + strings.Join(e.Args, " ") + "]"
	case flagsProblem:
		if e.Err == nil {
			return "invalid flags"
		}
		return e.Err.Error()
	default:
		return "UsageProblem(" + strconv.Itoa(int(e.Problem)) + ")"
	}
}

// Unwrap returns the flag package's error for flagsProblem, nil otherwise.
//
// Example: errors.Is(UsageError{Problem: flagsProblem, Err: flag.ErrHelp}, flag.ErrHelp) is true.
func (e UsageError) Unwrap() error {
	return e.Err
}

// usageLine reports whether err is a UsageError and returns the line main prints for it: "" for flagsProblem,
// because the flag package has already printed its error, or for -h only the usage text.
//
// Example: line, isUsage := usageLine(err); isUsage means exit status 2.
func usageLine(err error) (string, bool) {
	var usageErr UsageError
	if !errors.As(err, &usageErr) {
		return "", false
	}
	if usageErr.Problem == flagsProblem {
		return "", true
	}
	return usageErr.Error(), true
}
