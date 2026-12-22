package mvcc

// stores_schema_test.go — a schema conflict has its own series (rmp #3765).

import (
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestConflictStores_SchemaConflictCountsUnderSchema drives a schema conflict,
// shaped exactly as store/record's SchemaStore returns it (a sentinel wrapping
// a *Conflict whose Store is "schema"), through the attribution the paged
// rollback performs — errors.As, ConflictStoreIndex, WriteCounters.Conflict —
// and asserts it lands in the schema bucket and not in StoreOther.
func TestConflictStores_SchemaConflictCountsUnderSchema(t *testing.T) {
	testfw.Begin(t)
	errSchemaConflict := errors.New("record: schema write conflict")
	err := fmt.Errorf("%w: schema id %d: %w", errSchemaConflict, 7,
		&Conflict{Store: "schema", HeadTS: TxIDBase + 1, TxID: TxIDBase + 2})

	var c *Conflict
	if !errors.As(err, &c) {
		t.Fatalf("errors.As(%v, *Conflict) = false", err)
	}
	var wc WriteCounters
	wc.Conflict(ConflictStoreIndex(c.Store))
	got := wc.Load()

	// The literal is the name store/record emits; StoreSchema must equal it.
	schema, other := ConflictStoreIndex("schema"), ConflictStoreIndex(StoreOther)
	if schema == other {
		t.Fatalf("store %q resolves to the StoreOther bucket: schema conflicts lose their attribution", "schema")
	}
	if got.ByStore[schema] != 1 || got.ByStore[other] != 0 || got.Conflicts != 1 {
		t.Fatalf("after one schema conflict: schema=%d other=%d total=%d, want 1, 0, 1",
			got.ByStore[schema], got.ByStore[other], got.Conflicts)
	}
	if m := ConflictStoreMetric(schema); m != "schema" {
		t.Fatalf("schema bucket publishes under suffix %q, want %q", m, "schema")
	}
}
