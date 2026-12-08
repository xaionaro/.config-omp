package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

const (
	// runLogName is the append-only run outcome log in the backup root: one JSON line per non-dry run, so a timer
	// failure stays diagnosable on a host without a readable journal.
	//
	// Example: <backup>/run-outcomes.jsonl.
	runLogName = "run-outcomes.jsonl"
)

// runRecord is one line of the run outcome log.
//
// Example: {"time":"2026-12-08T13:07:02Z","duty":"all","outcome":"failed","error":"..."}.
type runRecord struct {
	Time    string `json:"time"`
	Duty    string `json:"duty"`
	Outcome string `json:"outcome"`
	Error   string `json:"error,omitempty"`
}

// RunLogError is a run outcome that could not be recorded durably.
//
// Example: RunLogError{Path: "/b/run-outcomes.jsonl", Err: syscall.ENXIO}.
type RunLogError struct {
	Path string
	Err  error
}

// Error names the sink and the failure.
//
// Example: "recording the run outcome in /b/run-outcomes.jsonl: permission denied".
func (e RunLogError) Error() string {
	return "recording the run outcome in " + e.Path + ": " + e.Err.Error()
}

// Unwrap returns the failure.
//
// Example: errors.Is(err, os.ErrPermission).
func (e RunLogError) Unwrap() error {
	return e.Err
}

// appendRunRecord appends one runRecord line to <backup>/run-outcomes.jsonl in the checked backup dir: the sink is
// opened without following a symlink and without waiting (O_NOFOLLOW, O_NONBLOCK), must be a regular file, and the
// write, sync and close are all checked; any failure is a RunLogError the run reports.
//
// Example: err := a.appendRunRecord(subcommandAll, nil).
func (a Archiver) appendRunRecord(
	cmd subcommand,
	runErr error,
) (_err error) {
	dir, err := a.backupDir(true)
	if err != nil {
		return RunLogError{Path: filepath.Join(a.Store.Backup, runLogName), Err: err}
	}
	sink := filepath.Join(dir, runLogName)
	rec := runRecord{Time: a.Now.UTC().Format(time.RFC3339), Duty: cmd.String(), Outcome: "ok"}
	if runErr != nil {
		rec.Outcome, rec.Error = "failed", runErr.Error()
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(sink, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK,
		privateFilePerm)
	if err != nil {
		return RunLogError{Path: sink, Err: err}
	}
	info, err := f.Stat()
	var v fileVersion
	if err == nil {
		v, err = versionOf(sink, info)
	}
	if err == nil && !v.IsRegular() {
		err = NonRegularError{Path: sink, Mode: v.Mode}
	}
	if err == nil {
		_, err = f.Write(append(line, '\n'))
	}
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return RunLogError{Path: sink, Err: err}
	}
	return nil
}

// String names the subcommand as typed on the command line.
//
// Example: subcommandAll.String() is "all".
func (c subcommand) String() string {
	switch c {
	case subcommandUnused:
		return "unused"
	case subcommandBig:
		return "big"
	case subcommandAll:
		return "all"
	case subcommandPlace:
		return "place"
	case subcommandHostedDir:
		return "hosted-dir"
	case subcommandRestart:
		return "restart"
	default:
		return "subcommand(" + strconv.Itoa(int(c)) + ")"
	}
}
