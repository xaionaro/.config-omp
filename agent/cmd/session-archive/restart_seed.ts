// session-archive restart's seed helper, loaded by pinned stock omp as its only extension in an isolated agent dir:
// it creates one fresh session linked to the archived predecessor and appends the operator's handoff as one
// namespaced custom message. session-archive verifies the journal it writes; this helper's exit status is never the
// success signal. After the journal is flushed and closed it writes the receipt {path, id} naming it.
import { readFileSync, writeFileSync } from "node:fs";
import { SessionManager } from "@oh-my-pi/pi-coding-agent";

export default async () => {
	const { RESTART_WORKSPACE, RESTART_STAGE, RESTART_PARENT, RESTART_SEED_FILE, RESTART_SEED_TYPE, RESTART_RECEIPT } = process.env;
	if (!RESTART_WORKSPACE || !RESTART_STAGE || !RESTART_PARENT || !RESTART_SEED_FILE || !RESTART_SEED_TYPE || !RESTART_RECEIPT) {
		throw new Error("session-archive restart: incomplete seed helper environment");
	}
	const seed = readFileSync(RESTART_SEED_FILE, "utf8");
	const sm = SessionManager.create(RESTART_WORKSPACE, RESTART_STAGE);
	try {
		await sm.newSession({ parentSession: RESTART_PARENT });
		sm.appendCustomMessageEntry(RESTART_SEED_TYPE, seed, true, {}, "agent");
		await sm.flush();
	} finally {
		await sm.close();
	}
	writeFileSync(RESTART_RECEIPT, JSON.stringify({ path: sm.getSessionFile(), id: sm.getSessionId() }));
};
