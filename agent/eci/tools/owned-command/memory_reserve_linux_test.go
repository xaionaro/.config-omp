package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMemoryReserveIdentitySource(t *testing.T) {
	t.Parallel()
	view := memoryHostView{Source: fstest.MapFS{
		"proc/meminfo":         {Data: []byte("MemAvailable: 4 kB\n")},
		"outer/memory.max":     {Data: []byte("4096")},
		"outer/memory.high":    {Data: []byte("max")},
		"outer/memory.current": {Data: []byte("0")},
	}}
	err := checkCommandMemory(t.Context(), view, memoryTopology{Ancestors: []string{"/outer"}}, "", 0, memoryDemand{Cap: 1, Reserve: 1})
	require.ErrorContains(t, err, "unsupported cgroup identity source")
	require.ErrorContains(t, err, "/outer")
	require.NotErrorIs(t, err, errMemoryCapacity)
}

func TestMemoryReservePeerIdentityReplacement(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const peer = "/peer"
	writeMemorySample(t, root, peer+"/memory.max", "4096")
	view := memoryHostView{Source: os.DirFS(root)}
	identity, err := view.memoryGroupInfo(peer)
	require.NoError(t, err)
	claim := memoryClaim{Path: peer, Cap: 4096, Identity: identity}
	gone, err := view.revalidateMemoryClaim(claim)
	require.NoError(t, err)
	require.False(t, gone)
	require.NoError(t, os.Rename(filepath.Join(root, peer), filepath.Join(root, "original")))
	writeMemorySample(t, root, peer+"/memory.max", "4096")
	gone, err = view.revalidateMemoryClaim(claim)
	require.ErrorContains(t, err, "cgroup changed at "+peer)
	require.False(t, gone)
}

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
	t.Run("nested growth binds inner ancestor", func(t *testing.T) {
		write(inner+"/memory.max", "3501\n")
		require.NoError(t, check(reserve, 0))
		write(inner+"/memory.max", "3500\n")
		var refusal *memoryAdmissionRefusal
		require.ErrorAs(t, check(reserve, 0), &refusal)
		require.Equal(t, inner, refusal.Bound.(cgroupMemoryBound).Path)
	})
	write(inner+"/memory.max", "25000\n")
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

// memoryReserveSequence scripts per-file changes between admission reads.
type memoryReserveSequence struct {
	fs.FS
	values        map[string][]string
	gone          string
	goneAfterRead string
}

func (s *memoryReserveSequence) ReadFile(name string) ([]byte, error) {
	values := s.values[name]
	if len(values) == 0 {
		return fs.ReadFile(s.FS, name)
	}
	if len(values) > 1 {
		s.values[name] = values[1:]
	}
	if name == s.goneAfterRead {
		s.goneAfterRead = ""
		s.gone = filepath.Dir(name)
	}
	if values[0] == "" {
		if filepath.Base(name) == "memory.current" {
			s.gone = filepath.Dir(name)
		}
		return nil, fs.ErrNotExist
	}
	return []byte(values[0]), nil
}

func (s *memoryReserveSequence) Stat(name string) (fs.FileInfo, error) {
	if name == s.gone {
		return nil, fs.ErrNotExist
	}
	return fs.Stat(s.FS, name)
}

func TestMemoryReserveRejectsObservedCeilingDrift(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		max, high []string
		wantDrift bool
	}{
		{"stable", []string{"200"}, []string{"100"}, false},
		{"same minimum, different controls", []string{"200", "100"}, []string{"100", "200"}, true},
		{"unlimited to finite", []string{"max", "100"}, []string{"max"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeMemorySample(t, root, "/proc/meminfo", "MemAvailable: 4 kB\n")
			writeMemorySample(t, root, "/outer/memory.current", "0\n")
			source := &memoryReserveSequence{FS: os.DirFS(root), values: map[string][]string{
				"outer/memory.max": tc.max, "outer/memory.high": tc.high,
			}}
			err := checkCommandMemory(t.Context(), memoryHostView{Source: source}, memoryTopology{Ancestors: []string{"/outer"}}, "", 0, memoryDemand{Cap: 99, Reserve: 1})
			if tc.wantDrift {
				require.Error(t, err)
				require.NotErrorIs(t, err, errMemoryCapacity)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestMemoryReservePeerBracket(t *testing.T) {
	t.Parallel()
	const peer = "/peer"
	for _, tc := range []struct {
		name             string
		current, caps    []string
		gone             bool
		wantCapacity     bool
		wantGuardFailure bool
	}{
		{"stable fit", []string{"900"}, []string{"1000"}, false, false, false},
		{"larger growth first", []string{"400", "900"}, []string{"1000"}, false, true, false},
		{"larger growth last", []string{"900", "400"}, []string{"1000"}, false, true, false},
		{"vanished at second edge", []string{"900", ""}, []string{"1000"}, false, true, false},
		{"unchanged cap then gone", []string{"900"}, []string{"1000"}, true, true, false},
		{"missing cap then gone", []string{"900"}, []string{"1000", ""}, true, true, false},
		{"changed cap then gone", []string{"900"}, []string{"1000", "1001"}, true, false, true},
		{"unlimited cap then gone", []string{"900"}, []string{"1000", "max"}, true, false, true},
		{"live peer missing cap", []string{"900"}, []string{"1000", ""}, false, false, true},
		{"live peer changed cap", []string{"900"}, []string{"1000", "1001"}, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeMemorySample(t, root, "/proc/meminfo", "MemAvailable: 4 kB\n")
			writeMemorySample(t, root, peer+"/memory.stat", memoryFixtureStat(1, 0))
			source := &memoryReserveSequence{FS: os.DirFS(root), values: map[string][]string{
				"peer/memory.current": tc.current, "peer/memory.max": tc.caps,
			}}
			view := memoryHostView{Source: source}
			identity, err := view.memoryGroupInfo(peer)
			require.NoError(t, err)
			// Discovery reads the first cap; admission revalidates it after sampling both edges.
			cap, finite, err := view.readMemoryControl(peer, memoryMaxFile, memoryLimitControl)
			require.NoError(t, err)
			require.True(t, finite)
			if tc.gone {
				source.goneAfterRead = "peer/memory.max"
			}
			topology := memoryTopology{Claims: []memoryClaim{{Path: peer, Cap: cap, Identity: identity}}}
			err = checkCommandMemory(t.Context(), view, topology, "", 4096-500, memoryDemand{Cap: 99, Reserve: 1})
			switch {
			case tc.wantCapacity:
				require.ErrorIs(t, err, errMemoryCapacity)
			case tc.wantGuardFailure:
				require.Error(t, err)
				require.NotErrorIs(t, err, errMemoryCapacity)
			default:
				require.NoError(t, err)
			}
		})
	}
}

func TestMemoryReserveFinalDecision(t *testing.T) {
	t.Parallel()
	const path = "/candidate"
	for _, tc := range []struct {
		name      string
		meminfo   string
		candidate string
		want      string
	}{
		{"fatal sample precedes candidate drift", "MemAvailable: bad kB\n", "4097", "/proc/meminfo"},
		{"candidate drift precedes capacity", "MemAvailable: 4 kB\n", "4097", path},
		{"valid candidate preserves capacity", "MemAvailable: 4 kB\n", "4096", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeMemorySample(t, root, "/proc/meminfo", tc.meminfo)
			writeMemorySample(t, root, path+"/memory.max", tc.candidate)
			view := memoryHostView{Source: os.DirFS(root)}
			identity, err := view.memoryGroupInfo(path)
			require.NoError(t, err)
			ctx := context.Background()
			demand := memoryDemand{Cap: 4096, Reserve: 1}
			candidate := memoryClaim{Path: path, Cap: demand.Cap, Identity: identity}
			sampled := checkCommandMemory(ctx, view, memoryTopology{}, "", 0, demand)
			err = view.finishMemoryAdmission(ctx, candidate, demand.strict(), sampled)
			if tc.want == "" {
				var refusal *memoryAdmissionRefusal
				require.ErrorAs(t, err, &refusal)
				return
			}
			require.ErrorContains(t, err, tc.want)
			var refusal *memoryAdmissionRefusal
			require.False(t, errors.As(err, &refusal), "guard errors must not be classified as capacity")
		})
	}
}

func TestMemoryReserveStatInputs(t *testing.T) {
	t.Parallel()
	const path = "/sample"
	const complete = "anon 0\nactive_anon 0\ninactive_anon 0\nactive_file 0\ninactive_file 0\nslab_reclaimable 0\nfile_dirty 0\nfile_writeback 0\n"
	for _, tc := range []struct {
		name   string
		peer   bool
		unused string
		needed string
	}{
		{"peer", true, "file_dirty 0\n", "inactive_anon 0\n"},
		{"protection", false, "active_anon 0\n", "slab_reclaimable 0\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			write := func(name, contents string) { writeMemorySample(t, root, name, contents) }
			write("/proc/meminfo", "MemAvailable: 4 kB\n")
			write("/proc/zoneinfo", "Node 0, zone Normal\n        low 0\n")
			write(path+"/memory.current", "0\n")
			write(path+"/memory.max", "1024\n")
			view := memoryHostView{Source: os.DirFS(root)}
			identity, err := view.memoryGroupInfo(path)
			require.NoError(t, err)
			var topology memoryTopology
			if tc.peer {
				topology.Claims = []memoryClaim{{Path: path, Cap: 1024, Identity: identity}}
			} else {
				topology.Protected = map[memoryBoundID][]string{hostMemoryBoundID: {path}}
			}
			check := func(reserve MemoryBytes) error {
				return checkCommandMemory(t.Context(), view, topology, "", 0, memoryDemand{Cap: 1, Reserve: reserve})
			}
			write(path+"/memory.stat", complete)
			require.NoError(t, check(0))
			partial := strings.Replace(complete, tc.unused, "", 1)
			write(path+"/memory.stat", partial)
			require.ErrorContains(t, check(0), "incomplete memory.stat")
			t.Run("unused omitted", func(t *testing.T) {
				require.NoError(t, check(1))
			})
			t.Run("required omitted", func(t *testing.T) {
				write(path+"/memory.stat", strings.Replace(partial, tc.needed, "", 1))
				require.ErrorContains(t, check(1), "incomplete memory.stat")
			})
			t.Run("required malformed", func(t *testing.T) {
				write(path+"/memory.stat", strings.Replace(complete, tc.needed, strings.Replace(tc.needed, "0", "bad", 1), 1))
				require.ErrorContains(t, check(1), "invalid "+strings.Fields(tc.needed)[0]+" counter")
			})
		})
	}
}

func TestCgroupMemoryReserveRefusal(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "started")
	path := filepath.Join(t.TempDir(), "receipt.json")
	cmd := exec.Command(os.Getenv("GUARD_TEST_BINARY"), "-deadline", "3s", "-receipt", path,
		"-memory-max", testMemoryLimit, "-memory-reserve-no-reclaim", testAboveHostMemoryLimit, "--", "/usr/bin/touch", marker)
	output, err := cmd.CombinedOutput()
	require.NotNil(t, cmd.Process, "%v: %s", err, output)
	var exit *exec.ExitError
	if assert.ErrorAs(t, err, &exit, "%s", output) {
		assert.Equal(t, guardFailure, exit.ExitCode(), "%s", output)
	}
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var r Receipt
	require.NoError(t, json.Unmarshal(data, &r))
	assert.Equal(t, "memory admission refused", r.Cause, r.Errors)
	assert.Zero(t, r.CommandPID)
	assert.True(t, r.CommandStarted.IsZero())
	_, err = os.Stat(marker)
	assert.ErrorIs(t, err, os.ErrNotExist)
	assertScopeCollected(t, cmd.Process.Pid)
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
