package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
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
)

// errLivenessUnknown marks a failure to determine whether anything is in use at all; the running command returns it
// at once and nothing further moves.
//
// Example: errors.Is(err, errLivenessUnknown) after the lease CLI exits non-zero.
var errLivenessUnknown = errors.New("cannot determine whether sessions are in use")

// Reason says why an item is skipped this run or why a candidate is rejected; the empty Reason means proceed.
//
// Example: Reason("live: lease held [01a2...]") skips a group; Reason("") lets it move.
type Reason string

// reasonChanged is the Reason for an item modified during the run.
//
// Example: a transcript appended to while its candidate was verified.
const reasonChanged Reason = "changed during the run"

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
	// Query returns the lease state of ids; an error matches errLivenessUnknown (errors.Is) and nothing may move.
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
}

// Query runs `omp session lease --json -- <ids>` under leaseTimeout and parses its {held, unknown} report; a
// non-zero exit, timeout or unparsable output is a LivenessError, which matches errLivenessUnknown (errors.Is).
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
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = childWaitDelay
	if err := cmd.Run(); err != nil {
		return LeaseReport{}, LivenessError{
			Step:   livenessLeaseRun,
			Err:    err,
			Stderr: string(bytes.TrimSpace(stderr.Bytes())),
		}
	}
	var report LeaseReport
	dec := json.NewDecoder(&stdout)
	// Fail closed: a field this tool does not know may be a new busy category omp added.
	dec.DisallowUnknownFields()
	if err := dec.Decode(&report); err != nil {
		return LeaseReport{}, LivenessError{
			Step:   livenessLeaseDecode,
			Output: stdout.String(),
			Err:    err,
		}
	}
	if report.Held == nil || report.Unknown == nil {
		return LeaseReport{}, fmt.Errorf("%w: omp session lease output %q lacks held or unknown", errLivenessUnknown,
			stdout.String())
	}
	return report, nil
}

// LiveCheck decides whether a session group, or a single file, is in use right now.
//
// Example: why, err := LiveCheck{Leases: OmpLeaseQuery{Binary: "omp"}}.GroupLive(ctx, entries).
type LiveCheck struct {
	Leases LeaseQuery
}

// GroupLive returns why the group with entries is live, or "" when it is not: any transcript id in it (nested
// included) is lease-held or unknown to omp, or any path in it is open in any process. Call it immediately before
// moving the group. A failure to determine liveness matches errLivenessUnknown (errors.Is); a group-local read
// failure does not.
//
// Example: why, err := c.GroupLive(ctx, entries).
func (c LiveCheck) GroupLive(
	ctx context.Context,
	entries []groupEntry,
) (Reason, error) {
	ids, err := transcriptIDs(entries)
	if err != nil {
		return "", err
	}
	if len(ids) > 0 {
		report, err := c.Leases.Query(ctx, ids)
		if err != nil {
			return "", err
		}
		if report.Busy() {
			return Reason(fmt.Sprintf("live: lease held %v unknown %v", report.Held, report.Unknown)), nil
		}
	}
	open, err := openPaths()
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if _, busy := open[e.Path]; busy {
			return Reason(fmt.Sprintf("live: %q is open", e.Path)), nil
		}
	}
	return "", nil
}

// FileLive returns why path is live ("is open"), or "" when no process has it open.
//
// Example: why, err := c.FileLive("/s/p/x.jsonl.shrink-1.bak").
func (c LiveCheck) FileLive(path string) (Reason, error) {
	open, err := openPaths()
	if err != nil {
		return "", err
	}
	if _, busy := open[path]; busy {
		return Reason(fmt.Sprintf("live: %q is open", path)), nil
	}
	return "", nil
}

// openPaths returns the set of cleaned absolute paths currently open by any process visible in procfs. Processes
// that exit or deny access mid-scan are skipped because their descriptors cannot be inspected anyway; any other
// failure is a LivenessError, which matches errLivenessUnknown (errors.Is).
//
// Example: open, err := openPaths(); _, busy := open["/x/s.jsonl"].
func openPaths() (map[string]struct{}, error) {
	pids, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, LivenessError{Step: livenessProcfsScan, Err: err}
	}
	open := map[string]struct{}{}
	for _, pid := range pids {
		if _, err := strconv.Atoi(pid.Name()); err != nil {
			continue // not a process entry
		}
		if err := addOpenPaths(filepath.Join(procRoot, pid.Name(), "fd"), open); err != nil {
			return nil, LivenessError{Step: livenessProcfsScan, Err: err}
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
// Example: livenessLeaseRun.
type LivenessStep int

const (
	// livenessProcfsScan is the scan of /proc for open session files.
	//
	// Example: LivenessError{Step: livenessProcfsScan, Err: err}.
	livenessProcfsScan LivenessStep = iota
	// livenessLeaseRun is running `omp session lease`.
	//
	// Example: LivenessError{Step: livenessLeaseRun, Err: err, Stderr: "boom"}.
	livenessLeaseRun
	// livenessLeaseDecode is decoding `omp session lease` output.
	//
	// Example: LivenessError{Step: livenessLeaseDecode, Output: "{}", Err: err}.
	livenessLeaseDecode
)

// LivenessError is a failed liveness check: Step names it, Err is the cause, Stderr the lease CLI's trimmed stderr
// (livenessLeaseRun only) and Output its stdout (livenessLeaseDecode only). It matches errLivenessUnknown
// (errors.Is), so the duty loops stop on it.
//
// Example: LivenessError{Step: livenessLeaseRun, Err: err, Stderr: "boom"}.
type LivenessError struct {
	Step   LivenessStep
	Output string
	Stderr string
	Err    error
}

// Error formats the sentinel, the step's context and the cause.
//
// Example: "cannot determine whether sessions are in use: omp session lease: exit status 1 (stderr: boom)".
func (e LivenessError) Error() string {
	prefix := errLivenessUnknown.Error() + ": "
	switch e.Step {
	case livenessLeaseRun:
		return prefix + "omp session lease: " + e.Err.Error() + " (stderr: " + e.Stderr + ")"
	case livenessLeaseDecode:
		return prefix + "parsing omp session lease output " + strconv.Quote(e.Output) + ": " + e.Err.Error()
	default:
		return prefix + e.Err.Error()
	}
}

// Is reports errLivenessUnknown.
//
// Example: errors.Is(LivenessError{Err: err}, errLivenessUnknown) is true.
func (e LivenessError) Is(target error) bool {
	return target == errLivenessUnknown
}

// Unwrap returns the cause.
//
// Example: errors.Is(err, fs.ErrPermission).
func (e LivenessError) Unwrap() error {
	return e.Err
}
