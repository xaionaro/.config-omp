package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strconv"
	"unicode/utf8"
)

// fileSHA256 returns path's sha256.
//
// Example: sum, err := fileSHA256("/b/x.jsonl").
func fileSHA256(path string) (_ BlobHash, _err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer closeJoin(&_err, f)
	return readerSHA256(f)
}

// readerSHA256 returns the sha256 of everything r yields.
//
// Example: sum, err := readerSHA256(f).
func readerSHA256(r io.Reader) (BlobHash, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return BlobHash(hex.EncodeToString(h.Sum(nil))), nil
}

// restartSeed returns the handoff bytes: the reviewed file, or, without one, the summary of the latest handoff
// compaction in main's checked version. The bytes must be non-empty UTF-8 within restartSeedLimit.
//
// Example: seed, err := restartSeed("", mainEntry).
func restartSeed(
	file string,
	main groupEntry,
) ([]byte, error) {
	var seed []byte
	var err error
	switch file {
	case "":
		seed, err = latestHandoff(main)
	default:
		seed, err = readLimited(file, restartSeedLimit)
	}
	switch {
	case err != nil:
		return nil, err
	case len(seed) == 0:
		return nil, HandoffError{Problem: "no handoff: pass -handoff or run /handoff in the session first"}
	case len(seed) > restartSeedLimit:
		return nil, HandoffError{Problem: "handoff exceeds " + strconv.Itoa(restartSeedLimit) + " bytes"}
	case !utf8.Valid(seed):
		return nil, HandoffError{Problem: "handoff is not UTF-8 text"}
	}
	return seed, nil
}

// HandoffError is a handoff input the restart cannot seed.
//
// Example: HandoffError{Problem: "handoff is not UTF-8 text"}.
type HandoffError struct {
	Problem string
}

// Error returns the problem.
//
// Example: "handoff is not UTF-8 text".
func (e HandoffError) Error() string {
	return e.Problem
}

// readLimited reads path, at most limit+1 bytes, so an oversized file is detected without reading it whole.
//
// Example: b, err := readLimited("h.md", restartSeedLimit).
func readLimited(
	path string,
	limit int,
) (_ []byte, _err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer closeJoin(&_err, f)
	return io.ReadAll(io.LimitReader(f, int64(limit)+1))
}

// latestHandoff returns the summary of the last handoff compaction in main's checked version, or nothing.
//
// Example: seed, err := latestHandoff(mainEntry).
func latestHandoff(main groupEntry) (_ []byte, _err error) {
	f, err := openEntry(main)
	if err != nil {
		return nil, err
	}
	defer closeJoin(&_err, f)
	var seed []byte
	dec := json.NewDecoder(io.LimitReader(f, main.Version.Size))
	for {
		var e struct {
			Type    EntryType `json:"type"`
			Method  string    `json:"method"`
			Summary *string   `json:"summary"`
		}
		switch err := dec.Decode(&e); {
		case errors.Is(err, io.EOF):
			return seed, nil
		case err != nil:
			return nil, err
		}
		if e.Type == entryCompaction && e.Method == handoffCompactionMethod && e.Summary != nil {
			seed = []byte(*e.Summary)
		}
	}
}
