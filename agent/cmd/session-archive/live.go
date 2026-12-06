package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os/exec"
)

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
	// Query returns the lease state of ids; an error means the state is unknown and nothing may move.
	//
	// Example: report, err := q.Query(ctx, ids).
	Query(ctx context.Context, ids []SessionID) (LeaseReport, error)
}

// OmpLeaseQuery queries leases through `omp session lease --json`, the public interface over omp's per-session
// lock files; it is the same check omp's own gc and the subagent-archive hook use.
//
// Example: OmpLeaseQuery{Binary: "omp"}.Query(ctx, ids).
type OmpLeaseQuery struct {
	Binary string
}

// Query runs `omp session lease --json -- <ids>` and parses its {held, unknown} report; a non-zero exit or
// unparsable output is an error.
//
// Example: report, err := OmpLeaseQuery{Binary: "omp"}.Query(ctx, []SessionID{"01a2..."}).
func (q OmpLeaseQuery) Query(
	ctx context.Context,
	ids []SessionID,
) (LeaseReport, error) {
	args := []string{"session", "lease", "--json", "--"}
	for _, id := range ids {
		args = append(args, string(id))
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, q.Binary, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return LeaseReport{}, fmt.Errorf("omp session lease: %w (stderr: %s)", err, bytes.TrimSpace(stderr.Bytes()))
	}
	var report LeaseReport
	dec := json.NewDecoder(&stdout)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&report); err != nil {
		return LeaseReport{}, fmt.Errorf("parsing omp session lease output %q: %w", stdout.String(), err)
	}
	if report.Held == nil || report.Unknown == nil {
		return LeaseReport{}, fmt.Errorf("omp session lease output %q lacks held or unknown", stdout.String())
	}
	return report, nil
}

// LiveCheck decides whether a session group, or a single file, is in use right now.
//
// Example: live, why, err := LiveCheck{Leases: OmpLeaseQuery{Binary: "omp"}}.GroupLive(ctx, g).
type LiveCheck struct {
	Leases LeaseQuery
}

// GroupLive reports whether g is live: any transcript id in it (nested included) is lease-held or unknown to omp,
// or any path in it is open in any process. It returns a reason for logging when live. Call it immediately before
// moving g.
//
// Example: live, why, err := c.GroupLive(ctx, g).
func (c LiveCheck) GroupLive(
	ctx context.Context,
	g Group,
) (bool, string, error) {
	ids, err := g.TranscriptIDs()
	if err != nil {
		return false, "", err
	}
	if len(ids) > 0 {
		report, err := c.Leases.Query(ctx, ids)
		if err != nil {
			return false, "", err
		}
		if report.Busy() {
			return true, fmt.Sprintf("lease held %v unknown %v", report.Held, report.Unknown), nil
		}
	}

	open, err := openPaths()
	if err != nil {
		return false, "", fmt.Errorf("listing open files: %w", err)
	}
	var openPath string
	err = g.Walk(func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if _, busy := open[path]; busy {
			openPath = path
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		return false, "", err
	}
	if openPath != "" {
		return true, fmt.Sprintf("%q is open", openPath), nil
	}
	return false, "", nil
}

// fileOpen reports whether path is open in any process.
//
// Example: busy, err := fileOpen("/s/p/x.jsonl.shrink-1.bak").
func fileOpen(path string) (bool, error) {
	open, err := openPaths()
	if err != nil {
		return false, fmt.Errorf("listing open files: %w", err)
	}
	_, busy := open[path]
	return busy, nil
}
