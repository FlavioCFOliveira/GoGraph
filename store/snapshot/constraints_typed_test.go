package snapshot

// constraints_typed_test.go — constraints.bin format 2 (rmp #2202): written only
// when a property-type constraint exists, format 1 byte-identical otherwise.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"reflect"
	"testing"
)

func TestConstraints_Format1UnchangedWithoutTypes(t *testing.T) {
	t.Parallel()
	specs := []ConstraintSpec{{Kind: 0, Label: "L", Property: "p", Name: "u"}, {Kind: 1, Label: "L", Property: "q", Name: "n"}}
	var buf bytes.Buffer
	if _, _, err := WriteConstraints(&buf, specs); err != nil {
		t.Fatal(err)
	}
	if v := binary.LittleEndian.Uint32(buf.Bytes()[4:8]); v != 1 {
		t.Fatalf("format word %d, want 1 for an untyped schema", v)
	}
	// Byte-identical to the format-1 layout: header + 1+3*(4+len) per record.
	if want := 12 + (1 + 4 + 1 + 4 + 1 + 4 + 1) + (1 + 4 + 1 + 4 + 1 + 4 + 1); buf.Len() != want {
		t.Fatalf("size %d, want %d", buf.Len(), want)
	}
}

func TestConstraints_Format2RoundTrip(t *testing.T) {
	t.Parallel()
	specs := []ConstraintSpec{
		{Kind: 0, Label: "L", Property: "p", Name: "u"},
		{Kind: 2, Label: "L", Property: "age", Name: "t", PropertyType: "INTEGER | FLOAT"},
	}
	var buf bytes.Buffer
	size, _, err := WriteConstraints(&buf, specs)
	if err != nil {
		t.Fatal(err)
	}
	if int(size) != buf.Len() {
		t.Fatalf("reported size %d, wrote %d", size, buf.Len())
	}
	if v := binary.LittleEndian.Uint32(buf.Bytes()[4:8]); v != 2 {
		t.Fatalf("format word %d, want 2", v)
	}
	got, err := ReadConstraints(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Specs, specs) {
		t.Fatalf("round trip: got %+v, want %+v", got.Specs, specs)
	}
	// A reader that knows only format 1 (every earlier build) rejects it.
	b := append([]byte(nil), buf.Bytes()...)
	binary.LittleEndian.PutUint32(b[4:8], 3)
	if _, err := ReadConstraints(bytes.NewReader(b)); !errors.Is(err, ErrConstraintsCorrupted) {
		t.Fatalf("unknown format word: got %v", err)
	}
	// Truncated before the type text: corrupted, never a shorter record.
	if _, err := ReadConstraints(bytes.NewReader(buf.Bytes()[:buf.Len()-3])); !errors.Is(err, ErrConstraintsCorrupted) {
		t.Fatalf("truncated: got %v", err)
	}
}
