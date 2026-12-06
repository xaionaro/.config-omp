package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// resumeTimeout bounds one omp RPC resume; resuming a ~500 MB transcript takes about 75 s.
	//
	// Example: a resume still running after resumeTimeout is killed and the gate fails.
	resumeTimeout = 10 * time.Minute

	// verifyScratchPattern names the private scratch dir the gate creates under the backup root.
	//
	// Example: "<backup>/.session-archive-verify-123456".
	verifyScratchPattern = ".session-archive-verify-*"
)

// resumeRequests are the RPC commands whose responses must match between original and candidate.
//
// Example: {"id":"1","type":"get_session_stats"}.
var resumeRequests = []rpcRequest{
	{ID: "1", Type: "get_session_stats"},
	{ID: "2", Type: "get_state"},
}

// ResumeVerifier checks that omp resumes a candidate transcript into the same session state as the original.
//
// Example: err := v.Verify(ctx, originalPath, candidatePath).
type ResumeVerifier interface {
	// Verify returns nil only when omp resumes candidate exactly as it resumes original; it must not modify either
	// file.
	//
	// Example: if err := v.Verify(ctx, orig, cand); err != nil { move without replacement }.
	Verify(ctx context.Context, original string, candidate string) error
}

// OmpResumeVerifier resumes private copies of both transcripts with `omp --mode rpc` and compares their
// get_session_stats and get_state responses, ignoring only data.sessionFile. Copies are needed because a resume
// appends records to the file it resumes.
//
// Example: OmpResumeVerifier{Binary: "omp", ScratchParent: s.Backup}.Verify(ctx, orig, cand).
type OmpResumeVerifier struct {
	Binary string
	// ScratchParent holds the private scratch dir; it is on the backup filesystem so copies can be reflinks.
	ScratchParent string
}

// Verify implements ResumeVerifier; it removes its scratch copies before returning.
//
// Example: err := v.Verify(ctx, "/s/p/x.jsonl", "/s/p/.x.jsonl.session-archive-1.tmp").
func (v OmpResumeVerifier) Verify(
	ctx context.Context,
	original string,
	candidate string,
) (_err error) {
	if err := os.MkdirAll(v.ScratchParent, backupDirPerm); err != nil {
		return err
	}
	scratch, err := os.MkdirTemp(v.ScratchParent, verifyScratchPattern)
	if err != nil {
		return err
	}
	defer func() {
		_err = errors.Join(_err, os.RemoveAll(scratch))
	}()

	var responses [2]map[string]any
	for i, src := range []string{original, candidate} {
		copyPath := filepath.Join(scratch, fmt.Sprintf("%d%s", i, transcriptSuffix))
		if err := cloneFile(src, copyPath); err != nil {
			return err
		}
		resp, err := v.resume(ctx, copyPath, filepath.Join(scratch, fmt.Sprintf("sessions-%d", i)))
		if err != nil {
			return fmt.Errorf("resuming %q: %w", src, err)
		}
		responses[i] = resp
	}

	var differing []string
	for _, req := range resumeRequests {
		if !reflect.DeepEqual(responses[0][req.ID], responses[1][req.ID]) {
			differing = append(differing, fmt.Sprintf("%s: %v", req.Type, diffKeys(responses[0][req.ID], responses[1][req.ID])))
		}
	}
	if len(differing) > 0 {
		return fmt.Errorf("omp resumes the candidate differently: %v", differing)
	}
	return nil
}

// diffKeys names the top-level and data.* keys whose values differ between two decoded responses.
//
// Example: diffKeys(a, b) is []string{"data.thinkingLevel"}.
func diffKeys(
	a any,
	b any,
) []string {
	am, _ := a.(map[string]any)
	bm, _ := b.(map[string]any)
	var keys []string
	for _, k := range unionKeys(am, bm) {
		if k == "data" {
			ad, _ := am[k].(map[string]any)
			bd, _ := bm[k].(map[string]any)
			for _, dk := range unionKeys(ad, bd) {
				if !reflect.DeepEqual(ad[dk], bd[dk]) {
					keys = append(keys, "data."+dk)
				}
			}
			continue
		}
		if !reflect.DeepEqual(am[k], bm[k]) {
			keys = append(keys, k)
		}
	}
	return keys
}

// unionKeys returns the sorted union of two maps' keys.
//
// Example: unionKeys({a:1}, {b:2}) is [a b].
func unionKeys(
	a map[string]any,
	b map[string]any,
) []string {
	set := map[string]struct{}{}
	for k := range a {
		set[k] = struct{}{}
	}
	for k := range b {
		set[k] = struct{}{}
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// rpcRequest is one omp RPC command line written to omp's stdin.
//
// Example: rpcRequest{ID: "2", Type: "get_state"}.
type rpcRequest struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

// rpcFrame is the routing part of one omp RPC stdout line.
//
// Example: {"id":"2","type":"response","command":"get_state","success":true,"data":{...}}.
type rpcFrame struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Success bool   `json:"success"`
}

// resume runs omp in RPC mode on transcript, sends resumeRequests and returns each response by request id with
// data.sessionFile removed. It reads stdout frames until every response arrived, then closes stdin and waits for
// omp to exit, all bounded by resumeTimeout.
//
// Example: resp, err := v.resume(ctx, "/scratch/0.jsonl", "/scratch/sessions-0").
func (v OmpResumeVerifier) resume(
	ctx context.Context,
	transcript string,
	sessionDir string,
) (_ map[string]any, _err error) {
	ctx, cancel := context.WithTimeout(ctx, resumeTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, v.Binary,
		"--mode", "rpc", "--resume", transcript, "--session-dir", sessionDir,
		"--offline", "--no-extensions", "--no-skills", "--no-rules", "--no-lsp", "--no-title", "--no-context-files",
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	defer func() {
		_ = stdin.Close()
		werr := cmd.Wait()
		if _err == nil && werr != nil {
			_err = fmt.Errorf("omp exited: %w (stderr: %s)", werr, bytes.TrimSpace(stderr.Bytes()))
		}
	}()

	enc := json.NewEncoder(stdin)
	for _, req := range resumeRequests {
		if err := enc.Encode(req); err != nil {
			return nil, err
		}
	}
	responses, err := readResponses(stdout)
	if err != nil {
		return nil, fmt.Errorf("%w (stderr: %s)", err, bytes.TrimSpace(stderr.Bytes()))
	}
	return responses, nil
}

// readResponses reads omp RPC stdout lines until a successful response for every resumeRequests id arrived, and
// returns them decoded with data.sessionFile deleted; a failed response or EOF first is an error.
//
// Example: responses, err := readResponses(stdout).
func readResponses(r io.Reader) (map[string]any, error) {
	want := map[string]struct{}{}
	for _, req := range resumeRequests {
		want[req.ID] = struct{}{}
	}
	responses := map[string]any{}
	br := bufio.NewReaderSize(r, 1<<20)
	for len(responses) < len(want) {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			if ferr := collectResponse(line, want, responses); ferr != nil {
				return nil, ferr
			}
		}
		switch {
		case err == nil:
		case errors.Is(err, io.EOF) && len(responses) < len(want):
			return nil, fmt.Errorf("omp closed stdout after %d of %d responses", len(responses), len(want))
		case errors.Is(err, io.EOF):
		default:
			return nil, err
		}
	}
	return responses, nil
}

// collectResponse stores line in responses when it is a response to a wanted id; other frames are ignored.
//
// Example: err := collectResponse(line, want, responses).
func collectResponse(
	line []byte,
	want map[string]struct{},
	responses map[string]any,
) error {
	var frame rpcFrame
	if json.Unmarshal(line, &frame) != nil || frame.Type != "response" {
		return nil
	}
	if _, ok := want[frame.ID]; !ok {
		return nil
	}
	if !frame.Success {
		return fmt.Errorf("omp RPC request %s failed: %s", frame.ID, bytes.TrimSpace(line))
	}
	var decoded map[string]any
	if err := json.Unmarshal(line, &decoded); err != nil {
		return err
	}
	if data, ok := decoded["data"].(map[string]any); ok {
		delete(data, "sessionFile")
	}
	responses[frame.ID] = decoded
	return nil
}

// cloneFile makes dst a reflink of src (FICLONE), or a byte copy when the filesystem cannot reflink.
//
// Example: err := cloneFile("/s/p/x.jsonl", "/b/.session-archive-verify-1/0.jsonl").
func cloneFile(
	src string,
	dst string,
) (_err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		_err = errors.Join(_err, out.Close())
	}()

	err = unix.IoctlFileClone(int(out.Fd()), int(in.Fd()))
	switch {
	case err == nil:
		return nil
	case errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.EXDEV), errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOTTY):
	default:
		return fmt.Errorf("reflinking %q: %w", src, err)
	}
	_, err = io.Copy(out, in)
	return err
}
