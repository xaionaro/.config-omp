package main

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/term"
)

func TestSealFencesAnAdmittedWriteWithoutWaitingOnIt(t *testing.T) {
	t.Parallel()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	defer w.Close()
	term := &Terminal{}
	term.target.Store(w)
	done := make(chan struct{})
	go func() {
		// Nobody reads: the pipe fills and this write blocks until its deadline.
		term.deliver(bytes.Repeat([]byte("x"), 1<<20))
		close(done)
	}()
	time.Sleep(20 * time.Millisecond) // let the write be admitted; Seal must then wait for it, boundedly

	start := time.Now()
	term.Seal()

	assert.Less(t, time.Since(start), time.Second, "Seal cuts the admitted write short instead of waiting on it")
	<-done
	require.NoError(t, r.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
	buffered := make([]byte, 2<<20)
	n, _ := r.Read(buffered)
	term.deliver([]byte("after the seal"))
	require.NoError(t, r.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
	m, _ := r.Read(buffered[n:])
	assert.NotContains(t, string(buffered[n:n+m]), "after the seal", "nothing reaches the sealed pty")
}

func TestOwnedTerminalModeIsRestored(t *testing.T) {
	t.Parallel()
	ptmx, tty, err := pty.Open()
	require.NoError(t, err)
	defer ptmx.Close()
	defer tty.Close()
	before, err := term.GetState(int(tty.Fd()))
	require.NoError(t, err)

	owned, err := OwnTerminal(tty, tty)
	require.NoError(t, err)
	raw, err := term.GetState(int(tty.Fd()))
	require.NoError(t, err)
	require.NotEqual(t, before, raw, "the terminal was made raw")
	require.NoError(t, owned.Restore())

	after, err := term.GetState(int(tty.Fd()))
	require.NoError(t, err)
	assert.Equal(t, before, after, "the original attributes are back")
}

func TestATerminatedHostRetiresItsGenerationOnce(t *testing.T) {
	t.Parallel()
	r := newCutRig(t, fakeState{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := r.m.terminated(ctx, r.s)

	assert.ErrorIs(t, err, context.Canceled, "the termination is reported")
	assert.True(t, r.termed(), "the generation was retired by its own SIGTERM")
	assert.Nil(t, r.m.Term.target.Load(), "ingress is sealed")
}

func TestNormalDeliveryWaitsForASlowReader(t *testing.T) {
	t.Parallel()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	defer w.Close()
	term := &Terminal{}
	term.target.Store(w)
	paste := bytes.Repeat([]byte("p"), 1<<20)
	got := make(chan []byte)
	go func() {
		time.Sleep(500 * time.Millisecond) // a busy session that reads nothing for half a second
		var all []byte
		buf := make([]byte, 64<<10)
		for len(all) < len(paste) {
			n, err := r.Read(buf)
			all = append(all, buf[:n]...)
			if err != nil {
				break
			}
		}
		got <- all
	}()

	term.deliver(paste)

	assert.Equal(t, len(paste), len(<-got), "every byte reaches a session that reads late")
}

func TestSealCutsABlockedWriteToARealSessionPty(t *testing.T) {
	t.Parallel()
	g := startShell(t, `exec sleep 30`) // never reads its input
	defer func() { _ = g.Retire(context.Background()) }()
	// The shipped path: Open sizes the master through its raw descriptor and routes keystrokes to it.
	outer, tty, err := pty.Open()
	require.NoError(t, err)
	defer outer.Close()
	defer tty.Close()
	require.NoError(t, pty.Setsize(tty, &pty.Winsize{Rows: 30, Cols: 100}))
	term := &Terminal{in: tty}
	term.Open(g.PTY)
	done := make(chan struct{})
	go func() {
		term.deliver(bytes.Repeat([]byte("p"), 1<<20)) // fills the pty and blocks
		close(done)
	}()
	require.Eventually(t, func() bool {
		term.mu.Lock()
		defer term.mu.Unlock()
		return term.inflight != nil
	}, 5*time.Second, time.Millisecond)

	sealed := make(chan error, 1)
	go func() { sealed <- term.Seal() }()

	select {
	case err := <-sealed:
		require.NoError(t, err, "the shipped master takes a deadline")
	case <-time.After(5 * time.Second):
		t.Fatal("Seal hung on a blocked write to the session's pty")
	}
	<-done
}
