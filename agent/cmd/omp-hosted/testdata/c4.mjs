// C4 component check of the hosted extension over its real control socket (no stock, no provider).
// Usage: node --experimental-strip-types c4.mjs <scenario>; exits nonzero when the scenario's expectation fails.
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { once } from "node:events";
import { mkdtempSync } from "node:fs";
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
const accounting = { tokensUsed: 10, timeUsedSeconds: 2, tokenBudget: 100 };
const mode = (id, parentId, status, acc = accounting) => ({
	type: "mode_change",
	id,
	parentId,
	mode: status === "paused" ? "goal_paused" : "goal",
	data: { goal: { id: "g", status, ...acc } },
});
const branch = [mode("p", null, "active")];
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
		getState: () => ({ goal: { status: "active" } }),
		set: async () => {
			mutations++;
			branch.push(mode("r", branch.at(-1).id, "active"));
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

try {
	await read("hello");
	const pauseParent = scenario === "wrong-parent" ? "elsewhere" : "p";
	const pauseAccounting = scenario === "wrong-accounting" ? { ...accounting, tokensUsed: 11 } : accounting;
	branch.push(mode("q", pauseParent, "paused", pauseAccounting));
	send({
		op: "arm",
		intent: { token: "x", sessionFile: "/h/p/j", sessionId: "S", goalId: "g", stoppedLeaf: "p", accounting },
	});
	const running = run("", context);
	const reply = await read("resumed");
	send({ op: "confirm", token: "x", ok: true });
	await running;
	if (scenario === "wrong-accounting" || scenario === "wrong-parent") {
		assert.equal(mutations, 0, "the resume mutated a goal whose stopped state does not match");
		assert.equal(reply.ok, false);
	} else {
		assert.equal(reply.ok, true);
		assert.equal(mutations, 1);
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
			case "admitted": {
				emit("agent_start");
				emit("context", { messages: [tag(now)] });
				emit("turn_start", { turnIndex: 0, timestamp: now });
				emit("message_start", { message: tag(now) });
				const seen = await reportsUntilStatus();
				assert.equal(seen.length, 1, "the paired tagged input admits once");
				assert.equal(seen[0].timestamp, now);
				assert.equal(seen[0].digest, digest("continue the goal"));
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
