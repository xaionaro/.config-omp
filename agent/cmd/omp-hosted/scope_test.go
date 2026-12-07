package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testScope is the delegated scope TestMain acquired for the test binary.
var testScope *Scope

func TestALeafHoldsASetsidDescendantUntilItIsKilled(t *testing.T) {
	t.Parallel()
	scope := testScope
	require.NoError(t, scope.probe(context.Background()), "a leaf can be validated")
	leaf, err := scope.Leaf("t")
	require.NoError(t, err)
	sentinel := exec.Command("sleep", "30")
	require.NoError(t, sentinel.Start())
	defer func() { _ = sentinel.Process.Kill(); _ = sentinel.Wait() }()

	root := exec.Command("/bin/sh", "-c", "setsid sleep 30 >/dev/null 2>&1 </dev/null &")
	root.SysProcAttr = leaf.Attach(&syscall.SysProcAttr{})
	require.NoError(t, root.Run(), "the root exits at once")

	populated, err := leaf.Populated()
	require.NoError(t, err)
	assert.True(t, populated, "a root's exit does not settle the family")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	assert.Error(t, leaf.WaitEmpty(ctx), "an escaped descendant keeps the leaf unsettled")

	require.NoError(t, leaf.Kill())
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, leaf.WaitEmpty(ctx), "killing the leaf settles the whole family")
	require.NoError(t, leaf.Close())
	assert.NoError(t, sentinel.Process.Signal(syscall.Signal(0)), "an unrelated process survives")
}

func TestNoUserManagerMeansNoScope(t *testing.T) {
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(t.TempDir(), "none"))
	self, err := selfCgroup()
	require.NoError(t, err)

	_, err = AcquireScope(context.Background())

	require.ErrorAs(t, err, &ScopeUnavailableError{})
	after, err := selfCgroup()
	require.NoError(t, err)
	assert.Equal(t, self, after, "nothing moved")
}
