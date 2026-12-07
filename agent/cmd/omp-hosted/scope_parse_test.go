package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPopulatedNeedsOneCompleteKernelFlag(t *testing.T) {
	t.Parallel()
	for data, want := range map[string]bool{"populated 1\nfrozen 0\n": true, "populated 0\nfrozen 0\n": false} {
		got, err := parsePopulated([]byte(data))
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	for _, data := range []string{
		"populated 2\n", "populated\n", "populated 1", "frozen 0\n", "populated 0\npopulated 1\n", "",
	} {
		_, err := parsePopulated([]byte(data))
		assert.ErrorAs(t, err, &InvalidEventsError{}, "%q settles nothing", data)
	}
}
