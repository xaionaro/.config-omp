package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	// crashCustodyArg selects the inherited-descriptor entry point, not a public CLI operation.
	//
	// Example: the guard execs itself with this argument before launching the workload.
	crashCustodyArg = "--private-crash-custody"
	// crashGuardFD binds the exact watchdog lifetime, not a recyclable PID.
	//
	// Example: pidfd readiness remains true after the watchdog is reaped.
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
	crashReady byte = 'R'
	// crashDisarm releases custody only after the guard observes an empty subtree.
	//
	// Example: a crash closes the control socket without sending this byte.
	crashDisarm byte = 'D'
)

// crashCustodian owns the live guard's control endpoint and its child's reaping identity.
//
// Example: a command wait cannot confuse the custodian's exit with the command's status.
type crashCustodian struct {
	Control  *os.File
	PID      int
	Disarmed bool
}

// startCrashCustodian arms an independent child before any command enters the subtree.
//
// Example: a terminal signal to the watchdog's process group cannot also hit the custodian.
func startCrashCustodian(
	ctx context.Context,
	kill *os.File,
) (_ *crashCustodian, resultErr error) {
	guardFD, err := unix.PidfdOpen(os.Getpid(), 0)
	if err != nil {
		return nil, fmt.Errorf("open watchdog pidfd: %w", err)
	}
	defer
	// Release the parent's duplicate even if arming fails.
	//
	// Example: only the child retains watchdog custody after setup.
	func() { resultErr = errors.Join(resultErr, unix.Close(guardFD)) }()

	sockets, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open crash custody socket: %w", err)
	}
	control := os.NewFile(uintptr(sockets[0]), "crash custody socket")
	defer
	// Close the control endpoint on setup failure without granting disarm.
	//
	// Example: a child surviving failed setup sees EOF and still waits on the pidfd.
	func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, control.Close())
		}
	}()

	// The custodian needs no stdio or caller environment. Command ForkExec is unchanged.
	closed := ^uintptr(0)
	pid, err := syscall.ForkExec("/proc/self/exe", []string{"owned-command", crashCustodyArg}, &syscall.ProcAttr{
		Files: []uintptr{closed, closed, closed, uintptr(guardFD), kill.Fd(), uintptr(sockets[1])},
		Sys:   &syscall.SysProcAttr{Setsid: true},
	})
	if err := errors.Join(err, unix.Close(sockets[1])); err != nil {
		return nil, fmt.Errorf("start crash custodian: %w", err)
	}
	until, _ := ctx.Deadline()
	if err := control.SetReadDeadline(until); err != nil {
		return nil, fmt.Errorf("bound crash custody startup: %w", err)
	}
	var ready [1]byte
	if _, err := io.ReadFull(control, ready[:]); err != nil {
		return nil, fmt.Errorf("wait for crash custodian: %w", err)
	}
	if ready[0] != crashReady {
		return nil, fmt.Errorf("invalid crash custody handshake: %d", ready[0])
	}
	return &crashCustodian{Control: control, PID: pid}, nil
}

// disarm releases a custodian after the live watchdog has verified subtree emptiness.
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
// Example: premature custodian exit yields EPIPE for the still-running watchdog.
func sendCrashControl(
	fd int,
	message byte,
) error {
	for {
		n, err := unix.SendmsgN(fd, []byte{message}, nil, nil, unix.MSG_NOSIGNAL)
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

// runCrashCustodian retires only the inherited command subtree after exact watchdog death.
//
// Example: a watchdog killed during command launch cannot leave its inherited workload alive.
func runCrashCustodian() error {
	fds := [2]unix.PollFd{{Fd: crashGuardFD, Events: unix.POLLIN}, {Fd: crashControlFD, Events: unix.POLLIN}}
	// If the watchdog dies before the handshake, no command can have been launched.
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
		case request[0] == crashDisarm:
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
