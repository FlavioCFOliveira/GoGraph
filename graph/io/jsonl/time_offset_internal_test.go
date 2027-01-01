package jsonl

import (
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestJSONL_TimeOffset_CodecPreservesOffset is the codec half of #1769: the
// property encoding carries a PropTime's zone offset, so a value that keeps
// its location (one never stored in the paged engine, whose format keeps UTC
// nanoseconds) round-trips with it.
func TestJSONL_TimeOffset_CodecPreservesOffset(t *testing.T) {
	t.Parallel()
	loc := time.FixedZone("IST", 5*3600+30*60) // +05:30
	want := time.Date(2025, 3, 15, 10, 30, 0, 123456789, loc)
	kind, val, err := encodePropertyValue(lpg.TimeValue(want))
	if err != nil {
		t.Fatalf("encodePropertyValue: %v", err)
	}
	v, err := decodePropertyValue(kind, val)
	if err != nil {
		t.Fatalf("decodePropertyValue(%q, %q): %v", kind, val, err)
	}
	ts, ok := v.Time()
	if !ok {
		t.Fatalf("kind = %v, want a time value", v.Kind())
	}
	if got, wantStr := ts.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano); got != wantStr {
		t.Errorf("offset not preserved: got %s, want %s", got, wantStr)
	}
}
