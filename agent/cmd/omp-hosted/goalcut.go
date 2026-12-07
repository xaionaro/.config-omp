package main

import (
	"context"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
	"github.com/fsnotify/fsnotify"
)

// Active-goal maintenance (the drain-free C4 amendment): below the ceiling a busy active goal is never cut; its
// journal waits, reported as an unmet bound, until the goal reaches a quiet point, where stock's own pause fences it,
// or until 200 MiB, the only mid-turn cut. Either cut continues the same goal in a C4 successor whose resume the
// launcher confirms in the journal before ingress reopens. Records resolve only on what actually happened.

const (
	// forcedGoalWarning is shown before the only mid-turn cut of an active goal.
	//
	// Example: printed when a busy goal's journal reaches 200 MiB.
	forcedGoalWarning = "omp-hosted: the journal reached 200 MiB while the goal was working; stopping it now. The " +
		"interrupted step continues from the journal and may repeat effects it already had (commands, commits, messages)."

	// forcedSealWarning is shown before the only mid-turn cut of a non-goal session.
	//
	// Example: printed when a busy session's journal reaches 200 MiB.
	forcedSealWarning = "omp-hosted: the journal reached 200 MiB mid-turn; stopping the session now. Unfinished work " +
		"continues natively and may repeat effects it already had; queued input will not be replayed and may need to " +
		"be entered again."
)

// deferBusy starts or continues the wait of a busy session below the ceiling: the first time it writes the
// unmet-bound record and shows the one warning; ingress stays open, nothing is cut, and later growth only updates the
// record.
//
// Example: m.deferBusy(ctx, s, status).
func (m Maintainer) deferBusy(
	ctx context.Context,
	s *session,
	status ControlMessage,
) {
	if s.record != nil {
		return
	}
	goalID := ""
	if ParseGoalStatus(status.Goal) == GoalActive {
		goalID = status.GoalID
	}
	id := JournalIdentity{Generation: s.gen.Number, Journal: s.journal, SessionID: s.id, GoalID: goalID}
	record, warn, err := EnterUnmetBound(m.UnmetDir, id, time.Now().UTC(), s.size)
	if err != nil {
		logger.Warnf(ctx, "omp-hosted: unmet-bound record: %v", err)
	}
	s.record = record
	if warn {
		m.Term.Notice(id.Warning())
		logger.Infof(ctx, "omp-hosted: %s is %d bytes; waiting for a quiet point", s.journal, s.size)
	}
}

// fence asks the generation to fence the active goal goalID and waits for the answer; false leaves the goal as the
// extension left it (its own pause undone) and the cut is not taken.
//
// Example: if !m.fence(ctx, s, goalID) { reopen ingress }.
func (m Maintainer) fence(
	ctx context.Context,
	s *session,
	goalID string,
) bool {
	s.seq++
	seq := s.seq
	if err := m.Control.Send(ControlMessage{Op: OpFence, Seq: seq, GoalID: goalID}); err != nil {
		return false
	}
	for {
		select {
		case msg := <-m.Control.Events():
			if msg.Generation == s.gen.Number && msg.Op == OpFenced && msg.Seq == seq {
				s.seq = 0
				return msg.OK
			}
		case <-s.gen.Exited():
			return false
		case <-ctx.Done():
			_ = m.Control.Send(ControlMessage{Op: OpUnfence})
			return false
		}
	}
}

// continueGoal arms the C4 successor with a one-use intent, waits for its resume report, confirms it only when the
// successor's own active record of the goal is durable in the journal after offset, and returns the outcome; a
// refusal, a missing record or the budget's end is ContinuationFailed and is never retried.
//
// Example: c := m.continueGoal(ctx, s, watcher, 1, SealQuiet, goalID, sizeAtStart).
func (m Maintainer) continueGoal(
	ctx context.Context,
	s *session,
	watcher *fsnotify.Watcher,
	predecessor int,
	cut SealDecision,
	goalID string,
	offset int64,
) ContinuationOutcome {
	intent, err := NewGoalRestoreIntent(predecessor, s.gen.Number, s.journal, s.id, goalID, cut)
	if err != nil {
		return ContinuationFailed
	}
	if err := m.Control.Send(ControlMessage{Op: OpArm, Intent: &intent}); err != nil {
		return ContinuationFailed
	}
	resumed, err := m.awaitResumed(ctx, s, intent.Token)
	if err != nil || !resumed.OK {
		return ContinuationFailed
	}
	durable := m.awaitDurableResume(ctx, s, watcher, offset, goalID)
	if err := m.Control.Send(ControlMessage{Op: OpConfirm, Token: intent.Token, OK: durable}); err != nil || !durable {
		return ContinuationFailed
	}
	if ParseGoalStatus(resumed.Goal) != GoalActive {
		return ContinuationGated
	}
	return ContinuationAdmitted
}

// awaitResumed waits for the successor's resume report for token.
//
// Example: msg, err := m.awaitResumed(ctx, s, token).
func (m Maintainer) awaitResumed(
	ctx context.Context,
	s *session,
	token string,
) (ControlMessage, error) {
	for {
		select {
		case msg := <-m.Control.Events():
			if msg.Generation == s.gen.Number && msg.Op == OpResumed && msg.Token == token {
				return msg, nil
			}
		case <-s.gen.Exited():
			return ControlMessage{}, GenerationExitedError{Number: s.gen.Number}
		case <-ctx.Done():
			return ControlMessage{}, ctx.Err()
		}
	}
}

// awaitDurableResume checks the journal for the successor's resume record and re-checks on every write to it until
// the record appears or ctx ends.
//
// Example: ok := m.awaitDurableResume(ctx, s, watcher, offset, goalID).
func (m Maintainer) awaitDurableResume(
	ctx context.Context,
	s *session,
	watcher *fsnotify.Watcher,
	offset int64,
	goalID string,
) bool {
	for {
		ok, err := GoalResumeDurable(s.journal, offset, goalID)
		if err != nil || ok {
			return ok
		}
		select {
		case <-watcher.Events:
		case <-watcher.Errors:
		case <-s.gen.Exited():
			return false
		case <-ctx.Done():
			return false
		}
	}
}

// recordOutcome records a cut's archive and continuation outcomes: a goal cut, or any cut of a journal that already
// has a record, resolves the record only on a proven outcome; a cut that left the bound unmet without a record gets
// one, so the unmet bound is always reported.
//
// Example: m.recordOutcome(ctx, s, SealQuiet, sealed, Resolution{Archive: PlacePlaced, Size: size}).
func (m Maintainer) recordOutcome(
	ctx context.Context,
	s *session,
	cut SealDecision,
	sealed ControlMessage,
	r Resolution,
) {
	switch cut {
	case SealQuiet, SealNormal:
		r.Kind = ResolvedQuiet
	default:
		r.Kind = ResolvedCeiling
	}
	r.Goal = SuccessorFor(cut) == SuccessorGoalRestore
	if !r.Goal && s.record != nil && s.record.Identity.GoalID != "" {
		r.Kind = ResolvedGoalLeft
	}
	if s.record == nil && r.proves() {
		return
	}
	if s.record == nil {
		id := JournalIdentity{Generation: s.gen.Number, Journal: s.journal, SessionID: s.id, GoalID: sealed.GoalID}
		record, _, err := EnterUnmetBound(m.UnmetDir, id, time.Now().UTC(), s.size)
		if err != nil {
			logger.Warnf(ctx, "omp-hosted: unmet-bound record: %v", err)
			return
		}
		s.record = record
	}
	if err := s.record.Resolve(m.UnmetDir, r); err != nil {
		logger.Warnf(ctx, "omp-hosted: unmet-bound record: %v", err)
	}
	if s.record.State == UnmetResolved {
		s.record = nil
	}
}

// placeAfterExit handles a generation that exited on its own with an unmet bound outstanding: once the family
// settled, it places the stopped journal if still oversized and records the result as a restart resolution; it
// never relaunches and never arms a goal continuation.
//
// Example: m.placeAfterExit(ctx, s, settleErr).
func (m Maintainer) placeAfterExit(
	ctx context.Context,
	s *session,
	settleErr error,
) {
	if s.record == nil || settleErr != nil || s.journal == "" || TriggerFor(s.size) == TriggerNone {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, handoffBudget)
	defer cancel()
	outcome, report, err := m.place(ctx, s.journal)
	if err != nil {
		logger.Warnf(ctx, "omp-hosted: placing %s after exit: %v", s.journal, err)
	}
	if err := s.record.Resolve(m.UnmetDir, Resolution{Kind: ResolvedRestart, Archive: outcome, Size: report.Size}); err != nil {
		logger.Warnf(ctx, "omp-hosted: unmet-bound record: %v", err)
	}
}
