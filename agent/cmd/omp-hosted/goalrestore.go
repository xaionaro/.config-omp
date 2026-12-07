package main

import (
	"bufio"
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
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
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
// resume entry entryID: a mode_change to the goal mode of goalID, not a record that was already there, whose
// parent chain through the entries written since offset reaches stoppedLeaf, the leaf the predecessor stopped at.
// The journal must still be the placed file anchor: a rewrite since placement proves nothing. It returns the goal
// status that record persists (stock persists "budget-limited" for an exhausted budget).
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
	info, err := os.Stat(journal)
	if err != nil {
		return "", false, err
	}
	if identityOf(info) != anchor {
		return "", false, JournalReplacedError{Journal: journal}
	}
	status := ""
	parents := map[EntryID]EntryID{}
	found, err := scanAfter(journal, offset, func(e journalEntry) bool {
		parents[e.ID] = e.ParentID
		if e.ID != entryID || e.Type != modeChangeEntry || e.Mode != goalActiveMode || e.Data.Goal.ID != goalID {
			return false
		}
		status = e.Data.Goal.Status
		return true
	})
	if err != nil || !found {
		return "", false, err
	}
	// Walk up from the resume through what the successor wrote; the walk must leave it at the stopped leaf.
	parent := parents[entryID]
	for seen := 0; seen < len(parents); seen++ {
		next, written := parents[parent]
		if !written {
			break
		}
		parent = next
	}
	return status, parent == stoppedLeaf, nil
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

// ContinuationWitnessed reports whether journal holds, after offset, the native goal-continuation message messageID
// on the branch that grows from the resume entry resumeID: that custom_message, tagged goal-continuation, whose
// parent chain reaches resumeID.
//
// Example: ok, err := ContinuationWitnessed(journal, sizeAtStart, resumeID, started.EntryID).
func ContinuationWitnessed(
	journal string,
	offset int64,
	resumeID EntryID,
	turn TurnFingerprint,
) (bool, error) {
	branch := map[EntryID]struct{}{}
	matches := 0
	_, err := scanAfter(journal, offset, func(e continuationEntry) bool {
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

// AccountingAt returns the accounting of goalID's newest goal mode entry on the branch ending at leaf.
//
// Example: acc, found, err := AccountingAt(journal, "p", "G").
func AccountingAt(
	journal string,
	leaf EntryID,
	goalID GoalID,
) (GoalAccounting, bool, error) {
	type node struct {
		parent EntryID
		goal   bool
		acc    GoalAccounting
	}
	nodes := map[EntryID]node{}
	if _, err := scanAfter(journal, 0, func(e journalEntry) bool {
		n := node{parent: e.ParentID}
		if e.Type == modeChangeEntry && (e.Mode == goalActiveMode || e.Mode == goalPausedMode) && e.Data.Goal.ID == goalID {
			n.goal, n.acc = true, e.Data.Goal.GoalAccounting
		}
		nodes[e.ID] = n
		return false
	}); err != nil {
		return GoalAccounting{}, false, err
	}
	for id, steps := leaf, 0; id != "" && steps <= len(nodes); steps++ {
		n, ok := nodes[id]
		if !ok {
			break
		}
		if n.goal {
			return n.acc, true, nil
		}
		id = n.parent
	}
	return GoalAccounting{}, false, nil
}
