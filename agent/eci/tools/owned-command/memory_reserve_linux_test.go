package main

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMemoryReserveNoReclaim(t *testing.T) {
	t.Parallel()
	const inner = "/outer/inner"
	const outer = "/outer"
	const peer = inner + "/owned-command-1.scope/command"
	const protected = "/protected"
	const capBytes = 1200
	const reserve = 1
	root := t.TempDir()
	write := func(path, value string) { writeMemorySample(t, root, path, value) }
	write("/proc/meminfo", "MemAvailable: 4 kB\n")
	write("/proc/zoneinfo", "Node 0, zone Normal\n        low 0\n")
	for _, path := range []string{inner, outer} {
		write(path+"/memory.max", "max\n")
		write(path+"/memory.high", "max\n")
		write(path+"/memory.current", "2000\n")
		write(path+"/memory.stat", memoryFixtureStat(0, 1))
	}
	write(inner+"/memory.max", "5000\n")
	write(outer+"/memory.high", "3200\n")
	view := memoryHostView{Source: os.DirFS(root)}
	topology := memoryTopology{Ancestors: []string{inner, outer}}
	check := func(extra MemoryBytes, floor MemoryBytes) error {
		return checkCommandMemory(t.Context(), view, topology, "", floor, memoryDemand{Cap: capBytes, Reserve: extra})
	}
	require.NoError(t, checkCommandMemory(t.Context(), view, topology, "", 0, memoryDemand{Cap: capBytes + reserve}), "stock admits the same demand with credit")
	var refusal *memoryAdmissionRefusal
	require.ErrorAs(t, check(reserve, 0), &refusal)
	require.Equal(t, outer, refusal.Bound.(cgroupMemoryBound).Path)
	require.Empty(t, refusal.WaitClaims)
	write(outer+"/memory.high", "3201\n")
	for _, path := range []string{"/proc/zoneinfo", inner + "/memory.stat", outer + "/memory.stat"} {
		require.NoError(t, os.Remove(filepath.Join(root, path)))
	}
	require.NoError(t, check(reserve, 0), "strict admission needs no reclaim-only input")
	require.ErrorIs(t, check(^MemoryBytes(0), 0), errMemoryCapacity)

	write(outer+"/memory.high", "25000\n")
	write(inner+"/memory.max", "25000\n")
	write("/proc/meminfo", "MemAvailable: 8 kB\n")
	write(protected+"/memory.stat", memoryFixtureStat(0, 1))
	write(peer+"/memory.max", "1000\n")
	write(peer+"/memory.current", "700\n")
	write(peer+"/memory.stat", memoryFixtureStat(1, 0))
	identity, err := view.memoryGroupInfo(peer)
	require.NoError(t, err)
	topology.Claims = []memoryClaim{{Path: peer, Cap: 1000, Identity: identity}}
	topology.Protected = map[memoryBoundID][]string{hostMemoryBoundID: {protected}}
	const floor = 8192 - 4096 - 300 - capBytes - reserve
	require.NoError(t, check(reserve, floor))
	require.ErrorAs(t, check(reserve, floor+1), &refusal)
	require.IsType(t, hostMemoryBound{}, refusal.Bound)
	write(peer+"/memory.current", "699\n")
	require.ErrorIs(t, check(reserve, floor), errMemoryCapacity)
	write(peer+"/memory.current", "700\n")
	write(peer+"/memory.max", "1001\n")
	require.NotErrorIs(t, check(reserve, floor), errMemoryCapacity)
	require.Error(t, check(reserve, floor))
	require.NoError(t, os.RemoveAll(filepath.Join(root, peer)))
	require.ErrorIs(t, check(reserve, floor), errMemoryCapacity, "vanished peers still hold their full discovered cap")
	require.NoError(t, check(reserve, floor-700))
	write(outer+"/memory.high", strconv.Quote("bad"))
	err = check(reserve, floor-700)
	require.Error(t, err)
	require.NotErrorIs(t, err, errMemoryCapacity)
}

func TestMemoryReserveFailsOnMissingLiveProtectedSample(t *testing.T) {
	t.Parallel()
	const path = "/protected"
	root := t.TempDir()
	writeMemorySample(t, root, "/proc/meminfo", "MemAvailable: 4 kB\n")
	writeMemorySample(t, root, path+"/memory.stat", memoryFixtureStat(0, 0))
	topology := memoryTopology{Protected: map[memoryBoundID][]string{hostMemoryBoundID: {path}}}
	view := memoryHostView{Source: os.DirFS(root)}
	check := func() error {
		return checkCommandMemory(t.Context(), view, topology, "", 0, memoryDemand{Cap: 1, Reserve: 1})
	}
	require.NoError(t, check())
	require.NoError(t, os.Remove(filepath.Join(root, path, "memory.stat")))
	require.ErrorIs(t, check(), os.ErrNotExist)
	require.NoError(t, os.Remove(filepath.Join(root, path)))
	require.NoError(t, check(), "a positively vanished protection root does not supply cache")
}

type driftingCeilingFS struct {
	fs.FS
	reads int
}

func (s *driftingCeilingFS) ReadFile(name string) ([]byte, error) {
	if name == "outer/memory.max" {
		s.reads++
		if s.reads > 1 {
			return []byte("100\n"), nil
		}
	}
	return fs.ReadFile(s.FS, name)
}

func TestMemoryReserveRejectsObservedCeilingDrift(t *testing.T) {
	t.Parallel()
	for _, first := range []string{"200\n", "max\n"} {
		t.Run(first, func(t *testing.T) {
			root := t.TempDir()
			writeMemorySample(t, root, "/proc/meminfo", "MemAvailable: 4 kB\n")
			writeMemorySample(t, root, "/outer/memory.max", first)
			writeMemorySample(t, root, "/outer/memory.high", first)
			writeMemorySample(t, root, "/outer/memory.current", "0\n")
			source := &driftingCeilingFS{FS: os.DirFS(root)}
			err := checkCommandMemory(t.Context(), memoryHostView{Source: source}, memoryTopology{Ancestors: []string{"/outer"}}, "", 0, memoryDemand{Cap: 100, Reserve: 1})
			require.Error(t, err)
			require.NotErrorIs(t, err, errMemoryCapacity)
		})
	}
}

func TestCgroupMemoryReserveRefusal(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "started")
	r, code, output := runGuard(t, "-memory-max", testMemoryLimit, "-memory-reserve-no-reclaim", testAboveHostMemoryLimit, "--", "/usr/bin/touch", marker)
	require.Equal(t, guardFailure, code, output)
	require.Equal(t, "memory admission refused", r.Cause, r.Errors)
	require.Zero(t, r.CommandPID)
	require.True(t, r.CommandStarted.IsZero())
	_, err := os.Stat(marker)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestCgroupMemoryReserveInvalidCombinations(t *testing.T) {
	t.Parallel()
	binary := os.Getenv("GUARD_TEST_BINARY")
	require.NotEmpty(t, binary)
	for _, tc := range []struct {
		name   string
		status int
		flags  []string
	}{
		{"explicit zero", 2, []string{"-memory-max", testMemoryLimit, "-memory-reserve-no-reclaim", "0", "--", "/bin/true"}},
		{"malformed", 2, []string{"-memory-max", testMemoryLimit, "-memory-reserve-no-reclaim", "no", "--", "/bin/true"}},
		{"uncapped", guardFailure, []string{"-memory-reserve-no-reclaim", "1", "--", "/bin/true"}},
		{"queue", guardFailure, []string{"-memory-max", testMemoryLimit, "-memory-reserve-no-reclaim", "1", "-memory-wait", "1s", "--", "/bin/true"}},
		{"cancel", guardFailure, []string{"-memory-reserve-no-reclaim", "1", "-cancel-pid", strconv.Itoa(os.Getpid()), "-cancel-birth", "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "receipt.json")
			output, err := exec.Command(binary, append([]string{"-receipt", path}, tc.flags...)...).CombinedOutput()
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit, "%s", output)
			require.Equal(t, tc.status, exit.ExitCode(), "%s", output)
			_, err = os.Stat(path)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}
