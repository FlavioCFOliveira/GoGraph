package recovery

// op_record_v4_test.go — the property-type constraint record and its version
// gate (rmp #2202, docs/design-schema-indexes-376.md §2.1).
//
// A frame carrying a property-type constraint is written with the
// txn.OpRecordV4 marker. This build replays it. A build that predates the
// marker must REFUSE the store rather than replay the record as a NOT NULL
// constraint: its Decode has no 0xFB case, so the frame reaches the default
// branch. The rejectOpRecordV4Key context switch reproduces exactly that
// dispatch (decodeWith(payload, false) is the pre-#2202 switch), so the open
// below is what such a build does with the same directory.

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

func v4Opts() Options[string, float64] {
	return Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()}
}

// writeV4Store builds a store whose WAL holds a property-type constraint, a
// NOT NULL constraint and one node, and returns its directory.
func writeV4Store(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	w, err := wal.Open(filepath.Join(dir, "wal"))
	if err != nil {
		t.Fatal(err)
	}
	g := lpg.New[string, float64](adjlist.Config{})
	store := txn.NewStoreWithOptions[string, float64](g, w, txn.Options[string, float64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
	})
	tx := store.Begin()
	if err := tx.CreatePropertyTypeConstraint("P", "age", "age_type", "INTEGER | FLOAT"); err != nil {
		t.Fatal(err)
	}
	if err := tx.CreateConstraint(txn.ConstraintNotNull, "P", "id", "id_nn"); err != nil {
		t.Fatal(err)
	}
	if err := tx.AddNode("n1"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestOpRecordV4_ReplayedByThisBuild: the record round-trips with its type,
// and the store-direct set carries the type for the engine's safety net.
func TestOpRecordV4_ReplayedByThisBuild(t *testing.T) {
	t.Parallel()
	res, err := Open[string, float64](writeV4Store(t), v4Opts())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	var typed *ConstraintRecord
	for i := range res.Constraints {
		if res.Constraints[i].Kind == txn.ConstraintPropertyType {
			typed = &res.Constraints[i]
		}
	}
	if typed == nil || typed.Label != "P" || typed.Property != "age" || typed.Name != "age_type" || typed.PropertyType != "INTEGER | FLOAT" {
		t.Fatalf("recovered constraints %+v", res.Constraints)
	}
	if len(res.Constraints) != 2 {
		t.Fatalf("want 2 constraints, got %+v", res.Constraints)
	}
	found := false
	for _, sc := range res.Graph.StoreConstraints() {
		if sc.Kind == uint8(txn.ConstraintPropertyType) && sc.PropertyType == "INTEGER | FLOAT" {
			found = true
		}
	}
	if !found {
		t.Fatalf("store-direct set lost the type: %+v", res.Graph.StoreConstraints())
	}
	if id, ok := res.Graph.AdjList().Mapper().Lookup("n1"); !ok || !res.Graph.NodeExistsAsOf(id, nil) {
		t.Fatal("the transaction's node was not replayed")
	}
}

// TestOpRecordV4_RefusedByPredatingReader: the same directory, opened with the
// dispatch of a build that predates the marker, is refused fail-stop.
func TestOpRecordV4_RefusedByPredatingReader(t *testing.T) {
	t.Parallel()
	dir := writeV4Store(t)
	ctx := context.WithValue(context.Background(), rejectOpRecordV4Key{}, true)
	_, err := OpenCtx[string, float64](ctx, dir, v4Opts())
	if !errors.Is(err, ErrUnsupportedRecordVersion) {
		t.Fatalf("predating reader: got %v, want ErrUnsupportedRecordVersion", err)
	}
	if !tailErrIsOpenFatal(err) {
		t.Fatalf("the refusal must be fail-stop: %v", err)
	}
}

// TestOpRecordV4_OnlyTypedFramesCarryTheMarker: a store with no property-type
// constraint carries no v4 frame, so every older build still opens it.
func TestOpRecordV4_OnlyTypedFramesCarryTheMarker(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	w, err := wal.Open(filepath.Join(dir, "wal"))
	if err != nil {
		t.Fatal(err)
	}
	g := lpg.New[string, float64](adjlist.Config{})
	store := txn.NewStoreWithOptions[string, float64](g, w, txn.Options[string, float64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
	})
	tx := store.Begin()
	if err := tx.CreateConstraint(txn.ConstraintUnique, "P", "id", "u"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), rejectOpRecordV4Key{}, true)
	res, err := OpenCtx[string, float64](ctx, dir, v4Opts())
	if err != nil {
		t.Fatalf("a store without typed records must open under the predating reader: %v", err)
	}
	if len(res.Constraints) != 1 {
		t.Fatalf("constraints %+v", res.Constraints)
	}
}

// TestDecodeConstraintBody_TypedTruncated: a typed body cut before its type
// text is a torn record, not a NOT NULL constraint.
func TestDecodeConstraintBody_TypedTruncated(t *testing.T) {
	t.Parallel()
	body := []byte{byte(txn.ConstraintPropertyType), 1, 0, 'P', 1, 0, 'a', 1, 0, 'n'}
	if _, ok := decodeConstraintBody(txn.OpCreateConstraint, body); ok {
		t.Fatal("a typed body without its type decoded")
	}
	full := append(append([]byte(nil), body...), 3, 0, 'I', 'N', 'T')
	rec, ok := decodeConstraintBody(txn.OpCreateConstraint, full)
	if !ok || rec.PropertyType != "INT" || rec.Kind != txn.ConstraintPropertyType {
		t.Fatalf("got %+v %v", rec, ok)
	}
}

// TestOpRecordV4_RelationshipIndexRefusedByPredatingReader: a relationship
// index definition (rmp #2166) is replayed by this build and refused by one
// that predates the marker, which would read it as a node btree.
func TestOpRecordV4_RelationshipIndexRefusedByPredatingReader(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	w, err := wal.Open(filepath.Join(dir, "wal"))
	if err != nil {
		t.Fatal(err)
	}
	g := lpg.New[string, float64](adjlist.Config{})
	store := txn.NewStoreWithOptions[string, float64](g, w, txn.Options[string, float64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
	})
	tx := store.Begin()
	if err := tx.CreateIndex(txn.IndexKindRelBTree, "T", "w", "tw"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	res, err := Open[string, float64](dir, v4Opts())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if len(res.Indexes) != 1 || res.Indexes[0].Kind != txn.IndexKindRelBTree || res.Indexes[0].Label != "T" {
		t.Fatalf("recovered indexes %+v", res.Indexes)
	}
	ctx := context.WithValue(context.Background(), rejectOpRecordV4Key{}, true)
	if _, err := OpenCtx[string, float64](ctx, dir, v4Opts()); !errors.Is(err, ErrUnsupportedRecordVersion) || !tailErrIsOpenFatal(err) {
		t.Fatalf("predating reader: got %v, want a fail-stop ErrUnsupportedRecordVersion", err)
	}
}

// TestDecode_UnknownIndexKindRefused (audit F6 of rmp #2166): a CREATE INDEX
// record of a kind this build does not know is refused fail-stop, never read as
// some other index.
func TestDecode_UnknownIndexKindRefused(t *testing.T) {
	t.Parallel()
	body := []byte{byte(txn.IndexKindBSI) + 1, 1, 0, 'i', 0, 0, 0, 0}
	for _, marker := range []byte{txn.OpRecordV3, txn.OpRecordV4} {
		payload := append([]byte{marker, byte(txn.OpCreateIndex), 1, 0, 0, 0, 0, 0, 0, 0}, body...)
		_, err := Decode(payload)
		if !errors.Is(err, ErrUnsupportedRecordVersion) || !tailErrIsOpenFatal(err) {
			t.Errorf("marker %#x: got %v, want a fail-stop ErrUnsupportedRecordVersion", marker, err)
		}
	}
	for _, k := range []txn.IndexKind{txn.IndexKindRelLookup, txn.IndexKindBSI} {
		ok := append([]byte{txn.OpRecordV4, byte(txn.OpCreateIndex), 1, 0, 0, 0, 0, 0, 0, 0}, byte(k), 1, 0, 'i', 0, 0, 0, 0)
		if _, err := Decode(ok); err != nil {
			t.Fatalf("known kind %d was refused: %v", k, err)
		}
	}
}
