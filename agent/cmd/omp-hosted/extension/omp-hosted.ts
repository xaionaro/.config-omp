/**
 * omp-hosted's view into a hosted omp generation. The launcher (agent/cmd/omp-hosted) loads this file into every
 * generation it starts and talks to it over the private unix socket named by OMP_HOSTED_CONTROL, one JSON object per
 * line. The extension reports and relays: it tells the launcher which journal the session writes, notices state
 * changes, answers status requests with a fresh sample, fences an active goal at a quiet point with stock's own
 * pause, shuts the generation down through stock's own exit path, restores the predecessor's draft as editable text
 * and shows notices. It never submits input. Outside a launcher-started generation (no OMP_HOSTED_CONTROL) it does
 * nothing.
 */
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
	op:
		| "hello"
		| "changed"
		| "status"
		| "shutdown"
		| "draft"
		| "fence"
		| "fenced"
		| "unfence"
		| "arm"
		| "resumed"
		| "confirm"
		| "continuationStarted"
		| "quietShutdown"
		| "shutdownAnswer";
	seq?: number;
	gen?: number;
	sessionFile?: string;
	sessionId?: string;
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
	pauseEntryId?: string;
	/** arm: the one-use intent; resumed/confirm/continuationStarted: its token. */
	intent?: GoalRestoreIntent;
	token?: string;
	/** resumed: the journal entry stock's resume wrote. */
	entryId?: string;
}

/** The launcher's one-use authorization for one C4 resume (agent/cmd/omp-hosted/goalrestore.go). */
interface GoalRestoreIntent {
	token: string;
	sessionFile: string;
	sessionId: string;
	goalId: string;
}

/** A journal entry as the session manager returns it; only the fields this extension reads. */
interface JournalEntry {
	type: string;
	id: string;
	mode?: string;
	data?: { goal?: { id?: string; status?: string } };
}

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
		set(request: { mode: "goal"; action: "pause" | "resume" }): Promise<{ ok: boolean }>;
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
	/** The pause record this generation's fence wrote, so only that pause is ever undone. */
	let maintenancePause: { goalId: string; entryId: string } | undefined;
	/** The armed C4 intent, consumed by its single use; resolves the command's wait for it. */
	let armed: GoalRestoreIntent | undefined;
	let consumed = false;
	let onArm: ((intent: GoalRestoreIntent) => void) | undefined;
	/** Ends the wait for an intent when the launcher's connection closes. */
	let onArmAbort: (() => void) | undefined;
	let onConfirm: ((ok: boolean) => void) | undefined;
	/** The launcher's connection closed: no intent or confirmation can arrive any more. */
	let disconnected = false;
	/** The confirmed resume whose first native continuation turn is being watched for, by token. */
	let watching: { token: string; tagged: boolean; started: boolean } | undefined;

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
		goalId: latestGoalRecord(c)?.data?.goal?.id,
		draft: c.hasUI ? c.ui.getEditorText() : "",
	});

	/** Whether s shows nothing that a stop now would cut. */
	const quiet = (s: ControlMessage): boolean => !s.pending && !s.compacting && s.idle === true && s.jobs === 0;

	/**
	 * Fences the active goal goalId at a quiet point: stock's own pause (refused while busy) cancels the next
	 * autonomous tick; the fence holds only when the pause record is this goal's newest and the session is still
	 * quiet afterwards. A fence that does not hold undoes exactly its own pause.
	 */
	const fence = async (c: HostedContext, seq: number, goalId: string): Promise<void> => {
		const before = sample(c);
		if (!quiet(before) || before.goal !== "active" || before.goalId !== goalId || !c.sessionModes) {
			send({ op: "fenced", seq, ok: false, reason: "not quiet or not the active goal" });
			return;
		}
		const result = await c.sessionModes.set({ mode: "goal", action: "pause" });
		const record = latestGoalRecord(c);
		if (!result.ok || record?.mode !== GOAL_PAUSED_MODE || record.data?.goal?.id !== goalId) {
			send({ op: "fenced", seq, ok: false, reason: "stock refused the pause" });
			return;
		}
		maintenancePause = { goalId, entryId: record.id };
		if (!quiet(sample(c))) {
			await unfence(c);
			send({ op: "fenced", seq, ok: false, reason: "work was admitted during the fence" });
			return;
		}
		send({ op: "fenced", seq, ok: true, pauseEntryId: record.id });
	};

	/** Resumes the goal only when its newest record is still this generation's own maintenance pause. */
	const unfence = async (c: HostedContext): Promise<void> => {
		const pause = maintenancePause;
		const record = latestGoalRecord(c);
		if (!pause || !c.sessionModes || record?.id !== pause.entryId) {
			maintenancePause = undefined;
			if (pause) c.ui.notify("omp-hosted: the goal's pause is no longer the maintenance pause; left as is", "warning");
			return;
		}
		const result = await c.sessionModes.set({ mode: "goal", action: "resume" });
		if (!result.ok) {
			c.ui.notify("omp-hosted: stock refused to resume the goal the maintenance fence paused; it stays paused", "error");
			return;
		}
		maintenancePause = undefined;
	};

	/** Acts on one launcher request; the socket opens only after the first session event set ctx. */
	const handle = async (m: ControlMessage): Promise<void> => {
		const c = ctx;
		if (!c) return;
		switch (m.op) {
			case "status":
				send({ ...sample(c), seq: m.seq ?? 0 });
				return;
			case "fence":
				await fence(c, m.seq ?? 0, m.goalId ?? "");
				return;
			case "unfence":
				await unfence(c);
				return;
			case "shutdown":
				c.shutdown();
				return;
			case "quietShutdown": {
				// The last check before stock's own close, which latches and rechecks admission itself: the request
				// must name this session (and, for a goal cut, the goal this generation's own fence paused), and the
				// session must still be quiet; otherwise it is refused and the session goes on. After shutdown() the
				// close is committed and not undone.
				const now = sample(c);
				const record = latestGoalRecord(c);
				const sameTarget =
					m.sessionFile === now.sessionFile &&
					m.sessionId === now.sessionId &&
					(!m.goalId ||
						(maintenancePause?.goalId === m.goalId && record?.id === maintenancePause.entryId));
				if (!sameTarget || !quiet(now)) {
					const reason = sameTarget ? "work was admitted" : "not the session or fence the request names";
					send({ op: "shutdownAnswer", seq: m.seq ?? 0, ok: false, reason });
					return;
				}
				send({ op: "shutdownAnswer", seq: m.seq ?? 0, ok: true });
				c.shutdown();
				return;
			}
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
		if (!socket) connect();
		send({ op: "hello", ...identity(c) });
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
	 * Resumes the armed goal once: the intent must match this session's journal, ID and newest paused goal record,
	 * and it is consumed whatever happens. After stock's resume the command waits for the launcher to confirm the
	 * durable record in the exact journal; without that confirmation it shuts the generation down instead of letting
	 * an unconfirmed activation run.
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
		const matches =
			intent.sessionFile === c.sessionManager.getSessionFile() &&
			intent.sessionId === c.sessionManager.getSessionId() &&
			record?.mode === GOAL_PAUSED_MODE &&
			record.data?.goal?.id === intent.goalId &&
			c.sessionModes !== undefined;
		if (!matches || !c.sessionModes) {
			send({ op: "resumed", token: intent.token, ok: false, reason: "intent does not match the paused goal" });
			c.shutdown();
			return;
		}
		const confirmation = Promise.withResolvers<boolean>();
		onConfirm = confirmation.resolve;
		if (disconnected) confirmation.resolve(false);
		const confirmed = confirmation.promise;
		const result = await c.sessionModes.set({ mode: "goal", action: "resume" });
		const resume = latestGoalRecord(c);
		send({
			op: "resumed",
			token: intent.token,
			ok: result.ok,
			goal: c.sessionModes.getState().goal.status,
			entryId: resume?.data?.goal?.id === intent.goalId ? resume.id : undefined,
		});
		if (!result.ok || !(await confirmed)) {
			c.ui.notify("omp-hosted: the goal resume was not confirmed in the journal; stopping", "error");
			c.shutdown();
			return;
		}
		watching = { token: intent.token, tagged: false, started: false };
	};

	/**
	 * Reports the first native continuation turn after a confirmed resume: stock's goal-continuation message and a
	 * run start, in either order. A generic start alone is not that turn.
	 */
	const witness = (tagged: boolean, started: boolean): void => {
		const w = watching;
		if (!w) return;
		w.tagged ||= tagged;
		w.started ||= started;
		if (w.tagged && w.started) {
			watching = undefined;
			send({ op: "continuationStarted", token: w.token });
		}
	};

	/** Marks stock's tagged goal-continuation message. */
	const continuationMessage = (event: unknown): void => {
		if (!event || typeof event !== "object" || !("message" in event)) return;
		const message = event.message;
		if (message && typeof message === "object" && "customType" in message && message.customType === GOAL_CONTINUATION_TYPE) {
			witness(true, false);
		}
	};

	pi.registerFlag(GOAL_RESTORE_FLAG, { description: "allow /goal-restore in an omp-hosted handoff", type: "boolean" });
	pi.registerCommand(GOAL_RESTORE_COMMAND, {
		description: "omp-hosted: resume the goal a launcher handoff paused (internal)",
		handler: goalRestore,
	});
	pi.on("agent_start", () => witness(false, true));
	pi.on("message_start", continuationMessage);
	pi.on("message_end", continuationMessage);

	pi.on("session_start", hello);
	pi.on("session_switch", hello);
	for (const event of CHANGE_EVENTS) pi.on(event, changed);
	pi.on("auto_compaction_start", compaction(true));
	pi.on("session_before_compact", compaction(true));
	pi.on("auto_compaction_end", compaction(false));
	pi.on("session_compact", compaction(false));
}
