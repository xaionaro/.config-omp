//go:build linux

package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	systemddbus "github.com/coreos/go-systemd/v22/dbus"
	"github.com/godbus/dbus/v5"
	"github.com/xaionaro-go/observability"
	"golang.org/x/sys/unix"
)

const (
	// cgroupSetupTimeout bounds manager acquisition independently of command runtime.
	//
	// Example: a missing manager cannot consume an unbounded prelaunch wait.
	cgroupSetupTimeout = 5 * time.Second

	// scopeRuntimeSlack leaves room for manager and supervisor scheduling around setup.
	//
	// Example: the manager's coarse limit does not replace the exact workload deadline.
	scopeRuntimeSlack = cgroupSetupTimeout

	// custodianReleaseBudget bounds helper exit after the workload is already empty.
	// It leaves part of the scope slack available for the guard to finish and write its receipt.
	//
	// Example: a 1 ms workload grace does not constrain custodian scheduling.
	custodianReleaseBudget = scopeRuntimeSlack / 2

	// memoryGuardLeaf names the guard sibling outside the command's memory cap.
	//
	// Example: controller delegation moves the supervisor into this leaf.
	memoryGuardLeaf = "guard"

	// commandLeaf names the workload subtree.
	//
	// Example: the guard retires processes only in this subtree.
	commandLeaf = "command"

	// ownedCommandCgroupMode allows other users' admissions to read our claims.
	//
	// Example: another user can traverse the command directory, but not modify it.
	ownedCommandCgroupMode = 0755

	// ownedCommandScopePrefix is the shared creation and discovery name prefix.
	//
	// Example: owned-command-123-456.scope holds a workload tree.
	ownedCommandScopePrefix = "owned-command-"

	// ownedCommandScopeSuffix identifies the systemd unit kind.
	//
	// Example: an unrelated service of the same prefix cannot hold a claim.
	ownedCommandScopeSuffix = ".scope"

	// oomdOmitXattr excludes the guard leaf from systemd-oomd kill selection.
	// oomd honors it when the leaf and monitored cgroup owners match.
	//
	// Example: the guard remains outside oomd's leaf candidates.
	oomdOmitXattr = "user.oomd_omit"

	// memoryPeakFile names the kernel's peak accounting control.
	//
	// Example: a receipt records the command's peak bytes.
	memoryPeakFile = "memory.peak"

	// memoryEventsFile names the kernel's memory event counters.
	//
	// Example: oom_kill records a workload killed at its limit.
	memoryEventsFile = "memory.events"

	// cgroupControllersFile lists controllers available to children.
	//
	// Example: a delegated scope supports a cap only when it lists memory.
	cgroupControllersFile = "cgroup.controllers"

	// cgroupProcsFile lists and moves a cgroup's member processes.
	//
	// Example: writing the guard's PID moves it into the guard leaf.
	cgroupProcsFile = "cgroup.procs"

	// cgroupSubtreeControlFile enables controllers for children.
	//
	// Example: enableMemoryController is written before capping the command.
	cgroupSubtreeControlFile = "cgroup.subtree_control"

	// memoryController names the kernel memory controller in controller lists.
	//
	// Example: hasMemoryController looks for it in cgroup.controllers.
	memoryController = "memory"

	// enableMemoryController requests the memory controller.
	//
	// Example: the parent enables memory for its command leaf.
	enableMemoryController = "+" + memoryController

	// cgroupRoot is the unified cgroup filesystem mount.
	//
	// Example: a delegated relative path resolves below it.
	cgroupRoot = "/sys/fs/cgroup"

	// selfCgroupFile names the supervisor's current cgroup membership.
	//
	// Example: membership is checked before using a delegated scope.
	selfCgroupFile = "/proc/self/cgroup"

	// memorySwapMaxFile names the workload swap limit.
	//
	// Example: a capped workload disables swap.
	memorySwapMaxFile = "memory.swap.max"

	// memoryOOMGroupFile names the group-wide OOM selection control.
	//
	// Example: a workload OOM retires its whole command group.
	memoryOOMGroupFile = "memory.oom.group"

	// memoryMaxFile names the aggregate workload memory limit.
	//
	// Example: a capped command receives its page-rounded maximum.
	memoryMaxFile = "memory.max"

	// cgroupV2Prefix identifies unified cgroup membership.
	//
	// Example: a membership line starts with this prefix.
	cgroupV2Prefix = "0::"

	// oomdOmitValue opts the guard leaf out of oomd selection.
	//
	// Example: the value is written to user.oomd_omit.
	oomdOmitValue = "1"

	// commandSwapMax disables swap for capped workloads.
	//
	// Example: the receipt reports zero swap bytes.
	commandSwapMax = 0

	// commandOOMGroup enables group-wide OOM handling.
	//
	// Example: the receipt reports group-wide OOM handling.
	commandOOMGroup = 1
)

// selfCgroupPath reads the supervisor's absolute unified membership path.
//
// Example: record membership before systemd moves an opted-in guard to a new scope.
func selfCgroupPath() (string, error) {
	membership, err := os.ReadFile(selfCgroupFile)
	if err != nil {
		return "", err
	}
	path, ok := strings.CutPrefix(strings.TrimSuffix(string(membership), "\n"), cgroupV2Prefix)
	if !ok || !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsRune(path, '\n') {
		return "", fmt.Errorf("invalid unified membership in %s", selfCgroupFile)
	}
	return path, nil
}

// selfCgroupMatches compares the supervisor's unified membership after a move.
//
// Example: a moved guard must match the delegated guard leaf.
func selfCgroupMatches(expected string) (bool, error) {
	path, err := selfCgroupPath()
	return path == expected, err
}

// commandCgroup owns the exclusive inherited command membership below a delegated scope.
// The supervisor stays outside it, in the scope parent or, with a memory limit,
// in the sibling guard leaf, and is never included in group retirement.
//
// Example: a setsid grandchild remains in Directory despite leaving the root's process group.
type commandCgroup struct {
	Directory *os.File
	Events    *os.File
	Kill      *os.File
	Path      string
	Relative  string
}

// prepareCommandScope moves this supervisor into a fresh manager-owned delegated scope.
// In-process registration preserves signals, environment, cwd, descriptors and PID.
// A nonzero memory limit enables the controller while the supervisor lives in a guard leaf.
//
// Example: a direct-built executable acquires the same ownership as the cache wrapper.
func prepareCommandScope(
	ctx context.Context,
	memoryMax MemoryBytes,
	limits commandScopeLimits,
) (string, error) {
	address := userManagerBusAddress()
	connection, err := systemddbus.NewConnection(
		// Connect uses an explicit address so bus discovery cannot mutate environment or launch helpers.
		//
		// Example: an omitted DBUS_SESSION_BUS_ADDRESS still leaves the command's environment untouched.
		func() (*dbus.Conn, error) { return dbus.Connect(address, dbus.WithContext(ctx)) },
	)
	if err != nil {
		return "", fmt.Errorf("connect to systemd user manager for cgroup delegation: %w", err)
	}
	defer connection.Close()
	unit := ownedCommandScopeName(os.Getpid(), time.Now().UnixNano())
	completed := make(chan string, 1)
	properties := []systemddbus.Property{
		systemddbus.PropPids(uint32(os.Getpid())),
		{Name: "Delegate", Value: dbus.MakeVariant(true)},
		{Name: "CollectMode", Value: dbus.MakeVariant("inactive-or-failed")},
		{Name: "RuntimeMaxUSec", Value: dbus.MakeVariant(limits.RuntimeUSec)},
		{Name: "TimeoutStopUSec", Value: dbus.MakeVariant(limits.StopUSec)},
	}
	if _, err := connection.StartTransientUnitContext(ctx, unit, "fail", properties, completed); err != nil {
		return "", fmt.Errorf("create delegated scope %s: %w", unit, err)
	}
	select {
	case result := <-completed:
		if result != "done" {
			return "", fmt.Errorf("delegated scope %s start result: %s", unit, result)
		}
	case <-ctx.Done():
		return "", fmt.Errorf("wait for delegated scope %s: %w", unit, ctx.Err())
	}
	values, err := connection.GetAllPropertiesContext(ctx, unit)
	if err != nil {
		return "", fmt.Errorf("inspect delegated scope %s: %w", unit, err)
	}
	delegated, ok := values["Delegate"].(bool)
	if !ok || !delegated {
		return "", fmt.Errorf("scope %s did not acquire cgroup delegation", unit)
	}
	if runtime, ok := values["RuntimeMaxUSec"].(uint64); !ok || runtime != limits.RuntimeUSec {
		return "", fmt.Errorf("scope %s did not acquire runtime limit of %d µs", unit, limits.RuntimeUSec)
	}
	if stop, ok := values["TimeoutStopUSec"].(uint64); !ok || stop != limits.StopUSec {
		return "", fmt.Errorf("scope %s did not acquire stop timeout of %d µs", unit, limits.StopUSec)
	}
	parent, ok := values["ControlGroup"].(string)
	if !ok || parent == "" || !strings.HasPrefix(parent, "/") || filepath.Clean(parent) != parent {
		return "", fmt.Errorf("scope %s returned invalid ControlGroup", unit)
	}
	matches, err := selfCgroupMatches(parent)
	if err != nil {
		return "", fmt.Errorf("verify delegated scope %s membership: %w", unit, err)
	}
	if !matches {
		return "", fmt.Errorf("supervisor did not enter delegated scope %s", unit)
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("delegated scope %s setup canceled: %w", unit, err)
	}
	if memoryMax != 0 {
		if err := prepareMemoryScope(ctx, parent); err != nil {
			return "", err
		}
	}
	return parent + "/" + commandLeaf, nil
}

// roundedScopeUSec rounds up to the manager's microsecond resolution.
//
// Example: an optional zero memory wait adds no time to the scope limit.
func roundedScopeUSec(duration time.Duration) uint64 {
	if duration == 0 {
		return 0
	}
	return uint64((duration-1)/time.Microsecond + 1)
}

// acquireCommandCgroup creates and opens the command leaf within a prepared scope.
//
// Example: a refused cap leaves the guard's scope available for a retry.
func acquireCommandCgroup(
	ctx context.Context,
	relative string,
	origin string,
	memoryMax MemoryBytes,
) (*commandCgroup, error) {
	path := filepath.Join(cgroupRoot, relative)
	switch {
	case memoryMax != 0:
		if err := createClaimedCommandCgroup(ctx, path, origin, memoryMax); err != nil {
			return nil, err
		}
	default:
		if err := createVisibleCgroup(ctx, cgroupRoot, path); err != nil {
			return nil, err
		}
	}
	directory, err := os.Open(path)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open command cgroup: %w", err), os.Remove(path))
	}
	events, err := os.Open(filepath.Join(path, "cgroup.events"))
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open command cgroup events: %w", err), directory.Close(), os.Remove(path))
	}
	kill, err := os.OpenFile(filepath.Join(path, "cgroup.kill"), os.O_WRONLY, 0)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open command cgroup kill control: %w", err), events.Close(), directory.Close(), os.Remove(path))
	}
	return &commandCgroup{Directory: directory, Events: events, Kill: kill, Path: path, Relative: relative}, nil
}

// ownedCommandScopeName formats the stable name for one delegated scope.
//
// Example: PID 123 at 456 nanoseconds gives owned-command-123-456.scope.
func ownedCommandScopeName(
	pid int,
	nanos int64,
) string {
	return fmt.Sprintf("%s%d-%d%s", ownedCommandScopePrefix, pid, nanos, ownedCommandScopeSuffix)
}

// isOwnedCommandScope recognizes the stable name used to find old launchers' claims.
//
// Example: another application scope's command directory is not a claim.
func isOwnedCommandScope(name string) bool {
	return strings.HasPrefix(name, ownedCommandScopePrefix) && strings.HasSuffix(name, ownedCommandScopeSuffix)
}

// makeOwnedCommandCgroup creates a fresh leaf readable by other admissions.
// The caller must hold the admission lock through mkdir and chmod.
//
// Example: a private umask cannot conceal an owned command's memory claim.
func makeOwnedCommandCgroup(path string) error {
	if err := os.Mkdir(path, ownedCommandCgroupMode); err != nil {
		return fmt.Errorf("create exclusive cgroup %s: %w", path, err)
	}
	if err := os.Chmod(path, ownedCommandCgroupMode); err != nil {
		return errors.Join(fmt.Errorf("set cgroup %s admissions visibility: %w", path, err), os.Remove(path))
	}
	return nil
}

// userManagerBusAddress returns the configured or standard user manager bus address.
//
// Example: without an override the address uses the caller's runtime directory.
func userManagerBusAddress() string {
	address := os.Getenv("DBUS_SESSION_BUS_ADDRESS")
	if address == "" {
		return "unix:path=" + dbus.EscapeBusAddressValue(fmt.Sprintf("/run/user/%d/bus", os.Getuid()))
	}
	return address
}

// guardCgroup identifies the sibling guard below a delegated scope.
//
// Example: a scope named /example contains /example/guard.
func guardCgroup(parent string) string {
	return parent + "/" + memoryGuardLeaf
}

// prepareMemoryScope moves the guard to a sibling before enabling the memory controller.
//
// Example: a populated scope cannot enable a domain controller until its guard moves.
func prepareMemoryScope(
	ctx context.Context,
	parent string,
) error {
	scope := filepath.Join(cgroupRoot, parent)
	controllers, err := os.ReadFile(filepath.Join(scope, cgroupControllersFile))
	if err != nil {
		return fmt.Errorf("read available cgroup controllers: %w", err)
	}
	if !hasMemoryController(controllers) {
		return errors.New("memory controller unavailable")
	}
	guard := filepath.Join(scope, memoryGuardLeaf)
	if err := createVisibleCgroup(ctx, cgroupRoot, guard); err != nil {
		return fmt.Errorf("create guard cgroup: %w", err)
	}
	if err := unix.Setxattr(guard, oomdOmitXattr, []byte(oomdOmitValue), 0); err != nil {
		return fmt.Errorf("exclude guard from oomd selection: %w", err)
	}
	if err := os.WriteFile(filepath.Join(guard, cgroupProcsFile), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
		return fmt.Errorf("move guard into sibling cgroup: %w", err)
	}
	matches, err := selfCgroupMatches(guardCgroup(parent))
	if err != nil {
		return fmt.Errorf("read guard cgroup membership: %w", err)
	}
	if !matches {
		return errors.New("guard did not enter sibling cgroup")
	}
	if err := os.WriteFile(filepath.Join(scope, cgroupSubtreeControlFile), []byte(enableMemoryController), 0600); err != nil {
		return fmt.Errorf("enable memory controller: %w", err)
	}
	enabled, err := os.ReadFile(filepath.Join(scope, cgroupSubtreeControlFile))
	if err != nil {
		return fmt.Errorf("read enabled cgroup controllers: %w", err)
	}
	if !hasMemoryController(enabled) {
		return errors.New("memory controller was not enabled")
	}
	return nil
}

// hasMemoryController reports whether a kernel controller list includes memory.
//
// Example: a delegated scope can enable memory only when it is available.
func hasMemoryController(data []byte) bool {
	for _, controller := range strings.Fields(string(data)) {
		if controller == memoryController {
			return true
		}
	}
	return false
}

// memoryControl describes an expected command cgroup control value.
//
// Example: swap is disabled before a capped workload starts.
type memoryControl struct {
	Name  string
	Value string
}

// commandMemoryControls returns the mandatory workload limits.
//
// Example: the aggregate limit is rounded down to a whole page.
func commandMemoryControls(limit MemoryBytes) [3]memoryControl {
	return [3]memoryControl{
		{memorySwapMaxFile, strconv.Itoa(commandSwapMax)},
		{memoryOOMGroupFile, strconv.Itoa(commandOOMGroup)},
		{memoryMaxFile, strconv.FormatUint(uint64(limit.pageFloor()), 10)},
	}
}

// configureCommandMemory installs and checks all mandatory workload controls before launch.
//
// Example: unavailable swap control refuses the workload rather than allowing uncapped swap.
func configureCommandMemory(
	path string,
	limit MemoryBytes,
) error {
	for _, control := range commandMemoryControls(limit) {
		name := filepath.Join(path, control.Name)
		if err := os.WriteFile(name, []byte(control.Value), 0600); err != nil {
			return fmt.Errorf("write %s: %w", control.Name, err)
		}
		if err := verifyMemoryControl(path, control); err != nil {
			return err
		}
	}
	for _, name := range []string{memoryPeakFile, memoryEventsFile} {
		if _, err := os.ReadFile(filepath.Join(path, name)); err != nil {
			return fmt.Errorf("%s unavailable before launch (requires Linux 5.19+ for memory.peak): %w", name, err)
		}
	}
	return nil
}

// verifyMemoryControl checks that a workload control retains its required value.
//
// Example: a changed memory limit fails closed before launch or receipt.
func verifyMemoryControl(
	path string,
	control memoryControl,
) error {
	data, err := os.ReadFile(filepath.Join(path, control.Name))
	if err != nil {
		return fmt.Errorf("read memory control %s: %w", control.Name, err)
	}
	actual := strings.TrimSpace(string(data))
	if actual != control.Value {
		return fmt.Errorf("memory control %s changed to %q, expected %q", control.Name, actual, control.Value)
	}
	return nil
}

// readMemoryReceipt collects final kernel counters before the command group is removed.
//
// Example: memory.events records whether the kernel killed a workload at its cap.
func readMemoryReceipt(
	group *commandCgroup,
	limit MemoryBytes,
) (*MemoryReceipt, error) {
	for _, control := range commandMemoryControls(limit) {
		if err := verifyMemoryControl(group.Path, control); err != nil {
			return nil, err
		}
	}
	peakData, err := os.ReadFile(filepath.Join(group.Path, memoryPeakFile))
	if err != nil {
		return nil, fmt.Errorf("read memory peak: %w", err)
	}
	peak, err := strconv.ParseUint(strings.TrimSpace(string(peakData)), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("parse memory peak: %w", err)
	}
	data, err := os.ReadFile(filepath.Join(group.Path, memoryEventsFile))
	if err != nil {
		return nil, fmt.Errorf("read memory events: %w", err)
	}
	events := make(map[string]uint64)
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("invalid memory event %q", line)
		}
		value, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse memory event %q: %w", line, err)
		}
		if _, exists := events[fields[0]]; exists {
			return nil, fmt.Errorf("duplicate memory event %q", fields[0])
		}
		events[fields[0]] = value
	}
	return &MemoryReceipt{
		RequestedMax: limit,
		EffectiveMax: limit.pageFloor(),
		SwapMax:      commandSwapMax,
		OOMGroup:     commandOOMGroup == 1,
		GuardCgroup:  guardCgroup(filepath.Dir(group.Relative)),
		Peak:         MemoryBytes(peak),
		Events:       events,
	}, nil
}

// Populated reads the kernel's subtree population independently of native zombie reaping.
//
// Example: populated zero still requires the sole reaper to report actual ECHILD.
func (c *commandCgroup) Populated() (bool, error) {
	data := make([]byte, 4096)
	count, err := c.Events.ReadAt(data, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("read command cgroup events: %w", err)
	}
	return parseCgroupPopulation(data[:count])
}

// cgroupWatch converts kernel population notifications into coalesced driver wakeups.
// Its private eventfd permits shutdown before any descriptor is closed.
//
// Example: subtree emptiness wakes the driver without a periodic observation timer.
type cgroupWatch struct {
	Group   *commandCgroup
	StopFD  int
	RootFD  int
	Updates chan error
	Done    chan struct{}
	Error   error
}

// newCgroupWatch allocates one interruptible watcher before command creation.
//
// Example: eventfd exhaustion rejects setup while there is no command to retire.
func newCgroupWatch(
	group *commandCgroup,
	rootFD int,
) (*cgroupWatch, error) {
	fd, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		return nil, fmt.Errorf("create cgroup watcher stop event: %w", err)
	}
	return &cgroupWatch{Group: group, StopFD: fd, RootFD: rootFD, Updates: make(chan error, 1), Done: make(chan struct{})}, nil
}

// Run waits for population changes or its private stop event and owns no native waits.
//
// Example: rapid changes coalesce because the driver rereads current state.
func (w *cgroupWatch) Run(ctx context.Context) {
	defer close(w.Done)
	rootFD := w.RootFD
	for {
		fds := []unix.PollFd{{Fd: int32(w.Group.Events.Fd()), Events: unix.POLLPRI | unix.POLLERR}, {Fd: int32(w.StopFD), Events: unix.POLLIN}, {Fd: int32(rootFD), Events: unix.POLLIN}}
		_, err := unix.Poll(fds, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err == nil && fds[1].Revents&unix.POLLIN != 0 {
			return
		}
		if err == nil && fds[0].Revents & ^int16(unix.POLLPRI|unix.POLLERR) != 0 {
			err = fmt.Errorf("unexpected cgroup event readiness %#x", fds[0].Revents)
		}
		if err == nil && fds[2].Revents != 0 {
			_, err = classifyReadiness(fds[2].Revents)
			rootFD = -1
		}
		if err == nil && fds[0].Revents != 0 {
			_, err = w.Group.Populated()
		}
		// The joined result preserves terminal failure even when a wake is already queued.
		w.Error = err
		select {
		case w.Updates <- err:
		default:
		}
		if err != nil {
			return
		}
	}
}

// Stop wakes and joins the watcher before releasing its private descriptor.
//
// Example: group descriptor closure cannot race a watcher polling a reused fd number.
//
// TODO: Replace this separate eventfd with the claim watch's close-signaled pipe, preserving join-before-close and stop error reporting.
func (w *cgroupWatch) Stop() error {
	if err := signalStopEvent(w.StopFD); err != nil {
		return fmt.Errorf("stop command cgroup watcher: %w", err)
	}
	<-w.Done
	return errors.Join(w.Error, unix.Close(w.StopFD))
}

// signalStopEvent wakes a watcher through its private eventfd.
//
// Example: EINTR retries the eventfd write before reporting a shutdown failure.
func signalStopEvent(fd int) error {
	var value [8]byte
	binary.NativeEndian.PutUint64(value[:], 1)
	for {
		count, err := unix.Write(fd, value[:])
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case err != nil:
			return err
		case count != len(value):
			return fmt.Errorf("short stop event write: %d", count)
		default:
			return nil
		}
	}
}

// parseCgroupPopulation requires one explicit kernel population observation.
//
// Example: a missing or duplicated populated field cannot establish an empty subtree.
func parseCgroupPopulation(data []byte) (bool, error) {
	found, populated := false, false
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "populated" {
			continue
		}
		if found || len(fields) != 2 || (fields[1] != "0" && fields[1] != "1") {
			return false, fmt.Errorf("invalid cgroup populated field %q", line)
		}
		found, populated = true, fields[1] == "1"
	}
	if !found {
		return false, errors.New("cgroup events has no populated field")
	}
	return populated, nil
}

// signalCgroupMember binds an observed member before a graceful lifetime-targeted TERM.
// Fresh anchored membership supplies ownership instead of numeric ancestry or process groups.
//
// Example: a reused member PID that now belongs to another cgroup receives no signal.
func (g *guard) signalCgroupMember(
	c *commandCgroup,
	pid int,
) {
	kernel := linuxKernel{}
	directory, err := kernel.OpenDirectory(pid)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ESRCH) {
		return
	}
	if err != nil {
		g.fail("open command member proc directory", fmt.Errorf("PID %d: %w", pid, err))
		return
	}
	defer g.closeSlot(&directory, "close command member directory")
	before := kernel.ReadStat(directory, pid)
	g.metadataErrors(before)
	if errors.Is(before.InspectionError, unix.ENOENT) || errors.Is(before.InspectionError, unix.ESRCH) {
		return
	}
	if before.InspectionError != nil {
		g.fail("read command member before pidfd", before.InspectionError)
		return
	}
	fd, err := kernel.OpenPIDFD(pid)
	if errors.Is(err, unix.ESRCH) {
		return
	}
	if err != nil {
		g.fail("open command member pidfd", fmt.Errorf("PID %d: %w", pid, err))
		return
	}
	defer g.closeSlot(&fd, "close command member pidfd")
	after := kernel.ReadStat(directory, pid)
	g.metadataErrors(after)
	if errors.Is(after.InspectionError, unix.ENOENT) || errors.Is(after.InspectionError, unix.ESRCH) {
		return
	}
	if after.InspectionError != nil {
		g.fail("read command member after pidfd", after.InspectionError)
		return
	}
	if before.Stat.ProcessIdentity != after.Stat.ProcessIdentity {
		g.fail("command member lifetime changed", fmt.Errorf("PID %d changed in anchored acquisition", pid))
		return
	}
	membershipFD, err := unix.Openat(directory, "cgroup", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ESRCH) {
		return
	}
	if err != nil {
		g.fail("open anchored command membership", fmt.Errorf("PID %d: %w", pid, err))
		return
	}
	membershipFile := os.NewFile(uintptr(membershipFD), "anchored-command-membership")
	data, readErr := io.ReadAll(membershipFile)
	closeErr := membershipFile.Close()
	if closeErr != nil {
		g.fail("close anchored command membership", closeErr)
	}
	if errors.Is(readErr, unix.ENOENT) || errors.Is(readErr, unix.ESRCH) {
		return
	}
	if readErr != nil {
		g.fail("read anchored command membership", readErr)
		return
	}
	membership := strings.TrimSpace(string(data))
	if membership != cgroupV2Prefix+c.Relative && !strings.HasPrefix(membership, cgroupV2Prefix+c.Relative+"/") {
		return
	}
	err = kernel.Send(fd, syscall.SIGTERM)
	if errors.Is(err, unix.ESRCH) {
		return
	}
	g.record(after.Stat.ProcessIdentity, "terminated", err)
}

// commandDrain distinguishes actual ECHILD from live children and a bounded batch yield.
//
// Example: a full batch is drained again after servicing the shared retirement clock.
type commandDrain int

// Native drain results retain incomplete work without turning it into settlement.
//
// Example: a zero-PID wait remains commandChildrenRunning.
const (
	commandChildrenRunning commandDrain = iota
	commandDrainYield
	commandChildrenAbsent
)

// drainCgroupCommand drains native children and clears and checks any reaped custodian.
// The dedicated exact-child wait during settlement runs on the same guard goroutine.
//
// Example: SIGCHLD wakes this drain; it never leaves a concurrent Wait4 outstanding.
func (g *guard) drainCgroupCommand(
	rootPID int,
	custodian *crashCustodian,
) commandDrain {
	for count := 0; count < drainBudget; count++ {
		g.consumeNotices()
		result := g.kernel.Wait()
		pid, status, err := result.PID, result.Status, result.Error
		switch {
		case errors.Is(err, unix.ECHILD):
			return commandChildrenAbsent
		case errors.Is(err, unix.EINTR):
			return commandDrainYield
		case err != nil:
			g.fail("native command wait", err)
			return commandChildrenRunning
		case pid == 0:
			return commandChildrenRunning
		case pid < 0:
			g.fail("native command wait", errors.New("negative PID without native error"))
			return commandChildrenRunning
		}
		if custodian != nil && pid == custodian.PID && (status.Exited() || status.Signaled()) {
			if err := custodian.reaped(status); err != nil {
				g.fail("crash custodian exited unexpectedly", err)
			}
		}
		if g.rootUnreaped && pid == rootPID && (status.Exited() || status.Signaled()) {
			g.rootDone, g.rootUnreaped = true, false
			g.receipt.CommandExit = status.ExitStatus()
			if status.Signaled() {
				g.receipt.CommandExit = 128 + int(status.Signal())
			}
			g.beginRetirement("command exited")
		}
		if g.boundary() {
			return commandDrainYield
		}
	}
	return commandDrainYield
}

// settleCgroupCommand releases the custodian only after root exit and subtree emptiness.
// Custodian scheduling does not consume workload grace. Only native ECHILD proves settlement.
//
// Example: a short grace cannot turn an already completed workload into an unsettled command.
func (g *guard) settleCgroupCommand(
	group *commandCgroup,
	custodian *crashCustodian,
	drained commandDrain,
	rootPID int,
) commandDrain {
	if !g.rootDone || drained != commandChildrenAbsent && !custodian.armed() {
		return drained
	}
	populated, err := group.Populated()
	if err != nil {
		g.fail("verify command cgroup settlement", err)
		return drained
	}
	if populated {
		return drained
	}
	if drained != commandChildrenAbsent {
		if err := custodian.release(custodianReleaseBudget); err != nil {
			g.fail("release crash custody", err)
		}
		drained = g.drainCgroupCommand(rootPID, custodian)
	}
	g.receipt.HostChildrenSettled = drained == commandChildrenAbsent
	return drained
}

// commandScopeLimits holds manager deadlines at D-Bus microsecond resolution.
//
// Example: acquisition applies and reads back both values unchanged.
type commandScopeLimits struct {
	RuntimeUSec uint64
	StopUSec    uint64
}

// scopeLimits covers two setup phases, one absolute queue wait, workload runtime,
// and the guard's two grace intervals plus slack for final custody settlement.
// An explicit manager stop starts at TERM, so it only needs the post-TERM budget.
//
// Example: an operator stopping the scope gives a live guard time to write its receipt.
func scopeLimits(
	memoryWait time.Duration,
	deadline time.Duration,
	grace time.Duration,
) commandScopeLimits {
	// Sum in microseconds so valid CLI durations cannot overflow time.Duration.
	stop := 2*roundedScopeUSec(grace) + roundedScopeUSec(scopeRuntimeSlack)
	return commandScopeLimits{
		RuntimeUSec: roundedScopeUSec(2*cgroupSetupTimeout) + roundedScopeUSec(memoryWait) + roundedScopeUSec(deadline) + stop,
		StopUSec:    stop,
	}
}

// startCommandSetupBudget bounds one uninterrupted setup phase.
// The caller cancels it before waiting and when setup finishes or fails.
//
// Example: each post-wait admission gets a fresh budget without extending command runtime.
func startCommandSetupBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, cgroupSetupTimeout)
}

// memoryClaimWaitError keeps refusal only for an uninterrupted queue expiry.
//
// Example: an exhausted inotify watch limit is a guard error, not a capacity refusal.
func memoryClaimWaitError(
	refusal *memoryAdmissionRefusal,
	waitErr error,
	interrupted bool,
) error {
	switch {
	case interrupted:
		return waitErr
	case errors.Is(waitErr, context.DeadlineExceeded):
		return errors.Join(refusal, fmt.Errorf("memory admission wait on %d claims: %w", len(refusal.WaitClaims), waitErr))
	default:
		return fmt.Errorf("memory admission wait on %d claims: %w", len(refusal.WaitClaims), waitErr)
	}
}

// acquireQueuedCommandCgroup releases the queue timer before handing setup back to launch.
//
// Example: a wake grants a fresh setup budget, not a new queue deadline.
func acquireQueuedCommandCgroup(
	setupNotices context.Context,
	ctx context.Context,
	cancel context.CancelFunc,
	relative string,
	origin string,
	memoryMax MemoryBytes,
	memoryWait time.Duration,
) (*commandCgroup, context.Context, context.CancelFunc, error) {
	var queueCtx context.Context
	for {
		group, err := acquireCommandCgroup(ctx, relative, origin, memoryMax)
		var refusal *memoryAdmissionRefusal
		if memoryWait == 0 || !errors.As(err, &refusal) || len(refusal.WaitClaims) == 0 || ctx.Err() != nil {
			return group, ctx, cancel, err
		}
		if queueCtx == nil {
			var stopQueue context.CancelFunc
			queueCtx, stopQueue = context.WithTimeout(setupNotices, memoryWait)
			defer stopQueue()
		}
		cancel()
		if waitErr := waitForMemoryClaims(queueCtx, refusal.WaitClaims); waitErr != nil {
			return nil, ctx, cancel, memoryClaimWaitError(refusal, waitErr, setupNotices.Err() != nil)
		}
		ctx, cancel = startCommandSetupBudget(setupNotices)
	}
}

// runCgroupCommand uses inherited kernel membership and native exit events for launch mode.
// Setup failures happen before command creation and enter the ordinary 125 receipt path.
//
// Example: an idle command waits for native exit, a notice or the command deadline.
func (g *guard) runCgroupCommand(
	args []string,
	memoryMax MemoryBytes,
	memoryWait time.Duration,
) {
	commandEnvironment := os.Environ()
	g.receipt.Backend = "cgroup-v2"
	g.receipt.FamilyCoverage = "inherited command cgroup plus native child reaping"
	setupNotices, stopSetupNotices := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer stopSetupNotices()
	ctx, cancel := startCommandSetupBudget(setupNotices)
	defer
	// A queued retry replaces the current setup budget.
	//
	// Example: extending setup for a retry never changes the runtime budget.
	func() { cancel() }()
	if !g.prepareKernel() {
		return
	}
	if err := ctx.Err(); err != nil {
		g.fail("native setup canceled", err)
		return
	}
	runtimeBudget := g.expires.Sub(g.started)
	var origin, relative string
	var err error
	if memoryWait > 0 {
		origin, err = selfCgroupPath()
		if err == nil {
			origin = filepath.Join(cgroupRoot, origin)
		}
	}
	if err == nil {
		relative, err = prepareCommandScope(ctx, memoryMax, scopeLimits(memoryWait, runtimeBudget, g.grace))
	}
	var group *commandCgroup
	if err == nil {
		group, ctx, cancel, err = acquireQueuedCommandCgroup(setupNotices, ctx, cancel, relative, origin, memoryMax, memoryWait)
	}
	g.consumeNotices()
	if setupNotices.Err() != nil {
		g.interrupted = true
		g.beginRetirement("signal: setup interrupted")
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("setup budget %s expired: %w", cgroupSetupTimeout, errors.Join(err, ctx.Err()))
		}
		var refusal *memoryAdmissionRefusal
		if errors.As(err, &refusal) {
			g.beginRetirement(errMemoryCapacity.Error())
		}
		g.fail("acquire command cgroup", err)
		return
	}
	g.receipt.Cgroup = group.Relative
	// Group removal follows all command retirement and native settlement work.
	//
	// Example: failed removal remains a guard failure instead of hiding residual ownership.
	defer func() {
		if err := group.Close(); err != nil {
			g.fail("close command cgroup", err)
		}
	}()
	if memoryMax != 0 {
		defer
		// Capture counters before the deferred command cgroup removal.
		//
		// Example: an OOM-killed workload still produces its final event counts.
		func() {
			if g.receipt.CommandPID == 0 {
				return
			}
			var err error
			g.receipt.Memory, err = readMemoryReceipt(group, memoryMax)
			if err != nil {
				g.fail("read command memory receipt", err)
			}
		}()
	}
	watch, err := newCgroupWatch(group, -1)
	if err != nil {
		g.fail("prepare command cgroup watcher", err)
		return
	}
	fd := -1
	defer g.closeSlot(&fd, "close root pidfd")
	watchStarted := false
	// Join before group descriptors are released by the earlier defer.
	//
	// Example: prelaunch interruption still consumes the watcher's stop descriptor.
	defer func() {
		var err error
		if watchStarted {
			err = watch.Stop()
		} else {
			err = unix.Close(watch.StopFD)
		}
		if err != nil {
			g.fail("close command cgroup watcher", err)
		}
	}()
	g.consumeNotices()
	if g.interrupted {
		return
	}
	if err := ctx.Err(); err != nil {
		g.fail("command cgroup setup canceled", err)
		return
	}
	path, err := exec.LookPath(args[0])
	if err != nil {
		g.fail("start failed", err)
		return
	}
	childNotices := make(chan os.Signal, 1)
	signal.Notify(childNotices, syscall.SIGCHLD)
	defer signal.Stop(childNotices)
	g.consumeNotices()
	if g.interrupted {
		return
	}
	if err := ctx.Err(); err != nil {
		g.fail("command launch setup canceled", err)
		return
	}
	custodian, err := startCrashCustodian(ctx, group.Kill)
	if custodian != nil {
		defer g.closeSlot(&custodian.PIDFD, "close crash custodian pidfd")
		defer
		// Once published, closing the socket alone preserves custody on unsettled retirement.
		//
		// Example: a failed ForkExec has no workload and takes the exact-child abort path.
		func() {
			if g.receipt.CommandPID == 0 {
				if err := custodian.release(g.grace); err != nil {
					g.fail("abort crash custody", err)
				}
			}
			if err := custodian.Control.Close(); err != nil {
				g.fail("close crash custody socket", err)
			}
		}()
	}
	if err != nil {
		g.fail("arm crash custody", err)
		return
	}
	g.consumeNotices()
	if g.interrupted {
		return
	}
	if err := ctx.Err(); err != nil {
		g.fail("command launch setup canceled", err)
		return
	}
	if err := custodian.verifyRunning(); err != nil {
		g.fail("verify crash custody before launch", err)
		return
	}
	pid, err := syscall.ForkExec(path, args, &syscall.ProcAttr{Env: commandEnvironment, Files: []uintptr{os.Stdin.Fd(), os.Stdout.Fd(), os.Stderr.Fd()}, Sys: &syscall.SysProcAttr{PidFD: &fd, UseCgroupFD: true, CgroupFD: int(group.Directory.Fd())}})
	if err != nil {
		g.fail("start failed in command cgroup", err)
		return
	}
	cancel()
	stopSetupNotices()
	commandStarted := g.clock.Now()
	g.expires = commandStarted.Add(runtimeBudget)
	g.receipt.CommandPID = pid
	g.receipt.CommandStarted = commandStarted.UTC()
	g.rootUnreaped = true
	root := ProcessIdentity{PID: pid}
	stat, metadataErr := readProcess(pid)
	switch {
	case metadataErr == nil:
		root = stat.ProcessIdentity
	case errors.Is(metadataErr, unix.ENOENT), errors.Is(metadataErr, unix.ESRCH):
	default:
		g.fail("root metadata unavailable", metadataErr)
	}
	g.record(root, "started", nil)
	if fd < 0 {
		g.fail("root pidfd unavailable", errors.New("successful cgroup launch returned no pidfd"))
	}
	watch.RootFD, watchStarted = fd, true
	observability.Go(context.Background(), watch.Run)
	timer := time.NewTimer(max(time.Until(g.expires), 0))
	defer timer.Stop()
	terminated, killed, reaped := false, false, false
	for {
		g.boundary()
		if !g.retirement.IsZero() && !terminated {
			term := cgroupTERM{Guard: g, Group: group}
			_, err := group.visitMembers(term, term)
			if err != nil {
				g.fail("discover command cgroup for TERM", err)
			}
			terminated = true
			g.appliedStage = retirementTERM
			timer.Reset(max(time.Until(g.retirement.Add(g.grace)), 0))
		}
		if g.stage() >= retirementKILL && !killed {
			g.killCommandCgroup(group)
			killed = true
			g.appliedStage = retirementKILL
			timer.Reset(max(time.Until(g.retirement.Add(2*g.grace)), 0))
		}
		drained := g.settleCgroupCommand(group, custodian, g.drainCgroupCommand(pid, custodian), pid)
		if g.receipt.HostChildrenSettled {
			return
		}
		reaped = drained == commandChildrenAbsent
		if g.stage() >= retirementFinal {
			members, err := group.inspectMembers(cgroupTraversalBudget)
			if err != nil {
				g.fail("inspect unsettled command members", err)
			}
			for _, member := range members {
				g.receipt.Survivors = append(g.receipt.Survivors, ProcessIdentity{PID: member})
			}
			if !g.rootDone && len(members) == 0 {
				g.receipt.Survivors = append(g.receipt.Survivors, root)
			}
			g.fail("host children unsettled", fmt.Errorf("cgroup retirement incomplete: root=%t native-ECHILD=%t", g.rootDone, reaped))
			return
		}
		if drained == commandDrainYield {
			continue
		}
		select {
		case <-childNotices:
		case err := <-watch.Updates:
			if err != nil {
				g.fail("watch command cgroup population", err)
			}
		case notice := <-g.notices:
			if notice != nil {
				g.interrupted = true
				g.beginRetirement("signal: " + notice.String())
			}
		case <-timer.C:
		}
	}
}

// killCommandCgroup applies and records the lifecycle owner's private subtree KILL.
//
// Example: ordinary TERM cutoff returns directly to this already-due bulk operation.
func (g *guard) killCommandCgroup(group *commandCgroup) {
	g.record(ProcessIdentity{}, "cgroup killed", writeCgroupKill(int(group.Kill.Fd())))
}

// cgroupTraversalResult distinguishes a complete traversal from ordinary lifecycle cutoff.
//
// Example: KILL due stops TERM discovery without producing an inspection error.
type cgroupTraversalResult int

const (
	// cgroupTraversalComplete means every available entry was inspected.
	//
	// Example: no cutoff was requested by the lifecycle or work allowance.
	cgroupTraversalComplete cgroupTraversalResult = iota
	// cgroupTraversalCutoff means the traversal yielded before further discovery.
	//
	// Example: due KILL now takes priority over remaining TERM candidates.
	cgroupTraversalCutoff
)

// visitMembers visits weak PID hints only while steps permits another bounded step.
// The allowance is checked before I/O, entries, parsing and synchronous candidates.
//
// Example: a TERM visitor stops discovering immediately when KILL becomes due.
func (c *commandCgroup) visitMembers(
	steps cgroupTraversalSteps,
	visitor cgroupMemberVisitor,
) (cgroupTraversalResult, error) {
	scan := cgroupMemberScan{Seen: make(map[int]bool), Visitor: visitor}
	result, err := c.walkGroups(c.Path, steps, &scan, false)
	if err != nil {
		return result, fmt.Errorf("read command cgroup subtree members: %w", err)
	}
	return result, nil
}

// cgroupTraversalSteps grants another bounded private-subtree operation.
//
// Example: TERM uses the lifecycle clock; final inspection uses a finite allowance.
type cgroupTraversalSteps interface {
	// take permits the next operation and accounts for its work.
	//
	// Example: false yields before opening another subgroup.
	take() bool
}

// cgroupMemberVisitor consumes distinct weak member hints synchronously.
//
// Example: TERM revalidates lifetime authority; final inspection records survivor hints.
type cgroupMemberVisitor interface {
	// visit consumes one weak PID hint after the traversal boundary check.
	//
	// Example: an existing pidfd/stat authority check precedes TERM.
	visit(int)
}

// cgroupMemberScan retains deduplication only for the current bounded traversal.
//
// Example: one member appearing in multiple groups is visited once.
type cgroupMemberScan struct {
	Seen    map[int]bool
	Visitor cgroupMemberVisitor
}

// cgroupTERM checks the shared retirement clock and uses existing anchored signal authority.
//
// Example: it yields immediately when the lifecycle owner must apply bulk KILL.
type cgroupTERM struct {
	Guard *guard
	Group *commandCgroup
}

// take checks notices and the lifecycle before another TERM discovery step.
//
// Example: a grace boundary crossing stops even duplicate membership parsing.
func (t cgroupTERM) take() bool {
	t.Guard.consumeNotices()
	return t.Guard.stage() < retirementKILL
}

// visit applies TERM only through the retained anchored member authority.
//
// Example: numeric membership alone never authorizes a signal.
func (t cgroupTERM) visit(pid int) { t.Guard.signalCgroupMember(t.Group, pid) }

// cgroupSurvivors collects finite final inspection hints, never signal authority.
//
// Example: an exhausted inspection returns its partial list with an explicit error.
type cgroupSurvivors []int

// visit records a distinct member hint after the finite work check.
//
// Example: duplicate membership does not grow the survivor list.
func (s *cgroupSurvivors) visit(pid int) { *s = append(*s, pid) }

// readGroup streams membership while closing its descriptor on every result.
//
// Example: benign descendant disappearance cannot hide a separate close error.
func (c *commandCgroup) readGroup(
	path string,
	steps cgroupTraversalSteps,
	scan *cgroupMemberScan,
) (cgroupTraversalResult, error) {
	if !steps.take() {
		return cgroupTraversalCutoff, nil
	}
	file, err := os.Open(filepath.Join(path, cgroupProcsFile))
	if errors.Is(err, unix.ENOENT) && path != c.Path {
		return cgroupTraversalComplete, nil
	}
	if err != nil {
		return cgroupTraversalComplete, err
	}
	result, readErr := readCgroupMembers(file, steps, scan)
	if errors.Is(readErr, unix.ENOENT) && path != c.Path {
		readErr = nil
	}
	return result, errors.Join(readErr, file.Close())
}

// cgroupTraversalBudget bounds final inspection and removal application work.
// Each directory, entry, read chunk, parsing byte, candidate and removal consumes a step.
//
// Example: duplicate-heavy membership cannot bypass the final reporting budget.
const (
	cgroupTraversalBudget = 65536
	// cgroupDirectoryBatch limits entries materialized by a single directory read.
	//
	// Example: a directory with many control files still yields between small batches.
	cgroupDirectoryBatch = 32
	// cgroupMemberChunk limits bytes materialized by a single membership read.
	//
	// Example: a large worker family never requires reading the whole membership file.
	cgroupMemberChunk = 4096
	// cgroupMemberDigits bounds a decimal PID token before numeric conversion.
	//
	// Example: malformed long tokens cannot cause unbounded token accumulation.
	cgroupMemberDigits = 20
)

// cgroupWork tracks a finite traversal allowance, independent of wall-clock syscall latency.
//
// Example: final reporting and cleanup each receive their own finite allowance.
type cgroupWork struct{ remaining int }

// take permits one more application-controlled step while work remains.
//
// Example: a zero allowance stops before opening another directory.
func (w *cgroupWork) take() bool {
	if w.remaining <= 0 {
		return false
	}
	w.remaining--
	return true
}

// walkGroups streams bounded directory batches, optionally removing groups bottom-up.
// steps guards every operation/entry; scan reads one group's members synchronously.
// Every opened directory closes on completion, cutoff and failure.
//
// Example: a disappearing descendant is benign, but a missing ownership root is an error.
func (c *commandCgroup) walkGroups(
	path string,
	steps cgroupTraversalSteps,
	scan *cgroupMemberScan,
	remove bool,
) (result cgroupTraversalResult, resultErr error) {
	if !steps.take() {
		return cgroupTraversalCutoff, nil
	}
	directory, err := os.Open(path)
	if errors.Is(err, unix.ENOENT) && path != c.Path {
		return cgroupTraversalComplete, nil
	}
	if err != nil {
		return cgroupTraversalComplete, err
	}
	defer
	// Dispose closes this directory even when a descendant fails or yields.
	//
	// Example: KILL cutoff unwinds all opened ancestor handles.
	func() { resultErr = errors.Join(resultErr, directory.Close()) }()
	if scan != nil {
		result, err = c.readGroup(path, steps, scan)
		if err != nil || result == cgroupTraversalCutoff {
			return result, err
		}
	}
	for {
		if !steps.take() {
			return cgroupTraversalCutoff, nil
		}
		entries, readErr := directory.ReadDir(cgroupDirectoryBatch)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			if errors.Is(readErr, unix.ENOENT) && path != c.Path {
				return cgroupTraversalComplete, nil
			}
			return cgroupTraversalComplete, readErr
		}
		for _, entry := range entries {
			if !steps.take() {
				return cgroupTraversalCutoff, nil
			}
			if !entry.IsDir() {
				continue
			}
			result, err = c.walkGroups(filepath.Join(path, entry.Name()), steps, scan, remove)
			if err != nil || result == cgroupTraversalCutoff {
				return result, err
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	if remove {
		if !steps.take() {
			return cgroupTraversalCutoff, nil
		}
		if err := os.Remove(path); err != nil && !(errors.Is(err, unix.ENOENT) && path != c.Path) {
			return cgroupTraversalComplete, fmt.Errorf("remove command cgroup %s: %w", path, err)
		}
	}
	return cgroupTraversalComplete, nil
}

// readCgroupMembers parses bounded chunks and tokens, checking even duplicate candidates.
// visit receives each distinct positive PID synchronously, as a weak hint only.
//
// Example: an invalid token beyond KILL cutoff is never inspected during TERM.
func readCgroupMembers(
	file *os.File,
	steps cgroupTraversalSteps,
	scan *cgroupMemberScan,
) (cgroupTraversalResult, error) {
	var chunk [cgroupMemberChunk]byte
	var token [cgroupMemberDigits]byte
	length := 0
	for {
		if !steps.take() {
			return cgroupTraversalCutoff, nil
		}
		count, readErr := file.Read(chunk[:])
		for index := 0; index <= count; index++ {
			if index == count && !errors.Is(readErr, io.EOF) {
				break
			}
			if !steps.take() {
				return cgroupTraversalCutoff, nil
			}
			value := byte('\n')
			if index < count {
				value = chunk[index]
			}
			if value >= '0' && value <= '9' {
				if length == len(token) {
					return cgroupTraversalComplete, errors.New("command cgroup member token too long")
				}
				token[length] = value
				length++
				continue
			}
			if value != '\n' && value != ' ' && value != '\t' && value != '\r' {
				return cgroupTraversalComplete, fmt.Errorf("invalid command cgroup member byte %q", value)
			}
			if length == 0 {
				continue
			}
			if !steps.take() {
				return cgroupTraversalCutoff, nil
			}
			pid, err := strconv.Atoi(string(token[:length]))
			length = 0
			if err != nil || pid <= 0 {
				return cgroupTraversalComplete, errors.New("invalid command cgroup member PID")
			}
			if !scan.Seen[pid] {
				scan.Seen[pid] = true
				scan.Visitor.visit(pid)
			}
		}
		if errors.Is(readErr, io.EOF) {
			return cgroupTraversalComplete, nil
		}
		if readErr != nil {
			return cgroupTraversalComplete, readErr
		}
	}
}

// inspectMembers reports a finite, potentially partial survivor list with explicit incompleteness.
//
// Example: exhausted duplicate-heavy input cannot be mistaken for exhaustive inspection.
func (c *commandCgroup) inspectMembers(limit int) ([]int, error) {
	var members cgroupSurvivors
	work := cgroupWork{remaining: limit}
	result, err := c.visitMembers(&work, &members)
	if result == cgroupTraversalCutoff {
		err = errors.Join(err, errors.New("work budget exhausted"))
	}
	if err != nil {
		err = fmt.Errorf("command cgroup survivor inspection incomplete: %w", err)
	}
	return members, err
}

// Close closes owned descriptors and finitely removes only this command's empty subgroups.
//
// Example: cleanup exhaustion returns an error even if physical settlement was independently proven.
func (c *commandCgroup) Close() error { return c.closeWithBudget(cgroupTraversalBudget) }

// closeWithBudget applies the cleanup allowance while always disposing owned descriptors.
//
// Example: a cutoff leaves remaining empty groups for service-manager cleanup.
func (c *commandCgroup) closeWithBudget(limit int) error {
	work := cgroupWork{remaining: limit}
	result, err := c.walkGroups(c.Path, &work, nil, true)
	if result == cgroupTraversalCutoff {
		err = errors.Join(err, errors.New("command cgroup cleanup incomplete: work budget exhausted"))
	}
	return errors.Join(err, c.Kill.Close(), c.Events.Close(), c.Directory.Close())
}
