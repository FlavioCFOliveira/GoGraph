package txn

// op_record_v4_test.go — the OpRecordV4 marker is written for exactly the
// property-type constraint frames (rmp #2202).

import (
	"testing"
)

func TestOpRecordMarker(t *testing.T) {
	t.Parallel()
	codec, wcodec := NewStringCodec(), NewFloat64WeightCodec()
	cases := []struct {
		op   Op[string, float64]
		want uint8
	}{
		{Op[string, float64]{Kind: OpCreateConstraint, ConstraintKind: ConstraintPropertyType, Label: "L", Key: "p", ConstraintName: "c", PropertyType: "INTEGER"}, OpRecordV4},
		{Op[string, float64]{Kind: OpDropConstraint, ConstraintKind: ConstraintPropertyType, Label: "L", Key: "p", ConstraintName: "c"}, OpRecordV4},
		{Op[string, float64]{Kind: OpCreateConstraint, ConstraintKind: ConstraintNotNull, Label: "L", Key: "p", ConstraintName: "c"}, OpRecordV3},
		{Op[string, float64]{Kind: OpCreateConstraint, ConstraintKind: ConstraintUnique, Label: "L", Key: "p", ConstraintName: "c"}, OpRecordV3},
		{Op[string, float64]{Kind: OpAddNode, Src: "n"}, OpRecordV3},
		// Relationship index kinds (rmp #2166) would read as a node btree in an
		// older build; node kinds and every DROP INDEX (by name) stay v3.
		{Op[string, float64]{Kind: OpCreateIndex, IndexKind: IndexKindRelHash, Label: "T", Key: "w", ConstraintName: "i"}, OpRecordV4},
		{Op[string, float64]{Kind: OpCreateIndex, IndexKind: IndexKindRelBTree, Label: "T", Key: "w", ConstraintName: "i"}, OpRecordV4},
		{Op[string, float64]{Kind: OpCreateIndex, IndexKind: IndexKindRelLookup, ConstraintName: "i"}, OpRecordV4},
		{Op[string, float64]{Kind: OpCreateIndex, IndexKind: IndexKindBSI, Label: "L", Key: "p", ConstraintName: "i"}, OpRecordV4},
		{Op[string, float64]{Kind: OpCreateIndex, IndexKind: IndexKindBTree, Label: "L", Key: "p", ConstraintName: "i"}, OpRecordV3},
		{Op[string, float64]{Kind: OpDropIndex, ConstraintName: "i"}, OpRecordV3},
	}
	for _, tc := range cases {
		b, err := encodeOpTypedV3Into(nil, tc.op, 7, codec, wcodec, maxWALValueLen)
		if err != nil {
			t.Fatal(err)
		}
		if b[0] != tc.want {
			t.Errorf("op %+v: marker %#x, want %#x", tc.op, b[0], tc.want)
		}
	}
	// The typed body ends with the uint16-prefixed type text.
	b, _ := encodeOpTypedV3Into(nil, cases[0].op, 7, codec, wcodec, maxWALValueLen)
	if tail := string(b[len(b)-len("INTEGER")-2:]); tail != "\x07\x00INTEGER" {
		t.Errorf("typed body tail %q", tail)
	}
}

func TestCreatePropertyTypeConstraint_RejectsOverlongType(t *testing.T) {
	t.Parallel()
	tx := &Tx[string, float64]{}
	long := make([]byte, maxWALSchemaStringLen+1)
	if err := tx.CreatePropertyTypeConstraint("L", "p", "c", string(long)); err == nil {
		t.Fatal("an over-long type text was staged")
	}
}
