package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	systemddbus "github.com/coreos/go-systemd/v22/dbus"
	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"
)

const (
	// cgroupRoot is where the unified cgroup hierarchy is mounted.
	//
	// Example: /sys/fs/cgroup/user.slice/.../omp-hosted-1-2.scope.
	cgroupRoot = "/sys/fs/cgroup"

	// selfCgroupFile names this process's cgroup membership.
	//
	// Example: "0::/user.slice/user-1000.slice/user@1000.service/app.slice/omp-hosted-1-2.scope".
	selfCgroupFile = "/proc/self/cgroup"

	// cgroupV2Prefix starts the unified membership line.
	//
	// Example: "0::/user.slice".
	cgroupV2Prefix = "0::"

	// scopeUnitPrefix starts the name of a host's delegated scope.
	//
	// Example: omp-hosted-123-456.scope.
	scopeUnitPrefix = "omp-hosted-"

	// scopeSetupBudget bounds acquiring and validating the scope.
	//
	// Example: 5 s for the user manager's answer and the probe.
	scopeSetupBudget = 5 * time.Second

	// leafMode lets only the owner use a leaf.
	//
	// Example: 0o700.
	leafMode = 0o700

	// probeLeaf is the leaf that validates the scope before hosting.
	//
	// Example: <scope>/probe.
	probeLeaf = "probe"
)

// Scope is the host's private delegated cgroup v2 subtree: every generation and every placement attempt runs in
// its own leaf below it, so its whole process family, setsid descendants included, is known, signalable and
// observably settled without process groups.
//
// Example: scope, err := AcquireScope(ctx).
type Scope struct {
	// Path is the scope's absolute directory below cgroupRoot.
	Path string
	// leaves numbers the leaves made, so names never repeat within the scope.
	leaves atomic.Uint64
}

// ScopeUnavailableError is a host without ordinary-user cgroup v2 delegation; the session is passed through
// unhosted.
//
// Example: ScopeUnavailableError{Err: errors.New("connect to the systemd user manager: ...")}.
type ScopeUnavailableError struct {
	Err error
}

// Error names the cause.
//
// Example: "no private cgroup v2 scope: connect to the systemd user manager: ...".
func (e ScopeUnavailableError) Error() string {
	return "no private cgroup v2 scope: " + e.Err.Error()
}

// Unwrap returns the cause.
//
// Example: errors.Is(err, context.DeadlineExceeded).
func (e ScopeUnavailableError) Unwrap() error {
	return e.Err
}

// AcquireScope moves this process into a fresh delegated systemd user scope and validates it: a probe process
// started into its own leaf must run there and the leaf must report itself empty after it exits. Any failure is a
// ScopeUnavailableError.
//
// Example: scope, err := AcquireScope(ctx).
func AcquireScope(ctx context.Context) (*Scope, error) {
	ctx, cancel := context.WithTimeout(ctx, scopeSetupBudget)
	defer cancel()
	scope, err := startScope(ctx)
	if err != nil {
		return nil, ScopeUnavailableError{Err: err}
	}
	if err := scope.probe(ctx); err != nil {
		return nil, ScopeUnavailableError{Err: err}
	}
	return scope, nil
}

// startScope asks the user manager for a delegated scope holding this process and checks the membership.
//
// Example: scope, err := startScope(ctx).
func startScope(ctx context.Context) (*Scope, error) {
	address := os.Getenv("DBUS_SESSION_BUS_ADDRESS")
	if address == "" {
		address = "unix:path=" + dbus.EscapeBusAddressValue(fmt.Sprintf("/run/user/%d/bus", os.Getuid()))
	}
	conn, err := systemddbus.NewConnection(
		// connect uses the explicit address, so bus discovery launches nothing.
		func() (*dbus.Conn, error) { return dbus.Connect(address, dbus.WithContext(ctx)) },
	)
	if err != nil {
		return nil, fmt.Errorf("connect to the systemd user manager: %w", err)
	}
	defer conn.Close()
	unit := fmt.Sprintf("%s%d-%d.scope", scopeUnitPrefix, os.Getpid(), time.Now().UnixNano())
	done := make(chan string, 1)
	props := []systemddbus.Property{
		systemddbus.PropPids(uint32(os.Getpid())),
		{Name: "Delegate", Value: dbus.MakeVariant(true)},
		{Name: "CollectMode", Value: dbus.MakeVariant("inactive-or-failed")},
	}
	if _, err := conn.StartTransientUnitContext(ctx, unit, "fail", props, done); err != nil {
		return nil, fmt.Errorf("create scope %s: %w", unit, err)
	}
	select {
	case result := <-done:
		if result != "done" {
			return nil, fmt.Errorf("scope %s start result: %s", unit, result)
		}
	case <-ctx.Done():
		return nil, fmt.Errorf("wait for scope %s: %w", unit, ctx.Err())
	}
	values, err := conn.GetAllPropertiesContext(ctx, unit)
	if err != nil {
		return nil, fmt.Errorf("inspect scope %s: %w", unit, err)
	}
	if delegated, ok := values["Delegate"].(bool); !ok || !delegated {
		return nil, fmt.Errorf("scope %s is not delegated", unit)
	}
	group, ok := values["ControlGroup"].(string)
	if !ok || !filepath.IsAbs(group) || filepath.Clean(group) != group {
		return nil, fmt.Errorf("scope %s has no valid control group", unit)
	}
	self, err := selfCgroup()
	if err != nil {
		return nil, err
	}
	if self != group {
		return nil, fmt.Errorf("this process is in %s, not in scope %s", self, unit)
	}
	return &Scope{Path: filepath.Join(cgroupRoot, group)}, nil
}

// selfCgroup reads this process's unified cgroup path.
//
// Example: path, err := selfCgroup().
func selfCgroup() (string, error) {
	data, err := os.ReadFile(selfCgroupFile)
	if err != nil {
		return "", err
	}
	path, ok := strings.CutPrefix(strings.TrimSuffix(string(data), "\n"), cgroupV2Prefix)
	if !ok || !filepath.IsAbs(path) || strings.ContainsRune(path, '\n') {
		return "", fmt.Errorf("no unified cgroup membership in %s", selfCgroupFile)
	}
	return path, nil
}

// probe starts a process into a fresh leaf, requires it to see itself in that leaf, and requires the leaf empty
// once it exited and its kill control writable.
//
// Example: err := scope.probe(ctx).
func (s *Scope) probe(ctx context.Context) (_err error) {
	leaf, err := s.Leaf(probeLeaf)
	if err != nil {
		return err
	}
	defer func() { _err = errors.Join(_err, leaf.Close()) }()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "cat /proc/self/cgroup")
	cmd.SysProcAttr = leaf.Attach(&syscall.SysProcAttr{})
	out, err := cmd.Output()
	if err != nil {
		return ScopeProbeError{Leaf: leaf.Path, Err: err}
	}
	want := cgroupV2Prefix + strings.TrimPrefix(leaf.Path, cgroupRoot) + "\n"
	if string(out) != want {
		return ScopeProbeError{Leaf: leaf.Path, RanIn: strings.TrimSpace(string(out))}
	}
	if err := leaf.WaitEmpty(ctx); err != nil {
		return err
	}
	// The kill control must work on this leaf before any family depends on it.
	return leaf.Kill()
}

// Leaf is one owned cgroup below the scope, holding exactly one generation's or placement attempt's family.
//
// Example: leaf, err := scope.Leaf("gen-2").
type Leaf struct {
	Path   string
	dir    *os.File
	events *os.File
}

// LeafError is a leaf that could not be created, read or controlled.
//
// Example: LeafError{Path: "/sys/fs/cgroup/.../gen-2", Step: "create", Err: fs.ErrExist}.
type LeafError struct {
	Path string
	Step string
	Err  error
}

// Error names the leaf, the step and the cause.
//
// Example: "cgroup leaf /sys/fs/cgroup/.../gen-2: create: file exists".
func (e LeafError) Error() string {
	return "cgroup leaf " + e.Path + ": " + e.Step + ": " + e.Err.Error()
}

// Unwrap returns the cause.
//
// Example: errors.Is(err, fs.ErrExist).
func (e LeafError) Unwrap() error {
	return e.Err
}

// Leaf creates and opens a fresh leaf named for its use, numbered so names never repeat in the scope.
//
// Example: leaf, err := scope.Leaf("gen-2") makes <scope>/gen-2.7.
func (s *Scope) Leaf(use string) (*Leaf, error) {
	path := filepath.Join(s.Path, use+"."+strconv.FormatUint(s.leaves.Add(1), 10))
	if err := os.Mkdir(path, leafMode); err != nil {
		return nil, LeafError{Path: path, Step: "create", Err: err}
	}
	dir, err := os.Open(path)
	if err != nil {
		return nil, errors.Join(LeafError{Path: path, Step: "open", Err: err}, os.Remove(path))
	}
	events, err := os.Open(filepath.Join(path, "cgroup.events"))
	if err != nil {
		return nil, errors.Join(LeafError{Path: path, Step: "open events", Err: err}, dir.Close(), os.Remove(path))
	}
	return &Leaf{Path: path, dir: dir, events: events}, nil
}

// Attach makes a process started with attr be born into the leaf, before it runs any code.
//
// Example: cmd.SysProcAttr = leaf.Attach(&syscall.SysProcAttr{Setsid: true}).
func (l *Leaf) Attach(attr *syscall.SysProcAttr) *syscall.SysProcAttr {
	attr.UseCgroupFD = true
	attr.CgroupFD = int(l.dir.Fd())
	return attr
}

// Populated reads whether any process lives in the leaf or below it.
//
// Example: busy, err := leaf.Populated().
func (l *Leaf) Populated() (bool, error) {
	var buf [256]byte
	n, err := l.events.ReadAt(buf[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, LeafError{Path: l.Path, Step: "read events", Err: err}
	}
	populated, err := parsePopulated(buf[:n])
	if err != nil {
		return false, LeafError{Path: l.Path, Step: "read events", Err: err}
	}
	return populated, nil
}

// InvalidEventsError is cgroup.events content without exactly one complete `populated 0` or `populated 1` line.
//
// Example: InvalidEventsError{Field: "populated 2"}.
type InvalidEventsError struct {
	Field string
}

// Error names the offending field.
//
// Example: `invalid cgroup.events populated field "populated 2"`.
func (e InvalidEventsError) Error() string {
	return "invalid cgroup.events populated field " + strconv.Quote(e.Field)
}

// parsePopulated reads the kernel's population flag from complete cgroup.events lines: exactly one `populated`
// field, valued 0 or 1, on a newline-terminated line.
//
// Example: parsePopulated([]byte("populated 1\nfrozen 0\n")) is (true, nil).
func parsePopulated(data []byte) (bool, error) {
	found, populated := false, false
	complete := string(data)
	if !strings.HasSuffix(complete, "\n") {
		return false, InvalidEventsError{Field: complete}
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(complete, "\n"), "\n") {
		name, value, _ := strings.Cut(line, " ")
		if name != "populated" {
			continue
		}
		if found || (value != "0" && value != "1") {
			return false, InvalidEventsError{Field: line}
		}
		found, populated = true, value == "1"
	}
	if !found {
		return false, InvalidEventsError{Field: "populated (missing)"}
	}
	return populated, nil
}

// WaitEmpty waits until the kernel reports no live process in the leaf or below it, woken by cgroup.events
// notifications.
//
// Example: if err := leaf.WaitEmpty(ctx); err != nil { settlement unknown }.
func (l *Leaf) WaitEmpty(ctx context.Context) error {
	for {
		populated, err := l.Populated()
		switch {
		case err != nil:
			return err
		case !populated:
			return nil
		}
		wait := -1
		if deadline, ok := ctx.Deadline(); ok {
			wait = int(max(time.Until(deadline), 0) / time.Millisecond)
		}
		fds := []unix.PollFd{{Fd: int32(l.events.Fd()), Events: unix.POLLPRI}}
		n, err := unix.Poll(fds, wait)
		switch {
		case errors.Is(err, unix.EINTR):
		case err != nil:
			return LeafError{Path: l.Path, Step: "watch events", Err: err}
		case n == 0:
			return LeafError{Path: l.Path, Step: "wait for an empty family", Err: context.DeadlineExceeded}
		}
	}
}

// Kill kills every process in the leaf and below it; it does not wait.
//
// Example: err := leaf.Kill() at the retirement deadline.
func (l *Leaf) Kill() error {
	if err := os.WriteFile(filepath.Join(l.Path, "cgroup.kill"), []byte("1"), 0); err != nil {
		return LeafError{Path: l.Path, Step: "kill", Err: err}
	}
	return nil
}

// Close releases the leaf's descriptors and removes it; removal fails while it is still populated.
//
// Example: defer leaf.Close().
func (l *Leaf) Close() error {
	err := errors.Join(l.events.Close(), l.dir.Close())
	if rmErr := os.Remove(l.Path); rmErr != nil {
		err = errors.Join(err, LeafError{Path: l.Path, Step: "remove", Err: rmErr})
	}
	return err
}

// ScopeProbeError is a leaf whose probe could not start, or ran in another cgroup than the leaf.
//
// Example: ScopeProbeError{Leaf: "/sys/fs/cgroup/.../probe", RanIn: "0::/user.slice"}.
type ScopeProbeError struct {
	Leaf  string
	RanIn string
	Err   error
}

// Error names the leaf and what went wrong.
//
// Example: `the probe ran in "0::/user.slice", not in /sys/fs/cgroup/.../probe`.
func (e ScopeProbeError) Error() string {
	if e.Err != nil {
		return "start a probe in " + e.Leaf + ": " + e.Err.Error()
	}
	return "the probe ran in " + strconv.Quote(e.RanIn) + ", not in " + e.Leaf
}

// Unwrap returns the start failure, if any.
//
// Example: errors.Is(err, exec.ErrNotFound).
func (e ScopeProbeError) Unwrap() error {
	return e.Err
}
