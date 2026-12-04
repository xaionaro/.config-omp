// Run with a private ECI_BASH_ROLES_TEST_HOME provisioned with the validator and verified test binaries.
import { expect, test } from "bun:test";
import { createHash } from "node:crypto";
import { copyFileSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import type { ExtensionAPI } from "@oh-my-pi/pi-coding-agent";
import eciBashGate from "../pre/eci-bash-gate.ts";

const testHome = process.env.ECI_BASH_ROLES_TEST_HOME;
const home = testHome ?? "";
const bin = join(home, ".omp/agent/eci/bin/eci-command-plan");
const validator = join(home, ".omp/agent/eci/hooks/validate-bash.sh");
const launcher = join(home, "record-hook.sh");
const calls = join(home, "calls.jsonl");
const normal = join(home, "normal.json");
const mode = join(home, "mode");
const tag = "eci-bash-roles/1";

test.skipIf(!testHome)("refines only passive parser roles before the original callback", async () => {
 const previous = { HOME: process.env.HOME, ECI_BASH: process.env.ECI_BASH };
 process.env.HOME = home;
 process.env.ECI_BASH = launcher;
 try {
  writeFileSync(launcher, `#!/bin/bash\nset -eu\nroot="\${0%/*}"\nif [[ \${2:-} == --bash-roles-v1 ]]; then
 printf 'role\\n' >>"$root/calls.jsonl"
 case $(/bin/cat "$root/mode") in
  empty) exit 0;;
  allow) printf '%s' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow"}}'; exit 0;;
  invalid) printf '{'; exit 0;;
  truncated) printf '%s' '{"kind":"${tag}","scope":'; exit 0;;
  version) printf '%s' '{"kind":"eci-bash-roles/2"}'; exit 0;;
  partial) printf '%s' '{"kind":"${tag}","complete":false}'; exit 0;;
  missing-scope) printf '%s' '{"kind":"${tag}","complete":true}'; exit 0;;
  unavailable) exit 2;;
 esac
else
 printf 'normal\\n' >>"$root/calls.jsonl"
 /bin/cat >"$root/normal.json"
 case $(/bin/cat "$root/mode") in
  invalid-native) printf '{'; exit 0;;
  unavailable-native) exit 2;;
 esac
 exec /bin/bash "$@" <"$root/normal.json"
fi
exec /bin/bash "$@"
`, { mode: 0o700 });
  let callback: ((event: unknown, ctx: unknown) => Promise<unknown>) | undefined;
  eciBashGate({ on(_name: string, handler: typeof callback) { callback = handler; }, registerTool() {}, zod: { object: () => ({}) } } as unknown as ExtensionAPI);
  const ctx = { cwd: home, sessionManager: { getSessionId: () => "role-test", getSessionFile: () => undefined } };
  const inspect = async (command: string, fault = "") => {
   writeFileSync(calls, "");
   writeFileSync(normal, "");
   writeFileSync(mode, fault);
   const start = performance.now();
   const verdict = await callback!({ toolName: "bash", input: { command, cwd: home } }, ctx);
   const processes = readFileSync(calls, "utf8").trim().split("\n").filter(Boolean);
   console.log(`hook ${processes.join("+") || "TS only"}: ${Math.round(performance.now()-start)} ms`);
   if (processes.includes("normal")) expect(JSON.parse(readFileSync(normal, "utf8"))).toMatchObject({ cwd: home, session_id: "role-test", tool_name: "Bash", tool_input: { command } });
   return { verdict, processes };
  };
  const passive = "printf 'λ\\n'; /bin/bash -euo pipefail -c 'case x in x|c'c1') :;; esac'";
  expect(await inspect(passive)).toEqual({ verdict: undefined, processes: ["role", "normal"] });
  const exact = readFileSync(join(home, "e14.json"), "utf8");
  const e14 = await inspect(JSON.parse(exact));
  expect(e14.processes).toEqual(["role", "normal"]);
  expect(JSON.stringify(e14.verdict) ?? "").not.toContain("ECI_LOCAL_COMPILE_DENIED");
  console.log("e14 native verdict:", e14.verdict ?? "allow");
  for (const [command, denial] of [
   ["case x in x|cc1) :;; esac; g++ a.cc", "g++"],
   ["case x in cc1|cc1plus) nice -n 19 ninja;; esac", "ninja"],
   ['case "$(cc1 a.cc)" in x|cc1) :;; esac', "cc1"],
   ['case x in x|cc1|"$(g++ a.cc)") :;; esac', "g++"],
   ["case x in x|cc1) :;; esac; DISTCC_FALLBACK=1 DISTCC_HOSTS=192.168.0.131 CC='distcc clang' nice make", "make"],
  ]) {
   const result = await inspect(command);
   expect(result.processes).not.toContain("normal");
   expect(result.verdict).toMatchObject({ block: true, reason: expect.stringContaining("`"+denial+"`") });
  }
  expect(await inspect("case x in x|cc1) gcc -c a.c;; esac; DISTCC_FALLBACK=0 DISTCC_HOSTS=192.168.0.131 CC='distcc clang' nice make")).toEqual({ verdict: undefined, processes: ["role", "normal"] });
  const actual = await inspect("time cc1 a.cc; case x in cc1) :;; esac");
  expect(actual.processes).toEqual([]);
  expect(actual.verdict).toMatchObject({ block: true, reason: expect.stringContaining("`cc1`") });
  expect(await inspect("printf ok")).toEqual({ verdict: undefined, processes: ["normal"] });
  for (const fault of ["empty", "allow", "invalid", "truncated", "version", "partial", "missing-scope", "unavailable"]) {
   const result = await inspect(passive, fault);
   expect(result.processes).toEqual(["role"]);
   expect(result.verdict).toMatchObject({ block: true, reason: expect.stringContaining("`cc1`") });
  }
  for (const fault of ["invalid-native", "unavailable-native"]) {
   const result = await inspect(passive, fault);
   expect(result.processes).toEqual(["role", "normal"]);
   expect(result.verdict).toMatchObject({ block: true, reason: expect.stringContaining(fault === "invalid-native" ? "invalid-json" : "exit 2") });
  }
  const denied = await inspect("rm -rf /");
  expect(denied.processes).toEqual(["normal"]);
  expect(denied.verdict).toMatchObject({ block: true, reason: expect.stringContaining("ECI_BROAD_DESTRUCTIVE_DENIED") });
  const candidate = readFileSync(validator);
  try {
   copyFileSync(join(home, "old-validator.sh"), validator);
   expect(await inspect(passive)).toMatchObject({ verdict: { block: true }, processes: ["role"] });
  } finally { writeFileSync(validator, candidate); }
  const installPrivate = (image: Uint8Array) => {
   writeFileSync(bin, image);
   writeFileSync(bin + ".sha256", `${createHash("sha256").update(image).digest("hex")}  eci-command-plan\n`);
  };
  const candidateImage = readFileSync(bin);
  try {
   installPrivate(readFileSync(join(home, "old-planner")));
   expect(await inspect(passive)).toMatchObject({ verdict: { block: true }, processes: ["role"] });
  } finally { installPrivate(candidateImage); }
 } finally {
  for (const [key, value] of Object.entries(previous)) {
   if (value === undefined) delete process.env[key]; else process.env[key] = value;
  }
 }
}, 10_000);
