package paged_test

// failed_build_4038_test.go — what a CREATE that fails while it reads the existing data
// leaves, and a DROP that meets a build (rmp #4038).

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

type (
	graph4038 = paged.Graph[int, int64]
	tx4038    = paged.Tx[int, int64]
)

// open4038 returns a graph with n nodes L, each with its own value of p, and their ids.
func open4038(t *testing.T, opts *paged.Options, n int) (*graph4038, []uint64) {
	t.Helper()
	ctx := t.Context()
	g, err := paged.OpenInMemory[int, int64](ctx, paged.Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()}, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.WithoutCancel(ctx)); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	var ids []uint64
	if err := g.Update(ctx, func(tx *tx4038) error {
		ids = ids[:0]
		for i := range n {
			id, err := tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: value.Int64Value(int64(i))}})
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return g, ids
}

// creates are the statements that build.
var creates = map[string]func(ctx context.Context, g *graph4038) error{
	"index": func(ctx context.Context, g *graph4038) error {
		_, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "x", Token: "L", PropKey: "p", Entity: record.SchemaNodes, Kind: 2})
		return err
	},
	"constraint": func(ctx context.Context, g *graph4038) error {
		_, err := g.CreateConstraint(ctx, paged.ConstraintSpec{Name: "x", Token: "L", PropKey: "p", Entity: record.SchemaNodes, Kind: index.ConstraintUnique})
		return err
	},
}

// definitions returns the definitions of g.
func definitions(t *testing.T, g *graph4038) (defs []record.SchemaDef) {
	t.Helper()
	for def, err := range g.Components().Schema.All(t.Context()) {
		if err != nil {
			t.Fatal(err)
		}
		defs = append(defs, def)
	}
	return defs
}

func begin4038(t *testing.T, g *graph4038) *tx4038 {
	t.Helper()
	tx, err := g.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func rollback4038(t *testing.T, tx *tx4038) {
	t.Helper()
	if err := tx.Rollback(t.Context()); err != nil {
		t.Error(err)
	}
}

// heldBuild starts create under ctx while a snapshot is open, and returns once the build waits for
// that snapshot: it has committed its definition and the fence after it. The transaction
// that holds the snapshot releases the build when it ends.
func heldBuild(ctx context.Context, t *testing.T, g *graph4038, create func(context.Context, *graph4038) error) (holder *tx4038, built chan error) {
	t.Helper()
	holder, built = begin4038(t, g), make(chan error, 1)
	from := g.SchemaGeneration()
	go func() { built <- create(ctx, g) }()
	for deadline := time.Now().Add(20 * time.Second); g.SchemaGeneration() < from+2; time.Sleep(time.Millisecond) {
		if len(built) > 0 || time.Now().After(deadline) {
			t.Fatal("the build did not reach its wait")
		}
	}
	return holder, built
}

// TestFailedBuildLeavesNoDefinition: a build fails while other writers have used up a bound.
// Its definition is dropped at once although the undo space is still full; when the drop
// cannot even begin, because the commit-status rings are full, the same CREATE succeeds
// once they are free.
func TestFailedBuildLeavesNoDefinition(t *testing.T) {
	for _, c := range []struct {
		name  string
		opts  paged.Options
		value int
		want  error
		left  int // definitions left while the bound is used up
	}{
		{"undo space", paged.Options{Streams: 32, UndoSpaceLimit: 1 << 20, MaxTxUndoBytes: 1 << 19}, 500, undo.ErrUndoSpace, 0},
		{"commit-status rings", paged.Options{Streams: 1}, 8, mvcc.ErrNoUndoStream, 1},
	} {
		for kind, create := range creates {
			t.Run(c.name+"/"+kind, func(t *testing.T) {
				testfw.Begin(t)
				ctx := t.Context()
				g, _ := open4038(t, &c.opts, 10)
				building, cancel := context.WithCancel(ctx)
				defer cancel()
				holder, built := heldBuild(building, t, g, create) // its snapshot also keeps the history of the writes below
				var id uint64
				if err := g.Update(ctx, func(tx *tx4038) (err error) { id, err = tx.CreateNode(ctx, nil, nil); return err }); err != nil {
					t.Fatal(err)
				}
				var refused error
				for n := 0; refused == nil; n++ {
					refused = g.Update(ctx, func(tx *tx4038) error {
						return tx.SetNodeProperty(ctx, id, "q", value.StringValue(strings.Repeat(string(rune('a'+n%26)), c.value)))
					})
				}
				if !errors.Is(refused, c.want) {
					t.Fatalf("%v, want %v", refused, c.want)
				}
				cancel()
				if err := <-built; !errors.Is(err, context.Canceled) {
					t.Fatalf("the cancelled build: %v", err)
				}
				if defs := definitions(t, g); len(defs) != c.left {
					t.Errorf("definitions beside the full bound: %+v, want %d", defs, c.left)
				}

				rollback4038(t, holder)
				for deadline := time.Now().Add(20 * time.Second); g.Health() != nil; time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("Health after the snapshot ended: %v", g.Health())
					}
				}
				if err := create(ctx, g); err != nil {
					t.Fatalf("the same CREATE: %v", err)
				}
				if defs := definitions(t, g); len(defs) != 1 || defs[0].State != record.SchemaOnline {
					t.Errorf("definitions at the end: %+v, want one ONLINE", defs)
				}
			})
		}
	}
}

// TestDropDuringBuildLeavesNoDefinition: a DROP commits while a build waits. The CREATE
// fails, reports no failed drop of its own, and leaves nothing.
func TestDropDuringBuildLeavesNoDefinition(t *testing.T) {
	for kind, create := range creates {
		t.Run(kind, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			g, _ := open4038(t, nil, 10)
			holder, built := heldBuild(ctx, t, g, create)
			id := definitions(t, g)[0].ID
			if err := g.Update(ctx, func(tx *tx4038) error { return tx.DropSchema(ctx, id) }); err != nil {
				t.Fatalf("DROP during the build: %v", err)
			}
			rollback4038(t, holder)
			if err := <-built; err == nil || strings.Contains(err.Error(), "drop failed schema definition") {
				t.Errorf("the CREATE: %v, want the error of the build alone", err)
			}
			if defs := definitions(t, g); len(defs) != 0 {
				t.Errorf("definitions left: %+v", defs)
			}
		})
	}
}

// TestDropWaitsForAStepOfTheBuild: a DROP that meets a step of a build being committed
// waits for it. It failed with record.ErrSchemaConflict. For an explicit transaction, which
// may stay open, it still does.
func TestDropWaitsForAStepOfTheBuild(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g, _ := open4038(t, nil, 1)
	if err := creates["index"](ctx, g); err != nil {
		t.Fatal(err)
	}
	id := definitions(t, g)[0].ID
	drop := func(tx *tx4038) error { return tx.DropSchema(ctx, id) }

	explicit := begin4038(t, g)
	if err := explicit.SetSchemaState(ctx, id, record.SchemaOnline); err != nil {
		t.Fatal(err)
	}
	if err := g.Update(ctx, drop); !errors.Is(err, record.ErrSchemaConflict) {
		t.Errorf("DROP beside an explicit transaction: %v, want ErrSchemaConflict", err)
	}
	rollback4038(t, explicit)

	wrote, finish, step := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		first := true
		step <- g.Update(ctx, func(tx *tx4038) error {
			err := tx.SetSchemaState(ctx, id, record.SchemaOnline)
			if first {
				first = false
				close(wrote)
				<-finish
			}
			return err
		})
	}()
	<-wrote
	dropped := make(chan error, 1)
	go func() { dropped <- g.Update(ctx, drop) }()
	select {
	case err := <-dropped:
		t.Errorf("DROP did not wait for the step: %v", err)
		close(finish)
	case <-time.After(50 * time.Millisecond):
		close(finish)
		if err := <-dropped; err != nil {
			t.Errorf("DROP after the step: %v", err)
		}
	}
	if err := <-step; err != nil {
		t.Errorf("the step: %v", err)
	}
}
