// Command omp-hosted runs interactive stock omp sessions so that their journals stay bounded without changing omp:
// the shell alias `omp='omp-hosted run'` enrolls a terminal session, which then runs as a sequence of stock omp
// generations on a pty the launcher owns, in a private per-project session store. When the journal grows past
// 100 MiB the launcher stops the generation at a safe point, has `session-archive place` replace the journal by a
// verified compaction (the original kept in ~/tmp/backup/omp-agent), and restores the same session on the same
// terminal with stock `omp --restore`. Every other invocation (print, RPC, subcommands, no terminal, explicit
// external stores) passes through to stock omp unchanged.
//
// Usage:
//
//	omp-hosted run [omp arguments...]
//	omp-hosted -h
//
// Build (rebuild after any change in this directory):
//
//	cd ~/.omp/agent/cmd/omp-hosted && go build -o ~/.local/bin/omp-hosted .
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
		"  runs an interactive omp session with its journal kept below 100 MiB; other omp invocations pass through"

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

// runOmp resolves the stock binary and its command line, then hosts the invocation or execs stock omp in place
// with the arguments unchanged.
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
	help, err := exec.CommandContext(ctx, stock, "--help").Output()
	if err != nil {
		return 1, StockHelpError{Binary: stock, Err: err}
	}
	cli, err := ParseStockHelp(string(help))
	if err != nil {
		return 1, err
	}
	archive, err := exec.LookPath(archiveName)
	if err != nil {
		return 1, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return 1, err
	}
	out, err := exec.CommandContext(ctx, archive, "hosted-dir", "-cwd", cwd).Output()
	if err != nil {
		return 1, err
	}
	sessionDir := strings.TrimSpace(string(out))
	if cli.Classify(args, IsTerminal(os.Stdin, os.Stdout), sessionDir) == LaunchPassthrough {
		return 1, syscall.Exec(stock, append([]string{stockName}, args...), os.Environ())
	}
	h := Host{Stock: stock, Archive: archive, CLI: cli, Args: args, SessionDir: sessionDir}
	return h.Run(ctx)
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

// StockHelpError is a failure to read the stock command line from `omp --help`.
//
// Example: StockHelpError{Binary: "/usr/bin/omp", Err: err}.
type StockHelpError struct {
	Binary string
	Err    error
}

// Error names the binary and the cause.
//
// Example: `reading "/usr/bin/omp" --help: exit status 1`.
func (e StockHelpError) Error() string {
	return "reading " + strconv.Quote(e.Binary) + " --help: " + e.Err.Error()
}

// Unwrap returns the cause.
//
// Example: errors.As(err, &exitErr).
func (e StockHelpError) Unwrap() error {
	return e.Err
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
