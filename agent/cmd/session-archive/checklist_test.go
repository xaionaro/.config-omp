package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"omp.local/unmetrecord"
)

// unmetReadDiagnostic is the log line a failed unmet-bound record read leaves: the observable trace of a lookup.
const unmetReadDiagnostic = "reading the unmet-bound record of"

// syncFailFS is the real file system whose directory sync fails with EIO.
type syncFailFS struct {
	osFileSystem
}

// SyncDir fails with EIO without syncing.
func (syncFailFS) SyncDir(string) error {
	return syscall.EIO
}

// swappingVerifier passes a candidate after replacing it, at its staged path, with different bytes.
type swappingVerifier struct{}

// Verify swaps the candidate for a substitute and passes it.
func (swappingVerifier) Verify(
	_ context.Context,
	_ string,
	candidate string,
) (Reason, error) {
	sub := candidate + ".sub"
	if err := os.WriteFile(sub, []byte("substitute\n"), 0o600); err != nil {
		return "", err
	}
	return "", os.Rename(sub, candidate)
}

// trapRecord makes path's unmet-bound record unreadable (a directory at its file), so any lookup logs
// unmetReadDiagnostic.
func trapRecord(
	t *testing.T,
	dir string,
	path string,
) {
	t.Helper()
	require.NoError(t, os.MkdirAll(unmetrecord.Path(dir, path), 0o700))
}

// receipt returns res as runPlace writes it.
func receipt(
	t *testing.T,
	res PlaceResult,
) map[string]any {
	t.Helper()
	data, err := json.Marshal(res)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(data, &m))
	return m
}

func TestPlacementReceiptsAreTheirObservedAuthority(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"A-24", "B-27", "C-28"} {
		t.Run(id+" sync failure after the rename keeps observations, grants no authority", func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			path := writeHostedJournal(t, e, "p/live.jsonl", "", testNow)
			a := e.archiver(t, fakeLeases{}, nil, false)
			a.Mover.FS = syncFailFS{}

			res, err := a.Place(e.ctx(), path, stopped(t, path), headerID(t, path))

			require.ErrorIs(t, err, syscall.EIO)
			got := receipt(t, res)
			assert.Equal(t, "failed", got["outcome"], "no durable placed")
			assert.Equal(t, false, got["unchanged"])
			assert.Equal(t, true, got["published"], "the observed publication is kept")
			assert.NotEmpty(t, got["backup"], "the known backup is kept")
			info, statErr := os.Stat(path)
			require.NoError(t, statErr)
			assert.Equal(t, unmetrecord.VersionOf(info).String(), got["result"], "the observed resulting identity")
			assert.EqualValues(t, info.Size(), got["size"])

			control := newEnv(t)
			cpath := writeHostedJournal(t, control, "p/live.jsonl", "", testNow)
			res, err = control.archiver(t, fakeLeases{}, nil, false).Place(control.ctx(), cpath, stopped(t, cpath), headerID(t, cpath))
			require.NoError(t, err)
			assert.Equal(t, "placed", receipt(t, res)["outcome"], "a synced rename is the durable placed receipt")
		})
	}
	for _, id := range []string{"A-25", "C-35"} {
		t.Run(id+" a lease turning live at the final guard grants no unchanged", func(t *testing.T) {
			t.Parallel()
			for _, flips := range []bool{true, false} {
				e := newEnv(t)
				path := writeHostedJournal(t, e, "p/live.jsonl", "", testNow)
				held := map[SessionID]bool{}
				queries := 0
				leases := fakeLeases{Held: held, OnQuery: func() {
					queries++
					if flips && queries > 1 {
						held["HOSTED"] = true
					}
				}}
				sum := fileSum(t, path)

				res, err := e.archiver(t, leases, testRejectionError{}, false).Place(e.ctx(), path, stopped(t, path), headerID(t, path))

				require.NoError(t, err)
				assert.Equal(t, !flips, res.Unchanged, "flips=%v", flips)
				assert.Equal(t, sum, fileSum(t, path), "nothing is replaced")
				assert.NotEmpty(t, res.Backup, "the backup stays reported")
				if flips {
					assert.Equal(t, placeConflict, res.Outcome)
				}
			}
		})
	}
	for _, id := range []string{"A-26", "C-33"} {
		t.Run(id+" no viable candidate and a verifier refusal are told apart", func(t *testing.T) {
			t.Parallel()
			refusals := map[string]any{}
			for name, verifyErr := range map[string]error{"irreducible": nil, "rejected": testRejectionError{}} {
				e := newEnv(t)
				path := writeHostedJournal(t, e, "p/live.jsonl", "", testNow)
				if verifyErr == nil {
					content, err := os.ReadFile(path)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(path, []byte(strings.ReplaceAll(string(content), `"summary":`, `"summary_":`)), 0o600))
				}

				res, err := e.archiver(t, fakeLeases{}, verifyErr, false).Place(e.ctx(), path, stopped(t, path), headerID(t, path))

				require.NoError(t, err)
				got := receipt(t, res)
				assert.Equal(t, "not_compactable", got["outcome"])
				assert.Equal(t, true, got["unchanged"], "both final guards held")
				assert.Equal(t, false, got["published"])
				refusals[name] = got["refusal"]
			}
			assert.Equal(t, map[string]any{"irreducible": "irreducible", "rejected": "rejected"}, refusals)
		})
	}
	t.Run("C-27 a candidate changed after verification is never published", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		path := writeHostedJournal(t, e, "p/live.jsonl", "", testNow)
		sum := fileSum(t, path)
		a := e.archiver(t, fakeLeases{}, nil, false)
		a.Verifier = swappingVerifier{}

		res, err := a.Place(e.ctx(), path, stopped(t, path), headerID(t, path))

		require.Error(t, err)
		assert.NotEqual(t, placePlaced, res.Outcome)
		assert.False(t, res.Published)
		assert.False(t, res.Unchanged)
		assert.Equal(t, sum, fileSum(t, path), "the substitute is not credited as the verified result")

		control := newEnv(t)
		cpath := writeHostedJournal(t, control, "p/live.jsonl", "", testNow)
		res, err = control.archiver(t, fakeLeases{}, nil, false).Place(control.ctx(), cpath, stopped(t, cpath), headerID(t, cpath))
		require.NoError(t, err)
		info, err := os.Stat(cpath)
		require.NoError(t, err)
		assert.Equal(t, unmetrecord.VersionOf(info).String(), res.Result, "the untouched candidate is receipted")
	})
}

func TestColdVerificationRefusalBesideAFailedExitIsNoTransportFailure(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"A-27", "B-23", "C-36"} {
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			for name, tc := range map[string]struct {
				script string
				moved  bool
			}{
				"refusal then exit 42":       {"read a; read b\n" + `echo '{"type":"response","id":"1","success":false}'` + "\nexit 42\n", false},
				"transport lost, clean exit": {"read a; read b\nexit 0\n", true},
			} {
				e := newEnv(t)
				path := writeBigJournal(t, e, "p/big.jsonl", "")
				a := e.archiver(t, fakeLeases{}, nil, false)
				a.Verifier = OmpResumeVerifier{Binary: fakeBinary(t, tc.script), Scratch: a.Store.Scratch()}

				err := a.Big(e.ctx())

				backup := filepath.Join(e.Backup, sessionsDirName, "p/big.jsonl")
				if tc.moved {
					require.NoError(t, err, name)
					assert.NoFileExists(t, path, name)
					assert.FileExists(t, backup, "%s: one guarded move", name)
					continue
				}
				assert.Error(t, err, name)
				assert.FileExists(t, path, "%s: the original stays", name)
				assert.NoFileExists(t, backup, "%s: no cold move", name)
			}
		})
	}
}

func TestColdEpisodeLookupsOnlyForCommittedHostedTranscripts(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"A-39", "B-34", "C-46"} {
		t.Run(id+" a dry run reads no episode and moves nothing", func(t *testing.T) {
			t.Parallel()
			for _, dry := range []bool{true, false} {
				e := newEnv(t)
				path := writeHostedJournal(t, e, "p/x.jsonl", "", old)
				unmet := t.TempDir()
				trapRecord(t, unmet, path)
				a := e.archiver(t, fakeLeases{}, nil, dry)
				a.UnmetDir = unmet

				require.NoError(t, a.Unused(e.ctx()))

				assert.Equal(t, !dry, strings.Contains(e.Log.String(), unmetReadDiagnostic), "dry=%v: episode lookup", dry)
				if dry {
					assert.FileExists(t, path, "a dry run moves nothing")
					assert.Contains(t, e.Log.String(), "would move", "the proposed move is still reported")
				} else {
					assert.NoFileExists(t, path, "the actual move commits")
				}
			}
		})
	}
	for _, id := range []string{"A-40", "C-47"} {
		t.Run(id+" a hosted non-transcript moves without an episode lookup", func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			other := e.hostedPath(t, "p/x/local/blob.bin")
			require.NoError(t, os.WriteFile(other, []byte("x"), 0o600))
			require.NoError(t, os.Truncate(other, testBigLimit+1))
			require.NoError(t, os.Chtimes(other, old, old))
			unmet := t.TempDir()
			trapRecord(t, unmet, other)
			a := e.archiver(t, fakeLeases{}, nil, false)
			a.UnmetDir = unmet

			require.NoError(t, a.Big(e.ctx()))

			assert.NoFileExists(t, other, "its eligible cold move proceeds")
			assert.NotContains(t, e.Log.String(), unmetReadDiagnostic, "a non-transcript has no episode")

			control := newEnv(t)
			journal := writeHostedJournal(t, control, "p/big.jsonl", "", old)
			trapRecord(t, unmet, journal)
			a = control.archiver(t, fakeLeases{}, nil, false)
			a.UnmetDir = unmet
			require.NoError(t, a.Big(control.ctx()))
			assert.Contains(t, control.Log.String(), unmetReadDiagnostic, "a hosted transcript looks its episode up")
		})
	}
}

func TestB35StockInsideTheHostedRootKeepsItsDuty(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	require.NoError(t, os.Symlink(filepath.Dir(e.Sessions), filepath.Join(e.AgentDir, hostedSessionsDirName)))
	stock := e.write(t, "p/stock.jsonl", header("S"), old)
	a := e.archiver(t, fakeLeases{}, nil, false)
	_, err := a.Store.HostedRoot()
	require.Error(t, err, "hosted enrollment in a root containing stock is refused")

	require.NoError(t, a.Unused(e.ctx()))

	assert.NoFileExists(t, stock, "the stock transcript leaves its path")
	assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/stock.jsonl"), "to the stock backup")
	assert.NoDirExists(t, filepath.Join(e.Backup, hostedSessionsDirName), "never to a hosted backup")
}

// stdlibWitness decodes content as the standard library's typed blocks would and reports an eval call.
func stdlibWitness(content string) bool {
	var blocks []struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if json.Unmarshal([]byte(content), &blocks) != nil {
		return false
	}
	for _, b := range blocks {
		if b.Type == contentToolCall && b.Name == evalToolName {
			return true
		}
	}
	return false
}

func TestProjectionKeepsStdlibFieldRules(t *testing.T) {
	t.Parallel()
	for id, cases := range map[string][]string{
		"C-41": {
			`[{"type":"toolCall","name":"eval"},{"type":"toolCall","name":"other\ud800"}]`,
			`[{"type":"toolCall","name":"eval"}]`,
			`[{"type":"toolCall","name":"eval"},{"type":"toolCall","name":"other\ud800"},{"name":8}]`,
		},
		"C-42": {
			`[{"type":"toolCall","name":"eval","ignored\ud800":null}]`,
			`[{"type":"toolCall","name":"eval","ignored":null}]`,
			`[{"type":"toolCall","name":"eval","ignored\ud800":null},{"type":8}]`,
		},
		"A-42": {
			`[{"type":"toolCall","\ud800":1,"name":"eval"}]`,
			`[{"type":"toolCall","\ud800":1,"name":"eval"},{"name":["x"]}]`,
		},
	} {
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			for _, content := range cases {
				line := `{"role":"assistant","content":` + content + `}`
				var v messageView
				require.NoError(t, json.Unmarshal([]byte(line), &v))
				assert.Equal(t, stdlibWitness(content), v.CallsEval, "%s decodes as the standard library would", content)
			}
		})
	}
}

// projectionAllocs returns the bytes decode allocates for data.
func projectionAllocs(
	data []byte,
	decode func([]byte) bool,
) (uint64, bool) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	hit := decode(data)
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc, hit
}

func TestA43ProjectionStaysBoundedOnOrdinaryBlocks(t *testing.T) {
	const limit = 32 << 10
	data := []byte(`[` + strings.Repeat(`{"type":"text","text":"x"},`, 1<<16) + `{"type":"toolCall","name":"eval"}]`)
	projected, hit := projectionAllocs(data, func(b []byte) bool {
		var c evalCalls
		return json.Unmarshal(b, &c) == nil && bool(c)
	})
	assert.True(t, hit, "the eval witness after the ordinary blocks")
	assert.Less(t, projected, uint64(limit), "the projection allocates per content block")
	typed, hit := projectionAllocs(data, func(b []byte) bool { return stdlibWitness(string(b)) })
	assert.True(t, hit)
	assert.Greater(t, typed, uint64(limit), "control: a materialized block slice exceeds the cap")
}
