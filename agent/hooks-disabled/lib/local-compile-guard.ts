// Keeps recognized C++ or unclassified compiler invocations on the remote routes.

/** The denial names the remote routes that replace a local compile. */
export const LOCAL_COMPILE_HATCH = "Use the project's configured remote build. Quiet distcc compiles can take many minutes; check the local build log and wait while there is no concrete failure. Keep distcc enabled. Do not retry locally or cancel on elapsed time alone. Do not SSH to or separately probe 192.168.0.131. See `~/.omp/agent/eci/hooks/gate-escape-hatches.md` for supported remote routes.";

const ASSIGNMENT = /^([A-Za-z_][A-Za-z0-9_]*)=(.*)$/s;

/** Reports whether a DISTCC_HOSTS value names only remote hosts. */
function remoteOnlyHosts(value: string | undefined): boolean {
	if (value === undefined) return false;
	const hosts = value.split(/\s+/).filter((h) => h !== "" && !h.startsWith("-") && !h.startsWith("--"));
	if (hosts.length === 0) return false;
	return hosts.every((h) => {
		const host = h.replace(/^@/, "").replace(/^[^@]*@/, "").replace(/[/:,].*$/, "").replace(/^\[|\]$/g, "");
		return host !== "" && host !== "localhost" && !host.startsWith("127.") && host !== "::1" && host !== "0.0.0.0";
	});
}

/** Reports whether env routes every compile through distcc to remote hosts only, with no local fallback. */
function remoteDistcc(env: Record<string, string>, niced: boolean, program: string): boolean {
	if (!niced || env.DISTCC_FALLBACK !== "0" || !remoteOnlyHosts(env.DISTCC_HOSTS)) return false;
	if (program === "distcc") return true;
	if (env.CCACHE_PREFIX === "distcc") return true;
	if (program === "ccache") return false; // A direct ccache launch does not use CC or CXX.
	const compilers = [env.CC, env.CXX].filter((v) => v !== undefined);
	return compilers.length > 0 && compilers.every((v) => /^(?:\S*\/)?distcc(?:\s|$)/.test(v.trim()));
}

/** Commands that run their remaining arguments as the real command. */
const WRAPPERS = ["env", "nice", "ionice", "timeout", "nohup", "time", "command", "exec", "sudo", "stdbuf", "chrt", "taskset", "setsid", "xargs", "prlimit", "systemd-run", "load-gate.sh"];

/** Wrapper options that take a separate value word. */
const WRAPPER_VALUE_OPTIONS: Record<string, string[]> = {
	env: ["-u", "--unset", "-C", "--chdir", "-S", "--split-string"],
	nice: ["-n", "--adjustment"],
	ionice: ["-c", "-n", "-p", "-P", "-u"],
	timeout: ["-s", "--signal", "-k", "--kill-after"],
	sudo: ["-u", "-g", "-C", "-D", "-h", "-p", "-r", "-t", "-U"],
	stdbuf: ["-i", "-o", "-e"],
	xargs: ["-a", "-d", "-E", "-I", "-L", "-n", "-P", "-s"],
	"systemd-run": ["-p", "--property", "-u", "--unit", "-E", "--setenv", "--slice", "-M", "--machine", "-H", "--host"],
};

/** Wrappers whose first non-option word is a value, not the command. */
const WRAPPER_LEADING_VALUES: Record<string, number> = { timeout: 1, chrt: 1, taskset: 1 };

const SHELLS = ["bash", "sh", "dash", "zsh", "ksh"];

/** Compiler driver names, optionally target-prefixed or version-suffixed. */
const COMPILERS = /^(?:[\w.]+-)*(gcc|g\+\+|cc|c\+\+|clang|clang\+\+|cc1|cc1plus)(?:-\d+(?:\.\d+)*)?$/;
const C_CAPABLE_COMPILERS = ["gcc", "cc", "clang", "cc1"];
const NATIVE_LANGUAGES = ["c", "c-header", "cpp-output", "assembler", "assembler-with-cpp"];
const NATIVE_INPUT = /\.(?:c|i|s|S|o|a|so(?:\.\d+)*)$/;
const COMPILER_VALUE_OPTIONS = [
	"-o", "-I", "-D", "-U", "-L", "-B", "-l", "-T", "-MF", "-MT", "-MQ", "-isystem",
	"-iquote", "-idirafter", "-iprefix", "-iwithprefix", "-iwithprefixbefore", "-include",
	"-imacros", "-isysroot", "--sysroot", "-target", "--target", "-arch", "-resource-dir",
	"-Xassembler", "-Xlinker", "-Xpreprocessor",
];
const OPAQUE_COMPILER_OPTIONS = /^(?:--config|--driver-mode|-specs|-fplugin)(?:=|$)/;
const BUILD_DRIVERS = ["make", "gmake", "ninja", "distcc", "ccache", "icecc", "samu"];

/** GCC and Clang can compile C++ under C-style driver names; classify each input, not the name. */
function nativeCompilerInputs(words: string[], start: number): boolean {
	let language: string | undefined;
	let input = false;
	let options = true;
	for (let i = start; i < words.length; i++) {
		const word = words[i];
		if (word.startsWith("@")) return false;
		if (options && word === "--") {
			options = false;
			continue;
		}
		if (options && word.startsWith("-") && word !== "-") {
			if (word === "-ObjC" || word === "-ObjC++" || word.startsWith("-Xclang") || OPAQUE_COMPILER_OPTIONS.test(word)) return false;
			if (word.startsWith("-x")) {
				language = word === "-x" ? words[++i] : word.slice(2);
				if (language === "none") language = undefined;
				else if (language === undefined || !NATIVE_LANGUAGES.includes(language)) return false;
			} else if (COMPILER_VALUE_OPTIONS.includes(word)) {
				if (++i === words.length || words[i].startsWith("@")) return false;
			}
			continue;
		}
		if (language === undefined && !NATIVE_INPUT.test(word)) return false;
		input = true;
	}
	return input;
}

/** Removes here-document bodies, which are data rather than commands. */
function withoutHereDocuments(command: string): string {
	const lines = command.split("\n");
	const kept: string[] = [];
	const pending: string[] = [];
	for (const line of lines) {
		if (pending.length > 0) {
			if (line.replace(/^\t+/, "") === pending[0]) pending.shift();
			continue;
		}
		kept.push(line);
		for (const match of line.matchAll(/<<-?\s*(['"]?)([A-Za-z_][\w.-]*)\1/g)) pending.push(match[2]);
	}
	return kept.join("\n");
}

type SourceSpan = readonly [start: number, end: number];
type CompileCommand = { words: string[]; spans?: SourceSpan[]; separator: string; projected?: true };
type BashRoleScope = {
	source: string;
	patterns: ReadonlyMap<number, number>;
	calls: readonly SourceSpan[];
	children: ReadonlyMap<number, { end: number; scope: BashRoleScope }>;
};

/** Private request/reply tag, disjoint from the normal callback object. */
export const BASH_ROLES_VERSION = "eci-bash-roles/1";

type CompileCandidate = { program: string; probe: boolean };

/** Splits a shell command into words per simple command; quotes are honored, expansions kept literal. */
function simpleCommands(command: string, track = false, offset = 0): CompileCommand[] {
	const commands: CompileCommand[] = [];
	let words: string[] = [];
	let spans: SourceSpan[] | undefined = track ? [] : undefined;
	let word = "";
	let inWord = false;
	let wordStart = 0;
	const endWord = (end: number) => {
		if (inWord) {
			words.push(word);
			spans?.push([offset + wordStart, offset + end]);
		}
		word = "";
		inWord = false;
	};
	const endCommand = (end: number, separator: string) => {
		endWord(end);
		if (words.length > 0) commands.push({ words, spans, separator });
		words = [];
		if (track) spans = [];
	};
	for (let i = 0; i < command.length; i++) {
		if (!inWord) wordStart = i;
		const c = command[i];
		if (c === "'") {
			const end = command.indexOf("'", i + 1);
			word += command.slice(i + 1, end < 0 ? command.length : end);
			inWord = true;
			i = end < 0 ? command.length : end;
		} else if (c === '"') {
			i++;
			while (i < command.length && command[i] !== '"') {
				if (command[i] === "\\" && i + 1 < command.length) i++;
				word += command[i];
				i++;
			}
			inWord = true;
		} else if (c === "\\" && i + 1 < command.length) {
			if (command[i + 1] !== "\n") {
				word += command[i + 1];
				inWord = true;
			}
			i++;
		} else if (c === ";" || c === "&" || c === "|" || c === "\n" || c === "(" || c === ")" || c === "`") {
			endCommand(i, c);
		} else if (c === "$" && command[i + 1] === "(") {
			endCommand(i, "$(");
			i++;
		} else if (c === " " || c === "\t") {
			endWord(i);
		} else if (c === "#" && !inWord) {
			const start = i;
			while (i < command.length && command[i] !== "\n") i++;
			endCommand(start, "#");
		} else {
			word += c;
			inWord = true;
		}
	}
	endCommand(command.length, "");
	return commands;
}

const SHELL_KEYWORDS = ["if", "then", "else", "elif", "while", "until", "do", "!", "{", "}"];

/** Returns the denied program of one simple command, or undefined. env holds the variables
 * exported before it; niced is whether an enclosing command already runs under nice.
 */
function deniedProgram(command: CompileCommand, depth: number, exported: Record<string, string>, outerNiced: boolean, caseStart: number, scope?: BashRoleScope): CompileCandidate | undefined {
	const { words, spans, separator } = command;
	const env = { ...exported };
	let niced = outerNiced;
	let i = 0;
	while (i < words.length) {
		const w = words[i];
		const assignment = ASSIGNMENT.exec(w);
		if (assignment) {
			env[assignment[1]] = assignment[2];
			i++;
			continue;
		}
		if (SHELL_KEYWORDS.includes(w) || /^\d*[<>]/.test(w)) {
			i += /^\d*[<>]+&?$/.test(w) ? 2 : 1;
			continue;
		}
		const name = w.slice(w.lastIndexOf("/") + 1);
		if (WRAPPERS.includes(name)) {
			if (name === "nice") niced = true;
			i++;
			let leading = WRAPPER_LEADING_VALUES[name] ?? 0;
			while (i < words.length) {
				const a = words[i];
				if (a === "--") {
					i++;
					break;
				}
				if (a.startsWith("-") && a !== "-") {
					i += WRAPPER_VALUE_OPTIONS[name]?.includes(a) ? 2 : 1;
					continue;
				}
				const wrapperAssignment = name === "env" ? ASSIGNMENT.exec(a) : null;
				if (wrapperAssignment) {
					env[wrapperAssignment[1]] = wrapperAssignment[2];
					i++;
					continue;
				}
				if (leading > 0) {
					leading--;
					i++;
					continue;
				}
				break;
			}
			continue;
		}
		if (SHELLS.includes(name)) {
			const flag = words.findIndex((a, k) => k > i && /^-[a-z]*c[a-z]*$/.test(a));
			if (depth >= 4) return undefined;
			const operand = spans?.[flag + 1];
			const child = operand === undefined ? undefined : scope?.children.get(operand[0]);
			const source = words[flag + 1];
			if (flag > 0 && source !== undefined) {
				const nested = child !== undefined && child.end === operand?.[1] && child.scope.source === source ? child.scope : undefined;
				return localCompileProgram(source, depth + 1, env, niced, nested);
			}
			return undefined;
		}
		let program: string | undefined;
		const compiler = COMPILERS.exec(name)?.[1];
		if (compiler !== undefined || BUILD_DRIVERS.includes(name)) program = name;
		else if (name === "cmake" && words.slice(i + 1).some((a) => a === "--build" || a === "--install")) program = "cmake --build";
		if (program === undefined || (compiler === undefined && remoteDistcc(env, niced, name))) return undefined;
		if (compiler !== undefined && C_CAPABLE_COMPILERS.includes(compiler) && nativeCompilerInputs(words, i + 1)) return undefined;
		const span = spans?.[i];
		if (words.length === 1 && span !== undefined && scope?.patterns.get(span[0]) === span[1]) return undefined;
		return { program, probe: caseStart >= 0 && span !== undefined && span[0] > caseStart && words.length === 1 && (separator === "|" || separator === ")") };
	}
	return undefined;
}

/** Merges legacy scanning with parsed calls hidden by shell syntax or quotes. */
function commandsInScope(command: string, scope: BashRoleScope | undefined, probe: boolean): CompileCommand[] {
	const commands = simpleCommands(command, scope !== undefined || probe);
	if (scope === undefined) return commands;
	const covered = new Set(commands.map((item) => item.spans![0][0]));
	for (const [start, end] of scope.calls) {
		if (covered.has(start)) continue;
		for (const projected of simpleCommands(command.slice(start, end), true, start)) {
			projected.projected = true;
			commands.push(projected);
		}
	}
	return commands.sort((a, b) => a.spans![0][0] - b.spans![0][0]);
}

function localCompileProgram(command: string, depth: number, inherited: Record<string, string>, niced: boolean, scope?: BashRoleScope): CompileCandidate | undefined {
	const exported = { ...inherited };
	// This is only a spawn filter. Only the parser can certify the role.
	const caseStart = command.search(/(?:^|[\s;(])case[\t ]/);
	for (const item of commandsInScope(command, scope, caseStart >= 0)) {
		const { words } = item;
		if (words[0] === "export") {
			// A projected call may execute in a substitution's environment.
			// Only the existing scan may establish exports for later commands.
			if (item.projected) continue;
			for (const word of words.slice(1)) {
				const assignment = ASSIGNMENT.exec(word);
				if (assignment) exported[assignment[1]] = assignment[2];
			}
			continue;
		}
		const candidate = deniedProgram(item, depth, exported, niced, caseStart, scope);
		if (candidate !== undefined) return candidate;
	}
	return undefined;
}

/** Baseline TypeScript decision; only a plausible passive case word merits parser work. */
export function localCompileCandidate(command: string): CompileCandidate | undefined {
	return localCompileProgram(withoutHereDocuments(command), 0, {}, false);
}

/** Formats both the baseline and refined TypeScript veto identically. */
export function localCompileReason(program: string): string {
	return `ECI_LOCAL_COMPILE_DENIED: \`${program}\` is a C++ compiler or a build not established as native C. ${LOCAL_COMPILE_HATCH}`;
}

/** Returns the denial reason for a recognized local compile not established as native C, or undefined. */
export function localCompileDenial(command: string): string | undefined {
	const candidate = localCompileCandidate(command);
	return candidate === undefined ? undefined : localCompileReason(candidate.program);
}

function exactRecord(value: unknown, keys: readonly string[]): value is Record<string, unknown> {
	return typeof value === "object" && value !== null && !Array.isArray(value) &&
		Object.keys(value).length === keys.length && keys.every((key) => Object.hasOwn(value, key));
}

/** Validates parser byte ranges and binds them to the exact corresponding JS source. */
function decodeScope(value: unknown, depth: number): BashRoleScope | undefined {
	if (!exactRecord(value, ["source", "patterns", "calls", "children"]) || typeof value.source !== "string" ||
		!Array.isArray(value.patterns) || !Array.isArray(value.calls) || !Array.isArray(value.children) || depth > 4) return undefined;
	const { source } = value;
	const boundaries = new Map<number, number>([[0, 0]]);
	let bytes = 0;
	let units = 0;
	for (const rune of source) {
		bytes += Buffer.byteLength(rune);
		units += rune.length;
		boundaries.set(bytes, units);
	}
	const decodeSpan = (span: unknown): SourceSpan | undefined => {
		if (!Array.isArray(span) || span.length !== 2 || !Number.isInteger(span[0]) || !Number.isInteger(span[1])) return undefined;
		const start = boundaries.get(span[0]);
		const end = boundaries.get(span[1]);
		return start !== undefined && end !== undefined && start < end ? [start, end] : undefined;
	};
	const patterns = new Map<number, number>();
	const calls: SourceSpan[] = [];
	const children = new Map<number, { end: number; scope: BashRoleScope }>();
	let previous = 0;
	for (const pattern of value.patterns) {
		const span = decodeSpan(pattern);
		if (!span || span[0] < previous) return undefined;
		patterns.set(span[0], span[1]);
		previous = span[1];
	}
	previous = -1;
	const operands = new Map<number, number>();
	for (const call of value.calls) {
		if (!exactRecord(call, ["span", "argv"]) || !Array.isArray(call.argv) || call.argv.length === 0) return undefined;
		const span = decodeSpan(call.span);
		if (!span || span[0] <= previous) return undefined;
		let wordEnd = span[0];
		for (const arg of call.argv) {
			const word = decodeSpan(arg);
			if (!word || word[0] < wordEnd || word[1] > span[1]) return undefined;
			operands.set(word[0], word[1]);
			wordEnd = word[1];
		}
		calls.push(span);
		previous = span[0];
	}
	previous = 0;
	for (const child of value.children) {
		if (!exactRecord(child, ["anchor", "scope"])) return undefined;
		const span = decodeSpan(child.anchor);
		if (!span || span[0] < previous || operands.get(span[0]) !== span[1]) return undefined;
		const scope = decodeScope(child.scope, depth + 1);
		if (!scope) return undefined;
		children.set(span[0], { end: span[1], scope });
		previous = span[1];
	}
	return { source, patterns, calls, children };
}

/** Retains the baseline veto unless a current, complete, source-bound role reply refines it. */
export function refineLocalCompile(command: string, baseline: CompileCandidate, reply: string): CompileCandidate | undefined {
	let parsed: unknown;
	try {
		parsed = JSON.parse(reply);
	} catch {
		return baseline;
	}
	if (!exactRecord(parsed, ["kind", "complete", "scope"]) || parsed.kind !== BASH_ROLES_VERSION || parsed.complete !== true) return baseline;
	const scope = decodeScope(parsed.scope, 0);
	if (!scope || scope.source !== command || withoutHereDocuments(command) !== command) return baseline;
	return localCompileProgram(command, 0, {}, false, scope);
}
