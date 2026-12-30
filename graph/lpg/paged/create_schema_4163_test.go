package paged_test

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestCreateSchemaRefusesANameInUse_4163: Tx.CreateSchema refuses the name of a committed definition and of
// one the transaction made, and accepts that of one the transaction dropped.
func TestCreateSchemaRefusesANameInUse_4163(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open4019(t, nil)
	nodes4019(t, g, 3)
	id, err := create4019(ctx, g) // "x"
	if err != nil {
		t.Fatal(err)
	}
	lookup := func(name string) record.SchemaDef {
		return record.SchemaDef{Name: name, Kind: record.SchemaIndex, Entity: record.SchemaRelationships, SubKind: 5, State: record.SchemaOnline, PropKeyID: record.NoPropKey}
	}
	create := func(tx *paged.Tx[int, int64], name string, refused bool) {
		_, err := tx.CreateSchema(ctx, lookup(name))
		if exists := (*paged.SchemaExistsError)(nil); errors.As(err, &exists) != refused || !refused && err != nil {
			t.Errorf("CreateSchema(%q) = %v, want refused: %t", name, err, refused)
		}
	}
	if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		create(tx, "x", true)
		create(tx, "y", false)
		create(tx, "y", true)
		if err := tx.DropSchema(ctx, id); err != nil {
			return err
		}
		create(tx, "x", false)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
