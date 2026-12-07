/**
 * omp-hosted's view into a hosted omp generation. The launcher (agent/cmd/omp-hosted) loads this file into every
 * generation it starts and talks to it over the private unix socket named by OMP_HOSTED_CONTROL, one JSON object per
 * line. The extension reports and relays: it tells the launcher which journal the session writes (with the file's
 * identity), notices state changes, answers status requests with a fresh sample, resumes once, in a C4 successor,
 * the goal stock's startup pause holds when it matches the stopped goal exactly, reports that goal's first native
 * continuation turn, restores the predecessor's draft as editable text and shows notices. It never submits input.
 * Outside a launcher-started generation (no OMP_HOSTED_CONTROL) it does nothing.
 */
import { createHash } from "node:crypto";
import { statSync } from "node:fs";
import * as net from "node:net";

/** Control socket path, set by the launcher for its generations only. */
const CONTROL_PATH = process.env.OMP_HOSTED_CONTROL;
/** Generation number the launcher gave this process; every report carries it. */
const GENERATION = Number(process.env.OMP_HOSTED_GENERATION ?? "0");
/** Events after which readiness or the goal mode may have changed; each prompts the launcher to sample again. */
const CHANGE_EVENTS = [
	"agent_start",
	"agent_end",
	"turn_end",
	"message_end",
	"tool_execution_end",
	"input",
	"mode_changed",
	"goal_updated",
];
/** Journal mode names stock writes for an active and a paused goal (goals/runtime.ts persist). */
const GOAL_MODES: Record<string, true> = { goal: true, goal_paused: true };
/** Stock's journal mode name for a paused goal. */
const GOAL_PAUSED_MODE = "goal_paused";
/** The Boolean flag that must accompany the goal-restore command; without this extension stock rejects it. */
const GOAL_RESTORE_FLAG = "omp-hosted-goal-restore";
/** The command a C4 successor runs at startup to resume its goal once. */
const GOAL_RESTORE_COMMAND = "goal-restore";
/** The custom message type of stock's native goal continuation tick (goals/runtime.ts). */
const GOAL_CONTINUATION_TYPE = "goal-continuation";

/** One control line, in either direction. */
interface ControlMessage {
	op: "hello" | "changed" | "status" | "draft" | "arm" | "resumed" | "confirm" | "continuationStarted";
	seq?: number;
	gen?: number;
	sessionFile?: string;
	sessionId?: string;
	/** The journal's "dev:ino" when a hello reports it. */
	fileId?: string;
	/** A continuationStarted turn's message fingerprint. */
	timestamp?: number;
	digest?: string;
	pending?: boolean;
	compacting?: boolean;
	idle?: boolean;
	jobs?: number;
	goal?: string;
	goalId?: string;
	draft?: string;
	text?: string;
	notice?: string;
	ok?: boolean;
	reason?: string;
	/** status: the current branch leaf, the entry a stopped journal ends its history at. */
	leafId?: string;
	/** arm: the one-use intent; resumed/confirm/continuationStarted: its token. */
	intent?: GoalRestoreIntent;
	token?: string;
	/** resumed: the journal entry stock's resume wrote. */
	entryId?: string;
}

/** The launcher's one-use authorization for one C4 resume (agent/cmd/omp-hosted/goalrestore.go). */
interface GoalRestoreIntent {
	token: string;
	/** The generation the launcher started to run this resume; any other generation refuses it. */
	successor: number;
	sessionFile: string;
	sessionId: string;
	goalId: string;
	/** The branch leaf the predecessor actually stopped at. */
	stoppedLeaf: string;
	/** The goal's accounting at the stopped leaf; the startup pause must carry exactly these values. */
	accounting: GoalAccounting;
}

/** A journal entry as the session manager returns it; only the fields this extension reads. */
interface JournalEntry {
	type: string;
	id: string;
	parentId?: string | null;
	customType?: string;
	mode?: string;
	data?: unknown;
	message?: { role?: unknown; stopReason?: unknown; content?: unknown };
}

/**
 * Whether entry is one of the entries stock itself writes between a signal stop and the successor's startup pause,
 * and nothing else: its session_exit and session_activation markers and the empty aborted assistant reply of the
 * interrupted turn (observed on stock 19.4.8; agent/cmd/omp-hosted/goalrestore.go isStockPassage).
 */
function isStockPassage(entry: JournalEntry): boolean {
	switch (entry.type) {
		case "custom":
			return entry.customType === "session_exit" || entry.customType === "session_activation";
		case "message": {
			const m = entry.message;
			return (
				m?.role === "assistant" && m.stopReason === "aborted" && Array.isArray(m.content) && m.content.length === 0
			);
		}
		default:
			return false;
	}
}

/**
 * Whether the branch entry pause descends from stoppedLeaf through stock's passage entries only, with throughLeaf
 * (the leaf this generation started at) on that chain.
 */
function descendsThroughStock(
	branch: JournalEntry[],
	pause: JournalEntry,
	stoppedLeaf: string,
	throughLeaf: string,
): boolean {
	const byId = new Map(branch.map((e) => [e.id, e]));
	let seenStartup = false;
	for (let id = pause.parentId ?? undefined; id !== undefined; ) {
		if (id === throughLeaf) seenStartup = true;
		if (id === stoppedLeaf) return seenStartup;
		const entry = byId.get(id);
		if (!entry || !isStockPassage(entry)) return false;
		id = entry.parentId ?? undefined;
	}
	return false;
}

/** The goal ID a mode-change entry records, if its data carries one; other entries' data is not inspected. */
const goalIdOf = (entry: JournalEntry | undefined): string | undefined => {
	const data = entry?.data;
	if (!data || typeof data !== "object" || !("goal" in data)) return undefined;
	const goal = data.goal;
	if (!goal || typeof goal !== "object" || !("id" in goal) || typeof goal.id !== "string") return undefined;
	return goal.id;
};

/** The part of stock's async job snapshot this extension reads (session/agent-session-types.ts). */
interface JobSnapshot {
	running: unknown[];
	delivery: { queued: number; delivering: boolean; pendingJobIds: string[] };
}

/** The part of stock's ExtensionContext this extension reads (extensibility/extensions/types.ts). */
interface HostedContext {
	sessionManager: {
		getSessionFile(): string | undefined;
		getSessionId(): string;
		getBranch(): JournalEntry[];
	};
	hasPendingMessages(): boolean;
	isIdle(): boolean;
	getAsyncJobSnapshot(): JobSnapshot | null;
	shutdown(): void;
	hasUI: boolean;
	ui: {
		getEditorText(): string;
		setEditorText(text: string): void;
		notify(message: string, type?: "info" | "warning" | "error"): void;
	};
	sessionModes?: {
		getState(): { goal: { status: string } };
		set(request: { mode: "goal"; action: "pause" | "resume" }): Promise<{ ok: boolean; changed?: boolean }>;
	};
}

/** The command context adds waiting for the session to settle. */
interface HostedCommandContext extends HostedContext {
	waitForIdle(): Promise<void>;
}

/** The part of stock's ExtensionAPI this extension uses. */
interface HostedAPI {
	on(event: string, handler: (event: unknown, ctx: HostedContext) => void): void;
	registerFlag(name: string, options: { description?: string; type: "boolean" }): void;
	registerCommand(
		name: string,
		options: { description?: string; handler: (args: string, ctx: HostedCommandContext) => Promise<void> },
	): void;
	getFlag(name: string): boolean | string | undefined;
}

/** The newest goal mode record on the session's branch: the native goal identity and its persisted status. */
function latestGoalRecord(c: HostedContext): JournalEntry | undefined {
	const branch = c.sessionManager.getBranch();
	for (let i = branch.length - 1; i >= 0; i--) {
		const entry = branch[i];
		if (entry.type === "mode_change" && entry.mode !== undefined && GOAL_MODES[entry.mode]) return entry;
	}
	return undefined;
}

/** A goal's budget accounting: what stock's native pause keeps unchanged. */
interface GoalAccounting {
	tokensUsed?: number;
	timeUsedSeconds?: number;
	tokenBudget?: number;
}

/** The accounting a goal (as a mode entry's data or a goal_updated event carries it) records. */
function accountingOf(goal: GoalAccounting | undefined): GoalAccounting {
	return { tokensUsed: goal?.tokensUsed, timeUsedSeconds: goal?.timeUsedSeconds, tokenBudget: goal?.tokenBudget };
}

/** The goal a mode entry's data records. */
function goalOf(entry: JournalEntry): (GoalAccounting & { id?: unknown; status?: unknown }) | undefined {
	return (entry.data as { goal?: GoalAccounting & { id?: unknown; status?: unknown } } | undefined)?.goal;
}

/** This generation's view of its session at its first session_start: the branch leaf and the active goal there. */
interface StartupSnapshot {
	leaf: string;
	goalId: string;
	accounting: GoalAccounting;
}

/** Whether two accountings are the same values. */
function sameAccounting(a: GoalAccounting, b: GoalAccounting): boolean {
	return a.tokensUsed === b.tokensUsed && a.timeUsedSeconds === b.timeUsedSeconds && a.tokenBudget === b.tokenBudget;
}

/** A watched native continuation: the resume's token and goal, when watching began, the fresh tagged messages the
 * run's context holds for its next turn, and whether that turn is open. */
interface TurnWatch {
	token: string;
	goalId: string;
	since: number;
	candidates: TurnFingerprint[];
	turnOpen: boolean;
}

/** A tagged goal-continuation message's identity: stock's message timestamp (ms) and the SHA-256 hex of its text. */
interface TurnFingerprint {
	timestamp: number;
	digest: string;
}

/** The fingerprint of message when it is stock's tagged goal-continuation message with text content. */
function fingerprintOf(message: unknown): TurnFingerprint | undefined {
	if (!message || typeof message !== "object") return undefined;
	const m = message as { role?: unknown; customType?: unknown; content?: unknown; timestamp?: unknown };
	if (m.role !== "custom" || m.customType !== GOAL_CONTINUATION_TYPE) return undefined;
	if (typeof m.content !== "string" || typeof m.timestamp !== "number") return undefined;
	return { timestamp: m.timestamp, digest: createHash("sha256").update(m.content).digest("hex") };
}

/** Work that would be cut by a stop now: running async jobs and results still owed to the session; -1 unknown. */
function liveJobs(c: HostedContext): number {
	const snapshot = c.getAsyncJobSnapshot();
	if (!snapshot) return -1;
	const delivery = snapshot.delivery;
	return snapshot.running.length + delivery.queued + delivery.pendingJobIds.length + (delivery.delivering ? 1 : 0);
}

/** Registers the reporting hooks when the launcher started this generation. */
export default function ompHosted(pi: HostedAPI): void {
	if (!CONTROL_PATH) return;
	const controlPath = CONTROL_PATH;
	let ctx: HostedContext | undefined;
	let compacting = false;
	let socket: net.Socket | undefined;
	let pendingLine = "";
	/** The armed C4 intent, consumed by its single use; resolves the command's wait for it. */
	let armed: GoalRestoreIntent | undefined;
	let consumed = false;
	/** The session at this generation's first session_start, before stock's own startup reconciliation. */
	let startup: StartupSnapshot | undefined;
	/** Stock's native startup pause of the startup goal: the paused mode entry its first goal_updated announced. */
	let startupPause: string | undefined;
	/** A switch, or a goal change other than that one pause, voids the startup provenance for good. */
	let provenanceLost = false;
	/** This extension's own resume is running; its goal_updated is not a foreign change. */
	let resuming = false;
	let started = false;
	let onArm: ((intent: GoalRestoreIntent) => void) | undefined;
	/** Ends the wait for an intent when the launcher's connection closes. */
	let onArmAbort: (() => void) | undefined;
	let onConfirm: ((ok: boolean) => void) | undefined;
	/** The launcher's connection closed: no intent or confirmation can arrive any more. */
	let disconnected = false;
	/** The confirmed resume whose first native continuation turn is being watched for. */
	let watching: TurnWatch | undefined;

	/** Writes m, tagged with this generation, to the launcher. */
	const send = (m: ControlMessage): void => {
		socket?.write(`${JSON.stringify({ ...m, gen: GENERATION })}\n`);
	};

	/** The journal and session c writes now. */
	const identity = (c: HostedContext): Pick<ControlMessage, "sessionFile" | "sessionId"> => ({
		sessionFile: c.sessionManager.getSessionFile(),
		sessionId: c.sessionManager.getSessionId(),
	});

	/** A fresh sample of everything a seal decision reads. */
	const sample = (c: HostedContext): ControlMessage => ({
		op: "status",
		...identity(c),
		pending: c.hasPendingMessages(),
		compacting,
		idle: c.isIdle(),
		jobs: liveJobs(c),
		goal: c.sessionModes?.getState().goal.status ?? "unknown",
		goalId: goalIdOf(latestGoalRecord(c)),
		leafId: c.sessionManager.getBranch().at(-1)?.id,
		draft: c.hasUI ? c.ui.getEditorText() : "",
	});

	/** Acts on one launcher request; the socket opens only after the first session event set ctx. */
	const handle = async (m: ControlMessage): Promise<void> => {
		const c = ctx;
		if (!c) return;
		switch (m.op) {
			case "status":
				send({ ...sample(c), seq: m.seq ?? 0 });
				return;
			case "draft":
				if (m.text && c.ui.getEditorText() === "") c.ui.setEditorText(m.text);
				if (m.notice) c.ui.notify(m.notice, "warning");
				return;
			case "arm":
				if (m.intent && !armed && !consumed) {
					armed = m.intent;
					onArm?.(m.intent);
				}
				return;
			case "confirm":
				if (armed && m.token === armed.token) onConfirm?.(m.ok === true);
				return;
		}
	};

	/** Connects to the launcher and dispatches its lines in order. */
	const connect = (): void => {
		socket = net.createConnection(controlPath);
		socket.setEncoding("utf8");
		let chain = Promise.resolve();
		socket.on("data", (chunk: string) => {
			pendingLine += chunk;
			for (let end = pendingLine.indexOf("\n"); end >= 0; end = pendingLine.indexOf("\n")) {
				const message = JSON.parse(pendingLine.slice(0, end)) as ControlMessage;
				pendingLine = pendingLine.slice(end + 1);
				chain = chain
					.then(() => handle(message))
					.catch((error: unknown) => {
						ctx?.ui.notify(`omp-hosted: control request ${message.op} failed: ${String(error)}`, "error");
					});
			}
		});
		socket.on("error", (error: Error) => {
			ctx?.ui.notify(`omp-hosted control channel: ${error.message}`, "error");
		});
		socket.on("close", () => {
			// Without the launcher nothing can arm or confirm a resume: end both waits as failures.
			disconnected = true;
			onArmAbort?.();
			onConfirm?.(false);
		});
	};

	/** Reports the session this generation now writes. */
	const hello = (_event: unknown, c: HostedContext): void => {
		ctx = c;
		if (!started) {
			started = true;
			const branch = c.sessionManager.getBranch();
			const record = latestGoalRecord(c);
			const goal = record && goalOf(record);
			const leaf = branch.at(-1)?.id;
			if (leaf !== undefined && record?.mode === "goal" && goal?.status === "active" && typeof goal.id === "string") {
				startup = { leaf, goalId: goal.id, accounting: accountingOf(goal) };
			}
		} else {
			// A session switch ends any watch and any startup provenance: its turn or pause would be another session's.
			watching = undefined;
			provenanceLost = true;
			startupPause = undefined;
		}
		if (!socket) connect();
		// The journal's identity as observed now, live; a journal not yet written has none.
		const file = c.sessionManager.getSessionFile();
		const st = file ? statSync(file, { bigint: true, throwIfNoEntry: false }) : undefined;
		send({ op: "hello", ...identity(c), fileId: st ? `${st.dev}:${st.ino}` : undefined });
	};

	/** Reports a change that may alter readiness. */
	const changed = (_event: unknown, c: HostedContext): void => {
		ctx = c;
		send({ op: "changed" });
	};

	/** Records whether a compaction, which holds its own input queue, is running. */
	const compaction =
		(running: boolean) =>
		(event: unknown, c: HostedContext): void => {
			compacting = running;
			changed(event, c);
		};

	/**
	 * Records stock's native startup pause, the first goal_updated after startup: the startup goal, now paused with
	 * its accounting unchanged, whose paused mode entry is the branch leaf. Any other goal change before the resume
	 * voids that provenance; after a confirmed resume, a change away from the active resumed goal ends the watch for
	 * its continuation. The extension's own resume is neither.
	 */
	const goalUpdated = (event: unknown, c: HostedContext): void => {
		if (resuming) return;
		const goal = (event as { goal?: (GoalAccounting & { id?: unknown; status?: unknown }) | null } | undefined)?.goal;
		if (watching) {
			if (goal?.id !== watching.goalId || goal.status !== "active") watching = undefined;
			return;
		}
		if (consumed) return;
		if (!startup || provenanceLost || startupPause !== undefined) {
			provenanceLost = true;
			startupPause = undefined;
			return;
		}
		const record = latestGoalRecord(c);
		const branch = c.sessionManager.getBranch();
		const pause =
			goal?.id === startup.goalId &&
			goal.status === "paused" &&
			sameAccounting(accountingOf(goal), startup.accounting) &&
			record?.mode === GOAL_PAUSED_MODE &&
			branch.at(-1)?.id === record.id &&
			goalIdOf(record) === startup.goalId &&
			sameAccounting(accountingOf(goalOf(record)), startup.accounting);
		if (pause) startupPause = record.id;
		else provenanceLost = true;
	};

	/**
	 * Resumes the armed goal once: the intent must be for this generation and match this session's journal and ID,
	 * the startup snapshot's active goal and accounting, and stock's native startup pause of it, still the current
	 * native state and branch leaf, descending from the intent's stopped leaf through stock's own passage entries.
	 * It is consumed whatever happens. After stock's resume the command waits for the launcher to confirm the durable
	 * record in the exact journal; without that confirmation it shuts the generation down instead of letting an
	 * unconfirmed activation run.
	 */
	const goalRestore = async (_args: string, c: HostedCommandContext): Promise<void> => {
		ctx = c;
		if (pi.getFlag(GOAL_RESTORE_FLAG) !== true || consumed) {
			c.ui.notify("omp-hosted: /goal-restore only runs once, in a launcher handoff", "error");
			return;
		}
		const arm = Promise.withResolvers<GoalRestoreIntent | undefined>();
		onArm = arm.resolve;
		onArmAbort = () => arm.resolve(undefined);
		if (disconnected) arm.resolve(undefined);
		const intent = armed ?? (await arm.promise);
		consumed = true;
		if (!intent) {
			c.ui.notify("omp-hosted: the launcher is gone; the goal stays paused", "error");
			c.shutdown();
			return;
		}
		await c.waitForIdle();
		const record = latestGoalRecord(c);
		const branch = c.sessionManager.getBranch();
		const matches =
			intent.successor === GENERATION &&
			intent.sessionFile === c.sessionManager.getSessionFile() &&
			intent.sessionId === c.sessionManager.getSessionId() &&
			startup !== undefined &&
			!provenanceLost &&
			startup.goalId === intent.goalId &&
			sameAccounting(startup.accounting, intent.accounting) &&
			record !== undefined &&
			record.id === startupPause &&
			branch.at(-1)?.id === record.id &&
			descendsThroughStock(branch, record, intent.stoppedLeaf, startup.leaf) &&
			c.sessionModes?.getState().goal.status === "paused";
		if (!matches || !c.sessionModes) {
			send({ op: "resumed", token: intent.token, ok: false, reason: "intent does not match the paused goal" });
			c.shutdown();
			return;
		}
		const confirmation = Promise.withResolvers<boolean>();
		onConfirm = confirmation.resolve;
		if (disconnected) confirmation.resolve(false);
		const confirmed = confirmation.promise;
		resuming = true;
		let result: { ok: boolean; changed?: boolean };
		try {
			result = await c.sessionModes.set({ mode: "goal", action: "resume" });
		} finally {
			resuming = false;
		}
		const resume = latestGoalRecord(c);
		// Only a change that wrote this goal's active record on the startup pause is the resume.
		const resumed =
			result.ok &&
			result.changed === true &&
			resume?.mode === "goal" &&
			resume.parentId === record.id &&
			goalIdOf(resume) === intent.goalId;
		send({
			op: "resumed",
			token: intent.token,
			ok: resumed,
			goal: c.sessionModes.getState().goal.status,
			entryId: resume && goalIdOf(resume) === intent.goalId ? resume.id : undefined,
		});
		if (!resumed || !(await confirmed)) {
			c.ui.notify("omp-hosted: the goal resume was not confirmed in the journal; stopping", "error");
			c.shutdown();
			return;
		}
		watching = { token: intent.token, goalId: intent.goalId, since: Date.now(), candidates: [], turnOpen: false };
	};

	/**
	 * Admits the first native continuation turn after a confirmed resume: a fresh tagged goal-continuation message
	 * that the run's context before the turn carries and that the first open turn then takes as its actual input,
	 * matched by stock's message timestamp and text. A run start, a tag outside a turn, a historical tag, another
	 * message's text or a later turn is not that turn: the watch ends with the first turn that opened.
	 */
	const contextSeen = (event: unknown): void => {
		const w = watching;
		if (!w) return;
		const messages = (event as { messages?: unknown[] } | undefined)?.messages ?? [];
		w.candidates = messages.flatMap((m) => {
			const fp = fingerprintOf(m);
			return fp && fp.timestamp >= w.since ? [fp] : [];
		});
	};
	const turnStarted = (): void => {
		if (watching) watching.turnOpen = true;
	};
	const turnOrRunEnded = (): void => {
		if (!watching) return;
		if (watching.turnOpen) {
			// The first native turn ended without the paired tagged input; no later turn is that continuation.
			watching = undefined;
			return;
		}
		watching.candidates = [];
	};
	const turnInput = (event: unknown): void => {
		const w = watching;
		if (!w?.turnOpen) return;
		const fp = fingerprintOf((event as { message?: unknown } | undefined)?.message);
		if (!fp) return;
		const paired = w.candidates.filter((c) => c.timestamp === fp.timestamp && c.digest === fp.digest);
		if (paired.length !== 1) return;
		watching = undefined;
		send({ op: "continuationStarted", token: w.token, timestamp: fp.timestamp, digest: fp.digest });
	};

	pi.registerFlag(GOAL_RESTORE_FLAG, { description: "allow /goal-restore in an omp-hosted handoff", type: "boolean" });
	pi.registerCommand(GOAL_RESTORE_COMMAND, {
		description: "omp-hosted: resume the goal a launcher handoff paused (internal)",
		handler: goalRestore,
	});
	pi.on("context", contextSeen);
	pi.on("turn_start", turnStarted);
	pi.on("turn_end", turnOrRunEnded);
	pi.on("agent_start", turnOrRunEnded);
	pi.on("agent_end", turnOrRunEnded);
	pi.on("message_start", turnInput);
	pi.on("message_end", turnInput);

	pi.on("session_start", hello);
	pi.on("session_switch", hello);
	for (const event of CHANGE_EVENTS) pi.on(event, changed);
	pi.on("goal_updated", goalUpdated);
	pi.on("auto_compaction_start", compaction(true));
	pi.on("session_before_compact", compaction(true));
	pi.on("auto_compaction_end", compaction(false));
	pi.on("session_compact", compaction(false));
}
