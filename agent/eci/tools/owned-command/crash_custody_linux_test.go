package main

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestCrashReadinessCancellation(t *testing.T) {
	t.Parallel()
	sockets, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	control := os.NewFile(uintptr(sockets[0]), "custody test socket")
	defer control.Close()
	defer unix.Close(sockets[1])
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- waitCrashReady(ctx, control) }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("waiting for silent custodian: %v, want cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("silent custodian delayed cancellation until the setup deadline")
	}
}

func TestCrashAbortReapsExactCustodian(t *testing.T) {
	t.Parallel()
	sockets, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	control := os.NewFile(uintptr(sockets[0]), "custody test control")
	defer control.Close()
	peer := os.NewFile(uintptr(sockets[1]), "custody test peer")
	defer peer.Close()
	fd := -1
	pid, err := syscall.ForkExec("/bin/sh", []string{"sh", "-c", "exec /usr/bin/head -c 1 <&3 >/dev/null"}, &syscall.ProcAttr{
		Files: []uintptr{0, 1, 2, peer.Fd()},
		Sys:   &syscall.SysProcAttr{PidFD: &fd},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	defer func() {
		_ = unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0)
		_, _ = unix.Wait4(pid, nil, 0, nil)
	}()
	custodian := crashCustodian{Control: control, PID: pid, PIDFD: fd}
	if err := custodian.release(time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := unix.Wait4(pid, nil, unix.WNOHANG, nil); !errors.Is(err, unix.ECHILD) {
		t.Fatalf("exact custodian is still waitable: %v", err)
	}
	if err := custodian.verifyRunning(); err == nil {
		t.Fatal("a dead custodian must not authorize workload launch")
	}
}
