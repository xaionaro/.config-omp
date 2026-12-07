package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"github.com/xaionaro-go/observability"
)

const (
	// placeStdoutLimit caps the captured placement result; the archiver's JSON result is far smaller.
	//
	// Example: 1 MiB.
	placeStdoutLimit = 1 << 20

	// placeStderrLimit caps the captured placement diagnostics.
	//
	// Example: 64 KiB.
	placeStderrLimit = 64 << 10

	// captureDrainGrace bounds the wait for a capture's reader after its writers should all be gone.
	//
	// Example: 1 s after the placement leaf emptied.
	captureDrainGrace = time.Second
)

// capture reads one child stream through a pipe the parent owns, keeping at most limit bytes and recording whether
// more came; it drains concurrently, so a writer never blocks on a full pipe.
//
// Example: out, w, err := startCapture(ctx, 1<<20); cmd.Stdout = w.
type capture struct {
	r         *os.File
	data      []byte
	limit     int
	truncated bool
	done      chan struct{}
	err       error
}

// startCapture starts draining a fresh pipe and returns it with the write end for the child; the caller closes its
// own copy of the write end once the child started.
//
// Example: out, w, err := startCapture(ctx, placeStdoutLimit).
func startCapture(
	ctx context.Context,
	limit int,
) (*capture, *os.File, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	c := &capture{r: r, limit: limit, done: make(chan struct{})}
	observability.Go(ctx, c.drain)
	return c, w, nil
}

// drain reads until EOF or a closed reader, keeping the first limit bytes.
//
// Example: observability.Go(ctx, c.drain).
func (c *capture) drain(context.Context) {
	defer close(c.done)
	buf := make([]byte, 32<<10)
	for {
		n, err := c.r.Read(buf)
		kept := min(n, c.limit-len(c.data))
		c.data = append(c.data, buf[:kept]...)
		c.truncated = c.truncated || kept < n
		switch {
		case errors.Is(err, io.EOF), errors.Is(err, os.ErrClosed):
			return
		case err != nil:
			c.err = err
			return
		}
	}
}

// finish waits up to captureDrainGrace for the stream's end, then closes the reader, which also ends a drain still
// held open by a stray writer.
//
// Example: err := c.finish().
func (c *capture) finish() error {
	timer := time.NewTimer(captureDrainGrace)
	defer timer.Stop()
	select {
	case <-c.done:
	case <-timer.C:
	}
	err := c.r.Close()
	<-c.done
	return errors.Join(c.err, err)
}

// Text returns what was kept as text for display, marked when the stream was cut off at its limit.
//
// Example: PlaceCommandError{Err: err, Stderr: stderr.Text()}.
func (c *capture) Text() string {
	text := strings.TrimSpace(string(c.data))
	if c.truncated {
		text += " [truncated]"
	}
	return text
}

// Report returns the stream as one whole report, valid after finish: a stream cut off at the limit is none.
//
// Example: ParsePlaceResult(out.Report(), 0).
func (c *capture) Report() []byte {
	if c.truncated {
		return nil
	}
	return c.data
}
