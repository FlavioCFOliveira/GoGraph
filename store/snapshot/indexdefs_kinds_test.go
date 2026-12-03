package snapshot

// indexdefs_kinds_test.go — indexdefs.bin format 2 (rmp #2166): written only
// when an index kind above 1 exists, format 1 byte-identical otherwise.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"reflect"
	"testing"
)

func TestIndexDefs_FormatFollowsKinds(t *testing.T) {
	t.Parallel()
	node := []IndexDefSpec{{Kind: 0, Name: "a", Label: "L", Property: "p"}, {Kind: 1, Name: "b", Label: "L", Property: "q"}}
	var b1 bytes.Buffer
	if _, _, err := WriteIndexDefs(&b1, node); err != nil {
		t.Fatal(err)
	}
	if v := binary.LittleEndian.Uint32(b1.Bytes()[4:8]); v != 1 {
		t.Fatalf("node-only schema: format %d, want 1", v)
	}
	rel := append(append([]IndexDefSpec(nil), node...),
		IndexDefSpec{Kind: 3, Name: "c", Label: "T", Property: "w"},
		IndexDefSpec{Kind: 4, Name: "d"},
		IndexDefSpec{Kind: 5, Name: "e", Label: "L", Property: "r"}) // BSI, rmp #3200
	var b2 bytes.Buffer
	if _, _, err := WriteIndexDefs(&b2, rel); err != nil {
		t.Fatal(err)
	}
	if v := binary.LittleEndian.Uint32(b2.Bytes()[4:8]); v != 2 {
		t.Fatalf("relationship schema: format %d, want 2", v)
	}
	got, err := ReadIndexDefs(bytes.NewReader(b2.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Specs, rel) {
		t.Fatalf("round trip: %+v", got.Specs)
	}
	bad := append([]byte(nil), b2.Bytes()...)
	binary.LittleEndian.PutUint32(bad[4:8], 3)
	if _, err := ReadIndexDefs(bytes.NewReader(bad)); !errors.Is(err, ErrIndexDefsCorrupted) {
		t.Fatalf("unknown format word: %v", err)
	}
}

// TestIndexDefs_UnknownKindRejected (audit F6 of rmp #2166): a kind this build
// does not know (above the BSI kind 5 of rmp #3200), or a kind above btree in a
// format-1 file, fails the read.
func TestIndexDefs_UnknownKindRejected(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		kind    uint8
		version uint32
	}{{6, 2}, {255, 2}, {2, 1}, {4, 1}, {5, 1}} {
		var b bytes.Buffer
		if _, _, err := WriteIndexDefs(&b, []IndexDefSpec{{Kind: 0, Name: "a", Label: "L", Property: "p"}}); err != nil {
			t.Fatal(err)
		}
		raw := b.Bytes()
		binary.LittleEndian.PutUint32(raw[4:8], c.version)
		raw[12] = c.kind // the first record's kind byte follows magic, version and count
		if _, err := ReadIndexDefs(bytes.NewReader(raw)); !errors.Is(err, ErrIndexDefsCorrupted) {
			t.Errorf("kind %d in format %d: got %v, want ErrIndexDefsCorrupted", c.kind, c.version, err)
		}
	}
}
