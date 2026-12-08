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
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"omp.local/stockbuild"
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

// resumeRequests are the RPC commands whose responses must match between original and candidate.
//
// Example: {"id":"1","type":"get_session_stats"}.
var resumeRequests = []rpcRequest{
	{ID: "1", Type: "get_session_stats"},
	{ID: "2", Type: "get_state"},
}

// ResumeVerifier checks that omp resumes a candidate transcript into the same session state as the original.
//
// Example: rejection, err := v.Verify(ctx, originalPath, candidatePath).
type ResumeVerifier interface {
	// Verify returns the gate's verdict as a rejection reason ("" = omp resumes candidate exactly as original) and,
	// separately, the tool's own failures (scratch dir, copies, pipes, process start, cleanup). Only an omp process
	// outcome — its exit, a timeout, EOF or a protocol error, omp resuming another file than the copy it was given,
	// or differing responses — is a rejection. An err whose every cause is fs.ErrNotExist reads as a vanished path
	// (see keepItemError), so an own failure that is not a vanished path hides its ENOENT cause, as OmpStartError
	// does. It must not modify either file.
	//
	// Example: rejection, err := v.Verify(ctx, orig, cand); err fails the item unless every cause is
	// fs.ErrNotExist (a skip); rejection != "" moves it only.
	Verify(
		ctx context.Context,
		original string,
		candidate string,
	) (Reason, error)
}

// OmpResumeVerifier resumes private copies of both transcripts with `omp --mode rpc`, checks that each response's
// data.sessionFile names the copy it resumed, then compares their get_session_stats and get_state responses,
// ignoring only data.sessionFile. Copies are needed because a resume
// appends records to the file it resumes.
//
// Example: OmpResumeVerifier{Binary: "omp", Scratch: s.Scratch()}.Verify(ctx, orig, cand).
type OmpResumeVerifier struct {
	Binary string
	// Build, when set, is the cut's pinned stock executable: both resumes exec that same open file, and a
	// verification is credited only if it is unmodified afterwards; a modification is a stockbuild.ModifiedError,
	// never a rejection.
	Build *stockbuild.Binding
	// Scratch holds the private scratch dir; it is on the backup filesystem so copies can be reflinks.
	Scratch string
}

// Verify implements ResumeVerifier; it removes its scratch copies before returning.
//
// Example: rejection, err := v.Verify(ctx, "/s/p/x.jsonl", "/s/p/.x.jsonl.session-archive-1.tmp").
func (v OmpResumeVerifier) Verify(
	ctx context.Context,
	original string,
	candidate string,
) (_ Reason, _err error) {
	if err := os.MkdirAll(v.Scratch, backupDirPerm); err != nil {
		return "", err
	}
	scratch, err := os.MkdirTemp(v.Scratch, verifyScratchPattern)
	if err != nil {
		return "", err
	}
	defer removeJoin(&_err, scratch)

	var responses [2]map[string]any
	for i, src := range []string{original, candidate} {
		copyPath := filepath.Join(scratch, fmt.Sprintf("%d%s", i, transcriptSuffix))
		if err := cloneFile(src, copyPath); err != nil {
			return "", err
		}
		resp, rejection, err := v.resume(ctx, copyPath, filepath.Join(scratch, fmt.Sprintf("%s-%d", sessionsDirName, i)))
		// A result of any kind from a modified build is an operational failure, never a verdict on the journal.
		if v.Build != nil {
			if checkErr := v.Build.Check(); checkErr != nil {
				return "", checkErr
			}
		}
		if err != nil || rejection != "" {
			return rejection, err
		}
		rejection, err = takeResumedFile(resp, copyPath)
		if err != nil || rejection != "" {
			return rejection, err
		}
		responses[i] = resp
	}
	if v.Build != nil {
		if err := v.Build.Check(); err != nil {
			return "", err
		}
	}

	var differing []string
	for _, req := range resumeRequests {
		if !reflect.DeepEqual(responses[0][req.ID], responses[1][req.ID]) {
			differing = append(differing, fmt.Sprintf("%s: %v", req.Type, diffKeys(responses[0][req.ID], responses[1][req.ID])))
		}
	}
	if len(differing) > 0 {
		return Reason(fmt.Sprintf("omp resumes the candidate differently: %v", differing)), nil
	}
	return "", nil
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

// rpcFrame is the routing part of one omp RPC stdout line. Success is a pointer so that an explicit false (a
// refusal) is told from a missing or null field (no answer).
//
// Example: {"id":"2","type":"response","command":"get_state","success":true,"data":{...}}.
type rpcFrame struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Success *bool  `json:"success"`
}

// resume runs omp in RPC mode on transcript, sends resumeRequests and returns each response by request id as
// decoded. It reads stdout frames until every response arrived, then closes stdin and waits for omp to exit, all
// bounded by resumeTimeout: the read is cancelled by closing the owned stdout read end when the context ends, also
// when a descendant inherited stdout, and Wait runs only after the read returned; WaitDelay keeps a descendant
// holding a pipe from extending the wait. A refusal (an explicit success:false for a wanted request) is the gate's
// verdict, returned as its own text, only when omp then exited cleanly, the pipes closed cleanly and the context
// did not end; every other outcome, a refusal beside any of those failures included, is a ResumeError keeping all
// its causes, and is no verdict. Pipe setup, start and stdin close failures are the tool's own errors.
//
// TODO: the gate's resumes take this session id's real lease, so a user's concurrent resume of the session
// continues in a new file, and each run leaves two dangling custom-session-files markers. XDG_STATE_HOME=<scratch>/state
// with <scratch>/state/omp created isolates both and keeps the responses equal, but starts a separate omp daemon
// inside the scratch dir; a fresh PI_CODING_AGENT_DIR fails the resume (saved model not restorable). Revisit when omp
// documents a lease-namespace option or a gate run causes a user-visible fork.
//
// Example: resp, rejection, err := v.resume(ctx, "/scratch/0.jsonl", "/scratch/sessions-0").
func (v OmpResumeVerifier) resume(
	ctx context.Context,
	transcript string,
	sessionDir string,
) (map[string]any, Reason, error) {
	ctx, cancel := context.WithTimeout(ctx, resumeTimeout)
	defer cancel()

	args := []string{
		"--mode", "rpc", "--resume", transcript, "--session-dir", sessionDir,
		"--offline", "--no-extensions", "--no-skills", "--no-rules", "--no-lsp", "--no-title", "--no-context-files",
	}
	cmd := exec.CommandContext(ctx, v.Binary, args...)
	if v.Build != nil {
		var err error
		if cmd, err = v.Build.Command(ctx, args...); err != nil {
			return nil, "", err
		}
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = childWaitDelay
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, "", err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, "", err
	}
	if err := cmd.Start(); err != nil {
		return nil, "", OmpStartError{Binary: v.Binary, err: err}
	}

	// The read ends with the context: closing the owned read end is the cancellation, and the closer is waited for
	// before Wait, since stopping an AfterFunc does not wait for a running one.
	closer := resumeReadCloser{Pipe: stdout, Done: make(chan struct{})}
	stop := context.AfterFunc(ctx, closer.Close)
	responses, protocolErr := sendAndRead(stdin, stdout)
	var readCloseErr error
	if !stop() {
		<-closer.Done
		readCloseErr = closer.Err
	}
	closeErr := stdin.Close()
	// os/exec closes the parent's pipe ends itself once WaitDelay elapses after a timeout kill, so ErrClosed is the
	// normal outcome of that path, not a failure.
	if errors.Is(closeErr, os.ErrClosed) {
		closeErr = nil
	}
	waitErr := cmd.Wait()
	ctxErr := ctx.Err()
	outcome := errors.Join(protocolErr, waitErr, ctxErr)
	cleanupErr := errors.Join(closeErr, readCloseErr)
	var refusal RequestFailedError
	switch {
	case outcome == nil && cleanupErr == nil:
		return responses, "", nil
	case errors.As(protocolErr, &refusal) && waitErr == nil && cleanupErr == nil && ctxErr == nil:
		// Stock answered, refused the transcript and ended cleanly: a verdict about the journal, in the refusal's own
		// words, whatever happened to the rest of the send. A refusal beside a failed exit, cleanup or context is no
		// completed verdict.
		return nil, Reason(fmt.Sprintf("omp resume of %q: %v (stderr: %s)", transcript, refusal, bytes.TrimSpace(stderr.Bytes()))), nil
	default:
		// EOF, a timeout, a protocol break, a broken pipe or an exit says nothing about the journal: an operational
		// failure, keeping every cause, a refusal among them.
		if outcome == nil {
			return nil, "", cleanupErr
		}
		return nil, "", errors.Join(ResumeError{Transcript: transcript, Err: outcome, Stderr: string(bytes.TrimSpace(stderr.Bytes()))}, cleanupErr)
	}
}

// resumeReadCloser owns cancellation of a verifier's stdout read and signals after publishing its close error.
//
// Example: context.AfterFunc(ctx, closer.Close).
type resumeReadCloser struct {
	Pipe io.Closer
	Done chan struct{}
	Err  error
}

// Close unblocks the verifier's read and publishes any unexpected cleanup error.
//
// Example: run when the resume context expires.
func (c *resumeReadCloser) Close() {
	defer close(c.Done)
	if err := c.Pipe.Close(); !errors.Is(err, os.ErrClosed) {
		c.Err = err
	}
}

// sendAndRead writes resumeRequests to omp's stdin and reads their responses from its stdout; any failure is part
// of omp's outcome. A broken pipe (omp closed its stdin) stops the send, but the replies omp already wrote are still
// read: a refusal among them stays the typed RequestFailedError beside the EPIPE, and an incomplete send is never a
// successful exchange, whatever came back. Any other write error ends the exchange at once, with nothing read.
//
// Example: responses, err := sendAndRead(stdin, stdout).
func sendAndRead(
	stdin io.Writer,
	stdout io.Reader,
) (map[string]any, error) {
	enc := json.NewEncoder(stdin)
	var sendErr error
	for _, req := range resumeRequests {
		err := enc.Encode(req)
		if err == nil {
			continue
		}
		if !errors.Is(err, unix.EPIPE) {
			return nil, err
		}
		sendErr = err
		break
	}
	responses, readErr := readResponses(stdout)
	if sendErr != nil {
		return nil, errors.Join(sendErr, readErr)
	}
	return responses, readErr
}

// readResponses reads omp RPC stdout lines until a successful response for every resumeRequests id arrived, and
// returns them decoded; a failed response or EOF first is an error.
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
			return nil, ResponseCountError{Got: len(responses), Want: len(want)}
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
	switch {
	case frame.Success == nil:
		// A wanted response without a boolean success is no answer: neither a refusal nor a success.
		return ResponseFieldError{ID: frame.ID, Line: string(bytes.TrimSpace(line))}
	case !*frame.Success:
		return RequestFailedError{ID: frame.ID, Line: string(bytes.TrimSpace(line))}
	}
	var decoded map[string]any
	if err := json.Unmarshal(line, &decoded); err != nil {
		return err
	}
	responses[frame.ID] = decoded
	return nil
}

// takeResumedFile checks that every response names copy as the file omp resumed, then deletes data.sessionFile so
// the comparison ignores only that field. omp may resume a newer continuation of the copy's session found among its
// directory siblings, or a fork it wrote there while another process held the session's lease; such a response
// does not describe the candidate, so it is a rejection naming both paths. A missing or non-string sessionFile, or
// one that cannot be stat'ed, names another file. omp reports the symlink-resolved path, so files compare by
// os.SameFile.
//
// Example: rejection, err := takeResumedFile(resp, "/b/.session-archive-tmp/verify-1/1.jsonl").
func takeResumedFile(
	responses map[string]any,
	copyPath string,
) (Reason, error) {
	copyInfo, err := os.Stat(copyPath)
	if err != nil {
		return "", err
	}
	for _, req := range resumeRequests {
		decoded, _ := responses[req.ID].(map[string]any)
		data, _ := decoded[rpcDataKey].(map[string]any)
		named, _ := data[sessionFileKey].(string)
		info, err := os.Stat(named)
		if named == "" || err != nil || !os.SameFile(info, copyInfo) {
			return resumedOtherFile(named, copyPath), nil
		}
		delete(data, sessionFileKey)
	}
	return "", nil
}

// cloneFile makes dst a reflink of src (FICLONE), or a byte copy when the filesystem cannot reflink. src is opened
// without following a final symlink or blocking, and only as a regular file (openRegular).
//
// Example: err := cloneFile("/s/p/x.jsonl", "/b/.session-archive-tmp/verify-1/0.jsonl").
func cloneFile(
	src string,
	dst string,
) (_err error) {
	in, _, err := openRegular(src)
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
		return CloneError{Src: src, Err: err}
	}
	_, err = io.Copy(out, in)
	return err
}

// OmpStartError is the tool's own failure to start omp for the gate. Its cause is hidden from matching (unexported,
// no Unwrap), so a missing omp binary (ENOENT) fails the item instead of reading as a vanished path; the cause
// appears only in the message.
//
// Example: OmpStartError{Binary: "omp", err: err}.
type OmpStartError struct {
	Binary string
	err    error
}

// Error implements error.
//
// Example: "starting omp \"omp\": exec: not found".
func (e OmpStartError) Error() string {
	return "starting omp " + strconv.Quote(e.Binary) + ": " + e.err.Error()
}

// CloneError is a failed reflink of a gate copy: Src is the source, Err the cause.
//
// Example: CloneError{Src: "/s/p/x.jsonl", Err: unix.EOPNOTSUPP}.
type CloneError struct {
	Src string
	Err error
}

// Error formats the source and the cause.
//
// Example: `reflinking "/s/p/x.jsonl": operation not supported`.
func (e CloneError) Error() string {
	return "reflinking " + strconv.Quote(e.Src) + ": " + e.Err.Error()
}

// Unwrap returns the cause.
//
// Example: errors.Is(err, unix.EOPNOTSUPP).
func (e CloneError) Unwrap() error {
	return e.Err
}

// ResponseCountError is omp closing stdout after Got of the Want responses the gate requested.
//
// Example: ResponseCountError{Got: 1, Want: 2}.
type ResponseCountError struct {
	Got  int
	Want int
}

// Error names both counts.
//
// Example: "omp closed stdout after 1 of 2 responses".
func (e ResponseCountError) Error() string {
	return "omp closed stdout after " + strconv.Itoa(e.Got) + " of " + strconv.Itoa(e.Want) + " responses"
}

// ResponseFieldError is a response to a wanted request without a boolean success field (missing or null): no
// answer, neither a refusal nor a success. ID is the request, Line the trimmed response.
//
// Example: ResponseFieldError{ID: "1", Line: `{"type":"response","id":"1"}`}.
type ResponseFieldError struct {
	ID   string
	Line string
}

// Error names the request and the response.
//
// Example: `omp response to request 1 has no success field: {"type":"response","id":"1"}`.
func (e ResponseFieldError) Error() string {
	return "omp response to request " + e.ID + " has no success field: " + e.Line
}

// RequestFailedError is an omp RPC response with success false: ID is the request, Line the trimmed response.
//
// Example: RequestFailedError{ID: "1", Line: `{"type":"response","id":"1","success":false}`}.
type RequestFailedError struct {
	ID   string
	Line string
}

// Error names the request and the response.
//
// Example: `omp RPC request 1 failed: {"type":"response","id":"1","success":false}`.
func (e RequestFailedError) Error() string {
	return "omp RPC request " + e.ID + " failed: " + e.Line
}

// ResumeError is an incomplete verifier exchange, possibly including a refusal alongside a transport, exit or
// context failure. It proves nothing about the journal.
//
// Example: ResumeError{Transcript: "/s/0.jsonl", Err: io.ErrUnexpectedEOF}.
type ResumeError struct {
	Transcript string
	Err        error
	Stderr     string
}

// Error names the transcript, the cause and stock's stderr.
//
// Example: `omp resume of "/s/0.jsonl" failed: unexpected EOF (stderr: ...)`.
func (e ResumeError) Error() string {
	return "omp resume of " + strconv.Quote(e.Transcript) + " failed: " + e.Err.Error() + " (stderr: " + e.Stderr + ")"
}

// Unwrap returns the cause.
//
// Example: errors.Is(err, context.DeadlineExceeded).
func (e ResumeError) Unwrap() error {
	return e.Err
}

// resumedOtherFilePrefix starts every rejection takeResumedFile makes: omp answered about another file than the
// candidate copy (a newer continuation, or a fork written while another process held the lease), which says nothing
// about the candidate's content.
//
// Example: strings.HasPrefix(string(r), resumedOtherFilePrefix).
const resumedOtherFilePrefix = "omp resumed "

// resumedOtherFile is the rejection for a resume that named another file than the candidate copy.
//
// Example: resumedOtherFile("/s/p/fork.jsonl", "/b/copy.jsonl").
func resumedOtherFile(
	named string,
	copyPath string,
) Reason {
	return Reason(fmt.Sprintf(resumedOtherFilePrefix+"%q instead of %q", named, copyPath))
}

// isContentRefusal reports whether a rejection is about the candidate's content (structure or gate verdict) and so
// holds for an unchanged version; a resume of another file is transient and is not.
//
// Example: isContentRefusal("responses differ") is true.
func isContentRefusal(r Reason) bool {
	return !strings.HasPrefix(string(r), resumedOtherFilePrefix)
}
