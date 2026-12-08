package archivepolicy

import (
	"encoding/json"
	"errors"
	"testing"
)

// wireReceipt is the part of a placement receipt that carries the blocker.
type wireReceipt struct {
	Blocker Blocker `json:"blocker,omitempty"`
}

func TestBlockerWire(t *testing.T) {
	t.Parallel()
	t.Run("LW1 each class round-trips", func(t *testing.T) {
		for _, b := range []Blocker{BlockerTarget, BlockerDescendant, BlockerUnknown} {
			line, err := json.Marshal(wireReceipt{Blocker: b})
			if err != nil {
				t.Fatalf("marshal %d: %v", b, err)
			}
			var got wireReceipt
			if err := json.Unmarshal(line, &got); err != nil {
				t.Fatalf("unmarshal %s: %v", line, err)
			}
			if got.Blocker != b {
				t.Errorf("%s decoded as %d, want %d", line, got.Blocker, b)
			}
		}
	})
	t.Run("LW1 omitted and empty are none", func(t *testing.T) {
		for _, line := range []string{`{}`, `{"blocker":""}`} {
			var got wireReceipt
			if err := json.Unmarshal([]byte(line), &got); err != nil {
				t.Fatalf("unmarshal %s: %v", line, err)
			}
			if got.Blocker != BlockerNone {
				t.Errorf("%s decoded as %d, want none", line, got.Blocker)
			}
		}
		line, err := json.Marshal(wireReceipt{})
		if err != nil || string(line) != `{}` {
			t.Errorf("none marshals as %s (%v), want it omitted", line, err)
		}
	})
	t.Run("LW2 an unrecognized nonempty blocker is invalid", func(t *testing.T) {
		var got wireReceipt
		err := json.Unmarshal([]byte(`{"blocker":"held"}`), &got)
		if !errors.As(err, &UnknownBlockerError{}) {
			t.Errorf("unknown blocker: %v, want UnknownBlockerError", err)
		}
	})
}
