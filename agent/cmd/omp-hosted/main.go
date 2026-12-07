// Command omp-hosted runs interactive stock omp sessions so that their journals stay bounded without changing omp:
// the shell alias `omp='omp-hosted run'` enrolls a terminal session, which then runs as a sequence of stock omp
// generations on a pty the launcher owns, in a private per-project session store. Past 100 MiB the launcher waits
// for a quiet point, seals terminal input and stops the generation by signal, has `session-archive place` replace
// the stopped journal by a verified compaction (the original kept in ~/tmp/backup/omp-agent) and continues the same
// session on the same terminal; a busy session is cut only at 200 MiB, and a bound it cannot meet is reported as
// unmet. Every other invocation (print, RPC, subcommands, no terminal, explicit external stores) passes through to
// stock omp unchanged, without needing the archiver.
//
// Usage:
//
//	omp-hosted run [omp arguments...]
//	omp-hosted -h
//
// Build and install (after any change here or in the sibling modules ../go.work lists):
//
//	~/.omp/agent/cmd/install.sh
//
// Enroll (opt-in, per shell):
//
//	alias omp='omp-hosted run'
package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/facebookincubator/go-belt/tool/logger"
	logrusimpl "github.com/facebookincubator/go-belt/tool/logger/implementation/logrus"
)

const (
	// stockName is the stock omp binary looked up in PATH; the alias is a shell alias, so PATH holds the real one.
	//
	// Example: "/home/u/.local/bin/omp".
	stockName = "omp"

	// archiveName is the session-archive binary looked up in PATH.
	//
	// Example: "/home/u/.local/bin/session-archive".
	archiveName = "session-archive"

	// runCommand is the launcher's only subcommand.
	//
	// Example: omp-hosted run --model opus.
	runCommand = "run"

	// usageText is the launcher's own usage.
	//
	// Example: printed for -h and, on stderr, for a wrong command line.
	usageText = "usage: omp-hosted run [omp arguments...]\n" +
		"  runs an interactive omp session and keeps its journal bounded near 100 MiB at quiet points, reporting an " +
		"unmet bound when it cannot; other omp invocations pass through\n" +
		"  a maintenance restart signals the session at a settled point (or mid-turn at 200 MiB) and reopens it here; " +
		"worktrees the session created are kept, not offered for removal\n" +
		"known limits:\n" +
		"  - stock command words and aliases are matched against stock v19.4.8's command registry; a command or alias " +
		"a later release adds is hosted as a start, with --session-dir and -e appended, until the table is updated\n" +
		"  - `omp -- ...` runs stock unhosted, its journal not bounded\n" +
		"  - to run stock omp directly, bypassing this launcher: command omp ..."

	// exitUsage is the status of a wrong command line.
	//
	// Example: omp-hosted all -h exits 2.
	exitUsage = 2
)

// main runs the launcher and exits with its status.
//
// Example: omp-hosted run.
func main() {
	ctx := logger.CtxWithLogger(context.Background(), logrusimpl.Default().WithLevel(logger.LevelWarning))
	os.Exit(launch(ctx, os.Args[1:]))
}

// launch parses the launcher's command line: -h prints usage and succeeds; run hosts or passes through; anything
// else is a usage failure that never reaches stock omp.
//
// Example: os.Exit(launch(ctx, os.Args[1:])).
func launch(
	ctx context.Context,
	args []string,
) int {
	switch {
	case len(args) == 1 && (args[0] == "-h" || args[0] == "--help"):
		fmt.Println(usageText)
		return 0
	case len(args) == 0 || args[0] != runCommand:
		fmt.Fprintln(os.Stderr, usageText)
		return exitUsage
	}
	code, err := runOmp(ctx, args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "omp-hosted: "+err.Error())
	}
	return code
}

// runOmp resolves the stock binary and execs it in place with the arguments unchanged unless the invocation is an
// interactive session the launcher hosts by its closed grammar (Enroll): a pass-through never needs the archiver,
// and a hosted prerequisite that fails runs stock omp unhosted with a warning instead of failing the user's
// command.
//
// Example: code, err := runOmp(ctx, []string{"--model", "opus"}).
func runOmp(
	ctx context.Context,
	args []string,
) (int, error) {
	stock, err := resolveStock()
	if err != nil {
		return 1, err
	}
	plan := planLaunch(args, IsTerminal(os.Stdin, os.Stdout), os.Getenv,
		func() (string, string, error) { return hostedStore(ctx) })
	if !plan.Hosted {
		if plan.Report != "" {
			_, _ = fmt.Fprintf(os.Stderr, "omp-hosted: running omp unhosted, its journal is not bounded: %s\n", plan.Report)
		}
		return 1, syscall.Exec(stock, append([]string{stockName}, args...), os.Environ())
	}
	scope, err := AcquireScope(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "omp-hosted: hosting is unavailable, running omp unhosted; its journal is not bounded: %v\n", err)
		return 1, syscall.Exec(stock, append([]string{stockName}, args...), os.Environ())
	}
	h := Host{Stock: stock, ResolveStock: resolveStock, Scope: scope, Archive: plan.Archive, Runtime: plan.Enrollment.Runtime, Args: args, SessionDir: plan.SessionDir}
	return h.Run(ctx)
}

// launchPlan is how an invocation runs: hosted with its enrollment, archiver and store, or passed through, with
// Report naming why an interactive start is not hosted (empty for a silent pass-through).
//
// Example: launchPlan{Report: "unsupported argument --cwd"}.
type launchPlan struct {
	Hosted     bool
	Enrollment Enrollment
	Archive    string
	SessionDir string
	Report     string
}

// planLaunch decides how args run, consulting the archiver only for an invocation the grammar enrolls, and
// proving an explicitly selected journal to be a canonical regular file in the hosted project store.
//
// Example: plan := planLaunch(args, true, os.Getenv, store).
func planLaunch(
	args []string,
	terminal bool,
	getenv func(string) string,
	store func() (string, string, error),
) launchPlan {
	e, report, ok := Enroll(args, terminal, getenv)
	if !ok {
		return launchPlan{Report: report}
	}
	archive, sessionDir, err := store()
	if err != nil {
		return launchPlan{Report: err.Error()}
	}
	if e.SessionPath != "" && !journalIn(e.SessionPath, sessionDir) {
		return launchPlan{Report: "the selected session " + e.SessionPath + " is not in the hosted store " + sessionDir}
	}
	return launchPlan{Hosted: true, Enrollment: e, Archive: archive, SessionDir: sessionDir}
}

// journalIn reports whether path is a canonical (symlink-free) regular file in dir.
//
// Example: journalIn("/h/p/x.jsonl", "/h/p").
func journalIn(
	path string,
	dir string,
) bool {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != filepath.Clean(path) || !within(path, dir) {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

// hostedStore finds the archiver and asks it for the current project's hosted session dir.
//
// Example: archive, dir, err := hostedStore(ctx).
func hostedStore(ctx context.Context) (string, string, error) {
	archive, err := exec.LookPath(archiveName)
	if err != nil {
		return "", "", err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", "", err
	}
	out, err := exec.CommandContext(ctx, archive, "hosted-dir", "-cwd", cwd).Output()
	if err != nil {
		return "", "", err
	}
	return archive, strings.TrimSpace(string(out)), nil
}

// resolveStock returns the real stock omp from PATH, refusing the launcher itself (a PATH entry named omp that is
// this binary would recurse).
//
// Example: stock, err := resolveStock().
func resolveStock() (string, error) {
	path, err := exec.LookPath(stockName)
	if err != nil {
		return "", err
	}
	stock, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		return "", err
	}
	if stock == self {
		return "", StockIsLauncherError{Path: stock}
	}
	return stock, nil
}

// StockIsLauncherError is a PATH whose omp is the launcher itself.
//
// Example: StockIsLauncherError{Path: "/home/u/.local/bin/omp"}.
type StockIsLauncherError struct {
	Path string
}

// Error names the path.
//
// Example: `"/home/u/.local/bin/omp" is omp-hosted itself, not stock omp`.
func (e StockIsLauncherError) Error() string {
	return strconv.Quote(e.Path) + " is omp-hosted itself, not stock omp"
}
