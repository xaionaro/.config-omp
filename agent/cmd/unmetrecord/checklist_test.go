package unmetrecord

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

// continuationRecord returns an otherwise valid durable record's JSON carrying field verbatim before its episode;
// an empty field leaves continuation absent.
func continuationRecord(field string) string {
	return `{"identity":{"generation":1,"journal":"/h/p/x.jsonl","sessionId":"S","goalId":"G",` +
		`"version":{"dev":1,"ino":2,"size":3,"modNs":4}},"state":"outstanding","sinceUTC":"2026-12-07T12:00:00Z",` +
		`"entrySize":3,"currentSize":3,"reason":"busy","archive":"",` + field + `"episode":"e1"}`
}

// TestContinuationDecodesOnlyItsClosedDomain closes A-41, B-36 and C-48 on the record reader and writer: absent and
// the existing spellings round-trip unchanged, an unknown spelling is a typed decode error.
func TestContinuationDecodesOnlyItsClosedDomain(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"", "admitted", "gated", "failed"} {
		field := ""
		if name != "" {
			field = `"continuation":"` + name + `",`
		}
		path := Path(t.TempDir(), "/h/p/x.jsonl")
		if err := os.WriteFile(path, []byte(continuationRecord(field)), 0o600); err != nil {
			t.Fatal(err)
		}
		r, err := read(path)
		if err != nil {
			t.Fatalf("%q: %v", name, err)
		}
		if got := fmt.Sprint(r.Continuation); got != name {
			t.Fatalf("decoded %q as %q", name, got)
		}
		if err := write(path, r); err != nil {
			t.Fatalf("rewriting %q: %v", name, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := `"continuation": "` + name + `"`
		if strings.Contains(string(data), `"continuation"`) != (name != "") ||
			(name != "" && !strings.Contains(string(data), want)) {
			t.Fatalf("%q re-encoded as %s", name, data)
		}
	}
	path := Path(t.TempDir(), "/h/p/x.jsonl")
	if err := os.WriteFile(path, []byte(continuationRecord(`"continuation":"not-a-state",`)), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := read(path)
	var unknown UnknownValueError
	if !errors.As(err, &unknown) || unknown.Kind != "continuation" || unknown.Value != "not-a-state" {
		t.Fatalf("an unknown continuation decoded as %+v, %v", r, err)
	}
}

// TestContinuationEncodesOnlyItsClosedDomain closes B-37 and C-49 on the record writer: every member round-trips
// with its existing spelling and absence stays optional, while an out-of-domain value fails the write and leaves
// the record as it was.
func TestContinuationEncodesOnlyItsClosedDomain(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	journal := "/h/p/x.jsonl"
	for _, c := range []Continuation{ContinuationNone, ContinuationAdmitted, ContinuationGated, ContinuationFailed} {
		r := outstanding(t, dir, journal, Version{Size: 3})
		r.Continuation = c
		if err := Update(dir, journal, func(*Record) *Record { return &r }); err != nil {
			t.Fatalf("%v: %v", c, err)
		}
		if got := load(t, dir, journal); got.Continuation != c {
			t.Fatalf("wrote %v, read %v", c, got.Continuation)
		}
		data, err := os.ReadFile(Path(dir, journal))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), `"continuation"`) != (c != ContinuationNone) {
			t.Fatalf("%v encoded as %s", c, data)
		}
	}
	bad := outstanding(t, dir, journal, Version{Size: 3})
	bad.Continuation = ContinuationFailed + 1
	err := Update(dir, journal, func(*Record) *Record { return &bad })
	var unknown UnknownValueError
	if !errors.As(err, &unknown) || unknown.Kind != "continuation" {
		t.Fatalf("an out-of-domain continuation wrote: %v", err)
	}
	if got := load(t, dir, journal); got.Continuation != ContinuationFailed {
		t.Fatalf("the failed write changed the record: %+v", got)
	}
}
