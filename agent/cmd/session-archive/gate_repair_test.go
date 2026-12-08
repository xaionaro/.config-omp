package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGateCancelAfterReadBeforeExit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ack, hold := filepath.Join(dir, "ack"), filepath.Join(dir, "hold")
	require.NoError(t, syscall.Mkfifo(ack, 0o600))
	require.NoError(t, syscall.Mkfifo(hold, 0o600))
	reader, err := os.OpenFile(ack, os.O_RDWR|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)
	defer reader.Close()
	require.NoError(t, reader.SetReadDeadline(time.Now().Add(5*time.Second)))
	bin := fakeBinary(t, `printf '%s\n' '{"type":"response","id":"1","success":false}'`+
		"\nwhile IFS= read -r line; do :; done\necho ready > '"+ack+"'\nread -r line < '"+hold+"'\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ackResult := make(chan error, 1)
	go func() {
		var marker [1]byte
		_, err := io.ReadFull(reader, marker[:])
		ackResult <- err
		if err == nil {
			cancel()
		}
	}()
	resp, why, err := (OmpResumeVerifier{Binary: bin}).resume(ctx, "/mock/a.jsonl", dir)
	_ = reader.Close()
	require.NoError(t, <-ackResult, "verifier result before acknowledgment: %v", err)
	require.Nil(t, resp)
	require.Empty(t, why)
	require.ErrorAs(t, err, &RequestFailedError{})
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	require.False(t, onlyTransport(err))
	require.ErrorIs(t, err, context.Canceled, "cancellation after stdin EOF remains in the error chain")
}
