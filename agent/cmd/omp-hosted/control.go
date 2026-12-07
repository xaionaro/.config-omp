package main

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
	"github.com/xaionaro-go/observability"
)

// The control channel is a unix socket in the host's private runtime dir. Each generation's copy of the host
// extension connects to it (its path arrives in the generation's environment) and exchanges JSON lines: the
// extension reports its session and every state change, and answers the host's status requests with a fresh sample
// tagged with its generation, so the host never acts on a report from another generation or an old sample.

const (
	// controlSocketName is the control socket's name in the host's runtime dir.
	//
	// Example: "/run/user/1000/omp-hosted-1234/control.sock".
	controlSocketName = "control.sock"

	// controlEnv names the control socket path in a generation's environment.
	//
	// Example: OMP_HOSTED_CONTROL=/run/user/1000/omp-hosted-1234/control.sock.
	controlEnv = "OMP_HOSTED_CONTROL"

	// extensionFileName is the host extension's file name in the runtime dir.
	//
	// Example: "/run/user/1000/omp-hosted-1234/omp-hosted.ts".
	extensionFileName = "omp-hosted.ts"

	// privateFilePerm is the mode of the host's private files.
	//
	// Example: 0o600.
	privateFilePerm = 0o600

	// controlEventBuffer is how many extension messages wait for the maintainer before the reader blocks; no
	// message is dropped.
	//
	// Example: 64.
	controlEventBuffer = 64

	// controlWriteTimeout bounds one control write, so a stalled extension cannot hold the maintainer.
	//
	// Example: 5 s.
	controlWriteTimeout = 5 * time.Second
)

// extensionSource is the stock omp extension each generation loads.
//
// Example: os.WriteFile(path, extensionSource, privateFilePerm).
//
//go:embed extension/omp-hosted.ts
var extensionSource []byte

// Op names one control message.
//
// Example: OpStatus.
type Op string

const (
	// OpHello is the extension's first report for a session: the journal it writes.
	//
	// Example: {"op":"hello","gen":1,"sessionFile":"/h/p/x.jsonl","sessionId":"01a2"}.
	OpHello Op = "hello"
	// OpChanged is the extension noticing a state change that may change readiness or the goal mode.
	//
	// Example: {"op":"changed","gen":1}.
	OpChanged Op = "changed"
	// OpStatus is a host request for a fresh sample and the extension's answer.
	//
	// Example: {"op":"status","seq":3}.
	OpStatus Op = "status"
	// OpShutdown asks the generation to shut down through stock's own exit path.
	//
	// Example: {"op":"shutdown"}.
	OpShutdown Op = "shutdown"
	// OpDraft gives a successor the predecessor's draft and the notice to show.
	//
	// Example: {"op":"draft","text":"half-typed","notice":"..."}.
	OpDraft Op = "draft"
	// OpFence asks for the quiet-point fence of the active goal GoalID; OpFenced answers it.
	//
	// Example: {"op":"fence","seq":4,"goalId":"G"}.
	OpFence Op = "fence"
	// OpFenced reports whether the fence holds.
	//
	// Example: {"op":"fenced","seq":4,"ok":true,"pauseEntryId":"e1"}.
	OpFenced Op = "fenced"
	// OpUnfence undoes a fence's own pause, if it is still the goal's newest record.
	//
	// Example: {"op":"unfence"}.
	OpUnfence Op = "unfence"
	// OpArm gives a C4 successor its one-use intent.
	//
	// Example: {"op":"arm","intent":{...}}.
	OpArm Op = "arm"
	// OpResumed is the successor's report that it resumed (or refused) the intent's goal.
	//
	// Example: {"op":"resumed","token":"ab12","ok":true,"goal":"active"}.
	OpResumed Op = "resumed"
	// OpConfirm tells the successor whether its resume is durable in the journal.
	//
	// Example: {"op":"confirm","token":"ab12","ok":true}.
	OpConfirm Op = "confirm"
	// OpContinuationStarted is the successor's report that a run started with stock's goal-continuation message.
	//
	// Example: {"op":"continuationStarted","token":"ab12"}.
	OpContinuationStarted Op = "continuationStarted"
	// OpQuietShutdown asks the extension to recheck the quiet point and request stock's settled shutdown.
	//
	// Example: {"op":"quietShutdown","seq":5}.
	OpQuietShutdown Op = "quietShutdown"
	// OpShutdownAnswer reports whether stock accepted the quiet shutdown (ok) or it was refused before that point.
	//
	// Example: {"op":"shutdownAnswer","seq":5,"ok":true}.
	OpShutdownAnswer Op = "shutdownAnswer"
)

// ControlMessage is one control line in either direction; fields not used by an op are empty.
//
// Example: ControlMessage{Op: OpStatus, Seq: 3}.
type ControlMessage struct {
	Op          Op     `json:"op"`
	Seq         int    `json:"seq,omitempty"`
	Generation  int    `json:"gen,omitempty"`
	SessionFile string `json:"sessionFile,omitempty"`
	SessionID   string `json:"sessionId,omitempty"`
	Pending     bool   `json:"pending,omitempty"`
	Compacting  bool   `json:"compacting,omitempty"`
	Idle        bool   `json:"idle,omitempty"`
	// Jobs is always sent by the extension, so a missing field never reads as zero live jobs.
	Jobs   *int               `json:"jobs,omitempty"`
	Goal   string             `json:"goal,omitempty"`
	GoalID string             `json:"goalId,omitempty"`
	Draft  string             `json:"draft,omitempty"`
	Text   string             `json:"text,omitempty"`
	Notice string             `json:"notice,omitempty"`
	OK     bool               `json:"ok,omitempty"`
	Reason string             `json:"reason,omitempty"`
	Token  string             `json:"token,omitempty"`
	Intent *GoalRestoreIntent `json:"intent,omitempty"`
	// EntryID is the journal entry a resume report names.
	EntryID string `json:"entryId,omitempty"`
}

// Control is the host's end of the control channel: at most one live connection, the current generation's.
//
// Example: c, err := ListenControl(ctx, path); for m := range c.Events() { ... }.
type Control struct {
	Path     string
	listener net.Listener
	events   chan ControlMessage
	// mu guards conn, the current generation's connection.
	mu   sync.Mutex
	conn net.Conn
}

// ListenControl listens on path and accepts extension connections until ctx ends; a newer connection replaces the
// older one.
//
// Example: c, err := ListenControl(ctx, filepath.Join(runtime, controlSocketName)).
func ListenControl(
	ctx context.Context,
	path string,
) (*Control, error) {
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, privateFilePerm); err != nil {
		return nil, errors.Join(err, l.Close())
	}
	c := &Control{Path: path, listener: l, events: make(chan ControlMessage, controlEventBuffer)}
	observability.Go(ctx, c.accept)
	return c, nil
}

// accept serves connections until the listener closes.
//
// Example: observability.Go(ctx, c.accept).
func (c *Control) accept(ctx context.Context) {
	for {
		conn, err := c.listener.Accept()
		if err != nil {
			return
		}
		c.replace(conn)
		observability.Go(ctx,
			// read the connection's messages into the event queue until it closes.
			func(ctx context.Context) { c.read(ctx, conn) },
		)
	}
}

// replace makes conn the current connection, closing the previous one.
//
// Example: c.replace(conn).
func (c *Control) replace(conn net.Conn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		if err := c.conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			logger.Debugf(context.Background(), "omp-hosted: closing the replaced control connection: %v", err)
		}
	}
	c.conn = conn
}

// read decodes conn's lines into the event queue; a malformed line is logged and skipped. A full queue blocks the
// reader rather than dropping a message: answers and hellos are single-shot.
//
// Example: c.read(ctx, conn).
func (c *Control) read(
	ctx context.Context,
	conn net.Conn,
) {
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		var m ControlMessage
		if err := json.Unmarshal(scanner.Bytes(), &m); err != nil {
			logger.Warnf(ctx, "omp-hosted: malformed control line: %v", err)
			continue
		}
		select {
		case c.events <- m:
		case <-ctx.Done():
			return
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, net.ErrClosed) {
		logger.Warnf(ctx, "omp-hosted: control channel: %v", err)
	}
}

// Events delivers the extension's messages.
//
// Example: case m := <-c.Events().
func (c *Control) Events() <-chan ControlMessage {
	return c.events
}

// Send writes m to the current generation's extension within controlWriteTimeout; without a connection it is a
// NotConnectedError, which means nothing was sent.
//
// Example: err := c.Send(ControlMessage{Op: OpStatus, Seq: 3}).
func (c *Control) Send(m ControlMessage) error {
	line, err := json.Marshal(m)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return NotConnectedError{Op: m.Op}
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(controlWriteTimeout)); err != nil {
		return err
	}
	_, err = c.conn.Write(append(line, '\n'))
	return err
}

// Close stops accepting and closes the current connection.
//
// Example: defer c.Close().
func (c *Control) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var errs []error
	if c.conn != nil {
		errs = append(errs, c.conn.Close())
	}
	return errors.Join(append(errs, c.listener.Close())...)
}

// NotConnectedError is a message for a generation whose extension is not connected.
//
// Example: NotConnectedError{Op: OpShutdown}.
type NotConnectedError struct {
	Op Op
}

// Error names the op.
//
// Example: `no extension connected for "shutdown"`.
func (e NotConnectedError) Error() string {
	return "no extension connected for " + strconv.Quote(string(e.Op))
}
