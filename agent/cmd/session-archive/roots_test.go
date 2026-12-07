package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// splitDeviceAgent returns an agent dir on /dev/shm and a base dir on the test's temporary filesystem, which this
// host keeps on another device; it skips where the two share one.
func splitDeviceAgent(t *testing.T) (string, string) {
	t.Helper()
	agent, err := os.MkdirTemp("/dev/shm", "session-archive-agent-")
	if err != nil {
		t.Skipf("no /dev/shm: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(agent) })
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	same, err := sameFilesystem(agent, base)
	require.NoError(t, err)
	if same {
		t.Skip("/dev/shm and the temporary dir share a device")
	}
	return agent, base
}

func TestRootsAreValidatedOnlyWhereTheyExist(t *testing.T) {
	t.Parallel()
	t.Run("stock sessions on the backup device, hosted root absent on another", func(t *testing.T) {
		t.Parallel()
		agent, base := splitDeviceAgent(t)
		sessions := filepath.Join(base, "sessions")
		require.NoError(t, os.Mkdir(sessions, 0o700))
		require.NoError(t, os.Symlink(sessions, filepath.Join(agent, sessionsDirName)))

		s, err := NewStore(agent, filepath.Join(base, "backup"))

		require.NoError(t, err, "an absent hosted root needs no device of its own")
		assert.Empty(t, s.Unsupported)
		assert.Equal(t, []sessionRoot{{Dir: sessions, Namespace: sessionsDirName}}, s.roots())
	})
	t.Run("hosted root on the backup device, stock sessions absent", func(t *testing.T) {
		t.Parallel()
		agent, base := splitDeviceAgent(t)
		hosted := filepath.Join(base, "hosted")
		require.NoError(t, os.Mkdir(hosted, 0o700))
		require.NoError(t, os.Symlink(hosted, filepath.Join(agent, hostedSessionsDirName)))

		s, err := NewStore(agent, filepath.Join(base, "backup"))

		require.NoError(t, err)
		assert.Empty(t, s.Unsupported)
		assert.Equal(t, []sessionRoot{{Dir: hosted, Namespace: hostedSessionsDirName}}, s.roots())
	})
	t.Run("an existing hosted root on another device is reported, not moved", func(t *testing.T) {
		t.Parallel()
		agent, base := splitDeviceAgent(t)
		sessions := filepath.Join(base, "sessions")
		require.NoError(t, os.Mkdir(sessions, 0o700))
		require.NoError(t, os.Symlink(sessions, filepath.Join(agent, sessionsDirName)))
		require.NoError(t, os.Mkdir(filepath.Join(agent, hostedSessionsDirName), 0o700))

		s, err := NewStore(agent, filepath.Join(base, "backup"))

		require.NoError(t, err, "the stock duty stays available")
		require.Len(t, s.Unsupported, 1)
		assert.Equal(t, filepath.Join(agent, hostedSessionsDirName), s.Unsupported[0].Dir)
		assert.Equal(t, []sessionRoot{{Dir: sessions, Namespace: sessionsDirName}}, s.roots())
	})
	t.Run("a root that exists but is no directory is an error", func(t *testing.T) {
		t.Parallel()
		agent, base := splitDeviceAgent(t)
		require.NoError(t, os.WriteFile(filepath.Join(agent, hostedSessionsDirName), nil, 0o600))

		_, err := NewStore(agent, filepath.Join(base, "backup"))

		assert.Error(t, err, "never treated as absent")
	})
}

func TestHostingNeedsAHostedRootOnTheBackupDevice(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T, hostedTarget func(base, sessions string) string) Store {
		t.Helper()
		agent, base := splitDeviceAgent(t)
		sessions := filepath.Join(base, "sessions")
		require.NoError(t, os.Mkdir(sessions, 0o700))
		require.NoError(t, os.Symlink(sessions, filepath.Join(agent, sessionsDirName)))
		if hostedTarget != nil {
			target := hostedTarget(base, sessions)
			require.NoError(t, os.MkdirAll(target, 0o700))
			require.NoError(t, os.Symlink(target, filepath.Join(agent, hostedSessionsDirName)))
		}
		s, err := NewStore(agent, filepath.Join(base, "backup"))
		require.NoError(t, err, "the stock duty stays available in every case")
		return s
	}
	t.Run("absent and on the agent's other device", func(t *testing.T) {
		t.Parallel()
		_, err := setup(t, nil).HostedRoot()
		assert.ErrorAs(t, err, &HostedDeviceError{}, "enrollment is refused, never created off the backup device")
	})
	t.Run("a distinct sibling of the sessions root", func(t *testing.T) {
		t.Parallel()
		s := setup(t, func(base, _ string) string { return filepath.Join(base, "hosted-sessions") })
		root, err := s.HostedRoot()
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(filepath.Dir(s.Sessions), "hosted-sessions"), root)
		assert.Len(t, s.roots(), 2, "both stores are kept bounded, each once")
	})
	t.Run("nested in the sessions root", func(t *testing.T) {
		t.Parallel()
		s := setup(t, func(_, sessions string) string { return filepath.Join(sessions, "hosted") })
		_, err := s.HostedRoot()
		assert.ErrorAs(t, err, &RootNestingError{})
		assert.Len(t, s.roots(), 1, "the nested store is not walked a second time")
	})
	t.Run("the sessions root itself", func(t *testing.T) {
		t.Parallel()
		s := setup(t, func(_, sessions string) string { return sessions })
		_, err := s.HostedRoot()
		assert.ErrorAs(t, err, &RootNestingError{})
	})
}
