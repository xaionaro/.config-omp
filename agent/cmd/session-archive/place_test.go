package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"omp.local/archivepolicy"
	"omp.local/stockbuild"
)

// hostedPath returns rel below the env's hosted sessions root, creating its parent.
func (e *testEnv) hostedPath(t *testing.T, rel string) string {
	t.Helper()
	path := filepath.Join(e.AgentDir, hostedSessionsDirName, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	return path
}

// writeHostedJournal writes the oversized compactable journal (writeBigJournal) below the hosted root, with mtime.
func writeHostedJournal(t *testing.T, e *testEnv, rel string, tail string, mtime time.Time) string {
	t.Helper()
	path := e.hostedPath(t, rel)
	f, err := os.Create(path)
	require.NoError(t, err)
	for i, line := range journal {
		switch i {
		case 1:
			line = `{"type":"session","version":3,"id":"HOSTED","cwd":"/x"}`
		case 5:
			_, err = io.WriteString(f, `{"type":"message","id":"d","parentId":"c","message":"`)
			require.NoError(t, err)
			_, err = io.CopyN(f, zeroDigits{}, testBigLimit)
			require.NoError(t, err)
			line = `"}`
		case len(journal) - 1:
			line = strings.Replace(line, `"content":"tail"`, `"content":"tail`+tail+`"`, 1)
		}
		_, err = io.WriteString(f, line+"\n")
		require.NoError(t, err)
	}
	require.NoError(t, f.Close())
	require.NoError(t, os.Chtimes(path, mtime, mtime))
	return path
}

func TestPlaceReplacesRecentHostedTranscript(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	path := writeHostedJournal(t, e, "p/live.jsonl", "", testNow)
	sum := fileSum(t, path)
	a := e.archiver(t, fakeLeases{}, nil, false)

	res, err := a.Place(e.ctx(), path, stopped(t, path), headerID(t, path))

	require.NoError(t, err)
	assert.Equal(t, placePlaced, res.Outcome)
	assert.True(t, res.Preferred, "a candidate below 10 MiB meets the preference")
	assert.Equal(t, 1, e.Verifys)
	backup := filepath.Join(e.Backup, hostedSessionsDirName, "p/live.jsonl")
	assert.Equal(t, backup, res.Backup)
	assert.Equal(t, sum, fileSum(t, backup), "byte-exact original in the hosted namespace")
	h, err := readTranscriptHeader(path)
	require.NoError(t, err)
	assert.Equal(t, SessionID("HOSTED"), h.ID, "the same session stays at the same path")
	live, err := os.Stat(path)
	require.NoError(t, err)
	assert.Less(t, live.Size(), int64(testBigLimit))
	kept, err := os.Stat(backup)
	require.NoError(t, err)
	assert.False(t, os.SameFile(live, kept), "the backup is no name of the writable journal")

	// The replacement's next append reaches only the live journal.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString(`{"type":"message","id":"z","parentId":"k"}` + "\n")
	require.NoError(t, errorsJoinClose(err, f))
	assert.Equal(t, sum, fileSum(t, backup), "backup unchanged by a post-placement append")
}

// errorsJoinClose closes f and returns err or the close failure.
func errorsJoinClose(err error, f *os.File) error {
	if closeErr := f.Close(); err == nil {
		return closeErr
	}
	return err
}

func TestColdBigKeepsRecentHostedTranscript(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	path := writeHostedJournal(t, e, "p/live.jsonl", "", testNow)
	sum := fileSum(t, path)

	require.NoError(t, e.archiver(t, fakeLeases{}, nil, false).Big(e.ctx()))

	assert.Equal(t, sum, fileSum(t, path), "the cold run still skips a recently written file")
	assert.Nil(t, tree(t, e.Backup))
	assert.Zero(t, e.Verifys)
}

func TestColdRunsCoverHostedRoot(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	big := writeHostedJournal(t, e, "p/big.jsonl", "", old)
	bigSum := fileSum(t, big)
	idle := e.hostedPath(t, "q/idle.jsonl")
	require.NoError(t, os.WriteFile(idle, []byte(header("IDLE")), 0o600))
	require.NoError(t, os.Chtimes(idle, old, old))
	normal := e.write(t, "p/normal.jsonl", header("N"), old)

	a := e.archiver(t, fakeLeases{}, nil, false)
	require.NoError(t, a.Big(e.ctx()))

	assert.Equal(t, bigSum, fileSum(t, filepath.Join(e.Backup, hostedSessionsDirName, "p/big.jsonl")))
	assert.NotEqual(t, bigSum, fileSum(t, big), "replaced in place")
	assert.NoFileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/big.jsonl"), "namespaces do not mix")

	require.NoError(t, a.Unused(e.ctx()))

	assert.FileExists(t, filepath.Join(e.Backup, hostedSessionsDirName, "q/idle.jsonl"), "idle hosted group moved")
	assert.NoFileExists(t, idle)
	assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/normal.jsonl"), "normal root keeps its namespace")
	assert.NoFileExists(t, normal)
}

func TestPlaceKeepsIrreducibleOriginal(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		verifyErr error
		compact   bool
	}{
		"no summarized compaction": {nil, false},
		"verifier rejection":       {testRejectionError{}, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			path := writeHostedJournal(t, e, "p/live.jsonl", "", testNow)
			if !tc.compact {
				content, err := os.ReadFile(path)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, []byte(strings.ReplaceAll(string(content), `"summary":`, `"summary_":`)), 0o600))
			}
			sum := fileSum(t, path)

			res, err := e.archiver(t, fakeLeases{}, tc.verifyErr, false).Place(e.ctx(), path, stopped(t, path), headerID(t, path))

			require.NoError(t, err)
			assert.Equal(t, placeNotCompactable, res.Outcome)
			assert.NotEmpty(t, res.Reason)
			assert.Equal(t, sum, fileSum(t, path), "the original stays in place, unchanged")
			assert.Equal(t, sum, fileSum(t, res.Backup), "an independent backup is still kept")
			assert.Equal(t, []string{".", "p", "p/live.jsonl"}, tree(t, filepath.Dir(filepath.Dir(path))), "no candidate left")
		})
	}
}

func TestPlaceMidsizeCandidateMissesPreference(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	path := writeHostedJournal(t, e, "p/live.jsonl", strings.Repeat("y", compactLimit), testNow)
	a := e.archiver(t, fakeLeases{}, nil, false)
	a.BigLimit = compactLimit + testBigLimit/2

	res, err := a.Place(e.ctx(), path, stopped(t, path), headerID(t, path))

	require.NoError(t, err)
	assert.Equal(t, placePlaced, res.Outcome, "a verified candidate within the bound replaces the original")
	assert.False(t, res.Preferred, "at or above 10 MiB the preference is missed")
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, info.Size(), int64(compactLimit))
	assert.LessOrEqual(t, info.Size(), a.BigLimit)

	a.BigLimit = compactLimit
	other := writeHostedJournal(t, e, "q/live.jsonl", strings.Repeat("y", compactLimit), testNow)
	sum := fileSum(t, other)
	res, err = a.Place(e.ctx(), other, stopped(t, other), headerID(t, other))
	require.NoError(t, err)
	assert.Equal(t, placeNotCompactable, res.Outcome, "a candidate above the bound is no live replacement")
	assert.Equal(t, sum, fileSum(t, other))
}

func TestPlaceConflict(t *testing.T) {
	t.Parallel()
	t.Run("lease held", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		path := writeHostedJournal(t, e, "p/live.jsonl", "", testNow)
		sum := fileSum(t, path)

		res, err := e.archiver(t, fakeLeases{Held: map[SessionID]bool{"HOSTED": true}}, nil, false).Place(e.ctx(), path, stopped(t, path), headerID(t, path))

		require.NoError(t, err)
		assert.Equal(t, placeConflict, res.Outcome)
		assert.Equal(t, sum, fileSum(t, path))
		assert.Nil(t, tree(t, e.Backup), "nothing is placed for a journal someone holds")
		assert.Zero(t, e.Verifys)
	})
	t.Run("not below the hosted root", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		path := writeBigJournal(t, e, "p/big.jsonl", "")
		sum := fileSum(t, path)

		_, err := e.archiver(t, fakeLeases{}, nil, false).Place(e.ctx(), path, stopped(t, path), headerID(t, path))

		require.ErrorAs(t, err, &NotHostedError{})
		assert.Equal(t, sum, fileSum(t, path))
	})
}

func TestRunLockWaitIsBounded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	held, err := AcquireRunLock(dir)
	require.NoError(t, err)

	start := time.Now()
	_, err = AcquireRunLockWait(context.Background(), dir, 50*time.Millisecond)
	require.ErrorAs(t, err, &LockHeldError{}, "contention is a non-success for place")
	assert.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond, "it waits before giving up")

	released := make(chan error, 1)
	go func() {
		time.Sleep(20 * time.Millisecond)
		released <- held.Close()
	}()
	lock, err := AcquireRunLockWait(context.Background(), dir, 5*time.Second)
	require.NoError(t, err, "a lock freed within the wait is taken")
	require.NoError(t, <-released)
	require.NoError(t, lock.Close())
}

// stopped returns path's current version as a caller that stopped its writer observes it.
func stopped(t *testing.T, path string) StoppedVersion {
	t.Helper()
	v, err := statVersion(path)
	require.NoError(t, err)
	return StoppedVersion{Dev: v.Dev, Ino: v.Ino, Size: v.Size, ModNs: v.ModTime().UnixNano()}
}

func TestPlaceActsOnlyOnTheStoppedVersion(t *testing.T) {
	t.Parallel()
	t.Run("a different version at the path is a conflict", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		path := writeHostedJournal(t, e, "p/live.jsonl", "", testNow)
		expect := stopped(t, path)
		replacement := writeHostedJournal(t, e, "p/other.jsonl", "", testNow)
		require.NoError(t, os.Rename(replacement, path))
		sum := fileSum(t, path)

		res, err := e.archiver(t, fakeLeases{}, nil, false).Place(e.ctx(), path, expect, headerID(t, path))

		require.NoError(t, err)
		assert.Equal(t, placeConflict, res.Outcome, "the stopped version is gone; another file is never placed")
		assert.Equal(t, sum, fileSum(t, path), "the file now at the path is untouched")
		assert.Nil(t, tree(t, e.Backup), "no backup of the wrong file")
		assert.Zero(t, e.Verifys)
	})
	t.Run("a symlinked ancestor is not a hosted path", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		path := writeHostedJournal(t, e, "p/live.jsonl", "", testNow)
		link := filepath.Join(filepath.Dir(filepath.Dir(path)), "alias")
		require.NoError(t, os.Symlink(filepath.Dir(path), link))
		via := filepath.Join(link, filepath.Base(path))
		sum := fileSum(t, path)

		_, err := e.archiver(t, fakeLeases{}, nil, false).Place(e.ctx(), via, stopped(t, via), headerID(t, via))

		require.ErrorAs(t, err, &NotHostedError{})
		assert.Equal(t, sum, fileSum(t, path))
	})
	t.Run("a verifier failure is an error, not irreducibility", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		path := writeHostedJournal(t, e, "p/live.jsonl", "", testNow)
		sum := fileSum(t, path)

		res, err := e.archiver(t, fakeLeases{}, errors.New("stock exited 1"), false).Place(e.ctx(), path, stopped(t, path), headerID(t, path))

		require.Error(t, err)
		assert.NotEqual(t, placeNotCompactable, res.Outcome, "an operational failure never claims irreducibility")
		assert.Equal(t, sum, fileSum(t, path), "the original stays")
	})
}

func TestVerifierRefusesAModifiedPinnedStock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stock := filepath.Join(dir, "omp")
	// Written under ForkLock, so no parallel test's fork inherits the write descriptor (ETXTBSY at exec).
	syscall.ForkLock.RLock()
	err := os.WriteFile(stock, []byte("#!/bin/sh\nexit 1\n"), 0o700)
	syscall.ForkLock.RUnlock()
	require.NoError(t, err)
	build, err := stockbuild.Select(stock)
	require.NoError(t, err)
	defer build.Close()
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(stock, later, later))
	journal := filepath.Join(dir, "x.jsonl")
	require.NoError(t, os.WriteFile(journal, []byte("{}\n"), 0o600))

	rejection, err := OmpResumeVerifier{Binary: stock, Build: build, Scratch: filepath.Join(dir, "s")}.
		Verify(context.Background(), journal, journal)

	require.ErrorAs(t, err, &stockbuild.ModifiedError{}, "a modified pinned build is an operational failure")
	assert.Empty(t, rejection, "never a verdict about the journal")
}

// headerID returns the session ID path's header names.
func headerID(
	t *testing.T,
	path string,
) SessionID {
	t.Helper()
	h, err := readTranscriptHeader(path)
	require.NoError(t, err)
	return h.ID
}

func TestPlaceActsOnlyOnTheStoppedSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	path := writeHostedJournal(t, e, "p/live.jsonl", strings.Repeat("y", compactLimit), testNow)
	sum := fileSum(t, path)

	res, err := e.archiver(t, fakeLeases{}, nil, false).Place(e.ctx(), path, stopped(t, path), "ANOTHER")

	require.NoError(t, err)
	assert.Equal(t, placeConflict, res.Outcome, "a substituted transcript is a conflict")
	assert.Empty(t, res.Backup, "nothing is backed up")
	assert.Equal(t, sum, fileSum(t, path), "and nothing changes")
}

func TestHostedLeaseQueryUsesThePinnedBuildAcrossAnUpdate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stock := filepath.Join(dir, "omp")
	install := func(script string) {
		syscall.ForkLock.RLock()
		err := os.WriteFile(stock+".new", []byte(script), 0o700)
		syscall.ForkLock.RUnlock()
		require.NoError(t, err)
		require.NoError(t, os.Rename(stock+".new", stock))
	}
	install("#!/bin/sh\necho '{\"held\":[\"B\"],\"unknown\":[]}'\n")
	build, err := stockbuild.Select(stock)
	require.NoError(t, err)
	defer build.Close()
	install("#!/bin/sh\nexit 1\n")

	report, err := OmpLeaseQuery{Binary: stock, Build: build}.Query(context.Background(), []SessionID{"B"})

	require.NoError(t, err, "the update renamed over the path; the pinned build still answers")
	assert.Equal(t, []SessionID{"B"}, report.Held)
	require.NoError(t, os.Remove(stock))
	_, err = OmpLeaseQuery{Binary: stock, Build: build}.Query(context.Background(), []SessionID{"B"})
	assert.NoError(t, err, "an absent path is no change either")
}

func TestPlaceFinalGuardHoldIsTyped(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	path := writeHostedJournal(t, e, "p/live.jsonl", "", testNow)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	// No summarized compaction: the placement refuses structurally and reaches its final guard without a verifier.
	require.NoError(t, os.WriteFile(path, []byte(strings.ReplaceAll(string(content), `"summary":`, `"summary_":`)), 0o600))
	sum := fileSum(t, path)
	queries := 0
	var holder *os.File
	t.Cleanup(func() {
		if holder != nil {
			_ = holder.Close()
		}
	})
	// The journal is opened for real only once the final guard asks, after the first liveness check passed.
	leases := fakeLeases{OnQuery: func() {
		queries++
		if queries == 2 {
			holder, err = os.Open(path)
			require.NoError(t, err)
		}
	}}

	res, placeErr := e.archiver(t, leases, nil, false).Place(e.ctx(), path, stopped(t, path), headerID(t, path))

	require.NoError(t, placeErr)
	require.Equal(t, 2, queries, "the hold appeared at the final guard")
	assert.Equal(t, placeConflict, res.Outcome)
	assert.Equal(t, archivepolicy.BlockerTarget, res.Blocker, "a hold found by the final guard is typed too")
	assert.Equal(t, openReason(path), res.Reason, "the reason text is unchanged")
	assert.False(t, res.Unchanged)
	assert.Equal(t, sum, fileSum(t, path))
	line, err := json.Marshal(res)
	require.NoError(t, err)
	assert.Contains(t, string(line), `"blocker":"target"`)
}
