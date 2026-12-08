package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
	"omp.local/archivepolicy"

	"omp.local/stockbuild"
)

const (
	// leaseTimeout bounds one `omp session lease` query; expiry is a liveness failure, so the run aborts.
	//
	// Example: a hung lease query is killed after leaseTimeout.
	leaseTimeout = time.Minute

	// childWaitDelay bounds how long Wait waits for a killed child's descendants to release its output pipes.
	//
	// Example: cmd.WaitDelay = childWaitDelay.
	childWaitDelay = 10 * time.Second

	// procRoot is the procfs mount scanned for open file descriptors.
	//
	// Example: openPaths reads procRoot/<pid>/fd/<n> links.
	procRoot = "/proc"

	// reasonChanged is the Reason for an item modified during the run.
	//
	// Example: a transcript appended to while its candidate was verified.
	reasonChanged Reason = "changed during the run"

	// reasonOtherSession is the Reason for a stopped journal whose header names another session than the one stopped.
	//
	// Example: the path was substituted by another transcript after the stop.
	reasonOtherSession Reason = "another session's transcript"

	// reasonAncestor prefixes the Reason of an item kept because a live session reaches it through parentSession.
	//
	// Example: "ancestor of a live session: live: lease held [01a2...]".
	reasonAncestor Reason = "ancestor of a live session: "

	// reasonNotTranscript is the Reason for a placement whose file has no session header.
	//
	// Example: a hosted path replaced by a log file.
	reasonNotTranscript Reason = "not a session transcript"
)

// Reason says why an item is skipped this run or why a candidate is rejected; the empty Reason means proceed.
//
// Example: Reason("live: lease held [01a2...]") skips a group; Reason("") lets it move.
type Reason string

// logSkip logs that item is skipped this run for why; an empty why logs nothing.
//
// Example: logSkip(ctx, path, why).
func logSkip(
	ctx context.Context,
	item string,
	why Reason,
) {
	if why != "" {
		logger.Infof(ctx, "skip %s: %s", item, why)
	}
}

// LeaseReport is omp's answer to a session lease query: ids a running omp owns, and ids whose owner it cannot tell.
//
// Example: LeaseReport{Held: []SessionID{"01a2..."}} for a session open in a live omp.
type LeaseReport struct {
	Held    []SessionID `json:"held"`
	Unknown []SessionID `json:"unknown"`
}

// Busy reports whether any queried id may be in use; an unknown lease counts as in use.
//
// Example: if report.Busy() { skip the group }.
func (r LeaseReport) Busy() bool {
	return len(r.Held) > 0 || len(r.Unknown) > 0
}

// LeaseQuery asks omp which sessions a running omp process owns.
//
// Example: report, err := q.Query(ctx, []SessionID{"01a2..."}).
type LeaseQuery interface {
	// Query returns the lease state of ids; an error is a LivenessError and nothing may move.
	//
	// Example: report, err := q.Query(ctx, ids).
	Query(
		ctx context.Context,
		ids []SessionID,
	) (LeaseReport, error)
}

// OmpLeaseQuery queries leases through `omp session lease --json`, the public interface over omp's per-session
// lock files; omp's own gc and the subagent-archive hook use the same check.
//
// Example: OmpLeaseQuery{Binary: "omp"}.Query(ctx, ids).
type OmpLeaseQuery struct {
	Binary string
	// Build, when set, is the cut's pinned stock executable; the query execs that open file instead of Binary.
	Build *stockbuild.Binding
}

// Query runs `omp session lease --json -- <ids>` under leaseTimeout and parses its {held, unknown} report; a
// non-zero exit, timeout or unparsable output is a LivenessError.
//
// Example: report, err := OmpLeaseQuery{Binary: "omp"}.Query(ctx, []SessionID{"01a2..."}).
func (q OmpLeaseQuery) Query(
	ctx context.Context,
	ids []SessionID,
) (LeaseReport, error) {
	ctx, cancel := context.WithTimeout(ctx, leaseTimeout)
	defer cancel()

	args := []string{"session", "lease", "--json", "--"}
	for _, id := range ids {
		args = append(args, string(id))
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, q.Binary, args...)
	if q.Build != nil {
		var err error
		if cmd, err = q.Build.Command(ctx, args...); err != nil {
			return LeaseReport{}, err
		}
	}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = childWaitDelay
	if err := cmd.Run(); err != nil {
		return LeaseReport{}, LivenessError{
			Step:   leaseRunStep,
			Err:    err,
			Stderr: string(bytes.TrimSpace(stderr.Bytes())),
		}
	}
	var report LeaseReport
	// Decode from a reader over the captured bytes so the error keeps the whole output.
	dec := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
	// Fail closed: a field this tool does not know may be a new busy category omp added.
	dec.DisallowUnknownFields()
	if err := dec.Decode(&report); err != nil {
		return LeaseReport{}, LivenessError{
			Step:   leaseDecodeStep,
			Output: stdout.String(),
			Err:    err,
		}
	}
	if report.Held == nil || report.Unknown == nil {
		return LeaseReport{}, LivenessError{Step: leaseFieldsStep, Output: stdout.String()}
	}
	return report, nil
}

// LiveCheck decides whether a session group, or a single file, is in use right now.
//
// Example: why, err := LiveCheck{Leases: OmpLeaseQuery{Binary: "omp"}}.ScopeLive(ctx, target, liveScope{}).
type LiveCheck struct {
	Leases LeaseQuery
}

// liveScope is what ScopeLive covers for one side of a check: session IDs to query leases for and paths that must
// not be open.
//
// Example: liveScope{IDs: []SessionID{"01a2..."}, Paths: []string{"/s/p/x.jsonl", "/s/p/x"}}.
type liveScope struct {
	IDs   []SessionID
	Paths []string
	// Certified reports that the scope rests on a stock certificate (an ancestry vertex certified ordinary).
	Certified bool
}

// Liveness is a liveness check's answer: what is in use (the shared archivepolicy class a placement receipt
// carries), and the display reason saying why.
//
// Example: Liveness{Blocker: archivepolicy.BlockerTarget, Reason: `live: "/s/p/x.jsonl" is open`}.
type Liveness struct {
	Blocker archivepolicy.Blocker
	Reason  Reason
	// Certified reports that the answer rests on a stock certificate, so the final guard rechecks the binding.
	Certified bool
}

// leaseLiveness classifies a lease report alone, by precedence: a confirmed target hold, else a confirmed
// descendant hold, else an id omp could not attribute (either side), else none. Only the selected fact is
// displayed; a confirmed descendant hold uses the ancestor prefix, and unknown evidence is inconclusive.
//
// Example: live := leaseLiveness(report, isTarget).
func leaseLiveness(
	report LeaseReport,
	isTarget map[SessionID]bool,
) Liveness {
	targetHeld := firstTarget(report.Held, isTarget)
	targetUnknown := firstTarget(report.Unknown, isTarget)
	switch {
	case targetHeld != "":
		return Liveness{Blocker: archivepolicy.BlockerTarget, Reason: heldLeaseReason(targetHeld)}
	case len(report.Held) > 0:
		return Liveness{Blocker: archivepolicy.BlockerDescendant, Reason: reasonAncestor + heldLeaseReason(report.Held[0])}
	case targetUnknown != "":
		return Liveness{Blocker: archivepolicy.BlockerUnknown, Reason: unknownLeaseReason(targetUnknown)}
	case len(report.Unknown) > 0:
		return Liveness{Blocker: archivepolicy.BlockerUnknown, Reason: unknownLeaseReason(report.Unknown[0])}
	default:
		return Liveness{}
	}
}

// ScopeLive returns what of target, or a descendant session that reaches it through parentSession, is in use, and
// why, or no blocker when neither is. Every ID is attributed to one side (target wins for an ID on both) and the
// union is queried once, sorted; a failed query is a LivenessError, never a clear result. A confirmed target lease
// decides outright. Otherwise at most one procfs scan follows, and only when it could improve the attribution (a
// target path, or a descendant path while no descendant hold is confirmed). The class is chosen by precedence,
// Target > Descendant > Unknown > None, with the selected side's fact as the reason: an open target path beats
// any lease; a confirmed descendant lease beats an open descendant path, which beats an unattributed lease. A scan
// failure beside a lease veto is logged and the veto kept; without one it is the error.
//
// Example: live, err := c.ScopeLive(ctx, target, descendants).
func (c LiveCheck) ScopeLive(
	ctx context.Context,
	target liveScope,
	descendants liveScope,
) (Liveness, error) {
	isTarget := make(map[SessionID]bool, len(target.IDs)+len(descendants.IDs))
	for _, id := range descendants.IDs {
		isTarget[id] = false
	}
	for _, id := range target.IDs {
		isTarget[id] = true
	}
	var report LeaseReport
	if len(isTarget) > 0 {
		var err error
		if report, err = c.Leases.Query(ctx, slices.Sorted(maps.Keys(isTarget))); err != nil {
			return Liveness{}, err
		}
	}
	lease := leaseLiveness(report, isTarget)
	scanTarget := len(target.Paths) > 0
	scanDescendants := len(descendants.Paths) > 0 && lease.Blocker != archivepolicy.BlockerDescendant
	if lease.Blocker == archivepolicy.BlockerTarget || (!scanTarget && !scanDescendants) {
		return lease, nil
	}
	open, err := openPaths()
	switch {
	case err == nil:
	case lease.Blocker != archivepolicy.BlockerNone:
		logger.Warnf(ctx, "liveness scan failed; keeping the lease veto %q: %v", lease.Reason, err)
		return lease, nil
	default:
		return Liveness{}, err
	}
	if p, busy := firstOpen(target.Paths, open); busy {
		return Liveness{Blocker: archivepolicy.BlockerTarget, Reason: openReason(p)}, nil
	}
	if lease.Blocker == archivepolicy.BlockerDescendant {
		return lease, nil
	}
	if p, busy := firstOpen(descendants.Paths, open); busy {
		return Liveness{Blocker: archivepolicy.BlockerDescendant, Reason: reasonAncestor + openReason(p)}, nil
	}
	return lease, nil
}

// heldLeaseReason identifies the selected confirmed lease.
//
// Example: heldLeaseReason("C") is "live: lease held [C]".
func heldLeaseReason(id SessionID) Reason {
	return Reason(fmt.Sprintf("live: lease held [%s]", id))
}

// unknownLeaseReason identifies the selected unresolved lease without asserting a hold.
//
// Example: unknownLeaseReason("C") is "lease liveness inconclusive for [C]".
func unknownLeaseReason(id SessionID) Reason {
	return Reason(fmt.Sprintf("lease liveness inconclusive for [%s]", id))
}

// openReason is the Reason for a path some process has open.
//
// Example: openReason("/s/p/x.jsonl") is `live: "/s/p/x.jsonl" is open`.
func openReason(path string) Reason {
	return Reason(fmt.Sprintf("live: %q is open", path))
}

// firstTarget returns the first ID attributed to the target, or empty.
//
// Example: firstTarget(report.Held, isTarget).
func firstTarget(
	ids []SessionID,
	isTarget map[SessionID]bool,
) SessionID {
	for _, id := range ids {
		if isTarget[id] {
			return id
		}
	}
	return ""
}

// firstOpen returns the first of paths that is open, if any.
//
// Example: p, busy := firstOpen(target.Paths, open).
func firstOpen(
	paths []string,
	open map[string]struct{},
) (string, bool) {
	for _, p := range paths {
		if _, busy := open[p]; busy {
			return p, true
		}
	}
	return "", false
}

// FileLive returns whether path is live (open, a target hold) and why, or no blocker when no process has it open.
//
// Example: live, err := c.FileLive("/s/p/x.jsonl.shrink-1.bak").
func (c LiveCheck) FileLive(path string) (Liveness, error) {
	open, err := openPaths()
	if err != nil {
		return Liveness{}, err
	}
	if _, busy := open[path]; busy {
		return Liveness{Blocker: archivepolicy.BlockerTarget, Reason: openReason(path)}, nil
	}
	return Liveness{}, nil
}

// openPaths returns the set of cleaned absolute paths currently open by any process visible in procfs. Processes
// that exit or deny access mid-scan are skipped because their descriptors cannot be inspected anyway; any other
// failure is a LivenessError.
//
// Example: open, err := openPaths(); _, busy := open["/x/s.jsonl"].
func openPaths() (map[string]struct{}, error) {
	pids, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, LivenessError{Step: procfsScanStep, Err: err}
	}
	open := map[string]struct{}{}
	for _, pid := range pids {
		if _, err := strconv.Atoi(pid.Name()); err != nil {
			continue // not a process entry
		}
		if err := addOpenPaths(filepath.Join(procRoot, pid.Name(), "fd"), open); err != nil {
			return nil, LivenessError{Step: procfsScanStep, Err: err}
		}
	}
	return open, nil
}

// addOpenPaths adds the absolute targets of every descriptor link in fdDir to open.
//
// Example: err := addOpenPaths("/proc/123/fd", open).
func addOpenPaths(
	fdDir string,
	open map[string]struct{},
) error {
	fds, err := os.ReadDir(fdDir)
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, fs.ErrPermission):
		return nil // process exited or belongs to another user
	default:
		return err
	}
	for _, fd := range fds {
		target, err := os.Readlink(filepath.Join(fdDir, fd.Name()))
		switch {
		case err == nil:
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, fs.ErrPermission):
			continue // descriptor closed or process exited mid-scan
		default:
			return err
		}
		if filepath.IsAbs(target) {
			open[filepath.Clean(target)] = struct{}{}
		}
	}
	return nil
}

// LivenessStep names the liveness check that failed.
//
// Example: leaseRunStep.
type LivenessStep int

const (
	// procfsScanStep is the scan of /proc for open session files.
	//
	// Example: LivenessError{Step: procfsScanStep, Err: err}.
	procfsScanStep LivenessStep = iota
	// leaseRunStep is running `omp session lease`.
	//
	// Example: LivenessError{Step: leaseRunStep, Err: err, Stderr: "boom"}.
	leaseRunStep
	// leaseDecodeStep is decoding `omp session lease` output.
	//
	// Example: LivenessError{Step: leaseDecodeStep, Output: "{}", Err: err}.
	leaseDecodeStep
	// leaseFieldsStep is lease output that decodes but lacks held or unknown.
	//
	// Example: LivenessError{Step: leaseFieldsStep, Output: "{}"}.
	leaseFieldsStep
)

// LivenessError is a failure to determine whether anything is in use at all; the running command returns it at
// once and nothing further moves. Step names the failed check, Err is its cause (none for leaseFieldsStep), Stderr
// the lease CLI's trimmed stderr (leaseRunStep) and Output its whole stdout (leaseDecodeStep, leaseFieldsStep).
//
// Example: errors.As(err, &LivenessError{}) after the lease CLI exits non-zero.
type LivenessError struct {
	Step   LivenessStep
	Output string
	Stderr string
	Err    error
}

// Error formats the failed check, its context and the cause.
//
// Example: "cannot determine whether sessions are in use: omp session lease: exit status 1 (stderr: boom)".
func (e LivenessError) Error() string {
	prefix := "cannot determine whether sessions are in use: "
	switch e.Step {
	case procfsScanStep:
		return prefix + e.Err.Error()
	case leaseRunStep:
		return prefix + "omp session lease: " + e.Err.Error() + " (stderr: " + e.Stderr + ")"
	case leaseDecodeStep:
		return prefix + "parsing omp session lease output " + strconv.Quote(e.Output) + ": " + e.Err.Error()
	case leaseFieldsStep:
		return prefix + "omp session lease output " + strconv.Quote(e.Output) + " lacks held or unknown"
	default:
		return prefix + "LivenessStep(" + strconv.Itoa(int(e.Step)) + ")"
	}
}

// Unwrap returns the cause, nil for leaseFieldsStep.
//
// Example: errors.Is(err, fs.ErrPermission).
func (e LivenessError) Unwrap() error {
	return e.Err
}
