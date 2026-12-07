package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
	"github.com/fsnotify/fsnotify"
	"omp.local/stockbuild"
)

// Active-goal maintenance (the drain-free C4 amendment): below the ceiling a busy active goal is never cut; its
// journal waits, reported as an unmet bound, until the goal reaches a quiet point or 200 MiB, the only mid-turn cut.
// The cut stops the generation by signal; stock's own startup pause holds the goal in the C4 successor, which
// resumes it on the stopped branch; the launcher confirms that resume in the journal before ingress reopens. Records resolve only on what actually happened.

const (
	// forcedGoalWarning is shown before the only mid-turn cut of an active goal.
	//
	// Example: printed when a busy goal's journal reaches 200 MiB.
	forcedGoalWarning = "omp-hosted: the journal reached 200 MiB while the goal was working; stopping it now. The " +
		"interrupted step continues from the journal and may repeat effects it already had (commands, commits, " +
		"messages); queued input will not be replayed and may need to be entered again."

	// forcedSealWarning is shown before the only mid-turn cut of a non-goal session.
	//
	// Example: printed when a busy session's journal reaches 200 MiB.
	// settledCutWarning announces a cut at a settled point above the bound, before the final check.
	//
	// Example: shown once the session is idle with a 150 MiB journal.
	settledCutWarning = "omp-hosted: the journal passed 100 MiB; restarting this session now to archive it. A " +
		"turn started at this moment may be interrupted and redone, repeating effects it already had; worktrees " +
		"this session created are kept."

	// forcedCutDroppedNotice withdraws a ceiling warning whose cut was not taken because the session or journal
	// changed before the signal.
	//
	// Example: the journal was rewritten below 200 MiB while stock omp was being selected.
	forcedCutDroppedNotice = "omp-hosted: the session or its journal changed before the stop; nothing was stopped, " +
		"and the session goes on"

	forcedSealWarning = "omp-hosted: the journal reached 200 MiB mid-turn; stopping the session now. Unfinished work " +
		"continues natively and may repeat effects it already had; queued input will not be replayed and may need to " +
		"be entered again."

	// unmetReasonUnknownMode is the recorded reason of a journal over the bound whose goal mode cannot be read.
	//
	// Example: a generation without mode control.
	unmetReasonUnknownMode = "goal mode unknown; no cut can be authorized"
)

// deferBusy starts or continues the wait of a session over the bound that cannot be cut now (busy below the
// ceiling, or of unknown mode): the first time it writes the unmet-bound record with reason (empty: the busy
// reason of its identity) and shows the one warning; ingress stays open, nothing is cut, and later growth only
// updates the record.
//
// Example: m.deferBusy(ctx, s, status, "").
func (m Maintainer) deferBusy(
	ctx context.Context,
	s *session,
	status ControlMessage,
	reason string,
) {
	if s.record != nil {
		// The first warning stands; a real change of reason is recorded and logged, not shown again.
		if reason == "" {
			reason = waitReason(s.record.Identity)
		}
		changed, err := s.record.SetReason(m.UnmetDir, reason)
		switch {
		case err != nil:
			logger.Warnf(ctx, "omp-hosted: unmet-bound record: %v", err)
		case changed:
			logger.Warnf(ctx, "omp-hosted: %s is still not archived, now because %s", s.journal, reason)
		}
		return
	}
	goalID := ""
	if ParseGoalStatus(status.Goal) == GoalActive {
		goalID = string(status.GoalID)
	}
	id := JournalIdentity{Generation: int(s.gen.Number), Journal: s.journal, SessionID: string(s.id), GoalID: goalID, Version: s.version}
	// The one warning names the actual reason no cut is taken; only a busy wait (no reason) uses the busy wording.
	m.Term.Notice(unmetWarning(id, reason))
	if reason == "" {
		reason = waitReason(id)
	}
	record, err := EnterUnmetBound(m.UnmetDir, id, time.Now().UTC(), s.size, reason)
	if err != nil {
		logger.Warnf(ctx, "omp-hosted: unmet-bound record: %v", err)
	}
	s.record = record
	logger.Warnf(ctx, "omp-hosted: %s is %d bytes and not archived: %s", s.journal, s.size, reason)
}

// continueGoal arms the C4 successor with a one-use intent and waits for its resume report naming the new native
// resume entry. The intent names the branch the predecessor actually stopped at: stoppedLeaf (its final sample) or
// the single chain stock durably grew from it before the stop, with the goal's accounting there, both read from the
// session's own placed file anchor; without them nothing is armed. It confirms the startup command only when that
// exact entry, for the same goal, is durable in the anchored journal after offset, directly on stock's startup
// pause descending from the stopped leaf, and the successor's stream neither ended nor switched meanwhile; it does
// not wait for the continuation there, which stock schedules only after the command returns. A resume that stock
// persisted budget-limited is Gated. Otherwise the goal counts as admitted only on the successor's first native
// continuation turn: stock's goal-continuation message on the branch grown from the resume entry, and the
// extension's report that a run started with it, in either order. A refusal, a missing record or the budget's end
// without that witness is ContinuationFailed and is never retried.
//
// Example: c := m.continueGoal(ctx, s, watcher, 1, SealQuiet, goalID, sealed.LeafID, placed, sizeAtStart).
func (m Maintainer) continueGoal(
	ctx context.Context,
	s *session,
	watcher *fsnotify.Watcher,
	predecessor GenerationNumber,
	cut SealDecision,
	goalID GoalID,
	stoppedLeaf EntryID,
	anchor fileIdentity,
	offset int64,
) ContinuationOutcome {
	intent, err := NewGoalRestoreIntent(predecessor, s.gen.Number, s.journal, s.id, goalID, cut)
	if err != nil {
		return ContinuationFailed
	}
	leaf, accounting, err := StoppedBranch(s.journal, anchor, offset, s.id, stoppedLeaf, goalID)
	if err != nil {
		logger.Warnf(ctx, "omp-hosted: not resuming the goal: %v", err)
		return ContinuationFailed
	}
	intent.StoppedLeaf, intent.Accounting = leaf, accounting
	if err := m.Control.Send(ctx, s.conn, ControlMessage{Op: OpArm, Intent: &intent}); err != nil {
		return ContinuationFailed
	}
	resumed, err := m.await(ctx, s, func(msg ControlMessage) bool { return msg.Op == OpResumed && msg.Token == intent.Token })
	if err != nil || !resumed.OK {
		return ContinuationFailed
	}
	status := ""
	durable := m.awaitJournal(ctx, s, watcher, func() (bool, error) {
		var found bool
		var err error
		status, found, err = ResumeRecord(s.journal, anchor, offset, goalID, resumed.EntryID, leaf)
		return found, err
	})
	if err := m.Control.Send(ctx, s.conn, ControlMessage{Op: OpConfirm, Token: intent.Token, OK: durable}); err != nil || !durable {
		return ContinuationFailed
	}
	if status == goalBudgetLimited || m.interactiveContinuationOff(ctx, s.stock) {
		return ContinuationGated
	}
	if !m.awaitAdmission(ctx, s, watcher, offset, resumed.EntryID, intent.Token, anchor) {
		return ContinuationFailed
	}
	return ContinuationAdmitted
}

// awaitJournal evaluates check now and again on every journal write until it holds, fails, the successor's stream
// ends or switches session, or the generation or ctx ends.
//
// Example: ok := m.awaitJournal(ctx, s, watcher, func() (bool, error) { return ResumeRecord(...) }).
func (m Maintainer) awaitJournal(
	ctx context.Context,
	s *session,
	watcher *fsnotify.Watcher,
	check func() (bool, error),
) bool {
	for {
		ok, err := check()
		if err != nil || ok {
			return ok
		}
		select {
		case <-watcherEvents(watcher):
		case <-watcherErrors(watcher):
		case msg := <-m.Control.Events():
			if s.streamEnded(msg) {
				return false
			}
		case <-s.gen.Exited():
			return false
		case <-ctx.Done():
			return false
		}
	}
}

// streamEnded reports whether msg ends the C4 handoff's exchange with s's generation: its accepted stream closed,
// or it reported another session (a switch, recorded in s.switched for Run to attach).
//
// Example: if s.streamEnded(msg) { return false }.
func (s *session) streamEnded(msg ControlMessage) bool {
	switch {
	case msg.Op == OpClosed && msg.Conn == s.conn:
		return true
	case msg.Generation != s.gen.Number:
		return false
	case msg.Op == OpHello:
		s.switched = &msg
		return true
	default:
		return false
	}
}

// awaitAdmission waits for both halves of the first native continuation turn: the tagged goal-continuation
// message on the resumed branch in the journal, and the extension's continuationStarted report for token.
//
// Example: ok := m.awaitAdmission(ctx, s, watcher, offset, resumeID, token, anchor).
func (m Maintainer) awaitAdmission(
	ctx context.Context,
	s *session,
	watcher *fsnotify.Watcher,
	offset int64,
	resumeID EntryID,
	token IntentToken,
	anchor fileIdentity,
) bool {
	// The turn report names its message by fingerprint; the journal must hold exactly one such tagged message on the
	// resumed branch. Report and journal may come in either order; neither alone admits.
	var turn TurnFingerprint
	for {
		// The resumed journal must still be the placed file: a replaced one proves nothing.
		if info, err := os.Stat(s.journal); err != nil || identityOf(info) != anchor {
			return false
		}
		if turn.Digest != "" {
			ok, err := ContinuationWitnessed(s.journal, anchor, offset, resumeID, turn)
			if err != nil {
				return false
			}
			if ok {
				return true
			}
		}
		select {
		case <-watcherEvents(watcher):
		case <-watcherErrors(watcher):
		case msg := <-m.Control.Events():
			switch {
			case s.streamEnded(msg):
				return false
			case msg.Generation != s.gen.Number:
			case msg.Conn == s.conn && msg.Op == OpContinuationStarted && msg.Token == token && msg.Digest != "" &&
				msg.Timestamp != 0:
				turn = TurnFingerprint{Timestamp: msg.Timestamp, Digest: msg.Digest}
			}
		case <-s.gen.Exited():
			return false
		case <-ctx.Done():
			return false
		}
	}
}

// watcherEvents returns w's event channel, or nil (never ready) without a watcher.
//
// Example: case <-watcherEvents(w):.
func watcherEvents(w *fsnotify.Watcher) <-chan fsnotify.Event {
	if w == nil {
		return nil
	}
	return w.Events
}

// watcherErrors returns w's error channel, or nil (never ready) without a watcher.
//
// Example: case <-watcherErrors(w):.
func watcherErrors(w *fsnotify.Watcher) <-chan error {
	if w == nil {
		return nil
	}
	return w.Errors
}

// recordOutcome records a cut's archive and continuation outcomes, and the stopped version it checked, for the
// predecessor's journal id: a cut of a journal that already has this exact episode resolves it only on a proven
// outcome; a cut that left the bound unmet without one gets a new episode, so the unmet bound is always reported.
// A held handle of another episode (another predecessor generation, journal, session or, for a goal cut, goal) is
// dropped untouched, so nothing of this cut, nor later growth, is attributed to it.
//
// Example: m.recordOutcome(ctx, s, id, SealQuiet, Resolution{Archive: PlacePlaced, Size: size}).
func (m Maintainer) recordOutcome(
	ctx context.Context,
	s *session,
	id JournalIdentity,
	cut SealDecision,
	r Resolution,
) {
	switch cut {
	case SealQuiet, SealNormal:
		r.Kind = ResolvedQuiet
	default:
		r.Kind = ResolvedCeiling
	}
	r.Goal = SuccessorFor(cut) == SuccessorGoalRestore
	r.Checked = id.Version
	if s.record != nil && !s.record.matches(id, r.Goal) {
		s.record = nil
	}
	record := s.record
	if !r.Goal && record != nil && record.Identity.GoalID != "" {
		r.Kind = ResolvedGoalLeft
	}
	if record == nil && r.proves() {
		return
	}
	if record == nil {
		var err error
		record, err = EnterUnmetBound(m.UnmetDir, id, time.Now().UTC(), s.size, waitReason(id))
		if err != nil {
			logger.Warnf(ctx, "omp-hosted: unmet-bound record: %v", err)
			return
		}
	}
	if err := record.Resolve(m.UnmetDir, r); err != nil {
		logger.Warnf(ctx, "omp-hosted: unmet-bound record: %v", err)
	}
	switch {
	case record.State == UnmetResolved:
		s.record = nil
	case record.Identity.Journal == canonicalJournal(s.journal):
		s.record = record
	}
}

// placeAfterExit handles a generation that exited on its own: once the family settled, it places the stopped
// journal if it is over the bound now, whether or not a wait was recorded, and records the result as a restart
// resolution (an unmet result gets a record); it never relaunches and never arms a goal continuation. Only a proven
// receipt counts as placed; any other result is a failure with what the archiver observed (its backup) kept. A held
// handle of another episode is dropped untouched.
//
// Example: m.placeAfterExit(ctx, s, settleErr).
func (m Maintainer) placeAfterExit(
	ctx context.Context,
	s *session,
	settleErr error,
) {
	if settleErr != nil || s.journal == "" {
		return
	}
	// Only the canonical regular journal in this project's hosted store, bound to a writer identity observed live,
	// is ever placed, whatever the session last named.
	if s.foreign || s.version.Ino == 0 || !m.inHostedStore(s.journal) {
		return
	}
	info, err := os.Lstat(s.journal)
	if err != nil || !info.Mode().IsRegular() || TriggerFor(info.Size()) == TriggerNone {
		return
	}
	s.size = info.Size()
	ctx, cancel := context.WithTimeout(ctx, m.budget())
	defer cancel()
	outcome, report := PlaceFailed, PlaceReport{}
	// The record names the checked stopped version, or on a conflict the last authorized identity, never a stat of
	// whatever is at the path now.
	authorized := s.version
	stopped, err := stoppedTarget(s)
	if err == nil {
		authorized = stopped
		var sel *stockbuild.Binding
		if sel, err = m.selectStock(); err == nil {
			outcome, report, err = m.place(ctx, s.journal, stopped, s.id, sel)
			m.closeBinding(ctx, sel)
		}
	}
	if err != nil {
		logger.Warnf(ctx, "omp-hosted: placing %s after exit: %v", s.journal, err)
	}
	if _, proven := placementReceipt(outcome, report, s.journal, s.id, stopped); !proven {
		outcome = PlaceFailed
	}
	r := Resolution{Kind: ResolvedRestart, Archive: outcome, Size: report.Size, Location: report.Backup, Checked: stopped}
	id := JournalIdentity{Generation: int(s.gen.Number), Journal: s.journal, SessionID: string(s.id),
		Version: authorized}
	if s.record != nil && !s.record.matches(id, false) {
		s.record = nil
	}
	if s.record == nil {
		if r.proves() {
			return
		}
		record, err := EnterUnmetBound(m.UnmetDir, id, time.Now().UTC(), s.size, "exited over the bound")
		if err != nil {
			logger.Warnf(ctx, "omp-hosted: unmet-bound record: %v", err)
			return
		}
		s.record = record
	}
	if err := s.record.Resolve(m.UnmetDir, r); err != nil {
		logger.Warnf(ctx, "omp-hosted: unmet-bound record: %v", err)
	}
}

const (
	// modeControlKey is stock's setting that lets extensions change modes, which the successor's goal resume needs.
	//
	// Example: omp config get extensionHandlers.modeControl --json.
	modeControlKey = "extensionHandlers.modeControl"

	// continuationModesKey is stock's setting naming the run modes in which an active goal auto-continues.
	//
	// Example: ["interactive","rpc"].
	continuationModesKey = "goal.continuationModes"

	// interactiveMode is the continuation mode of a terminal session.
	//
	// Example: "interactive".
	interactiveMode = "interactive"

	// unmetReasonModeControlDisabled is the recorded reason of an active goal stock would not let the successor resume.
	//
	// Example: extensionHandlers.modeControl is false in the operator's config.
	unmetReasonModeControlDisabled = "mode control disabled; the active goal cannot be resumed after a cut"

	// unmetReasonModeControlUnknown is the recorded reason of an active goal whose resume capability cannot be read.
	//
	// Example: `omp config get` failed.
	unmetReasonModeControlUnknown = "mode control capability unknown; the active goal cannot be resumed after a cut"

	// unmetReasonBridge is the recorded reason of an oversize journal whose bridge is lost or not answering.
	//
	// Example: the extension disconnected after an update.
	unmetReasonBridge = "the hosted bridge is unavailable"

	unmetReasonStockSelection = "stock omp could not be selected for the cut; retrying at the next maintenance trigger"
)

// settingValue is the part of `omp config get --json` output this host reads.
//
// Example: {"key":"extensionHandlers.modeControl","value":true}.
type settingValue struct {
	Key   string `json:"key"`
	Value *bool  `json:"value"`
}

// goalRouteBlocked asks stock, with the session's own --config overlays, for its effective mode-control setting
// and returns why the active-goal route cannot be taken: disabled, unknown, or "" when stock allows the resume.
//
// The query runs stock build b.
//
// Example: if reason := m.goalRouteBlocked(ctx, s.stock); reason != "" { defer with reason }.
func (m Maintainer) goalRouteBlocked(
	ctx context.Context,
	b *stockbuild.Binding,
) string {
	var v settingValue
	err := m.stockSetting(ctx, b, modeControlKey, &v)
	switch {
	case err != nil, v.Key != modeControlKey, v.Value == nil:
		logger.Warnf(ctx, "omp-hosted: reading %s: %v", modeControlKey, err)
		return unmetReasonModeControlUnknown
	case !*v.Value:
		return unmetReasonModeControlDisabled
	default:
		return ""
	}
}

// stockSetting decodes stock build b's effective value of key, with the session's own --config overlays, into v.
//
// Example: err := m.stockSetting(ctx, s.stock, modeControlKey, &v).
func (m Maintainer) stockSetting(
	ctx context.Context,
	b *stockbuild.Binding,
	key string,
	v any,
) error {
	var args []string
	for _, opt := range m.Host.Runtime {
		if strings.HasPrefix(opt, "--config"+flagValueSeparator) {
			args = append(args, opt)
		}
	}
	out, err := stockOutput(ctx, b, append(args, "config", "get", key, "--json")...)
	if err != nil {
		return err
	}
	return json.Unmarshal(out, v)
}

// interactiveContinuationOff reports whether stock build b positively disables goal auto-continuation in an
// interactive session; an unreadable setting is not such proof.
//
// Example: if m.interactiveContinuationOff(ctx, s.stock) { gated }.
func (m Maintainer) interactiveContinuationOff(
	ctx context.Context,
	b *stockbuild.Binding,
) bool {
	var v struct {
		Key   string    `json:"key"`
		Value *[]string `json:"value"`
	}
	if err := m.stockSetting(ctx, b, continuationModesKey, &v); err != nil || v.Key != continuationModesKey || v.Value == nil {
		logger.Warnf(ctx, "omp-hosted: reading %s: %v", continuationModesKey, err)
		return false
	}
	return !slices.Contains(*v.Value, interactiveMode)
}

// stockOutput runs stock build b with args and returns its stdout.
//
// Example: out, err := stockOutput(ctx, s.stock, "config", "get", key, "--json").
func stockOutput(
	ctx context.Context,
	b *stockbuild.Binding,
	args ...string,
) ([]byte, error) {
	cmd, err := b.Command(ctx, args...)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	err = cmd.Run()
	return out.Bytes(), err
}

// selectForCut selects the stock build for a cut about to commit: it resolves the stock entry as the launcher does
// and pins it. For a goal cut on a build other than the running generation's, that build's effective mode control
// must allow the resume too. When either fails, the generation and journal stay as they are, ingress reopens and
// the deferral is recorded; the next maintenance trigger selects afresh.
//
// Example: sel, ok := m.selectForCut(ctx, s, cut, sealed).
func (m Maintainer) selectForCut(
	ctx context.Context,
	s *session,
	cut SealDecision,
	sealed ControlMessage,
) (*stockbuild.Binding, bool) {
	sel, err := m.selectStock()
	reason := ""
	switch {
	case err != nil:
		reason = unmetReasonStockSelection + ": " + err.Error()
	case (cut == SealQuiet || cut == SealForcedGoal) && !sel.Same(s.stock):
		reason = m.goalRouteBlocked(ctx, sel)
	}
	if reason == "" {
		return sel, true
	}
	m.closeBinding(ctx, sel)
	m.Term.Open(s.gen.PTY)
	m.deferBusy(ctx, s, sealed, reason)
	return nil, false
}

// selectStock resolves the current stock entry and pins it.
//
// Example: sel, err := m.selectStock().
func (m Maintainer) selectStock() (*stockbuild.Binding, error) {
	path := m.Host.Stock
	if m.Host.ResolveStock != nil {
		var err error
		if path, err = m.Host.ResolveStock(); err != nil {
			return nil, stockbuild.SelectionError{Path: path, Err: err}
		}
	}
	return stockbuild.Select(path)
}
