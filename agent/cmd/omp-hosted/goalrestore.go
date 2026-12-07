package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strconv"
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

	// goalActiveMode is stock's journal mode of an active goal (goals/runtime.ts persist "goal").
	//
	// Example: {"mode":"goal"}.
	goalActiveMode = "goal"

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
	Token       string       `json:"token"`
	Predecessor int          `json:"predecessor"`
	Successor   int          `json:"successor"`
	Journal     string       `json:"sessionFile"`
	SessionID   string       `json:"sessionId"`
	GoalID      string       `json:"goalId"`
	Cut         SealDecision `json:"cut"`
}

// NewGoalRestoreIntent makes an intent with a fresh random token.
//
// Example: intent, err := NewGoalRestoreIntent(1, 2, "/h/p/x.jsonl", "S", "G", SealForcedGoal).
func NewGoalRestoreIntent(
	predecessor int,
	successor int,
	journal string,
	sessionID string,
	goalID string,
	cut SealDecision,
) (GoalRestoreIntent, error) {
	token := make([]byte, intentTokenBytes)
	if _, err := rand.Read(token); err != nil {
		return GoalRestoreIntent{}, err
	}
	return GoalRestoreIntent{
		Token: hex.EncodeToString(token), Predecessor: predecessor, Successor: successor,
		Journal: journal, SessionID: sessionID, GoalID: goalID, Cut: cut,
	}, nil
}

// modeChangeRecord is the part of a journal line GoalResumeDurable reads.
//
// Example: {"type":"mode_change","mode":"goal","data":{"goal":{"id":"G","status":"active"}}}.
type modeChangeRecord struct {
	Type string `json:"type"`
	Mode string `json:"mode"`
	Data struct {
		Goal struct {
			ID string `json:"id"`
		} `json:"goal"`
	} `json:"data"`
}

// GoalResumeDurable reports whether journal holds, after offset (its size when the successor started), an
// active-goal record of goalID: the successor's own durable resume, not a record that was already there.
//
// Example: ok, err := GoalResumeDurable(journal, sizeAtStart, intent.GoalID).
func GoalResumeDurable(
	journal string,
	offset int64,
	goalID string,
) (_ bool, _err error) {
	f, err := os.Open(journal)
	if err != nil {
		return false, err
	}
	defer func() {
		if closeErr := f.Close(); _err == nil {
			_err = closeErr
		}
	}()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return false, err
	}
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		var rec modeChangeRecord
		if json.Unmarshal(line, &rec) == nil && rec.Type == modeChangeEntry && rec.Mode == goalActiveMode &&
			rec.Data.Goal.ID == goalID {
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
