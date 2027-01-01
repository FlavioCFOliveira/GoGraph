package paged_test

import (
	"errors"
	"fmt"
	"maps"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestEditPropertiesContract pins what the callers of the two edit methods rely on, for
// nodes and relationships: one version for the whole edit, the last value of a repeated
// key, a key in both lists is set, a key the entity does not have is no error and changes
// nothing, a name nothing ever had gets no token, and a rollback restores all.
func TestEditPropertiesContract(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openKeyed(t)
	val := lpg.Int64Value
	set := func(kv ...any) (ps []paged.Property) {
		for i := 0; i < len(kv); i += 2 {
			ps = append(ps, paged.Property{Key: kv[i].(string), Value: val(int64(kv[i+1].(int)))})
		}
		return ps
	}
	var node, rel uint64
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) (err error) {
		if node, err = tx.CreateNode(ctx, nil, set("a", 1, "b", 2, "c", 3)); err != nil {
			return err
		}
		rel, err = tx.CreateRel(ctx, node, node, "R", 0, set("a", 1, "b", 2, "c", 3))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, entity := range []struct {
		name string
		edit func(tx *paged.Tx[string, int64], e paged.PropEdit) (had, removed int, err error)
		init func(pc *kernel.PropertyCursor, tx *paged.Tx[string, int64]) (bool, error)
	}{
		{"node", func(tx *paged.Tx[string, int64], e paged.PropEdit) (int, int, error) {
			return tx.EditNodeProperties(ctx, node, e)
		}, func(pc *kernel.PropertyCursor, tx *paged.Tx[string, int64]) (bool, error) {
			return pc.InitNode(ctx, tx.Snapshot(), node)
		}},
		{"relationship", func(tx *paged.Tx[string, int64], e paged.PropEdit) (int, int, error) {
			return tx.EditRelProperties(ctx, rel, e)
		}, func(pc *kernel.PropertyCursor, tx *paged.Tx[string, int64]) (bool, error) {
			return pc.InitRel(ctx, tx.Snapshot(), rel)
		}},
	} {
		read := func(tx *paged.Tx[string, int64]) map[string]int64 {
			t.Helper()
			pc := g.Kernel().PropertyCursor()
			defer pc.Close()
			ok, err := entity.init(pc, tx)
			if err != nil || !ok {
				t.Fatalf("%s: %t, %v", entity.name, ok, err)
			}
			out := map[string]int64{}
			for pc.Next() {
				key, _, err := g.Tokens().Resolve(ctx, record.TokenPropKey, pc.Key())
				if err != nil {
					t.Fatal(err)
				}
				v, err := pc.Value()
				if err != nil {
					t.Fatal(err)
				}
				out[key], _ = v.Int64()
			}
			if err := pc.Err(); err != nil {
				t.Fatal(err)
			}
			return out
		}
		start := map[string]int64{"a": 1, "b": 2, "c": 3}
		for _, c := range []struct {
			name         string
			edit         paged.PropEdit
			want         map[string]int64
			had, removed int
			records      uint64 // of undo: one for the version, none without a change
		}{
			{"set, remove and add", paged.PropEdit{Set: set("a", 9, "d", 4), Remove: []string{"b"}}, map[string]int64{"a": 9, "c": 3, "d": 4}, 1, 1, 1},
			{"the last value of a key", paged.PropEdit{Set: set("a", 7, "a", 8, "a", 9)}, map[string]int64{"a": 9, "b": 2, "c": 3}, 1, 0, 1},
			{"a key in both lists", paged.PropEdit{Set: set("a", 9), Remove: []string{"a", "b", "b"}}, map[string]int64{"a": 9, "c": 3}, 1, 1, 1},
			{"absent keys", paged.PropEdit{Remove: []string{"d", "never_" + entity.name}}, start, 0, 0, 0},
			{"the values it has", paged.PropEdit{Set: set("a", 1), Remove: []string{"d"}}, start, 1, 0, 0},
			{"nothing", paged.PropEdit{}, start, 0, 0, 0},
			{"replace", paged.PropEdit{Set: set("c", 3, "d", 4), Replace: true}, map[string]int64{"c": 3, "d": 4}, 1, 2, 1},
			{"replace by nothing", paged.PropEdit{Replace: true}, map[string]int64{}, 0, 3, 1},
		} {
			undone := errors.New("undone")
			err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
				// The first write of a transaction has records of its own.
				if _, err := tx.CreateNode(ctx, nil, nil); err != nil {
					return err
				}
				before := g.Components().Undo.Stats().Records
				had, removed, err := entity.edit(tx, c.edit)
				if err != nil {
					return err
				}
				if n := g.Components().Undo.Stats().Records - before; n != c.records {
					t.Errorf("%s, %s: %d undo records, want %d", entity.name, c.name, n, c.records)
				}
				if had != c.had || removed != c.removed {
					t.Errorf("%s, %s: had %d, removed %d, want %d and %d", entity.name, c.name, had, removed, c.had, c.removed)
				}
				if got := read(tx); !maps.Equal(got, c.want) {
					t.Errorf("%s, %s: %v, want %v", entity.name, c.name, got, c.want)
				}
				return undone
			})
			if !errors.Is(err, undone) {
				t.Fatalf("%s, %s: %v", entity.name, c.name, err)
			}
			if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
				if got := read(tx); !maps.Equal(got, start) {
					return fmt.Errorf("%v after the rollback, want %v", got, start)
				}
				return nil
			}); err != nil {
				t.Errorf("%s, %s: %v", entity.name, c.name, err)
			}
		}
		if _, found, err := g.Tokens().Lookup(ctx, record.TokenPropKey, "never_"+entity.name); err != nil || found {
			t.Errorf("%s: a key that was only removed has a token: %t, %v", entity.name, found, err)
		}
	}
}
