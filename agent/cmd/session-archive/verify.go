package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// resumeTimeout bounds one omp RPC resume; resuming a ~500 MB transcript takes about 75 s.
	//
	// Example: a resume still running after resumeTimeout is killed and the gate fails.
	resumeTimeout = 10 * time.Minute

	// verifyScratchPattern names the gate's private scratch dir inside the tool's scratch dir.
	//
	// Example: "<backup>/.session-archive-tmp/verify-123456".
	verifyScratchPattern = "verify-*"

	// rpcResponseType is the "type" of an omp RPC response frame.
	//
	// Example: {"id":"1","type":"response","success":true}.
	rpcResponseType = "response"

	// rpcDataKey is the response field holding the command's result.
	//
	// Example: data.sessionFile.
	rpcDataKey = "data"

	// sessionFileKey is the response data field naming the resumed file.
	//
	// Example: "sessionFile": "/scratch/0.jsonl".
	sessionFileKey = "sessionFile"
)

// errGateRejected marks the gate's verdict against a candidate: omp resumes it differently, or omp itself fails or
// times out (the external boundary). The caller moves the transcript without replacement; any other Verify error is
// the tool's own failure.
//
// Example: errors.Is(err, errGateRejected) after the responses differ.
var errGateRejected = errors.New("omp resume gate rejected the candidate")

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
	Verify(
		ctx context.Context,
		original string,
		candidate string,
	) error
}

// OmpResumeVerifier resumes private copies of both transcripts with `omp --mode rpc` and compares their
// get_session_stats and get_state responses, ignoring only data.sessionFile. Copies are needed because a resume
// appends records to the file it resumes.
//
// Example: OmpResumeVerifier{Binary: "omp", Scratch: s.Scratch()}.Verify(ctx, orig, cand).
type OmpResumeVerifier struct {
	Binary string
	// Scratch holds the private scratch dir; it is on the backup filesystem so copies can be reflinks.
	Scratch string
}

// Verify implements ResumeVerifier; it removes its scratch copies before returning.
//
// Example: err := v.Verify(ctx, "/s/p/x.jsonl", "/s/p/.x.jsonl.session-archive-1.tmp").
func (v OmpResumeVerifier) Verify(
	ctx context.Context,
	original string,
	candidate string,
) (_err error) {
	if err := os.MkdirAll(v.Scratch, backupDirPerm); err != nil {
		return err
	}
	scratch, err := os.MkdirTemp(v.Scratch, verifyScratchPattern)
	if err != nil {
		return err
	}
	defer removeJoin(&_err, scratch)

	var responses [2]map[string]any
	for i, src := range []string{original, candidate} {
		copyPath := filepath.Join(scratch, fmt.Sprintf("%d%s", i, transcriptSuffix))
		if err := cloneFile(src, copyPath); err != nil {
			return err
		}
		resp, err := v.resume(ctx, copyPath, filepath.Join(scratch, fmt.Sprintf("%s-%d", sessionsDirName, i)))
		if err != nil {
			return fmt.Errorf("%w: resuming %q: %w", errGateRejected, src, err)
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
		return fmt.Errorf("%w: omp resumes the candidate differently: %v", errGateRejected, differing)
	}
	return nil
}

// diffKeys names, for the Warn log, the top-level and data.* keys whose values differ between two decoded
// responses; it names data itself when either side's data is not an object. The verdict itself compares whole
// responses.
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
		if k != rpcDataKey && !reflect.DeepEqual(am[k], bm[k]) {
			keys = append(keys, k)
		}
	}
	ad, aok := am[rpcDataKey].(map[string]any)
	bd, bok := bm[rpcDataKey].(map[string]any)
	if !aok || !bok {
		if !reflect.DeepEqual(am[rpcDataKey], bm[rpcDataKey]) {
			keys = append(keys, rpcDataKey)
		}
		return keys
	}
	for _, k := range unionKeys(ad, bd) {
		if !reflect.DeepEqual(ad[k], bd[k]) {
			keys = append(keys, rpcDataKey+"."+k)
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
	keys := slices.AppendSeq(slices.Collect(maps.Keys(a)), maps.Keys(b))
	slices.Sort(keys)
	return slices.Compact(keys)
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
// omp to exit, all bounded by resumeTimeout; WaitDelay keeps a descendant holding a pipe from extending the wait.
//
// TODO: the gate's resume holds the original session id's lease while it runs (a concurrent user resume forks to a
// new file) and leaves two custom-session-files markers per run; run the gate under an isolated PI_CODING_AGENT_DIR
// once a PoC shows equivalence still holds.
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
	cmd.WaitDelay = childWaitDelay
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
	// stopOmp closes omp's stdin (an already closed or broken pipe is expected) and waits for it to exit, joining
	// both outcomes into the result.
	//
	// Example: deferred right after cmd.Start.
	defer func() {
		cerr := stdin.Close()
		if errors.Is(cerr, os.ErrClosed) || errors.Is(cerr, syscall.EPIPE) {
			cerr = nil
		}
		werr := cmd.Wait()
		if werr != nil {
			werr = fmt.Errorf("omp exited: %w (stderr: %s)", werr, bytes.TrimSpace(stderr.Bytes()))
		}
		_err = errors.Join(_err, cerr, werr)
	}()

	enc := json.NewEncoder(stdin)
	for _, req := range resumeRequests {
		if err := enc.Encode(req); err != nil {
			return nil, err
		}
	}
	return readResponses(stdout)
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
	br := bufio.NewReaderSize(r, lineReadBuffer)
	for len(responses) < len(want) {
		line, err := br.ReadBytes('\n')
		if ferr := collectResponse(line, want, responses); ferr != nil {
			return nil, ferr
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
	if json.Unmarshal(line, &frame) != nil || frame.Type != rpcResponseType {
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
	if data, ok := decoded[rpcDataKey].(map[string]any); ok {
		delete(data, sessionFileKey)
	}
	responses[frame.ID] = decoded
	return nil
}

// cloneFile makes dst a reflink of src (FICLONE), or a byte copy when the filesystem cannot reflink.
//
// Example: err := cloneFile("/s/p/x.jsonl", "/b/.session-archive-tmp/verify-1/0.jsonl").
func cloneFile(
	src string,
	dst string,
) (_err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer closeJoin(&_err, in)
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, privateFilePerm)
	if err != nil {
		return err
	}
	defer closeJoin(&_err, out)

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
