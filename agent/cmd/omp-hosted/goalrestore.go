package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strconv"
	"time"
)

// C4 handoff for an active goal: instead of stock --restore (which would re-run the interrupted turn and its
// children), the successor starts with `--resume F --omp-hosted-goal-restore /goal-restore`. The extension's
// /goal-restore command resumes the same native goal once, but only when the launcher armed it with a one-use intent
// bound to this handoff, and it returns to stock startup only after the launcher saw the successor's own new
// active-goal record in the exact journal. Without the extension the flag fails stock's CLI parse, so the command
// can never reach the model as a prompt.

const (
	// goalRestoreFlag is the extension's Boolean flag that must accompany the command; stock rejects it unknown.
	//
	// Example: --omp-hosted-goal-restore.
	goalRestoreFlag = "--omp-hosted-goal-restore"

	// goalRestoreCommand is the extension command the successor runs as its startup input.
	//
	// Example: /goal-restore.
	goalRestoreCommand = "/goal-restore"

	// resumeFlag is stock's flag opening an existing session.
	//
	// Example: --resume /h/p/x.jsonl.
	resumeFlag = "--resume"

	// modeChangeEntry is stock's journal entry type for a mode transition.
	//
	// Example: {"type":"mode_change","mode":"goal",...}.
	modeChangeEntry = "mode_change"

	// customMessageEntry is stock's journal entry type for a custom message.
	//
	// Example: {"type":"custom_message","customType":"goal-continuation",...}.
	customMessageEntry = "custom_message"

	// goalContinuationType tags stock's native goal continuation message.
	//
	// Example: {"customType":"goal-continuation"}.
	goalContinuationType = "goal-continuation"

	// goalBudgetLimited is the goal status stock persists when the goal's budget is spent: a native gate.
	//
	// Example: {"goal":{"status":"budget-limited"}}.
	goalBudgetLimited = "budget-limited"

	// goalActiveStatus is the goal status stock persists for a running goal.
	//
	// Example: {"goal":{"status":"active"}}.
	goalActiveStatus = "active"

	// customEntry is stock's journal entry type for an extension or session marker that is no message.
	//
	// Example: {"type":"custom","customType":"session_exit"}.
	customEntry = "custom"

	// messageEntry is stock's journal entry type for a conversation message.
	//
	// Example: {"type":"message","message":{"role":"assistant"}}.
	messageEntry = "message"

	// sessionExitType marks stock's own record of a session ending, written by the stopped generation.
	//
	// Example: {"type":"custom","customType":"session_exit","data":{"reason":"sigterm"}}.
	sessionExitType = "session_exit"

	// sessionActivationType marks stock's own record of a session reopening, written by the successor.
	//
	// Example: {"type":"custom","customType":"session_activation"}.
	sessionActivationType = "session_activation"

	// sessionEntry is stock's journal header type; its id is the session ID.
	//
	// Example: {"type":"session","version":3,"id":"S"}.
	sessionEntry = "session"

	// goalActiveMode is stock's journal mode of an active goal (goals/runtime.ts persist "goal").
	//
	// Example: {"mode":"goal"}.
	goalActiveMode = "goal"

	// goalPausedMode is stock's journal mode of a paused goal (goals/runtime.ts persist "goal_paused").
	//
	// Example: {"mode":"goal_paused"}.
	goalPausedMode = "goal_paused"

	// intentTokenBytes is the size of an intent's random token.
	//
	// Example: 16 bytes, 32 hex digits.
	intentTokenBytes = 16
)

// Successor is the stock startup a cut leads to.
//
// Example: SuccessorFor(SealQuiet) is SuccessorGoalRestore.
type Successor int

const (
	// SuccessorRestore is stock --restore: the interrupted turn and its children continue natively.
	//
	// Example: a non-goal session cut at a quiet point.
	SuccessorRestore Successor = iota
	// SuccessorGoalRestore is the C4 startup that resumes the same goal once.
	//
	// Example: an active goal fenced at a quiet point.
	SuccessorGoalRestore
)

// SuccessorFor returns the successor a cut leads to: an active-goal cut resumes the goal through C4, every other
// cut restores natively; the two are never combined for one attempt.
//
// Example: SuccessorFor(decision).Args(runtimeArgs, journal).
func SuccessorFor(cut SealDecision) Successor {
	switch cut {
	case SealQuiet, SealForcedGoal:
		return SuccessorGoalRestore
	default:
		return SuccessorRestore
	}
}

// Args returns the successor's stock arguments: the predecessor's runtime options, then the session selection.
//
// Example: SuccessorRestore.Args([]string{"--model", "m"}, "/h/p/x.jsonl").
func (s Successor) Args(
	runtime []string,
	journal string,
) []string {
	args := append([]string(nil), runtime...)
	switch s {
	case SuccessorGoalRestore:
		return append(args, resumeFlag, journal, goalRestoreFlag, goalRestoreCommand)
	default:
		return append(args, restoreFlag, journal)
	}
}

// GoalRestoreIntent is the one-use authorization for one C4 handoff: which journal, session and native goal it may
// resume, between which generations, after which kind of cut.
//
// Example: intent, err := NewGoalRestoreIntent(1, 2, journal, sessionID, goalID, SealQuiet).
type GoalRestoreIntent struct {
	Token       IntentToken      `json:"token"`
	Predecessor GenerationNumber `json:"predecessor"`
	Successor   GenerationNumber `json:"successor"`
	Journal     string           `json:"sessionFile"`
	SessionID   SessionID        `json:"sessionId"`
	GoalID      GoalID           `json:"goalId"`
	Cut         SealDecision     `json:"cut"`
	// StoppedLeaf is the branch leaf the predecessor stopped at; the successor resumes only on that branch.
	StoppedLeaf EntryID `json:"stoppedLeaf"`
	// Accounting is the goal's accounting at StoppedLeaf; stock's startup pause keeps it unchanged.
	Accounting GoalAccounting `json:"accounting"`
}

// NewGoalRestoreIntent makes an intent with a fresh random token.
//
// Example: intent, err := NewGoalRestoreIntent(1, 2, "/h/p/x.jsonl", "S", "G", SealForcedGoal).
func NewGoalRestoreIntent(
	predecessor GenerationNumber,
	successor GenerationNumber,
	journal string,
	sessionID SessionID,
	goalID GoalID,
	cut SealDecision,
) (GoalRestoreIntent, error) {
	token := make([]byte, intentTokenBytes)
	if _, err := rand.Read(token); err != nil {
		return GoalRestoreIntent{}, err
	}
	return GoalRestoreIntent{
		Token: IntentToken(hex.EncodeToString(token)), Predecessor: predecessor, Successor: successor,
		Journal: journal, SessionID: sessionID, GoalID: goalID, Cut: cut,
	}, nil
}

// journalEntry is the part of a journal line the C4 checks read.
//
// Example: {"type":"mode_change","id":"r","parentId":"p","mode":"goal","data":{"goal":{"id":"G","status":"active"}}}.
type journalEntry struct {
	Type       string  `json:"type"`
	ID         EntryID `json:"id"`
	ParentID   EntryID `json:"parentId"`
	Mode       string  `json:"mode"`
	CustomType string  `json:"customType"`
	Data       struct {
		Goal struct {
			ID     GoalID `json:"id"`
			Status string `json:"status"`
			GoalAccounting
		} `json:"goal"`
	} `json:"data"`
	Message struct {
		Role       string       `json:"role"`
		StopReason string       `json:"stopReason"`
		Content    emptyContent `json:"content"`
	} `json:"message"`
}

// emptyContent records only whether a message's content is the empty array, never the content itself, so a scan
// over a journal of large replies keeps none of them.
//
// Example: stock's empty aborted reply {"content":[]} decodes to true.
type emptyContent bool

// UnmarshalJSON sets c to whether data is the empty JSON array.
//
// Example: json.Unmarshal(line, &entry) fills entry.Message.Content.
func (c *emptyContent) UnmarshalJSON(data []byte) error {
	*c = emptyContent(bytes.Equal(bytes.TrimSpace(data), []byte("[]")))
	return nil
}

// isGoalMode reports whether e is a mode_change of goalID to mode.
//
// Example: if e.isGoalMode(goalPausedMode, intent.GoalID) { it is the startup pause }.
func (e journalEntry) isGoalMode(
	mode string,
	goalID GoalID,
) bool {
	return e.Type == modeChangeEntry && e.Mode == mode && e.Data.Goal.ID == goalID
}

// isStockPassage reports whether e is one of the entries stock itself writes between a signal stop and the
// successor's startup pause, and nothing else: its session_exit and session_activation markers and the empty
// aborted assistant reply of the interrupted turn (observed on stock 19.4.8).
//
// Example: a pause whose parent chain to the stopped leaf holds only such entries descends from that leaf.
func (e journalEntry) isStockPassage() bool {
	switch {
	case e.Type == customEntry && (e.CustomType == sessionExitType || e.CustomType == sessionActivationType):
		return true
	case e.Type == messageEntry:
		return e.Message.Role == "assistant" && e.Message.StopReason == "aborted" && bool(e.Message.Content)
	default:
		return false
	}
}

// scanAfter calls visit for each decodable entry of journal after offset until visit returns true or the file
// ends; it reports whether visit stopped it.
//
// Example: found, err := scanAfter(journal, offset, func(e journalEntry) bool { return e.ID == id }).
func scanAfter[E any](
	journal string,
	offset int64,
	visit func(E) bool,
) (_ bool, _err error) {
	f, err := os.Open(journal)
	if err != nil {
		return false, err
	}
	defer func() { _err = errors.Join(_err, f.Close()) }()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return false, err
	}
	return scanEntries(f, visit)
}

// openJournal opens a journal for an anchored read; the identity check runs on what it returns.
//
// Example: f, err := openJournal("/h/p/x.jsonl").
var openJournal = os.Open

// scanAnchored is scanAfter on the placed file anchor itself, from offset up to end (end < 0: its current end):
// the opened file must be anchor, so a file installed at the path at any moment proves nothing.
//
// Example: found, err := scanAnchored(journal, anchor, offset, -1, visit).
func scanAnchored[E any](
	journal string,
	anchor fileIdentity,
	offset int64,
	end int64,
	visit func(E) bool,
) (_ bool, _err error) {
	f, err := openJournal(journal)
	if err != nil {
		return false, err
	}
	defer func() { _err = errors.Join(_err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if identityOf(info) != anchor {
		return false, JournalReplacedError{Journal: journal}
	}
	if end < 0 {
		end = info.Size()
	}
	return scanEntries(io.NewSectionReader(f, offset, end-offset), visit)
}

// scanEntries calls visit for each decodable JSON line of r until visit returns true or r ends; it reports whether
// visit stopped it.
//
// Example: found, err := scanEntries(f, visit).
func scanEntries[E any](
	r io.Reader,
	visit func(E) bool,
) (bool, error) {
	lines := bufio.NewReader(r)
	for {
		line, err := lines.ReadBytes('\n')
		var e E
		if json.Unmarshal(line, &e) == nil && visit(e) {
			return true, nil
		}
		switch {
		case err == nil:
		case errors.Is(err, io.EOF):
			return false, nil
		default:
			return false, err
		}
	}
}

// ResumeRecord finds, after offset (the journal's size when the successor started), the successor's reported
// resume entry entryID: a mode_change of goalID to the goal mode persisting the status a resume can have (active,
// or stock's budget-limited gate), written directly on stock's startup pause of that goal, which in turn descends
// from stoppedLeaf, the leaf the predecessor stopped at, through stock's own passage entries only. It reads the
// placed file anchor itself: a rewrite or substitute since placement proves nothing. It returns the persisted
// status.
//
// Example: status, ok, err := ResumeRecord(journal, anchor, sizeAtStart, intent.GoalID, resumed.EntryID, leaf).
func ResumeRecord(
	journal string,
	anchor fileIdentity,
	offset int64,
	goalID GoalID,
	entryID EntryID,
	stoppedLeaf EntryID,
) (string, bool, error) {
	if entryID == "" || stoppedLeaf == "" {
		return "", false, nil
	}
	written := map[EntryID]journalEntry{}
	found, err := scanAnchored(journal, anchor, offset, -1,
		// collect what the successor wrote, up to the reported resume entry.
		//
		// Example: written["r"] is the resume once visit returns true for it.
		func(e journalEntry) bool {
			written[e.ID] = e
			return e.ID == entryID
		})
	if err != nil || !found {
		return "", false, err
	}
	resume := written[entryID]
	status := resume.Data.Goal.Status
	if !resume.isGoalMode(goalActiveMode, goalID) || (status != goalActiveStatus && status != goalBudgetLimited) {
		return "", false, nil
	}
	pause, ok := written[resume.ParentID]
	if !ok || !pause.isGoalMode(goalPausedMode, goalID) {
		return "", false, nil
	}
	// Up from the pause through what the successor wrote: only stock's passage entries, then the stopped leaf.
	parent := pause.ParentID
	for range len(written) {
		e, ok := written[parent]
		if !ok {
			break
		}
		if !e.isStockPassage() {
			return "", false, nil
		}
		parent = e.ParentID
	}
	if parent != stoppedLeaf {
		return "", false, nil
	}
	return status, true, nil
}

// JournalReplacedError is a journal whose file changed identity after placement, so no record in it can confirm
// a handoff.
//
// Example: JournalReplacedError{Journal: "/h/p/x.jsonl"}.
type JournalReplacedError struct {
	Journal string
}

// Error names the journal.
//
// Example: `"/h/p/x.jsonl" was replaced after placement`.
func (e JournalReplacedError) Error() string {
	return strconv.Quote(e.Journal) + " was replaced after placement"
}

// ContinuationWitnessed reports whether the placed file anchor at journal holds, after offset, exactly one native
// goal-continuation message matching turn on the branch that grows from the resume entry resumeID: a custom_message
// tagged goal-continuation whose parent chain reaches resumeID. A substitute at the path proves nothing.
//
// Example: ok, err := ContinuationWitnessed(journal, anchor, sizeAtStart, resumeID, turn).
func ContinuationWitnessed(
	journal string,
	anchor fileIdentity,
	offset int64,
	resumeID EntryID,
	turn TurnFingerprint,
) (bool, error) {
	branch := map[EntryID]struct{}{}
	matches := 0
	_, err := scanAnchored(journal, anchor, offset, -1,
		// grow the resumed branch and count the tagged messages on it that match turn.
		//
		// Example: the goal-continuation message c on the resume r counts once.
		func(e continuationEntry) bool {
			_, onBranch := branch[e.ParentID]
			switch {
			case e.ID == resumeID && resumeID != "":
				branch[e.ID] = struct{}{}
				return false
			case !onBranch:
				return false
			}
			branch[e.ID] = struct{}{}
			if e.Type == customMessageEntry && e.CustomType == goalContinuationType && turn.matches(e) {
				matches++
			}
			return false
		})
	return err == nil && matches == 1, err
}

// TurnFingerprint identifies the native continuation message a turn carried: stock's own message timestamp (ms)
// and the SHA-256 of its text content, as the extension saw them as that turn's input.
//
// Example: TurnFingerprint{Timestamp: 1765000000000, Digest: "ab12..."}.
type TurnFingerprint struct {
	Timestamp int64
	Digest    string
}

// matches reports whether journal entry e is the message turn names: the same timestamp, which stock keeps on the
// entry, and the same text content.
//
// Example: if turn.matches(e) { count it }.
func (turn TurnFingerprint) matches(e continuationEntry) bool {
	at, err := time.Parse(time.RFC3339Nano, e.Timestamp)
	if err != nil || turn.Timestamp == 0 || at.UnixMilli() != turn.Timestamp {
		return false
	}
	var text string
	if json.Unmarshal(e.Content, &text) != nil {
		return false
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:]) == turn.Digest
}

// continuationEntry is a journal entry read for a continuation witness: the tree fields, the tag, and a custom
// message's timestamp and content.
//
// Example: {"type":"custom_message","id":"c","parentId":"r","customType":"goal-continuation","content":"go","timestamp":"2026-12-07T10:00:00.000Z"}.
type continuationEntry struct {
	Type       string          `json:"type"`
	ID         EntryID         `json:"id"`
	ParentID   EntryID         `json:"parentId"`
	CustomType string          `json:"customType"`
	Timestamp  string          `json:"timestamp"`
	Content    json.RawMessage `json:"content"`
}

// GoalRestoreError is a C4 handoff that did not end in a confirmed resume of the same goal.
//
// Example: GoalRestoreError{GoalID: "G", Reason: "no durable resume record"}.
type GoalRestoreError struct {
	GoalID string
	Reason string
}

// Error names the goal and the reason.
//
// Example: `goal "G" not resumed: no durable resume record`.
func (e GoalRestoreError) Error() string {
	return "goal " + strconv.Quote(e.GoalID) + " not resumed: " + e.Reason
}

// GoalAccounting is a goal's budget accounting as stock records it in its mode entries; the numbers keep their
// JSON spelling, so the extension compares exactly what stock wrote.
//
// Example: GoalAccounting{TokensUsed: "10", TimeUsedSeconds: "2", TokenBudget: "100"}.
type GoalAccounting struct {
	TokensUsed      json.Number `json:"tokensUsed,omitempty"`
	TimeUsedSeconds json.Number `json:"timeUsedSeconds,omitempty"`
	TokenBudget     json.Number `json:"tokenBudget,omitempty"`
}

// StoppedGoal is the branch a stopped predecessor's journal replays to and the goal's accounting there: what a C4
// intent arms.
//
// Example: StoppedGoal{Leaf: "q", Accounting: GoalAccounting{TokensUsed: "12"}}.
type StoppedGoal struct {
	Leaf       EntryID
	Accounting GoalAccounting
}

// replayEntry is the part of a journal line stock's replay leaf and the goal accounting depend on: the tree, the
// captured active leaf of an off-branch entry, and a goal mode's facts; no message payload.
//
// Example: {"type":"sampling_change","id":"s","parentId":"q","activeLeafId":"q"}.
type replayEntry struct {
	Type         string     `json:"type"`
	ID           EntryID    `json:"id"`
	ParentID     EntryID    `json:"parentId"`
	ActiveLeafID activeLeaf `json:"activeLeafId"`
	Mode         string     `json:"mode"`
	Data         struct {
		Goal struct {
			ID GoalID `json:"id"`
			GoalAccounting
		} `json:"goal"`
	} `json:"data"`
}

// activeLeaf is an entry's captured active leaf: absent (the entry selects itself on replay), null (it clears the
// leaf) or an entry ID.
//
// Example: stock's late usage {"activeLeafId":"q"} replays to q, not to itself.
type activeLeaf struct {
	Set bool
	ID  *EntryID
}

// UnmarshalJSON records that the field is present, and its ID unless it is null.
//
// Example: json.Unmarshal(line, &entry) fills entry.ActiveLeafID.
func (a *activeLeaf) UnmarshalJSON(data []byte) error {
	a.Set = true
	return json.Unmarshal(data, &a.ID)
}

// selects returns the leaf replaying e selects, as stock's sessionEntryLeafId does, and false when it clears it.
//
// Example: leaf, ok := e.selects().
func (e replayEntry) selects() (EntryID, bool) {
	switch {
	case !e.ActiveLeafID.Set:
		return e.ID, true
	case e.ActiveLeafID.ID == nil:
		return "", false
	default:
		return *e.ActiveLeafID.ID, true
	}
}

// replayNode is what StoppedBranch keeps of one entry: its parent and, for the goal's mode entries, the accounting.
//
// Example: replayNode{Parent: "p", Goal: true, Accounting: acc}.
type replayNode struct {
	Parent     EntryID
	Goal       bool
	Accounting GoalAccounting
}

// StoppedBranch returns the branch the predecessor actually stopped on, read from the placed file anchor up to end
// (its size at placement): the journal must be the session sessionID's own (its first stock session header names
// it); its leaf is the one stock's replay of those bytes selects (resolveSessionLeafId: the last entry's captured
// active leaf or itself, else the newest self-selecting entry), and it must be sampled, the leaf of the final busy
// sample, or descend from it. The accounting is that of goalID's newest goal mode entry on that branch.
//
// Example: stopped, err := StoppedBranch(journal, anchor, size, "S", sealed.LeafID, "G").
func StoppedBranch(
	journal string,
	anchor fileIdentity,
	end int64,
	sessionID SessionID,
	sampled EntryID,
	goalID GoalID,
) (StoppedGoal, error) {
	// fail reports that no stopped branch can be armed, and why.
	//
	// Example: return fail("the journal replays to no leaf").
	fail := func(reason string) (StoppedGoal, error) {
		return StoppedGoal{}, StoppedBranchError{Journal: journal, Reason: reason}
	}
	header := false
	headerOK := false
	nodes := map[EntryID]replayNode{}
	var last replayEntry
	var newestSelf EntryID
	if _, err := scanAnchored(journal, anchor, 0, end,
		// replay one entry: the first header names the session; title slots and other ID-less lines are no entries.
		//
		// Example: a sampling_change keeps the leaf it captured.
		func(e replayEntry) bool {
			switch {
			case e.Type == sessionEntry && !header:
				header, headerOK = true, string(e.ID) == string(sessionID)
				return !headerOK
			case e.ID == "":
				return false
			}
			n := replayNode{Parent: e.ParentID}
			if e.Type == modeChangeEntry && (e.Mode == goalActiveMode || e.Mode == goalPausedMode) && e.Data.Goal.ID == goalID {
				n.Goal, n.Accounting = true, e.Data.Goal.GoalAccounting
			}
			nodes[e.ID] = n
			if leaf, ok := e.selects(); ok && leaf == e.ID {
				newestSelf = e.ID
			}
			last = e
			return false
		}); err != nil {
		return StoppedGoal{}, err
	}
	if !headerOK {
		return fail("the journal is not the session's own")
	}
	leaf, ok := last.selects()
	if _, exists := nodes[leaf]; ok && !exists {
		leaf = newestSelf
	}
	if !ok || leaf == "" {
		return fail("the journal replays to no leaf")
	}
	onSampled := false
	var accounting *GoalAccounting
	id := leaf
	for range len(nodes) {
		n, exists := nodes[id]
		if !exists {
			break
		}
		if n.Goal && accounting == nil {
			accounting = &n.Accounting
		}
		onSampled = onSampled || id == sampled
		if onSampled && accounting != nil {
			return StoppedGoal{Leaf: leaf, Accounting: *accounting}, nil
		}
		id = n.Parent
	}
	if !onSampled {
		return fail("the replayed leaf is not on the sampled branch")
	}
	return fail("no accounting of the goal on the stopped branch")
}

// StoppedBranchError is a stopped journal from which no exact stopped branch and accounting can be armed.
//
// Example: StoppedBranchError{Journal: "/h/p/x.jsonl", Reason: "the branch forked after the final sample"}.
type StoppedBranchError struct {
	Journal string
	Reason  string
}

// Error names the journal and the reason.
//
// Example: `no stopped branch in "/h/p/x.jsonl": the branch forked after the final sample`.
func (e StoppedBranchError) Error() string {
	return "no stopped branch in " + strconv.Quote(e.Journal) + ": " + e.Reason
}
