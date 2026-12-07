/**
 * omp-hosted's view into a hosted omp generation. The launcher (agent/cmd/omp-hosted) loads this file into every
 * generation it starts and talks to it over the private unix socket named by OMP_HOSTED_CONTROL, one JSON object per
 * line. The extension only reports and relays: it tells the launcher which journal the session writes, notices
 * state changes, answers status requests with a fresh sample, and on request shuts the generation down through
 * stock's own exit path, restores the predecessor's draft as editable text, or shows a notice. It never submits
 * input. Outside a launcher-started generation (no OMP_HOSTED_CONTROL) it does nothing.
 */
import * as net from "node:net";

/** Control socket path, set by the launcher for its generations only. */
const CONTROL_PATH = process.env.OMP_HOSTED_CONTROL;
/** Generation number the launcher gave this process; every report carries it. */
const GENERATION = Number(process.env.OMP_HOSTED_GENERATION ?? "0");
/** Events after which readiness or the goal mode may have changed; each prompts the launcher to sample again. */
const CHANGE_EVENTS = ["agent_start", "agent_end", "turn_end", "message_end", "input", "mode_changed", "goal_updated"];

/** One control line, in either direction. */
interface ControlMessage {
	op: "hello" | "changed" | "status" | "shutdown" | "draft" | "notify";
	seq?: number;
	gen?: number;
	sessionFile?: string;
	sessionId?: string;
	pending?: boolean;
	compacting?: boolean;
	goal?: string;
	draft?: string;
	text?: string;
	notice?: string;
}

/** The part of stock's ExtensionContext this extension reads (extensibility/extensions/types.ts). */
interface HostedContext {
	sessionManager: { getSessionFile(): string | undefined; getSessionId(): string };
	hasPendingMessages(): boolean;
	shutdown(): void;
	hasUI: boolean;
	ui: {
		getEditorText(): string;
		setEditorText(text: string): void;
		notify(message: string, type?: "info" | "warning" | "error"): void;
	};
	sessionModes?: { getState(): { goal: { status: string } } };
}

/** The part of stock's ExtensionAPI this extension uses. */
interface HostedAPI {
	on(event: string, handler: (event: unknown, ctx: HostedContext) => void): void;
}

/** Registers the reporting hooks when the launcher started this generation. */
export default function ompHosted(pi: HostedAPI): void {
	if (!CONTROL_PATH) return;
	const controlPath = CONTROL_PATH;
	let ctx: HostedContext | undefined;
	let compacting = false;
	let socket: net.Socket | undefined;
	let pendingLine = "";

	/** Writes m, tagged with this generation, to the launcher. */
	const send = (m: ControlMessage): void => {
		socket?.write(`${JSON.stringify({ ...m, gen: GENERATION })}\n`);
	};

	/** The journal and session c writes now. */
	const identity = (c: HostedContext): Pick<ControlMessage, "sessionFile" | "sessionId"> => ({
		sessionFile: c.sessionManager.getSessionFile(),
		sessionId: c.sessionManager.getSessionId(),
	});

	/** Answers a status request with a fresh sample of everything a seal decision reads. */
	const status = (c: HostedContext, seq: number): void => {
		send({
			op: "status",
			seq,
			...identity(c),
			pending: c.hasPendingMessages(),
			compacting,
			goal: c.sessionModes?.getState().goal.status ?? "unknown",
			draft: c.hasUI ? c.ui.getEditorText() : "",
		});
	};

	/** Acts on one launcher request; the socket opens only after the first session event set ctx. */
	const handle = (m: ControlMessage): void => {
		const c = ctx;
		if (!c) return;
		switch (m.op) {
			case "status":
				status(c, m.seq ?? 0);
				return;
			case "shutdown":
				c.shutdown();
				return;
			case "draft":
				if (m.text && c.ui.getEditorText() === "") c.ui.setEditorText(m.text);
				if (m.notice) c.ui.notify(m.notice, "warning");
				return;
			case "notify":
				if (m.notice) c.ui.notify(m.notice, "warning");
				return;
		}
	};

	/** Connects to the launcher and dispatches its lines. */
	const connect = (): void => {
		socket = net.createConnection(controlPath);
		socket.setEncoding("utf8");
		socket.on("data", (chunk: string) => {
			pendingLine += chunk;
			for (let end = pendingLine.indexOf("\n"); end >= 0; end = pendingLine.indexOf("\n")) {
				const line = pendingLine.slice(0, end);
				pendingLine = pendingLine.slice(end + 1);
				handle(JSON.parse(line) as ControlMessage);
			}
		});
		socket.on("error", (error: Error) => {
			ctx?.ui?.notify(`omp-hosted control channel: ${error.message}`, "error");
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
	const compaction = (running: boolean) => (_event: unknown, c: HostedContext): void => {
		compacting = running;
		changed(_event, c);
	};

	pi.on("session_start", hello);
	pi.on("session_switch", hello);
	for (const event of CHANGE_EVENTS) pi.on(event, changed);
	pi.on("auto_compaction_start", compaction(true));
	pi.on("session_before_compact", compaction(true));
	pi.on("auto_compaction_end", compaction(false));
	pi.on("session_compact", compaction(false));
}
