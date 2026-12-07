package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// wrapperBuild is the omp-hosted binary built once for the wrapper tests.
var wrapperBuild struct {
	once sync.Once
	path string
	err  error
}

// wrapperBinary builds omp-hosted once into a temp dir shared by the wrapper tests.
func wrapperBinary(t *testing.T) string {
	t.Helper()
	wrapperBuild.once.Do(func() {
		dir, err := os.MkdirTemp("", "omp-hosted-wrapper-")
		if err != nil {
			wrapperBuild.err = err
			return
		}
		wrapperBuild.path = filepath.Join(dir, "omp-hosted")
		build := exec.Command("go", "build", "-o", wrapperBuild.path, ".")
		// Workspace mode refuses a user-wide -mod=mod, as install.sh does.
		build.Env = append(os.Environ(), "GOFLAGS=")
		if out, err := build.CombinedOutput(); err != nil {
			wrapperBuild.err = errorString(string(out))
		}
	})
	require.NoError(t, wrapperBuild.err)
	return wrapperBuild.path
}

// errorString is a build failure's output as an error.
type errorString string

// Error returns the output.
func (e errorString) Error() string { return string(e) }

// fakeStock is a PATH dir holding a fake stock `omp` that records its argv, one word per line, and exits 0; the
// returned record path holds what it saw. No session-archive is on that PATH.
func fakeStock(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	record := filepath.Join(dir, "argv")
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done > " + record + "\nexit 0\n"
	writeExecutable(t, filepath.Join(dir, "omp"), script)
	return dir, record
}

// runWrapper runs `omp-hosted run args...` with PATH=pathDir (plus the system dirs the fake needs) on a pty when
// tty is set, and returns its combined terminal output once it exits.
func runWrapper(
	t *testing.T,
	pathDir string,
	tty bool,
	args ...string,
) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, wrapperBinary(t), append([]string{"run"}, args...)...)
	cmd.Env = []string{"PATH=" + pathDir + ":/usr/bin:/bin", "HOME=" + t.TempDir(), "XDG_RUNTIME_DIR=" + t.TempDir()}
	if !tty {
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	ptmx, err := pty.Start(cmd)
	require.NoError(t, err)
	defer ptmx.Close()
	var out strings.Builder
	_, _ = io.Copy(&out, ptmx)
	_ = cmd.Wait()
	return out.String()
}

// recordedArgv returns the argv the fake stock recorded, or nil when it never ran.
func recordedArgv(
	t *testing.T,
	record string,
) []string {
	t.Helper()
	data, err := os.ReadFile(record)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	if len(data) == 0 {
		return []string{}
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func TestWrapperFixtureRunsFakeStock(t *testing.T) {
	t.Parallel()
	dir, record := fakeStock(t)
	runWrapper(t, dir, true, "update")
	require.Equal(t, []string{"update"}, recordedArgv(t, record), "a pass-through reaches stock with argv unchanged")
}

// TestMain moves the test binary into a private delegated scope, whose leaves the tests use, runs the package's tests and removes the shared wrapper build.
func TestMain(m *testing.M) {
	scope, err := AcquireScope(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, "omp-hosted tests need user cgroup v2 delegation:", err)
		os.Exit(1)
	}
	testScope = scope
	code := m.Run()
	if wrapperBuild.path != "" {
		_ = os.RemoveAll(filepath.Dir(wrapperBuild.path))
	}
	if f2ArchiverDir != "" {
		_ = os.RemoveAll(f2ArchiverDir)
	}
	os.Exit(code)
}

func TestWrapperPassThroughNeedsNoArchiver(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"update":         {"update"},
		"print mode":     {"-p", "hi there"},
		"excluded start": {"--cwd", "/x", "fix it"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, record := fakeStock(t)
			out := runWrapper(t, dir, true, args...)
			require.Equal(t, args, recordedArgv(t, record), "stock gets the argv unchanged with no archiver on PATH")
			if name == "excluded start" {
				require.Contains(t, out, "running omp unhosted", "an excluded interactive start is reported")
			} else {
				require.NotContains(t, out, "omp-hosted:", "a stock command or mode passes silently")
			}
		})
	}
}

func TestWrapperHostsAnUnknownCommandWordUnchanged(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	record := filepath.Join(dir, "argv")
	stock := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done > " + record + "\nexit 7\n"
	writeExecutable(t, filepath.Join(dir, "omp"), stock)
	store := filepath.Join(dir, "store")
	archive := "#!/bin/sh\necho " + store + "\n"
	writeExecutable(t, filepath.Join(dir, "session-archive"), archive)
	args := []string{"--model", "m", "newcmd", "x"}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, wrapperBinary(t), append([]string{"run"}, args...)...)
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "HOME=" + t.TempDir(), "XDG_RUNTIME_DIR=" + shortDir(t),
		"XDG_STATE_HOME=" + t.TempDir()}
	ptmx, err := pty.Start(cmd)
	require.NoError(t, err)
	defer ptmx.Close()
	var out strings.Builder
	_, _ = io.Copy(&out, ptmx)
	err = cmd.Wait()
	t.Log(out.String())

	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 7, exit.ExitCode(), "the generation's own status is the launcher's, with no restart")
	got := recordedArgv(t, record)
	require.GreaterOrEqual(t, len(got), len(args))
	require.Equal(t, args, got[:len(args)], "the hosted generation gets the user's argv unchanged")
	require.Contains(t, got[len(args):], store, "it runs in the hosted store")
}

// shortDir is a fresh dir under /tmp, short enough for unix socket paths below it.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "oh-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestWrapperPassesAnAlternateAgentRootThroughUnhosted(t *testing.T) {
	t.Parallel()
	dir, record := fakeStock(t)
	calls := filepath.Join(dir, "archive.calls")
	writeExecutable(t, filepath.Join(dir, "session-archive"), "#!/bin/sh\necho called >> "+calls+"\necho /x\n")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, wrapperBinary(t), "run", "fix it")
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "HOME=" + t.TempDir(), "XDG_RUNTIME_DIR=" + t.TempDir(),
		"PI_CODING_AGENT_DIR=" + t.TempDir()}
	ptmx, err := pty.Start(cmd)
	require.NoError(t, err)
	defer ptmx.Close()
	var out strings.Builder
	_, _ = io.Copy(&out, ptmx)
	_ = cmd.Wait()

	assert.Equal(t, []string{"fix it"}, recordedArgv(t, record), "stock gets the argv unchanged")
	assert.Contains(t, out.String(), "running omp unhosted", "the unhosted run is reported, not called bounded")
	assert.NoFileExists(t, calls, "no hosted store is looked up or written")
}
