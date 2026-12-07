package main

import (
	"path/filepath"
	"strings"
)

// Enrollment is a closed grammar decided before anything else runs: only a terminal start made of the runtime
// options below, at most one session-selecting one-shot, and a positional prompt (or @file) is hosted. Every other
// word (an unknown or variable-arity flag, `--`, a stock subcommand, a profile or explicit store) passes through to
// stock unchanged without any hosted prerequisite. The grammar is fixed here rather than read from `omp --help`, so
// an invocation stock would parse differently is never enrolled by a guess.

// flagValueSeparator joins a long flag and its value in one argument.
//
// Example: "--model=opus".
const flagValueSeparator = "="

// valueOptions are the runtime options with exactly one nonempty value that a hosted session keeps across
// generations.
//
// Example: --model opus.
var valueOptions = map[string]struct{}{
	"--model": {}, "--provider": {}, "--thinking": {}, "--config": {},
}

// booleanOptions are the runtime options without a value that a hosted session keeps across generations.
//
// Example: --no-lsp.
var booleanOptions = map[string]struct{}{
	"--no-lsp": {}, "--hide-thinking": {},
}

// stockCommands are stock v19.4.8's registered top-level commands and aliases (packages/coding-agent/src/
// cli-commands.ts, `commands`), without `launch`; a first positional naming one runs that command, never a
// session, behind any leading flags, as stock's resolveCliArgv dispatches it.
//
// Example: omp wt list.
var stockCommands = map[string]struct{}{
	"__complete": {}, "acp": {}, "agents": {}, "anonymize": {}, "auth": {}, "auth-broker": {}, "auth-gateway": {},
	"bash": {}, "bench": {}, "browser-relay": {}, "cleanse": {}, "clip": {}, "collab": {}, "commit": {},
	"completions": {}, "compress": {}, "config": {}, "debug": {}, "dry-balance": {}, "find": {}, "gallery": {},
	"gc": {}, "git": {}, "grep": {}, "grievances": {}, "if-bench": {}, "images": {}, "img": {}, "install": {},
	"join": {}, "login": {}, "models": {}, "mv": {}, "play": {}, "plugin": {}, "plugins": {}, "predict": {},
	"ps": {}, "q": {}, "read": {}, "render": {}, "say": {}, "search": {}, "secrets": {}, "session": {}, "setup": {},
	"sh": {}, "share": {}, "shell": {}, "size-bench": {}, "skill": {}, "skills": {}, "ssh": {}, "stats": {},
	"stream": {}, "tiny-models": {}, "token": {}, "toks": {}, "ttsr": {}, "update": {}, "usage": {},
	"web-search": {}, "wm-bench": {}, "worktree": {}, "wt": {}, "zsh": {},
}

// launchCommand is stock's explicit session command; a hosted start may begin with it.
//
// Example: omp --model opus launch wt list sends "wt list" as the prompt.
const launchCommand = "launch"

// helpCommand is stock's informational `help` spelling, passed through like --help.
//
// Example: omp help.
const helpCommand = "help"

// reservedWords are stock's management verbs that are not commands (cli-commands.ts, RESERVED_TOP_LEVEL_WORDS);
// stock refuses them with a hint when reservedTopLevelWord holds.
//
// Example: omp marketplace.
var reservedWords = map[string]struct{}{
	"extensions": {}, "list": {}, "remove": {}, "uninstall": {}, "marketplace": {}, "discover": {}, "upgrade": {},
	"enable": {}, "disable": {},
}

// marketplaceActions are the second words that make `marketplace` a refused management call
// (cli-commands.ts, MARKETPLACE_SUBCOMMANDS).
//
// Example: omp marketplace add x.
var marketplaceActions = map[string]struct{}{"add": {}, "remove": {}, "rm": {}, "update": {}, "list": {}}

// reservedTopLevelWord is stock's reservedTopLevelWordMessage predicate: a reserved verb as the very first argument
// alone, `marketplace` with a marketplace action, or a later non-flag argument holding `@` (a plugin id); a
// genuine prompt beginning with such a word (`list all my files`) is not reserved.
//
// Example: reservedTopLevelWord([]string{"uninstall", "foo@bar"}) is true.
func reservedTopLevelWord(args []string) bool {
	first := args[0]
	if _, ok := reservedWords[first]; !ok {
		return false
	}
	if len(args) == 1 {
		return true
	}
	if _, ok := marketplaceActions[args[1]]; ok && first == "marketplace" {
		return true
	}
	for _, arg := range args[1:] {
		if !strings.HasPrefix(arg, "-") && strings.Contains(arg, "@") {
			return true
		}
	}
	return false
}

// excludingEnv are environment variables that select a profile or an explicit store: their presence passes the
// invocation through.
//
// Example: OMP_PROFILE=work.
var excludingEnv = []string{"OMP_PROFILE", "PI_PROFILE", "PI_CODING_AGENT_SESSION_DIR", "PI_CODING_AGENT_DIR"}

// Enrollment is an invocation the launcher may host: its runtime options, normalized for successors, and the
// session it selects, if any.
//
// Example: Enrollment{Runtime: []string{"--model=opus"}, SessionPath: "/h/p/x.jsonl"}.
type Enrollment struct {
	// Runtime are the kept runtime options as `--name=value` or `--name` words.
	Runtime []string
	// SessionPath is the absolute journal an explicit --resume/-r/--restore selects; it must prove to lie in the
	// hosted project store before hosting.
	SessionPath string
}

// silentOptions are stock's non-interactive or informational options: they pass through without a report.
//
// Example: omp -p hi.
var silentOptions = map[string]struct{}{
	"-p": {}, "--print": {}, "--mode": {}, "-h": {}, "--help": {}, "-v": {}, "--version": {}, "--export": {},
}

// Enroll parses args by the closed grammar; ok is false for anything to pass through, with report naming why an
// interactive start is not hosted (empty for a non-terminal launch, a stock subcommand or a non-interactive mode).
// getenv reads the environment.
//
// Example: e, report, ok := Enroll([]string{"--model", "opus", "fix it"}, true, os.Getenv).
func Enroll(
	args []string,
	terminal bool,
	getenv func(string) string,
) (Enrollment, string, bool) {
	if !terminal {
		return Enrollment{}, "", false
	}
	for _, name := range excludingEnv {
		if getenv(name) != "" {
			return Enrollment{}, name + " is set", false
		}
	}
	if len(args) > 0 && (args[0] == helpCommand || reservedTopLevelWord(args)) {
		return Enrollment{}, "", false
	}
	var e Enrollment
	oneShot, positional := false, false
	for i := 0; i < len(args); i++ {
		word := args[i]
		if !strings.HasPrefix(word, "-") {
			if !positional {
				if _, command := stockCommands[word]; command {
					return Enrollment{}, "", false
				}
				if word == launchCommand {
					// stock's explicit launch: every later word is the prompt, even a command name.
					positional = true
					continue
				}
			}
			positional = true
			continue
		}
		name, value, inline := strings.Cut(word, flagValueSeparator)
		_, isValue := valueOptions[name]
		_, isBoolean := booleanOptions[name]
		_, isSilent := silentOptions[name]
		switch {
		case isSilent:
			return Enrollment{}, "", false
		case isBoolean && !inline:
			e.Runtime = append(e.Runtime, name)
		case isValue, name == "--goal", name == "--resume", name == "-r", name == "--restore":
			if !inline {
				if i+1 >= len(args) {
					return Enrollment{}, name + " without a value", false
				}
				i++
				value = args[i]
			}
			if value == "" || strings.HasPrefix(value, "-") {
				return Enrollment{}, name + " without a value", false
			}
			if isValue {
				e.Runtime = append(e.Runtime, name+flagValueSeparator+value)
				continue
			}
			if oneShot {
				return Enrollment{}, "more than one session-selecting option", false
			}
			oneShot = true
			if name != "--goal" {
				if !filepath.IsAbs(value) {
					return Enrollment{}, name + " needs an absolute journal path in the hosted store", false
				}
				e.SessionPath = value
			}
		case (name == "-c" || name == "--continue") && !inline:
			if oneShot {
				return Enrollment{}, "more than one session-selecting option", false
			}
			oneShot = true
		default:
			return Enrollment{}, "unsupported argument " + name, false
		}
	}
	return e, "", true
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
