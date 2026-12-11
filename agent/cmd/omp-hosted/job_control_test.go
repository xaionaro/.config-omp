package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// pty.Open uses File.Fd during setup, which can restore blocking mode on a Go-owned descriptor.
func enablePTYDeadlines(t *testing.T, master *os.File) {
	t.Helper()
	raw, err := master.SyscallConn()
	require.NoError(t, err)
	var modeErr error
	require.NoError(t, raw.Control(func(fd uintptr) { modeErr = unix.SetNonblock(int(fd), true) }))
	require.NoError(t, modeErr)
}

func TestHostedJobForegroundAfterBackground(t *testing.T) {
	t.Parallel()
	bash, err := exec.LookPath("bash")
	require.NoError(t, err)
	testBinary, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command(bash, "--noprofile", "--norc", "-i")
	cmd.Env = append(os.Environ(), "PS1=HOSTED_FIXTURE> ", "HOSTED_FIXTURE_BINARY="+testBinary)
	master, err := pty.Start(cmd)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = master.Close() // hang up Bash's terminal and its jobs on assertion failure
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	enablePTYDeadlines(t, master)

	send := func(line string) {
		t.Helper()
		_, err := io.WriteString(master, line+"\n")
		require.NoError(t, err)
	}
	await := func(marker string) string {
		t.Helper()
		require.NoError(t, master.SetReadDeadline(time.Now().Add(2*time.Second)))
		var received strings.Builder
		var b [1]byte // avoid reading into the next assertion's phase
		for !strings.Contains(received.String(), marker) {
			n, err := master.Read(b[:])
			received.Write(b[:n])
			require.NoError(t, err, "waiting for %q after receiving %q", marker, received.String())
		}
		return received.String()
	}

	await("HOSTED_FIXTURE> ")
	// The shim stays in the foreground job and deliberately does not exec the host.
	send(`bash -c 'HOSTED_JOB_FIXTURE=1 "$HOSTED_FIXTURE_BINARY" -test.run=^TestHostedJobFixture$; status=$?; exit "$status"'`)
	await("STOCK STOPPED\r\n")
	require.Contains(t, await("HOSTED_FIXTURE> "), "Stopped")
	send(`stty -a; bg; jobs -r`)
	background := await("HOSTED_FIXTURE> ")
	require.Contains(t, background, "icanon")
	require.NotContains(t, background, "-icanon")
	require.Contains(t, background, "Running")
	require.NotContains(t, background, "STOCK RESUMED")
	send(`printf 'SHELL READ %s\n' 'AFTER BG'; jobs -r`)
	background = await("HOSTED_FIXTURE> ")
	require.Contains(t, background, "SHELL READ AFTER BG")
	require.Contains(t, background, "Running")
	require.NotContains(t, background, "STOCK RESUMED")
	send(`fg`)
	require.NotContains(t, await("SAME STOCK RESUMED IN FOREGROUND"), "Stopped")
	await("HOSTED_FIXTURE> ")
	send(`exit`)
}

func TestHostedJobFixture(t *testing.T) {
	if os.Getenv("HOSTED_JOB_FIXTURE") != "1" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	terminal, err := OwnTerminal(os.Stdin, os.Stdout)
	require.NoError(t, err)
	defer terminal.Restore()
	stock := exec.Command("sh", "-c", "kill -STOP 0; exit 42")
	inner, err := pty.Start(stock)
	require.NoError(t, err)
	defer inner.Close()
	defer stock.Process.Kill()
	g := &Generation{cmd: stock, PTY: inner}
	go terminal.PumpInput(ctx)
	terminal.Open(inner)
	var state unix.Siginfo
	require.NoError(t, unix.Waitid(unix.P_PID, stock.Process.Pid, &state, unix.WSTOPPED|unix.WNOWAIT, nil))
	stopped, err := g.takeStop()
	require.NoError(t, err)
	require.True(t, stopped)
	fmt.Print("STOCK STOPPED\r\n")
	require.NoError(t, terminal.suspend(ctx, g, true))
	foreground, err := unix.IoctlGetInt(int(os.Stdin.Fd()), unix.TIOCGPGRP)
	require.NoError(t, err)
	require.Equal(t, unix.Getpgrp(), foreground)
	var exit *exec.ExitError
	require.ErrorAs(t, stock.Wait(), &exit)
	require.Equal(t, 42, exit.ExitCode())
	fmt.Print("SAME STOCK RESUMED IN FOREGROUND\r\n")
}

func TestStopBeforeTermAbortsCutAndStopAfterTermAllowsExit(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	childState := make(chan os.Signal, 1)
	signal.Notify(childState, syscall.SIGCHLD)
	defer signal.Stop(childState)

	// TERM cannot run in an already stopped generation. When it does run, request another stop before exit
	// to exercise the retirement wait's SIGCHLD path as well as the already-observed stop.
	g := startShell(t, `trap 'kill -STOP 0; exit 42' TERM; kill -STOP 0; while :; do sleep 0.1; done`)
	t.Cleanup(func() { _ = g.leaf.Kill() })
	var state unix.Siginfo
	require.NoError(t, unix.Waitid(unix.P_PID, g.Pid(), &state, unix.WSTOPPED|unix.WNOWAIT, nil))
	signaled, err := g.terminate(ctx, nil, true) // no SIGCHLD wake to rely on at the commitment boundary
	require.ErrorIs(t, err, errGenerationStopped)
	require.False(t, signaled)
	select {
	case <-g.Exited():
		t.Fatal("the reversible cut retired the stopped generation")
	default:
	}

	signaled, err = g.terminate(ctx, childState, false)
	require.NoError(t, err)
	require.True(t, signaled)
	require.Equal(t, 42, g.ExitCode(), "the TERM trap ran after both stops; cgroup kill was not needed")
	assertGroupGone(t, g)
}

func TestStoppedStockContinuesWithoutSupervisingShell(t *testing.T) {
	t.Parallel()
	executable, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command(executable, "-test.run=^TestHostedJobFixture$")
	cmd.Env = append(os.Environ(), "HOSTED_JOB_FIXTURE=1")
	master, err := pty.Start(cmd)
	require.NoError(t, err)
	defer master.Close()
	defer cmd.Process.Kill()
	enablePTYDeadlines(t, master)
	require.NoError(t, master.SetReadDeadline(time.Now().Add(2*time.Second)))
	output, err := io.ReadAll(master)
	require.ErrorIs(t, err, unix.EIO, "the stand-in closed its tty rather than stopping this unsupervised job")
	require.NoError(t, cmd.Wait())
	require.Contains(t, string(output), "SAME STOCK RESUMED IN FOREGROUND")
}

func TestTerminalHandbackInterruptsBlockedOutput(t *testing.T) {
	t.Parallel()
	master, slave, err := pty.Open()
	require.NoError(t, err)
	defer master.Close()
	defer slave.Close()
	enablePTYDeadlines(t, master)
	terminal, err := OwnTerminal(slave, slave)
	require.NoError(t, err)
	defer terminal.Restore()
	written := make(chan error, 1)
	go func() {
		// Larger than the PTY can buffer. Do not drain it while testing the handback fence.
		_, err := terminal.Write(make([]byte, 1<<20))
		written <- err
	}()
	require.NoError(t, master.SetReadDeadline(time.Now().Add(time.Second)))
	_, err = io.ReadFull(master, make([]byte, 1))
	require.NoError(t, err, "the write reached the real terminal")
	select {
	case err := <-written:
		t.Fatalf("the oversized write did not block: %v", err)
	default:
	}

	paused := make(chan error, 1)
	go func() { paused <- terminal.pauseTransport() }()
	select {
	case err := <-paused:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("terminal handback waited on blocked output")
	}
	require.NoError(t, <-written)
	terminal.Notice("late notice")
	_, err = terminal.Write([]byte("late generation output"))
	require.NoError(t, err)
	require.NoError(t, master.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
	queued, err := io.ReadAll(master)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.NotContains(t, string(queued), "late", "both writers are fenced while the shell owns the terminal")
}
