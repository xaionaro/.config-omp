// C4 component check of the hosted extension over its real control socket (no stock, no provider).
// Usage: node --experimental-strip-types c4.mjs <scenario>; exits nonzero when the scenario's expectation fails.
// Standard positive fixture: the startup snapshot is active goal g at stopped leaf p; stock's native startup pause
// (goal_updated active→paused, counters unchanged) writes q directly on p; the one-use arm names successor 2.
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { once } from "node:events";
import { mkdtempSync, readFileSync } from "node:fs";
import { createServer } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createInterface } from "node:readline";

const scenario = process.argv[2];
process.env.OMP_HOSTED_CONTROL = join(mkdtempSync(join(tmpdir(), "c4-")), "s.sock");
process.env.OMP_HOSTED_GENERATION = "2";
const { default: extension } = await import(new URL("../extension/omp-hosted.ts", import.meta.url).href);
const server = createServer();
const connecting = once(server, "connection");
server.listen(process.env.OMP_HOSTED_CONTROL);
await once(server, "listening");

const hooks = new Map();
let run;
let mutations = 0;
extension({
	getFlag: () => true,
	registerFlag() {},
	registerCommand(_n, cmd) {
		run = cmd.handler;
	},
	on(n, f) {
		hooks.set(n, [...(hooks.get(n) ?? []), f]);
	},
});
// E2E-1 on the real path: the journal real stock 19.4.8 wrote across a signal stop and the successor's startup pause.
const real =
	scenario === "e2e-real"
		? readFileSync(new URL("e2e1-stock-19.4.8.jsonl", import.meta.url), "utf8").trim().split("\n").map((l) => JSON.parse(l))
		: undefined;
const GOAL = real ? "15ebbbfb8111a4cc" : "g";
const accounting = real ? { tokensUsed: 2, timeUsedSeconds: 4 } : { tokensUsed: 10, timeUsedSeconds: 2, tokenBudget: 100 };
const goal = (status, acc = accounting, id = GOAL) => ({ id, status, ...acc });
const mode = (id, parentId, status, acc = accounting) => ({
	type: "mode_change",
	id,
	parentId,
	mode: status === "paused" ? "goal_paused" : "goal",
	data: { goal: goal(status, acc) },
});
// Stock's own entries between a signal stop and the successor's startup pause (E2E-1, real stock 19.4.8).
const exit = { type: "custom", customType: "session_exit", id: "exit", parentId: "p" };
const abort = {
	type: "message",
	id: "abort",
	parentId: "exit",
	message: { role: "assistant", content: [], stopReason: "aborted" },
};
const activation = { type: "custom", customType: "session_activation", id: "act", parentId: "abort" };
const foreign = { type: "message", id: "abort", parentId: "exit", message: { role: "user", content: "hi" } };

const startupAccounting = scenario === "startup-other-accounting" ? { ...accounting, tokensUsed: 11 } : accounting;
const branch = [mode("p", null, "active", startupAccounting)];
let stoppedLeaf = "p";
switch (scenario) {
	case "e2e-chain":
		branch.push(exit, abort, activation);
		break;
	case "e2e-abort-leaf":
		branch.push(exit, abort, activation);
		stoppedLeaf = "abort";
		break;
	case "e2e-real":
		// Everything after the title slot and header, through stock's own activation of the successor.
		branch.splice(0, branch.length, ...real.slice(2, 21));
		stoppedLeaf = "276ab9ea";
		break;
	case "e2e-foreign":
		branch.push(exit, foreign, activation);
		break;
}
let nativeStatus = "active";
const context = {
	sessionManager: { getSessionFile: () => "/h/p/j", getSessionId: () => "S", getBranch: () => branch },
	hasPendingMessages: () => false,
	isIdle: () => true,
	getAsyncJobSnapshot: () => null,
	hasUI: false,
	waitForIdle: async () => {},
	shutdown() {},
	ui: { notify() {} },
	sessionModes: {
		getState: () => ({ goal: { status: nativeStatus } }),
		set: async () => {
			mutations++;
			branch.push(mode("r", branch.at(-1).id, "active"));
			nativeStatus = "active";
			emit("goal_updated", { goal: goal("active") });
			return { ok: true, changed: true };
		},
	},
};
const emit = (n, other = {}) => {
	for (const f of hooks.get(n) ?? []) f({ type: n, ...other }, context);
};
emit("session_start");
const [socket] = await connecting;
const lines = createInterface({ input: socket })[Symbol.asyncIterator]();
const send = (o) => socket.write(`${JSON.stringify(o)}\n`);
const read = async (name) => {
	for (;;) {
		const l = await lines.next();
		if (l.done) throw new Error(`unexpected EOF: ${name}`);
		const o = JSON.parse(l.value);
		if (o.op === name) return o;
	}
};
/** Reads up to the answer to a status request, returning the continuationStarted reports before it. */
const reportsUntilStatus = async () => {
	send({ op: "status", seq: 7 });
	const seen = [];
	for (;;) {
		const l = await lines.next();
		assert.ok(!l.done);
		const o = JSON.parse(l.value);
		if (o.op === "continuationStarted") seen.push(o);
		if (o.op === "status" && o.seq === 7) return seen;
	}
};
const tag = (timestamp, content = "continue the goal") => ({
	role: "custom",
	customType: "goal-continuation",
	content,
	timestamp,
});
const digest = (content) => createHash("sha256").update(content).digest("hex");
/** Stock's first native turn carrying the tag as its actual input. */
const nativeTurn = (now) => {
	emit("agent_start");
	emit("context", { messages: [tag(now)] });
	emit("turn_start", { turnIndex: 0, timestamp: now });
	emit("message_start", { message: tag(now) });
};

const refused = new Set([
	"wrong-accounting",
	"wrong-parent",
	"startup-other-accounting",
	"no-native-pause",
	"wrong-successor",
	"native-active",
	"switch",
	"e2e-foreign",
]);
try {
	await read("hello");
	// Stock's startup pause: the paused mode entry on the stopped branch, then its native goal_updated.
	const pauseParent = scenario === "wrong-parent" ? "elsewhere" : branch.at(-1).id;
	const pauseAccounting = scenario === "wrong-accounting" ? { ...accounting, tokensUsed: 11 } : accounting;
	branch.push(real ? real[21] : mode("q", pauseParent, "paused", pauseAccounting));
	nativeStatus = "paused";
	if (scenario !== "no-native-pause") emit("goal_updated", { goal: goal("paused", pauseAccounting) });
	if (scenario === "native-active") nativeStatus = "active";
	if (scenario === "switch") {
		emit("session_switch");
		emit("goal_updated", { goal: goal("paused", pauseAccounting) });
	}
	const successor = scenario === "wrong-successor" ? 3 : 2;
	send({
		op: "arm",
		intent: { token: "x", successor, sessionFile: "/h/p/j", sessionId: "S", goalId: GOAL, stoppedLeaf, accounting },
	});
	const running = run("", context);
	const reply = await read("resumed");
	send({ op: "confirm", token: "x", ok: true });
	await running;
	if (refused.has(scenario)) {
		assert.equal(mutations, 0, "the resume mutated a goal without the exact stopped state and native pause");
		assert.equal(reply.ok, false);
	} else {
		assert.equal(reply.ok, true);
		assert.equal(mutations, 1);
		assert.equal(reply.entryId, "r");
		const now = Date.now() + 1000;
		switch (scenario) {
			case "orphan": {
				emit("message_end", { message: tag(now) });
				emit("agent_end", { messages: [] });
				emit("agent_start");
				emit("turn_start", { turnIndex: 0, timestamp: now + 1 });
				assert.deepEqual(await reportsUntilStatus(), [], "an orphan tag is credited to an unrelated run");
				break;
			}
			case "historical": {
				emit("agent_start");
				emit("context", { messages: [tag(1)] });
				emit("turn_start", { turnIndex: 0, timestamp: now });
				emit("message_start", { message: { role: "user", content: "hi", timestamp: now } });
				assert.deepEqual(await reportsUntilStatus(), [], "a historical tag in context is no fresh input");
				break;
			}
			case "other-timestamp": {
				emit("agent_start");
				emit("context", { messages: [tag(now)] });
				emit("turn_start", { turnIndex: 0, timestamp: now });
				emit("message_start", { message: tag(now + 5) });
				assert.deepEqual(await reportsUntilStatus(), [], "equal text at another timestamp is another message");
				break;
			}
			case "later-turn": {
				emit("agent_start");
				emit("context", { messages: [] });
				emit("turn_start", { turnIndex: 0, timestamp: now });
				emit("message_start", { message: { role: "user", content: "hi", timestamp: now } });
				emit("turn_end");
				emit("context", { messages: [tag(now + 2)] });
				emit("turn_start", { turnIndex: 1, timestamp: now + 2 });
				emit("message_start", { message: tag(now + 2) });
				assert.deepEqual(await reportsUntilStatus(), [], "a tag in a later turn is not the first native turn");
				break;
			}
			case "goal-changed": {
				emit("goal_updated", { goal: goal("complete") });
				nativeTurn(now);
				assert.deepEqual(await reportsUntilStatus(), [], "a turn after the goal changed is not its continuation");
				break;
			}
			case "admitted":
			case "e2e-chain":
			case "e2e-real":
			case "e2e-abort-leaf": {
				nativeTurn(now);
				const seen = await reportsUntilStatus();
				assert.equal(seen.length, 1, "the paired tagged input admits once");
				assert.equal(seen[0].timestamp, now);
				assert.equal(seen[0].digest, digest("continue the goal"));
				// The intent is one-use: a second arm and run cannot mutate again.
				send({
					op: "arm",
					intent: { token: "y", successor: 2, sessionFile: "/h/p/j", sessionId: "S", goalId: GOAL, stoppedLeaf, accounting },
				});
				await run("", context);
				assert.equal(mutations, 1, "a second arm resumed again");
				break;
			}
			default:
				throw new Error(`unknown scenario ${scenario}`);
		}
	}
} finally {
	socket.destroy();
	server.close();
}
