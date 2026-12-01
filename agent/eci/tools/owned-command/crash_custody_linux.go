package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// crashControlMessage is one byte on the private custody socket.
//
// Example: EOF is never a disarm message.
type crashControlMessage byte

const (
	// crashCustodyArg selects the inherited-descriptor entry point, not a public CLI operation.
	//
	// Example: the guard execs itself with this argument before launching the workload.
	crashCustodyArg = "--private-crash-custody"
	// crashGuardFD binds the exact guard lifetime, not a recyclable PID.
	//
	// Example: pidfd readiness remains true after the guard is reaped.
	crashGuardFD = 3
	// crashKillFD addresses only the command subtree opened by the guard.
	//
	// Example: this FD cannot resolve to a newly created cgroup at the same path.
	crashKillFD = 4
	// crashControlFD carries readiness to the guard and explicit disarm to the custodian.
	//
	// Example: EOF alone cannot authorize disarm.
	crashControlFD = 5
	// crashReady is the handshake after the custodian enters its independent session.
	//
	// Example: setup waits for this byte before command creation.
	crashReady crashControlMessage = 'R'
	// crashDisarm releases custody only after the guard observes an empty subtree.
	//
	// Example: a crash closes the control socket without sending this byte.
	crashDisarm crashControlMessage = 'D'
)

// custodianReleaseBudget bounds custodian exit when no workload remains.
// It leaves part of the scope slack for the guard to finish and write its receipt.
//
// Example: a 1 ms workload grace does not constrain custodian scheduling.
const custodianReleaseBudget = scopeRuntimeSlack / 2

// crashCustodian owns the live guard's control endpoint and its child's reaping identity.
//
// Example: a command wait cannot confuse the custodian's exit with the command's status.
type crashCustodian struct {
	Control  *os.File
	PID      int
	PIDFD    int
	Disarmed bool
}

// startCrashCustodian arms an independent child before any command enters the subtree.
//
// Example: a terminal signal to the guard's process group cannot also hit the custodian.
func startCrashCustodian(
	ctx context.Context,
	kill *os.File,
) (custodian *crashCustodian, resultErr error) {
	guardFD, err := unix.PidfdOpen(os.Getpid(), 0)
	if err != nil {
		return nil, fmt.Errorf("open guard pidfd: %w", err)
	}
	defer
	// Release the parent's duplicate even if arming fails.
	//
	// Example: only the child retains guard custody after setup.
	func() { resultErr = errors.Join(resultErr, unix.Close(guardFD)) }()

	sockets, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open crash custody socket: %w", err)
	}
	control := os.NewFile(uintptr(sockets[0]), "crash custody socket")
	defer
	// A successful fork transfers cleanup to the caller, even if readiness fails.
	//
	// Example: interrupted setup still disarms and reaps the child.
	func() {
		if custodian == nil {
			resultErr = errors.Join(resultErr, control.Close())
		}
	}()

	// The custodian needs no stdio or caller environment.
	closed := ^uintptr(0)
	files := [...]uintptr{closed, closed, closed, crashGuardFD: uintptr(guardFD), crashKillFD: kill.Fd(), crashControlFD: uintptr(sockets[1])}
	pidfd := -1
	pid, err := syscall.ForkExec("/proc/self/exe", []string{"owned-command", crashCustodyArg}, &syscall.ProcAttr{
		Files: files[:],
		Sys:   &syscall.SysProcAttr{Setsid: true, PidFD: &pidfd},
	})
	closeErr := unix.Close(sockets[1])
	if err != nil {
		return nil, fmt.Errorf("start crash custodian: %w", errors.Join(err, closeErr))
	}
	custodian = &crashCustodian{Control: control, PID: pid, PIDFD: pidfd}
	return custodian, errors.Join(closeErr, waitCrashReady(ctx, control))
}

// waitCrashReady reads the handshake until setup ends.
//
// Example: cancellation wakes an otherwise silent socket before its deadline.
func waitCrashReady(
	ctx context.Context,
	control *os.File,
) error {
	until, _ := ctx.Deadline()
	if err := control.SetReadDeadline(until); err != nil {
		return fmt.Errorf("bound crash custody startup: %w", err)
	}
	deadlineSet := make(chan error, 1)
	stop := context.AfterFunc(ctx,
		// Interrupt the blocked handshake when setup is canceled.
		//
		// Example: a silent custodian cannot hold up an interrupted setup.
		func() { deadlineSet <- control.SetReadDeadline(time.Now()) },
	)
	var ready [1]byte
	_, err := io.ReadFull(control, ready[:])
	if !stop() {
		if deadlineErr := <-deadlineSet; deadlineErr != nil {
			return fmt.Errorf("interrupt crash custody handshake: %w", errors.Join(ctx.Err(), deadlineErr))
		}
	}
	if cause := ctx.Err(); cause != nil {
		return cause
	}
	if err != nil {
		return fmt.Errorf("wait for crash custodian: %w", err)
	}
	if crashControlMessage(ready[0]) != crashReady {
		return fmt.Errorf("invalid crash custody handshake: %d", ready[0])
	}
	return nil
}

// verifyRunning checks exact lifetime without consuming the custodian's wait status.
//
// Example: a dead custodian cannot authorize command creation.
func (c *crashCustodian) verifyRunning() error {
	state, err := (linuxKernel{}).Poll(c.PIDFD)
	if err != nil {
		return err
	}
	if state != processRunning {
		return errors.New("crash custodian exited before command launch")
	}
	return nil
}

// armed reports whether a live child identity can still receive a disarm.
//
// Example: a reaped child's old PID cannot name a new descendant.
func (c *crashCustodian) armed() bool {
	return c.PID != 0 && !c.Disarmed
}

// reaped clears the child's identity and requires a successful disarmed exit.
//
// Example: reaping a SIGKILLed custodian detects lost custody.
func (c *crashCustodian) reaped(status syscall.WaitStatus) error {
	c.PID = 0
	if !c.Disarmed || !status.Exited() || status.ExitStatus() != 0 {
		return fmt.Errorf("unexpected crash custodian wait status %#x", status)
	}
	return nil
}

// release disarms and reaps only the exact custodian, never a workload child.
//
// Example: an empty subtree can settle even when workload grace is shorter than custodian exit latency.
func (c *crashCustodian) release() error {
	disarmErr := c.disarm()
	if errors.Is(disarmErr, unix.EPIPE) {
		// An exited peer cannot act on custody. Still require pidfd readiness and reap.
		disarmErr = nil
	}
	until := time.Now().Add(custodianReleaseBudget)
	fds := [1]unix.PollFd{{Fd: int32(c.PIDFD), Events: unix.POLLIN}}
	for {
		remaining := unix.NsecToTimespec(max(time.Until(until), 0).Nanoseconds())
		_, err := unix.Ppoll(fds[:], &remaining, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return errors.Join(disarmErr, err)
		}
		state, err := classifyReadiness(fds[0].Revents)
		if err != nil {
			return errors.Join(disarmErr, err)
		}
		if state != processExited {
			return errors.Join(disarmErr, fmt.Errorf("crash custodian did not exit within %s", custodianReleaseBudget))
		}
		break
	}
	for {
		var status unix.WaitStatus
		_, err := unix.Wait4(c.PID, &status, 0, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return errors.Join(disarmErr, err)
		}
		return errors.Join(disarmErr, c.reaped(syscall.WaitStatus(status)))
	}
}

// disarm releases a custodian when no published workload remains in its custody.
//
// Example: the existing native wait can then observe actual ECHILD.
func (c *crashCustodian) disarm() error {
	if err := sendCrashControl(int(c.Control.Fd()), crashDisarm); err != nil {
		return err
	}
	c.Disarmed = true
	return nil
}

// sendCrashControl writes one protocol byte without raising SIGPIPE on a closed peer.
//
// Example: premature custodian exit yields EPIPE for the still-running guard.
func sendCrashControl(
	fd int,
	message crashControlMessage,
) error {
	for {
		n, err := unix.SendmsgN(fd, []byte{byte(message)}, nil, nil, unix.MSG_NOSIGNAL)
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case err != nil:
			return err
		case n != 1:
			return io.ErrShortWrite
		default:
			return nil
		}
	}
}

// runCrashCustodian retires only the inherited command subtree after exact guard death.
//
// Example: a guard killed during command launch cannot leave its inherited workload alive.
func runCrashCustodian() error {
	// A manager stop signals the whole scope; custody stays armed until the guard settles or dies.
	signal.Ignore(syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	fds := [2]unix.PollFd{{Fd: crashGuardFD, Events: unix.POLLIN}, {Fd: crashControlFD, Events: unix.POLLIN}}
	// If the guard dies before the handshake, no command can have been launched.
	if err := sendCrashControl(crashControlFD, crashReady); err != nil {
		return err
	}
	for {
		if _, err := unix.Poll(fds[:], -1); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return err
		}
		state, err := classifyReadiness(fds[0].Revents)
		if err != nil {
			return err
		}
		if state == processExited {
			return writeCgroupKill(crashKillFD)
		}
		if fds[1].Revents == 0 {
			continue
		}
		var request [1]byte
		n, err := unix.Read(crashControlFD, request[:])
		switch {
		case errors.Is(err, unix.EINTR), errors.Is(err, unix.EAGAIN):
			continue
		case err != nil:
			return err
		case n == 0:
			// The guard may be between closing FDs and publishing pidfd exit readiness.
			fds[1].Fd = -1
		case crashControlMessage(request[0]) == crashDisarm:
			return nil
		default:
			return fmt.Errorf("invalid crash custody request: %d", request[0])
		}
	}
}

// writeCgroupKill invokes the kernel's recursive atomic kill on an already-owned FD.
//
// Example: members racing to fork are covered by cgroup.kill, not PID enumeration.
func writeCgroupKill(fd int) error {
	for {
		n, err := unix.Write(fd, []byte("1"))
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case err != nil:
			return err
		case n != 1:
			return io.ErrShortWrite
		default:
			return nil
		}
	}
}
