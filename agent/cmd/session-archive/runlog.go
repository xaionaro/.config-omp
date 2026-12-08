package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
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

// recordRun appends the run's outcome to <backup>/run-outcomes.jsonl inside the checked backup custody. A failure to
// record is logged; it never changes the run's own result.
//
// Example: a.recordRun(ctx, subcommandAll, err).
func (a Archiver) recordRun(
	ctx context.Context,
	cmd subcommand,
	runErr error,
) {
	if err := a.appendRunRecord(cmd, runErr); err != nil {
		logger.Warnf(ctx, "recording the run outcome: %v", err)
	}
}

// appendRunRecord writes one runRecord line with O_APPEND.
//
// Example: err := a.appendRunRecord(subcommandAll, nil).
func (a Archiver) appendRunRecord(
	cmd subcommand,
	runErr error,
) (_err error) {
	dir, err := a.backupDir(true)
	if err != nil {
		return err
	}
	rec := runRecord{Time: a.Now.UTC().Format(time.RFC3339), Duty: cmd.String(), Outcome: "ok"}
	if runErr != nil {
		rec.Outcome, rec.Error = "failed", runErr.Error()
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, runLogName), os.O_WRONLY|os.O_APPEND|os.O_CREATE, privateFilePerm)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	return errors.Join(err, f.Close())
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
