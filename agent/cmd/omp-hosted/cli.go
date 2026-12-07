package main

import (
	"path/filepath"
	"regexp"
	"strings"
)

// The launcher never guesses stock omp's command line: it reads the flag and command tables from the installed
// build's own `omp --help` on every launch, so daily `omp update`s that add flags or commands keep classifying
// correctly. Only the launcher's own policy (which flags mean "not an interactive hosted session", which flags a
// successor must not repeat) is fixed here.

const (
	// helpFlagsHeading starts the flag table of `omp --help`.
	//
	// Example: "FLAGS".
	helpFlagsHeading = "FLAGS"

	// helpCommandsHeading starts the command table of `omp --help`.
	//
	// Example: "COMMANDS".
	helpCommandsHeading = "COMMANDS"

	// flagValueSeparator joins a long flag and its value in one argument.
	//
	// Example: "--model=opus".
	flagValueSeparator = "="
)

// helpFlagLine matches one flag row of `omp --help`: an optional short alias, the long flag, and "=<value>" when it
// takes a value.
//
// Example: "  -r, --resume=<value>   Resume a session" gives ("-r", "--resume", "=<value>").
var helpFlagLine = regexp.MustCompile(`^\s+(?:(-[A-Za-z]), )?(--[A-Za-z0-9][A-Za-z0-9-]*)(=<[^>]+>)?\s`)

// helpCommandLine matches one command row of `omp --help`.
//
// Example: "  update         Check for and install updates" gives "update".
var helpCommandLine = regexp.MustCompile(`^  ([a-z][a-z0-9-]*)\s{2,}\S`)

// passthroughFlags are stock flags whose presence means the invocation is not an interactive session the launcher
// may host: another output mode, an informational exit, no saved session, an explicit external store, or no
// extensions (the launcher's extension is its only view into the session).
//
// Example: "omp -p hi" passes through unchanged.
var passthroughFlags = map[string]struct{}{
	"-p": {}, "--print": {}, "--mode": {}, "-h": {}, "--help": {}, "-v": {}, "--version": {}, "--export": {},
	"--alias": {}, "--no-session": {}, "--session-dir": {}, "--no-tools": {},
}

// sessionPathFlags select an existing session by id or path; a path outside the hosted store is an explicit
// external store and passes through.
//
// Example: "--resume /s/p/x.jsonl".
var sessionPathFlags = map[string]struct{}{
	"-r": {}, "--resume": {}, "--restore": {},
}

// oneShotFlags only shape how a fresh process starts or picks its session; a successor that restores the same
// journal must not repeat them.
//
// Example: "--goal" would start another goal.
var oneShotFlags = map[string]struct{}{
	"--goal": {}, "-c": {}, "--continue": {}, "-r": {}, "--resume": {}, "--restore": {}, "--session-id": {},
	"--plan-yolo": {}, "--from-claude": {}, "--from-codex": {},
}

// FlagSpec is what the launcher needs to know about one stock flag.
//
// Example: FlagSpec{TakesValue: true} for --model.
type FlagSpec struct {
	TakesValue bool
}

// StockCLI is the command line of the installed stock omp build, as its `omp --help` describes it.
//
// Example: cli, err := ParseStockHelp(help); cli.Classify(os.Args[2:], true, dir).
type StockCLI struct {
	// Flags maps every long flag and short alias to its spec.
	Flags map[string]FlagSpec
	// Commands are the subcommand names.
	Commands map[string]struct{}
}

// ParseStockHelp reads the flag and command tables from the text of `omp --help`; a text without a flag table is a
// HelpFormatError, since classification would silently misread every value-taking flag.
//
// Example: cli, err := ParseStockHelp(string(out)).
func ParseStockHelp(help string) (StockCLI, error) {
	cli := StockCLI{Flags: map[string]FlagSpec{}, Commands: map[string]struct{}{}}
	section := ""
	for _, line := range strings.Split(help, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == helpFlagsHeading || trimmed == helpCommandsHeading:
			section = trimmed
			continue
		case trimmed == "" && section == helpCommandsHeading:
			section = ""
			continue
		case line != "" && line[0] != ' ':
			section = ""
			continue
		}
		cli.addRow(section, line)
	}
	if len(cli.Flags) == 0 {
		return StockCLI{}, HelpFormatError{Missing: helpFlagsHeading}
	}
	return cli, nil
}

// addRow records one table row of section.
//
// Example: cli.addRow("FLAGS", "  -p, --print   Non-interactive mode").
func (c StockCLI) addRow(
	section string,
	line string,
) {
	switch section {
	case helpFlagsHeading:
		m := helpFlagLine.FindStringSubmatch(line)
		if m == nil {
			return
		}
		spec := FlagSpec{TakesValue: m[3] != ""}
		c.Flags[m[2]] = spec
		if m[1] != "" {
			c.Flags[m[1]] = spec
		}
	case helpCommandsHeading:
		if m := helpCommandLine.FindStringSubmatch(line); m != nil {
			c.Commands[m[1]] = struct{}{}
		}
	}
}

// LaunchKind is how the launcher runs one invocation.
//
// Example: LaunchHosted for a bare interactive `omp`.
type LaunchKind int

const (
	// LaunchHosted runs stock omp as a hosted generation on the launcher's pty.
	//
	// Example: `omp --model opus "fix it"` in a terminal.
	LaunchHosted LaunchKind = iota
	// LaunchPassthrough execs stock omp with the arguments, streams and status unchanged.
	//
	// Example: `omp -p hi`, `omp update`, or any run without a terminal.
	LaunchPassthrough
)

// cliArg is one parsed stock argument: a flag with its value, or a positional.
//
// Example: cliArg{Name: "--model", Value: "opus", Raw: []string{"--model", "opus"}}.
type cliArg struct {
	// Name is the flag name; empty for a positional.
	Name  string
	Value string
	// Raw are the argument words this arg occupied, as given.
	Raw []string
}

// parse splits args into flags (with their values, per the flag table) and positionals; an unknown flag is taken
// as Boolean, as stock's extension-aware reparse decides the rest.
//
// Example: c.parse([]string{"--model", "opus", "hi"}) is [--model=opus, hi].
func (c StockCLI) parse(args []string) []cliArg {
	var out []cliArg
	for i := 0; i < len(args); i++ {
		word := args[i]
		if !strings.HasPrefix(word, "-") || word == "-" {
			out = append(out, cliArg{Value: word, Raw: []string{word}})
			continue
		}
		name, value, inline := strings.Cut(word, flagValueSeparator)
		arg := cliArg{Name: name, Value: value, Raw: []string{word}}
		if !inline && c.Flags[name].TakesValue && i+1 < len(args) {
			i++
			arg.Value = args[i]
			arg.Raw = append(arg.Raw, args[i])
		}
		out = append(out, arg)
	}
	return out
}

// Classify decides whether the launcher hosts this invocation: only a terminal session the launcher can serve
// through its private store and extension is hosted; every other form passes through unchanged.
//
// Example: cli.Classify([]string{"-p", "hi"}, true, dir) is LaunchPassthrough.
func (c StockCLI) Classify(
	args []string,
	terminal bool,
	hostedDir string,
) LaunchKind {
	if !terminal {
		return LaunchPassthrough
	}
	sawPositional := false
	for _, a := range c.parse(args) {
		switch {
		case a.Name == "" && !sawPositional:
			sawPositional = true
			if _, command := c.Commands[a.Value]; command {
				return LaunchPassthrough
			}
		case a.Name == "":
		case isListed(passthroughFlags, a.Name):
			return LaunchPassthrough
		case isListed(sessionPathFlags, a.Name) && strings.Contains(a.Value, "/") && !within(a.Value, hostedDir):
			return LaunchPassthrough
		}
	}
	return LaunchHosted
}

// SuccessorArgs returns the runtime options of args that a successor generation keeps: every flag except the
// one-shot startup and session-selection flags, with its value; no positional prompt or @file.
//
// Example: cli.SuccessorArgs([]string{"--model", "opus", "fix it"}) is ["--model", "opus"].
func (c StockCLI) SuccessorArgs(args []string) []string {
	var out []string
	for _, a := range c.parse(args) {
		if a.Name == "" || isListed(oneShotFlags, a.Name) {
			continue
		}
		out = append(out, a.Raw...)
	}
	return out
}

// isListed reports whether name is in set.
//
// Example: isListed(passthroughFlags, "-p") is true.
func isListed(
	set map[string]struct{},
	name string,
) bool {
	_, ok := set[name]
	return ok
}

// within reports whether path lies in dir after cleaning both.
//
// Example: within("/h/p/x.jsonl", "/h/p") is true.
func within(
	path string,
	dir string,
) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// HelpFormatError is an `omp --help` text without the table the launcher needs: Missing names its heading.
//
// Example: HelpFormatError{Missing: "FLAGS"}.
type HelpFormatError struct {
	Missing string
}

// Error names the missing table.
//
// Example: "omp --help has no FLAGS table".
func (e HelpFormatError) Error() string {
	return "omp --help has no " + e.Missing + " table"
}
