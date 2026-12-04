// omp PreToolUse gate for `bash` → validate-bash.sh.
import type { ExtensionAPI } from "@oh-my-pi/pi-coding-agent";
import { join } from "node:path";
import { BASH_GATE_DEADLINE_SEC, basePayload, bashGateRepairable, bashGateUnavailable, bashHostCwd, bashPreToolVerdict, eciHome, identityFor, resolveHookBash, runEciHook } from "../lib/eci-hook-runner.ts";
import { registerBashGateRepair } from "../lib/eci-bash-repair.ts";
import { BASH_ROLES_VERSION, localCompileCandidate, localCompileReason, refineLocalCompile } from "../lib/local-compile-guard.ts";

const SCRIPT = "validate-bash.sh";
const REPAIR_COMMAND = ": eci-bash-gate-repair";
const ROLE_SELECTOR = "--bash-roles-v1";
const ROLE_OUTPUT_LIMIT = 256 << 10;

/** Quotes one fixed path for the shell, including paths containing apostrophes. */
function shellQuote(value: string): string {
	return `'${value.replaceAll("'", "'\\''")}'`;
}

export default function eciBashGate(pi: ExtensionAPI): void {
	pi.on("tool_call", async (event, ctx) => {
		try {
			if (event.toolName !== "bash") return undefined;
			const input = event.input as { command?: unknown; cwd?: unknown };
			const command = typeof input.command === "string" ? input.command : "";
			const deadline = performance.now() + BASH_GATE_DEADLINE_SEC * 1000;
			const baseline = localCompileCandidate(command);
			if (baseline !== undefined && !baseline.probe) return { block: true, reason: localCompileReason(baseline.program) };
			const cwd = bashHostCwd(input.cwd, command, ctx.cwd);
			const id = { ...identityFor(ctx, { useHostAgentKind: true }), sessionId: ctx.sessionManager.getSessionId() };
			const home = eciHome();
			const root = join(home, ".omp", "agent", "eci");
			const hooks = join(root, "hooks");
			const remaining = () => (deadline - performance.now()) / 1000;
			if (baseline !== undefined) {
				const deny = (detail?: string) => ({
					block: true as const,
					reason: localCompileReason(baseline.program) + (detail === undefined ? "" : ` Bash role check unavailable: ${detail}.`),
				});
				const roleBudget = remaining();
				if (roleBudget <= 0) return deny("deadline");
				const role = await runEciHook(join(hooks, SCRIPT), [BASH_ROLES_VERSION, command], id, roleBudget, {
					cleanup: "owned-group",
					args: [ROLE_SELECTOR],
					maxOutputBytes: ROLE_OUTPUT_LIMIT,
				});
				const outcome = role.outcome;
				if (outcome.kind !== "ran") return deny(outcome.kind);
				if (outcome.cleanup !== "graceful") return deny(`${outcome.cleanup} cleanup`);
				if (outcome.stop.kind !== "exit") return deny(outcome.stop.kind);
				if (outcome.stop.code !== 0) return deny(`exit ${outcome.stop.code}`);
				if (role.outputTruncated) return deny("truncated output");
				const candidate = refineLocalCompile(command, baseline, role.stdout);
				if (candidate !== undefined) return { block: true, reason: localCompileReason(candidate.program) };
			}
			const nativeBudget = remaining();
			if (nativeBudget <= 0) return bashGateUnavailable("deadline");
			const run = await runEciHook(join(hooks, SCRIPT),
				{ ...basePayload(id, "PreToolUse"), ...(cwd === undefined ? { cwd: undefined, cwd_unknown: true } : { cwd }), tool_name: "Bash", tool_input: { command } },
				id,
				nativeBudget,
				{ cleanup: "owned-group" },
			);
			if (command.trim() === REPAIR_COMMAND && bashGateRepairable(run)) {
				const bash = resolveHookBash();
				if ("bash" in bash) {
					return { input: {
						command: `HOME=${shellQuote(home)} ${shellQuote(bash.bash)} ${shellQuote(join(hooks, "build-native-binaries.sh"))} --gate-repair`,
						cwd: hooks,
						timeout: 600,
					} };
				}
			}
			return bashPreToolVerdict(run);
		} catch {
			return bashGateUnavailable("adapter");
		}
	});
	try {
		registerBashGateRepair(pi);
	} catch {
		console.error("ECI Bash gate repair tool registration failed; Bash gate remains active.");
	}
}
