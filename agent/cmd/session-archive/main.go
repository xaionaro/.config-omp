// Command session-archive bounds the omp session stores: it moves unused session groups and oversized session files
// from ~/.omp/agent/sessions and ~/.omp/agent/hosted-sessions to ~/tmp/backup/omp-agent, leaving a verified
// compacted replacement (<10 MiB) for an oversized transcript when omp resumes it identically, and preserving the
// blobs moved sessions reference. It never moves anything a live omp leases or any process holds open, and never
// deletes or overwrites session data.
//
// Subcommands:
//
//	unused      move session groups idle for -min-age (default 168h)
//	big         archive every session file over 100 MiB: a transcript is replaced by a verified compaction when omp
//	            resumes it identically; every other file is moved
//	all         unused, then big, under one run lock (what the timer runs)
//	place       bound one stopped hosted journal (-path) in place for omp-hosted; prints a JSON PlaceResult and exits
//	            0 placed, 3 not compactable (original kept), 4 conflict, 1 failure (its line says whether the
//	            original was already replaced)
//	hosted-dir  print the private session dir omp-hosted gives omp for project dir -cwd
//	adopt       move one stopped stock session (-path, its main transcript in ~/.omp/agent/sessions; -cwd, its
//	            project dir as pwd prints it) with its whole group into the hosted store, after hard-linking every file into the
//	            backup; prints the hosted journal for `omp-hosted run --resume`
//	restart     archive one stopped stock session (-path, -cwd as for adopt) as a verified complete group under
//	            <backup>/restarts, then publish a fresh hosted session linked to that archive and seeded with the
//	            reviewed handoff (-handoff, or its latest /handoff compaction); the original is left in place, and
//	            prints the `omp-hosted run --resume` command for the successor
//
// Backup layout: a session path <agent-dir>/<root>/<rel> (root sessions or hosted-sessions) goes to
// <backup>/<root>/<rel>, a blob name N to <backup>/blobs/N; the tool's own temps live in
// <backup>/.session-archive-tmp/.
//
// # Runbook
//
// Build and install (after any change here or in the sibling modules ../go.work lists; the timer runs this binary):
//
//	~/.omp/agent/cmd/install.sh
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
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
	logrusimpl "github.com/facebookincubator/go-belt/tool/logger/implementation/logrus"
	"omp.local/stockbuild"
	"omp.local/unmetrecord"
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

	// defaultPlaceLockWait is how long `place` waits for a running archive run before failing.
	//
	// Example: -lock-wait 30s.
	defaultPlaceLockWait = 30 * time.Second
)

// main runs the requested subcommand and exits non-zero on error.
//
// TODO: SIGTERM/SIGINT end the process without cancelling ctx; every publish is atomic and the stale sweep removes
// leftovers, so convert them with signal.NotifyContext only if stop latency starts to matter.
//
// Example: session-archive all -dry-run.
func main() {
	ctx := logger.CtxWithLogger(context.Background(), logrusimpl.Default().WithLevel(logger.LevelInfo))
	err := run(ctx, os.Args[1:], os.Stdout)
	var outcome PlaceOutcomeError
	switch line, isUsage := usageLine(err); {
	case err == nil:
	case isUsage:
		if line != "" {
			fmt.Fprintln(os.Stderr, line)
		}
		os.Exit(2)
	case errors.As(err, &outcome):
		os.Exit(outcome.Outcome.ExitCode())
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
	// subcommandPlace bounds one stopped hosted journal in place.
	//
	// Example: session-archive place -path /a/hosted-sessions/--p--/x.jsonl -omp /usr/bin/omp.
	subcommandPlace
	// subcommandHostedDir prints a project's hosted session dir.
	//
	// Example: session-archive hosted-dir -cwd /home/u/proj.
	subcommandHostedDir
	// subcommandAdopt moves one stopped stock session into the hosted store.
	//
	// Example: session-archive adopt -path ~/.omp/agent/sessions/--p--/x.jsonl -cwd /home/u/p.
	subcommandAdopt
	// subcommandRestart archives one stopped stock session and publishes a fresh hosted successor seeded with its
	// handoff, leaving the original in place.
	//
	// Example: session-archive restart -path ~/.omp/agent/sessions/--p--/x.jsonl -cwd /home/u/p -handoff h.md.
	subcommandRestart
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
	case "place":
		return subcommandPlace, nil
	case "hosted-dir":
		return subcommandHostedDir, nil
	case "adopt":
		return subcommandAdopt, nil
	case "restart":
		return subcommandRestart, nil
	default:
		return 0, UsageError{Problem: unknownSubcommandProblem, Name: name}
	}
}

// run parses the subcommand and its flags and runs it: unused, big and all take the run lock (a held lock ends the
// run successfully), sweep stale temps and run their duty; place and hosted-dir write their result to out.
//
// Example: err := run(ctx, []string{"all", "-dry-run"}, os.Stdout).
func run(
	ctx context.Context,
	args []string,
	out io.Writer,
) error {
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
	roots := storeFlags{
		AgentDir: fset.String("agent-dir", filepath.Join(home, agentDirInHome), "omp agent dir holding sessions/ and blobs/"),
		Backup:   fset.String("backup", filepath.Join(home, backupRootInHome), "backup root mirroring the agent dir"),
	}
	switch cmd {
	case subcommandPlace:
		f := placeFlags{
			Path:    fset.String("path", "", "the stopped hosted journal to bound"),
			Expect:  fset.String("expect", "", "the stopped version dev:ino:size:mtime-ns; place acts only on it"),
			Session: fset.String("session", "", "the stopped session's ID; place acts only on its transcript"),
			Omp:     fset.String("omp", ompBinary, "the stock path the verifier's resumes show as argv[0]"),
			OmpFD: fset.Int("omp-fd", 0,
				"an inherited descriptor of the cut's pinned stock executable; both resumes exec exactly it"),
			OmpWitness: fset.String("omp-witness", "",
				"the selecting parent's dev:ino:size:mtime-ns witness of the -omp-fd executable"),
			LockWait: fset.Duration("lock-wait", defaultPlaceLockWait, "how long to wait for a running archive run"),
		}
		if err := parseFlags(fset, args[1:]); err != nil {
			return err
		}
		expect, ok := ParseStoppedVersion(*f.Expect)
		if *f.Path == "" || !ok || *f.Session == "" {
			return UsageError{Problem: missingFlagProblem, Name: "path, -expect and -session"}
		}
		if *f.OmpFD < stockbuild.AnchoredFD {
			return UsageError{Problem: missingFlagProblem, Name: "omp-fd"}
		}
		build, err := stockbuild.Adopt(os.NewFile(uintptr(*f.OmpFD), *f.Omp), *f.Omp, *f.OmpWitness)
		if err != nil {
			return err
		}
		return runPlace(ctx, roots, f, expect, build, out)
	case subcommandHostedDir:
		cwd := fset.String("cwd", "", "the project dir omp runs in")
		if err := parseFlags(fset, args[1:]); err != nil {
			return err
		}
		if *cwd == "" {
			return UsageError{Problem: missingFlagProblem, Name: "cwd"}
		}
		store, err := NewStore(*roots.AgentDir, *roots.Backup)
		if err != nil {
			return err
		}
		if _, err := store.HostedRoot(); err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, store.HostedProjectDir(*cwd))
		return err
	case subcommandAdopt:
		path := fset.String("path", "", "the stopped stock session's main transcript")
		cwd := fset.String("cwd", "", "the project dir as `pwd` prints it where omp-hosted will run (must resolve to the header cwd)")
		dryRun := fset.Bool("dry-run", false, "check and print the hosted path; change nothing")
		lockWait := fset.Duration("lock-wait", defaultPlaceLockWait, "how long to wait for a running archive run")
		if err := parseFlags(fset, args[1:]); err != nil {
			return err
		}
		if *path == "" || *cwd == "" {
			return UsageError{Problem: missingFlagProblem, Name: "path and -cwd"}
		}
		return runAdopt(ctx, roots, *path, *cwd, *dryRun, *lockWait, out)
	case subcommandRestart:
		req := RestartRequest{}
		fset.StringVar(&req.Path, "path", "", "the stopped stock session's main transcript")
		fset.StringVar(&req.Cwd, "cwd", "", "the project dir as `pwd` prints it where omp-hosted will run (must resolve to the header cwd)")
		fset.StringVar(&req.HandoffFile, "handoff", "", "the reviewed handoff to seed; default: the session's latest /handoff compaction")
		fset.StringVar(&req.Stock, "omp", ompBinary, "the stock omp that writes the seeded successor")
		lockWait := fset.Duration("lock-wait", defaultPlaceLockWait, "how long to wait for a running archive run")
		if err := parseFlags(fset, args[1:]); err != nil {
			return err
		}
		if req.Path == "" || req.Cwd == "" {
			return UsageError{Problem: missingFlagProblem, Name: "path and -cwd"}
		}
		return runRestart(ctx, roots, req, *lockWait, out)
	default:
		dryRun := fset.Bool("dry-run", false, "log planned actions and change nothing")
		minAge := fset.Duration("min-age", defaultMinAge, "unused, all: minimum time since a group's newest modification")
		if err := parseFlags(fset, args[1:]); err != nil {
			return err
		}
		return runArchiveDuty(ctx, cmd, roots, *dryRun, *minAge)
	}
}

// storeFlags are the root flags every subcommand takes.
//
// Example: NewStore(*f.AgentDir, *f.Backup).
type storeFlags struct {
	AgentDir *string
	Backup   *string
}

// placeFlags are the flags of `place`.
//
// Example: *f.Path is the journal to bound.
type placeFlags struct {
	Path   *string
	Expect *string
	// Session is the stopped session's ID.
	Session *string
	Omp     *string
	// OmpFD is the inherited descriptor of the cut's pinned stock executable.
	OmpFD *int
	// OmpWitness is the selecting parent's witness of the OmpFD executable.
	OmpWitness *string
	LockWait   *time.Duration
}

// ParseStoppedVersion reads a stopped version written as dev:ino:size:mtime-ns; ok is false for any other text.
//
// Example: v, ok := ParseStoppedVersion("2049:1234:157286400:1765000000000000000").
func ParseStoppedVersion(text string) (StoppedVersion, bool) {
	parts := strings.Split(text, ":")
	if len(parts) != 4 {
		return StoppedVersion{}, false
	}
	dev, errDev := strconv.ParseUint(parts[0], 10, 64)
	ino, errIno := strconv.ParseUint(parts[1], 10, 64)
	size, errSize := strconv.ParseInt(parts[2], 10, 64)
	mod, errMod := strconv.ParseInt(parts[3], 10, 64)
	if err := errors.Join(errDev, errIno, errSize, errMod); err != nil {
		return StoppedVersion{}, false
	}
	return StoppedVersion{Dev: dev, Ino: ino, Size: size, ModNs: mod}, true
}

// parseFlags parses args into fset and refuses positional arguments.
//
// Example: if err := parseFlags(fset, args[1:]); err != nil { return err }.
func parseFlags(
	fset *flag.FlagSet,
	args []string,
) error {
	if err := fset.Parse(args); err != nil {
		return UsageError{Problem: flagsProblem, Err: err}
	}
	if fset.NArg() > 0 {
		return UsageError{Problem: extraArgumentsProblem, Args: fset.Args()}
	}
	return nil
}

// newArchiver builds the production Archiver over store, with omp the binary for lease queries and resumes.
//
// Example: a := newArchiver(store, "omp", false, defaultMinAge).
func newArchiver(
	store Store,
	omp string,
	dryRun bool,
	minAge time.Duration,
) Archiver {
	now := time.Now()
	return Archiver{
		Store:    store,
		Live:     LiveCheck{Leases: OmpLeaseQuery{Binary: omp}},
		Mover:    Mover{FS: osFileSystem{}, RunTime: now, Scratch: store.Scratch()},
		Verifier: OmpResumeVerifier{Binary: omp, Scratch: store.Scratch()},
		MinAge:   minAge,
		BigLimit: bigLimit,
		Now:      now,
		DryRun:   dryRun,
	}
}

// runArchiveDuty takes the run lock and runs unused, big or all; a held lock ends the run successfully, since the
// next timer run repeats the duty.
//
// Example: err := runArchiveDuty(ctx, subcommandAll, roots, false, defaultMinAge).
func runArchiveDuty(
	ctx context.Context,
	cmd subcommand,
	roots storeFlags,
	dryRun bool,
	minAge time.Duration,
) (_err error) {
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

	store, err := NewStore(*roots.AgentDir, *roots.Backup)
	if err != nil {
		return err
	}
	unmetDir, err := unmetrecord.Dir()
	if err != nil {
		return err
	}
	a := newArchiver(store, ompBinary, dryRun, minAge)
	a.UnmetDir = unmetDir
	return a.Run(ctx, cmd)
}

// runPlace waits a bounded time for the run lock (contention is a failure: the launcher waits on this result),
// places the stopped version expect of the journal and writes its PlaceResult as one JSON line to out; an outcome
// other than placed is a PlaceOutcomeError after the line is written. An operational failure still writes its line,
// with outcome failed and whether the original was already replaced (published), before the error.
//
// Example: err := runPlace(ctx, roots, f, expect, build, os.Stdout).
func runPlace(
	ctx context.Context,
	roots storeFlags,
	f placeFlags,
	expect StoppedVersion,
	build *stockbuild.Binding,
	out io.Writer,
) (_err error) {
	defer closeJoin(&_err, build)
	lock, err := AcquireRunLockWait(ctx, os.Getenv("XDG_RUNTIME_DIR"), *f.LockWait)
	if err != nil {
		return err
	}
	defer closeJoin(&_err, lock)

	store, err := NewStore(*roots.AgentDir, *roots.Backup)
	if err != nil {
		return err
	}
	a := newArchiver(store, *f.Omp, false, defaultMinAge)
	a.Live = LiveCheck{Leases: OmpLeaseQuery{Binary: build.Path, Build: build}}
	a.Stock = build
	a.Verifier = OmpResumeVerifier{Binary: build.Path, Build: build, Scratch: store.Scratch()}
	res, placeErr := a.Place(ctx, *f.Path, expect, SessionID(*f.Session))
	line, err := json.Marshal(res)
	if err != nil {
		return errors.Join(placeErr, err)
	}
	if _, err := fmt.Fprintln(out, string(line)); err != nil {
		return errors.Join(placeErr, err)
	}
	if placeErr != nil {
		return placeErr
	}
	if res.Outcome != placePlaced {
		return PlaceOutcomeError{Outcome: res.Outcome}
	}
	return nil
}

// PlaceOutcomeError is a placement that ended without placing; main exits with the outcome's ExitCode.
//
// Example: PlaceOutcomeError{Outcome: placeConflict}.
type PlaceOutcomeError struct {
	Outcome PlaceOutcome
}

// Error names the outcome.
//
// Example: "placement ended: conflict".
func (e PlaceOutcomeError) Error() string {
	return "placement ended: " + placeOutcomeNames[e.Outcome]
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
	unsupported := make([]error, 0, len(a.Store.Unsupported))
	for _, e := range a.Store.Unsupported {
		unsupported = append(unsupported, e)
	}
	// The duty still runs for the supported roots; an unsupported one is reported, never counted as kept bounded.
	return errors.Join(sweepErr, a.runDuty(ctx, cmd), errors.Join(unsupported...))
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
	// unknownSubcommandProblem is subcommand Name, which names no subcommand.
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
	// missingFlagProblem is required flag Name left empty.
	//
	// Example: UsageError{Problem: missingFlagProblem, Name: "cwd"}.
	missingFlagProblem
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
// Example: `unknown subcommand "gc", want unused, big, all, place, hosted-dir, adopt or restart`.
func (e UsageError) Error() string {
	switch e.Problem {
	case missingSubcommandProblem:
		return "usage: session-archive {unused|big|all|place|hosted-dir|adopt|restart} [flags]"
	case unknownSubcommandProblem:
		return "unknown subcommand " + strconv.Quote(e.Name) + ", want unused, big, all, place, hosted-dir, adopt or restart"
	case extraArgumentsProblem:
		return "unexpected arguments [" + strings.Join(e.Args, " ") + "]"
	case missingFlagProblem:
		return "-" + e.Name + " is required"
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
