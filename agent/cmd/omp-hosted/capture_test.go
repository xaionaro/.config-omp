package main

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestACutOffCaptureIsNoReportAndIsMarkedWhenShown(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		limit   int
		written string
		report  string
		text    string
	}{
		"within the limit": {20, `{"outcome":"placed"}`, `{"outcome":"placed"}`, `{"outcome":"placed"}`},
		"cut off":          {8, strings.Repeat("x", 20), "", "xxxxxxxx [truncated]"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, w, err := startCapture(context.Background(), tc.limit)
			require.NoError(t, err)
			_, err = w.WriteString(tc.written)
			require.NoError(t, err)
			require.NoError(t, w.Close())

			require.NoError(t, c.finish())

			assert.Equal(t, tc.report, string(c.Report()), "a cut-off stream is no report")
			assert.Equal(t, tc.text, c.Text())
		})
	}
}
