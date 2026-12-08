package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGateCancelAfterReadBeforeExit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ack, hold := filepath.Join(dir, "ack"), filepath.Join(dir, "hold")
	require.NoError(t, syscall.Mkfifo(ack, 0o600))
	require.NoError(t, syscall.Mkfifo(hold, 0o600))
	bin := fakeBinary(t, `printf '%s\n' '{"type":"response","id":"1","success":false}'`+
		"\nwhile IFS= read -r line; do :; done\necho ready > '"+ack+"'\nread -r line < '"+hold+"'\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ackResult := make(chan error, 1)
	go func() {
		_, err := os.ReadFile(ack)
		ackResult <- err
		if err == nil {
			cancel()
		}
	}()
	resp, why, err := (OmpResumeVerifier{Binary: bin}).resume(ctx, "/mock/a.jsonl", dir)
	require.NoError(t, <-ackResult)
	require.Nil(t, resp)
	require.Empty(t, why)
	require.ErrorAs(t, err, &RequestFailedError{})
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	require.False(t, onlyTransport(err))
	require.ErrorIs(t, err, context.Canceled, "cancellation after stdin EOF remains in the error chain")
}
