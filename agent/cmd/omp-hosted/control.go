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
	"syscall"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
	"github.com/xaionaro-go/observability"
	"omp.local/unmetrecord"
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

	// controlAnswerTimeout bounds the wait for the answer to one status request.
	//
	// Example: 10 s.
	controlAnswerTimeout = 10 * time.Second
	// firstHelloTimeout is how long a started generation has to report its session before the user is told its
	// journal is not kept bounded.
	firstHelloTimeout = 30 * time.Second
)

// extensionSource is the stock omp extension each generation loads.
//
// Example: os.WriteFile(path, extensionSource, privateFilePerm).
//
//go:embed extension/omp-hosted.ts
var extensionSource []byte

// Op names one control message; it crosses the socket as its fixed wire string (opWire).
//
// Example: OpStatus.
type Op int

const (
	// OpHello is the extension's first report for a session: the journal it writes.
	//
	// Example: {"op":"hello","gen":1,"sessionFile":"/h/p/x.jsonl","sessionId":"01a2"}.
	OpHello Op = iota + 1
	// OpChanged is the extension noticing a state change that may change readiness or the goal mode.
	//
	// Example: {"op":"changed","gen":1}.
	OpChanged
	// OpStatus is a host request for a fresh sample and the extension's answer.
	//
	// Example: {"op":"status","seq":3}.
	OpStatus
	// OpDraft gives a successor the predecessor's draft and the notice to show.
	//
	// Example: {"op":"draft","text":"half-typed","notice":"..."}.
	OpDraft
	// OpArm gives a C4 successor its one-use intent.
	//
	// Example: {"op":"arm","intent":{...}}.
	OpArm
	// OpResumed is the successor's report that it resumed (or refused) the intent's goal.
	//
	// Example: {"op":"resumed","token":"ab12","ok":true,"goal":"active"}.
	OpResumed
	// OpConfirm tells the successor whether its resume is durable in the journal.
	//
	// Example: {"op":"confirm","token":"ab12","ok":true}.
	OpConfirm
	// OpContinuationStarted is the successor's report that a run started with stock's goal-continuation message.
	//
	// Example: {"op":"continuationStarted","token":"ab12"}.
	OpContinuationStarted
	// OpClosed is the host's own event after the last message of a connection; it never crosses the socket.
	//
	// Example: ControlMessage{Op: OpClosed, Conn: 3}.
	OpClosed
)

// opWire are the ops' wire strings; OpClosed has none, since it never crosses the socket.
//
// Example: opWire[OpStatus] is "status".
var opWire = map[Op]string{
	OpHello: "hello", OpChanged: "changed", OpStatus: "status", OpDraft: "draft",
	OpArm: "arm", OpResumed: "resumed",
	OpConfirm: "confirm", OpContinuationStarted: "continuationStarted",
}

// UnknownOpError is an op without a wire string, or a wire string naming no op.
//
// Example: UnknownOpError{Wire: "reboot"}.
type UnknownOpError struct {
	Op   Op
	Wire string
}

// Error names the op or the wire string.
//
// Example: `unknown control op "reboot"`.
func (e UnknownOpError) Error() string {
	if e.Wire != "" {
		return "unknown control op " + strconv.Quote(e.Wire)
	}
	return "control op " + strconv.Itoa(int(e.Op)) + " has no wire form"
}

// String returns the op's wire string, or its number for an op that never crosses the socket.
//
// Example: OpStatus.String() is "status".
func (o Op) String() string {
	if wire, ok := opWire[o]; ok {
		return wire
	}
	return "op(" + strconv.Itoa(int(o)) + ")"
}

// MarshalText writes the op's wire string.
//
// Example: json.Marshal(ControlMessage{Op: OpStatus}) has "op":"status".
func (o Op) MarshalText() ([]byte, error) {
	wire, ok := opWire[o]
	if !ok {
		return nil, UnknownOpError{Op: o}
	}
	return []byte(wire), nil
}

// UnmarshalText reads a wire string; an unknown one is an UnknownOpError.
//
// Example: json.Unmarshal([]byte(`{"op":"hello"}`), &m) sets m.Op to OpHello.
func (o *Op) UnmarshalText(text []byte) error {
	for op, wire := range opWire {
		if wire == string(text) {
			*o = op
			return nil
		}
	}
	return UnknownOpError{Wire: string(text)}
}

// ControlMessage is one control line in either direction; fields not used by an op are empty.
//
// Example: ControlMessage{Op: OpStatus, Seq: 3}.
type ControlMessage struct {
	// Op is the message kind; an unknown wire op fails decoding (UnknownOpError).
	Op Op `json:"op"`
	// Seq pairs a status reply with its query.
	Seq RequestSeq `json:"seq,omitempty"`
	// Generation is the sender's generation number (OMP_HOSTED_GEN).
	Generation GenerationNumber `json:"gen,omitempty"`
	// SessionFile and SessionID are the session the sender has open.
	SessionFile string    `json:"sessionFile,omitempty"`
	SessionID   SessionID `json:"sessionId,omitempty"`
	// Pending, Compacting and Idle are the readiness facts of a status sample.
	Pending    bool `json:"pending,omitempty"`
	Compacting bool `json:"compacting,omitempty"`
	Idle       bool `json:"idle,omitempty"`
	// Jobs is always sent by the extension, so a missing field never reads as zero live jobs.
	Jobs *int `json:"jobs,omitempty"`
	// Goal is stock's goal status text, read through ParseGoalStatus; GoalID names that goal.
	Goal   string `json:"goal,omitempty"`
	GoalID GoalID `json:"goalId,omitempty"`
	// Draft is the unsent editor text of a sample; Text is a draft the host hands back to a successor.
	Draft string `json:"draft,omitempty"`
	Text  string `json:"text,omitempty"`
	// Notice is text for the user's terminal.
	Notice string `json:"notice,omitempty"`
	// OK and Reason are a resumed report's result and, on refusal, its cause.
	OK     bool   `json:"ok,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Token names the goal-restore intent a message belongs to.
	Token IntentToken `json:"token,omitempty"`
	// Intent is the goal-restore intent an arm message carries.
	Intent *GoalRestoreIntent `json:"intent,omitempty"`
	// LeafID is the current branch leaf a status sample reports: the history a cut's successor must extend.
	LeafID EntryID `json:"leafId,omitempty"`
	// EntryID is the journal entry a resume report names.
	EntryID EntryID `json:"entryId,omitempty"`
	// Timestamp and Digest fingerprint the native continuation message a continuationStarted report's turn carried:
	// stock's message timestamp (ms) and the SHA-256 hex of its text.
	Timestamp int64  `json:"timestamp,omitempty"`
	Digest    string `json:"digest,omitempty"`
	// FileID is the journal's "dev:ino" as the extension observed it when reporting a Hello; absent before the file
	// exists.
	FileID string `json:"fileId,omitempty"`
	// CleanEOF marks an OpClosed whose stream reached its own end in order; a read error, an overlong frame or a
	// replaced connection leaves it false. Never sent.
	CleanEOF bool `json:"-"`
	// Conn is the host-side epoch of the connection a received message came on; never sent.
	Conn StreamEpoch `json:"-"`
}

// Control is the host's end of the control channel: at most one live connection, the current generation's.
//
// Example: c, err := ListenControl(ctx, path); for m := range c.Events() { ... }.
type Control struct {
	Path     string
	listener net.Listener
	events   chan ControlMessage
	// mu guards conn, the current generation's connection, and epoch, its number.
	mu    sync.Mutex
	conn  net.Conn
	epoch StreamEpoch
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
		epoch := c.replace(conn)
		observability.Go(ctx,
			// read the connection's messages into the event queue until it closes.
			func(ctx context.Context) { c.read(ctx, conn, epoch) },
		)
	}
}

// replace makes conn the current connection, closing the previous one, and returns its epoch.
//
// Example: epoch := c.replace(conn).
func (c *Control) replace(conn net.Conn) StreamEpoch {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		if err := c.conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			logger.Debugf(context.Background(), "omp-hosted: closing the replaced control connection: %v", err)
		}
	}
	c.conn = conn
	c.epoch++
	return c.epoch
}

// read decodes conn's lines into the event queue, stamped with its epoch; a malformed line is logged and skipped. A
// full queue blocks the reader rather than dropping a message: answers and hellos are single-shot. At the
// connection's end it is forgotten if still current, and an OpClosed event with its epoch follows its last message.
//
// Example: c.read(ctx, conn, 3).
func (c *Control) read(
	ctx context.Context,
	conn net.Conn,
	epoch StreamEpoch,
) {
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		var m ControlMessage
		if err := json.Unmarshal(scanner.Bytes(), &m); err != nil {
			logger.Warnf(ctx, "omp-hosted: malformed control line: %v", err)
			continue
		}
		m.Conn = epoch
		select {
		case c.events <- m:
		case <-ctx.Done():
			return
		}
	}
	// Only the peer's own end of the stream is a clean EOF: an overlong frame, another read error or the host
	// closing a replaced connection is not. A peer that exits with host requests still unread ends in a reset; on a
	// unix stream its frames were all read before the reset, so that too is its own end.
	scanErr := scanner.Err()
	clean := scanErr == nil || errors.Is(scanErr, syscall.ECONNRESET)
	if !clean && !errors.Is(scanErr, net.ErrClosed) {
		logger.Warnf(ctx, "omp-hosted: control channel: %v", scanErr)
	}
	c.forget(epoch)
	select {
	case c.events <- ControlMessage{Op: OpClosed, Conn: epoch, CleanEOF: clean}:
	case <-ctx.Done():
	}
}

// Events delivers the extension's messages.
//
// Example: case m := <-c.Events().
func (c *Control) Events() <-chan ControlMessage {
	return c.events
}

// Accepted returns the epoch of the newest connection the listener accepted, whether or not its frames were read
// yet: a stream older than it has been replaced and its end is no end of the current one.
//
// Example: if c.Accepted() != s.conn { keep draining for the successor stream }.
func (c *Control) Accepted() StreamEpoch {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.epoch
}

// Send writes m on connection epoch, which must still be the current one, within controlWriteTimeout or ctx's
// deadline if sooner; without that connection it is a NotConnectedError, which means nothing was sent.
//
// Example: err := c.Send(ctx, s.conn, ControlMessage{Op: OpStatus, Seq: 3}).
func (c *Control) Send(
	ctx context.Context,
	epoch StreamEpoch,
	m ControlMessage,
) error {
	line, err := json.Marshal(m)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil || c.epoch != epoch {
		return NotConnectedError{Op: m.Op}
	}
	deadline := time.Now().Add(controlWriteTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := c.conn.SetWriteDeadline(deadline); err != nil {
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
// Example: NotConnectedError{Op: OpStatus}.
type NotConnectedError struct {
	Op Op
}

// Error names the op.
//
// Example: `no extension connected for "shutdown"`.
func (e NotConnectedError) Error() string {
	return "no extension connected for " + strconv.Quote(e.Op.String())
}

// forget drops the current connection if it is still the one with epoch.
//
// Example: c.forget(epoch) once its reader ends.
func (c *Control) forget(epoch StreamEpoch) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch == epoch {
		c.conn = nil
	}
}

// GenerationNumber numbers a hosted session's stock generations from 1; the extension reports it as "gen". It is
// the unmet-bound record's own generation type, so a record identity takes it without conversion.
//
// Example: GenerationNumber(2) is the first successor.
type GenerationNumber = unmetrecord.Generation

// StreamEpoch numbers the control connections the host accepted; 0 is none. It never goes on the wire.
//
// Example: s.conn == msg.Conn.
type StreamEpoch uint64

// RequestSeq numbers a session's status requests monotonically; an answer carries its request's number.
//
// Example: ControlMessage{Op: OpStatus, Seq: 3}.
type RequestSeq int

// IntentToken is a goal-restore intent's random token; every message of that handoff carries it.
//
// Example: IntentToken("9f2c...").
type IntentToken string

// SessionID is stock's session ID, as its journal header and the extension report it; the record's own type.
//
// Example: SessionID("01a2b3c4-...").
type SessionID = unmetrecord.SessionID

// GoalID is stock's goal ID; the record's own type.
//
// Example: GoalID("g-1").
type GoalID = unmetrecord.GoalID

// EntryID is a journal entry's ID: a branch leaf, a resume record.
//
// Example: EntryID("a1b2c3d4").
type EntryID string
