package graphml

// time_offset_test.go — regression gate for the 2026-06-25 round-2 audit
// (#1769): the GraphML property codec must carry a PropTime's non-UTC zone
// offset, not normalise it to UTC (TestGraphML_TimeOffset_CodecPreservesOffset).
// Through a graph the instant round-trips: the paged store keeps times as UTC
// Unix nanoseconds (docs/storage-format-v1.md, value kind 5).

import (
	"bytes"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

func TestGraphML_TimeOffset_RoundTrips(t *testing.T) {
	t.Parallel()
	loc := time.FixedZone("IST", 5*3600+30*60) // +05:30
	want := time.Date(2025, 3, 15, 10, 30, 0, 123456789, loc)

	g := lpgtest.StringInt64(t)
	if err := g.SetNodeProperty("n", "stamp", lpg.TimeValue(want)); err != nil {
		t.Fatalf("SetNodeProperty: %v", err)
	}

	var buf bytes.Buffer
	if err := WriteWithProps(&buf, g); err != nil {
		t.Fatalf("WriteWithProps: %v", err)
	}
	got, _, err := ReadWithProps(bytes.NewReader(buf.Bytes()))
	lpgtest.Own(t, got)
	if err != nil {
		t.Fatalf("ReadWithProps: %v", err)
	}
	v, ok := got.NodeProperties("n")["stamp"]
	if !ok {
		t.Fatal("missing property 'stamp' after round-trip")
	}
	ts, ok := v.Time()
	if !ok {
		t.Fatalf("stamp kind = %v, want a time value", v.Kind())
	}
	// Storage format v1 keeps a PropTime as UTC Unix nanoseconds
	// (docs/storage-format-v1.md, value kind 5), so the graph holds the
	// instant and reads it back in UTC: the round trip through the store
	// preserves the instant, and the codec-level test preserves the offset.
	if !ts.Equal(want) {
		t.Errorf("instant not preserved: got %s, want %s", ts.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
}

func TestGraphML_TimeOffset_CodecPreservesOffset(t *testing.T) {
	t.Parallel()
	loc := time.FixedZone("IST", 5*3600+30*60) // +05:30
	want := time.Date(2025, 3, 15, 10, 30, 0, 123456789, loc)
	s, err := serialisePropertyValue(lpg.TimeValue(want))
	if err != nil {
		t.Fatalf("serialisePropertyValue: %v", err)
	}
	v, err := deserialisePropertyValue(graphMLAttrType(lpg.PropTime), s)
	if err != nil {
		t.Fatalf("deserialisePropertyValue(%q): %v", s, err)
	}
	ts, ok := v.Time()
	if !ok {
		t.Fatalf("kind = %v, want a time value", v.Kind())
	}
	if got, wantStr := ts.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano); got != wantStr {
		t.Errorf("offset not preserved: got %s, want %s", got, wantStr)
	}
}
