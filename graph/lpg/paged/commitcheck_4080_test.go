package paged_test

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

var specs4080 = []paged.ConstraintSpec{
	{Name: "req", Token: "L", PropKey: "p", Entity: record.SchemaNodes, Kind: index.ConstraintNotNull},
	{Name: "typed", Token: "L", PropKey: "p", Entity: record.SchemaNodes, Kind: index.ConstraintPropertyType, TypeText: "INTEGER"},
	{Name: "uniq", Token: "L", PropKey: "q", Entity: record.SchemaNodes, Kind: index.ConstraintUnique},
	{Name: "relreq", Token: "T", PropKey: "p", Entity: record.SchemaRelationships, Kind: index.ConstraintNotNull},
}

// TestConstraintCreatedDuringATransaction_4080: the commit is checked against the constraints
// in force at the commit, also those that came after the write.
func TestConstraintCreatedDuringATransaction_4080(t *testing.T) {
	testfw.Begin(t)
	for _, spec := range specs4080 {
		t.Run(spec.Name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			g, err := paged.OpenInMemory(ctx, paged.Config[string, int64]{Codec: codec.String(), WeightCodec: codec.Int64Weight()}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = g.Close(ctx) }()
			tx, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// It violates each of the constraints.
			var ids [2]uint64
			for i := range ids {
				if ids[i], _, err = tx.CreateKeyedNode(ctx, fmt.Sprint("n", i), []string{"L"}, []paged.Property{{Key: "q", Value: lpg.Int64Value(1)}}); err != nil {
					t.Fatal(err)
				}
			}
			if spec.Name == "typed" {
				if err := tx.SetNodeProperty(ctx, ids[0], "p", lpg.StringValue("x")); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := tx.CreateRel(ctx, ids[0], ids[1], "T", 1, nil); err != nil {
				t.Fatal(err)
			}
			before := g.Constraints().Generation()
			created := make(chan error, 1)
			go func() {
				_, err := g.CreateConstraint(ctx, spec)
				created <- err
			}()
			for end := time.Now().Add(time.Minute); g.Constraints().Generation() == before; time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the constraint does not come into force")
				}
			}
			if err := tx.Commit(ctx); !errors.Is(err, index.ErrConstraintViolation) {
				t.Errorf("Commit = %v, want a constraint violation", err)
			}
			if err := <-created; err != nil {
				t.Errorf("CreateConstraint = %v", err)
			}
			if n, err := g.Order(ctx); n != 0 || err != nil {
				t.Errorf("%d nodes are stored, %v; want none", n, err)
			}
		})
	}
}

// TestCommitCheckOfTheFinalState_4080: a transaction may pass through a state that violates a
// constraint, and may delete what violates it.
func TestCommitCheckOfTheFinalState_4080(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g, err := paged.OpenInMemory(ctx, paged.Config[string, int64]{Codec: codec.String(), WeightCodec: codec.Int64Weight()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Close(ctx) }()
	for _, spec := range specs4080 {
		if _, err := g.CreateConstraint(ctx, spec); err != nil {
			t.Fatal(err)
		}
	}
	var id, kept uint64
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		var err error
		if id, _, err = tx.CreateKeyedNode(ctx, "a", []string{"L"}, nil); err != nil {
			return err
		}
		gone, _, err := tx.CreateKeyedNode(ctx, "b", []string{"L"}, nil)
		if err != nil {
			return err
		}
		rel, err := tx.CreateRel(ctx, id, gone, "T", 1, nil)
		if err != nil {
			return err
		}
		kept, err = tx.CreateRel(ctx, id, id, "T", 1, []paged.Property{{Key: "p", Value: lpg.Int64Value(1)}})
		return errors.Join(err, tx.DeleteRel(ctx, rel), tx.DeleteNode(ctx, gone), tx.SetNodeProperty(ctx, id, "p", lpg.Int64Value(1)))
	}); err != nil {
		t.Fatalf("a right final state: %v", err)
	}
	for name, change := range map[string]func(tx *paged.Tx[string, int64]) error{
		"removal": func(tx *paged.Tx[string, int64]) error { _, err := tx.RemoveNodeProperty(ctx, id, "p"); return err },
		"replacement": func(tx *paged.Tx[string, int64]) error {
			_, _, err := tx.EditNodeProperties(ctx, id, paged.PropEdit{Replace: true})
			return err
		},
		"removal from a relationship": func(tx *paged.Tx[string, int64]) error { _, err := tx.RemoveRelProperty(ctx, kept, "p"); return err },
		"replacement on a relationship": func(tx *paged.Tx[string, int64]) error {
			_, _, err := tx.EditRelProperties(ctx, kept, paged.PropEdit{Replace: true})
			return err
		},
		"relationship": func(tx *paged.Tx[string, int64]) error { _, err := tx.CreateRel(ctx, id, id, "T", 1, nil); return err },
		"another type": func(tx *paged.Tx[string, int64]) error { return tx.SetNodeProperty(ctx, id, "p", lpg.StringValue("x")) },
	} {
		if err := g.Update(ctx, change); !errors.Is(err, index.ErrConstraintViolation) {
			t.Errorf("%s = %v, want a constraint violation", name, err)
		}
	}
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		_, lerr := tx.RemoveLabel(ctx, id, "L")
		_, perr := tx.RemoveNodeProperty(ctx, id, "p")
		return errors.Join(lerr, perr)
	}); err != nil {
		t.Errorf("without the label: %v", err)
	}
}

// TestCommitCheckBesideSchemaChanges_4080: random transactions, right and wrong, run beside
// constraints that come and go, and then beside all of them. The store has no violation at the
// end.
func TestCommitCheckBesideSchemaChanges_4080(t *testing.T) {
	env := testfw.Begin(t)
	ctx, dir := t.Context(), t.TempDir()
	o, err := store.OpenCtx(ctx, dir, store.Options[string, int64]{Codec: codec.String(), WeightCodec: codec.Int64Weight()})
	if err != nil {
		t.Fatal(err)
	}
	g := o.Paged()
	var refused, committed, made atomic.Int64
	stop := make(chan struct{})
	var wg, ddl sync.WaitGroup
	expected := func(err error) bool {
		return err == nil || errors.Is(err, index.ErrConstraintViolation) || errors.Is(err, mvcc.ErrSerializationConflict) || errors.Is(err, paged.ErrNodeNotFound) || errors.Is(err, paged.ErrNodeDeleted)
	}
	writers := func(n int) {
		t.Helper()
		for range 3 {
			r := env.Fork()
			wg.Go(func() {
				for range n {
					write := func(tx *paged.Tx[string, int64]) error {
						var ids []uint64
						for range 1 + r.IntN(3) {
							id, _, err := tx.MergeNode(ctx, fmt.Sprint("n", r.IntN(12)))
							if err != nil {
								return err
							}
							ids = append(ids, id)
							switch r.IntN(6) {
							case 0:
								_, err = tx.AddLabel(ctx, id, "L")
							case 1:
								_, err = tx.RemoveLabel(ctx, id, "L")
							case 2:
								_, err = tx.RemoveNodeProperty(ctx, id, "p")
							case 3:
								err = tx.SetNodeProperty(ctx, id, "p", lpg.StringValue("x"))
							case 4:
								err = tx.SetNodeProperty(ctx, id, "q", lpg.Int64Value(int64(r.IntN(6))))
							default:
								err = tx.SetNodeProperty(ctx, id, "p", lpg.Int64Value(1))
							}
							if err != nil {
								return err
							}
						}
						if r.IntN(8) == 0 {
							var ps []paged.Property
							if r.IntN(2) == 0 {
								ps = []paged.Property{{Key: "p", Value: lpg.Int64Value(1)}}
							}
							_, err := tx.CreateRel(ctx, ids[0], ids[len(ids)-1], "T", 1, ps)
							return err
						}
						return nil
					}
					var err error
					if r.IntN(2) == 0 {
						err = g.Update(ctx, write)
					} else if tx, berr := g.Begin(ctx); berr != nil {
						err = berr
					} else if err = write(tx); err != nil {
						err = errors.Join(err, tx.Rollback(ctx))
					} else {
						err = tx.Commit(ctx)
					}
					switch {
					case err == nil:
						committed.Add(1)
					case errors.Is(err, index.ErrConstraintViolation):
						refused.Add(1)
					case !expected(err):
						t.Errorf("write: %v", err)
						return
					}
				}
			})
		}
	}
	r := env.Fork()
	ids := map[string]uint32{}
	// clean removes every node, so that any constraint can be created.
	clean := func() error {
		return g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
			for n := range 12 {
				id, ok, err := tx.NodeID(ctx, fmt.Sprint("n", n))
				if err != nil {
					return err
				}
				if ok {
					if err := tx.DetachDeleteNode(ctx, id); err != nil {
						return err
					}
				}
			}
			return nil
		})
	}
	ddl.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			spec := specs4080[r.IntN(len(specs4080))]
			var err error
			if id, ok := ids[spec.Name]; ok {
				if err = g.Update(ctx, func(tx *paged.Tx[string, int64]) error { return tx.DropSchema(ctx, id) }); err == nil {
					delete(ids, spec.Name)
				}
			} else {
				if err = clean(); err == nil {
					var id uint32
					if id, err = g.CreateConstraint(ctx, spec); err == nil {
						ids[spec.Name] = id
						made.Add(1)
					}
				}
			}
			if !expected(err) {
				t.Errorf("schema change of %s: %v", spec.Name, err)
				return
			}
		}
	})
	writers(300)
	wg.Wait()
	close(stop)
	ddl.Wait()
	if err := clean(); err != nil {
		t.Fatal(err)
	}
	for _, spec := range specs4080 {
		if _, ok := ids[spec.Name]; !ok {
			if _, err := g.CreateConstraint(ctx, spec); err != nil {
				t.Fatal(err)
			}
		}
	}
	writers(100)
	wg.Wait()
	env.Logf("%d committed, %d refused, %d constraints made", committed.Load(), refused.Load(), made.Load())
	if committed.Load() == 0 || refused.Load() == 0 || made.Load() == 0 {
		t.Errorf("%d committed, %d refused, %d constraints made: the test shows too little", committed.Load(), refused.Load(), made.Load())
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	if rep, err := check.Verify(ctx, dir, check.VerifyOptions{CrossReferences: true}); err != nil || !rep.OK() || rep.StaleIndexEntries != 0 {
		t.Fatalf("the store is not sound: %v, %v", rep, err)
	}
}

// TestRefusedCommitEndsTheTransaction_4080: a commit that the check refuses has ended the
// transaction. To end it again returns ErrTxDone, and changes nothing for the transaction that
// has got its working memory meanwhile: neither what that one wrote nor what is checked of it.
func TestRefusedCommitEndsTheTransaction_4080(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g, err := paged.OpenInMemory(ctx, paged.Config[string, int64]{Codec: codec.String(), WeightCodec: codec.Int64Weight()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Close(ctx) }()
	for _, spec := range specs4080 {
		if _, err := g.CreateConstraint(ctx, spec); err != nil {
			t.Fatal(err)
		}
	}
	begin := func(key string, props ...paged.Property) *paged.Tx[string, int64] {
		t.Helper()
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := tx.CreateKeyedNode(ctx, key, []string{"L"}, props); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	right := paged.Property{Key: "p", Value: lpg.Int64Value(1)}
	ends := map[string]func(*paged.Tx[string, int64]) error{
		"Commit":   func(tx *paged.Tx[string, int64]) error { return tx.Commit(ctx) },
		"Rollback": func(tx *paged.Tx[string, int64]) error { return tx.Rollback(ctx) },
	}
	stored := uint64(0)
	for name, again := range ends {
		for _, wrong := range []bool{false, true} { // what the second transaction writes
			refused := begin("bad")
			if err := refused.Commit(ctx); !errors.Is(err, index.ErrConstraintViolation) {
				t.Fatalf("Commit = %v, want a constraint violation", err)
			}
			key := fmt.Sprint(name, wrong)
			var other *paged.Tx[string, int64]
			if wrong {
				other = begin(key)
			} else {
				other = begin(key, right)
			}
			if err := again(refused); !errors.Is(err, paged.ErrTxDone) {
				t.Errorf("%s after the refused commit = %v, want ErrTxDone", name, err)
			}
			if d := refused.CountDeltas(); d != nil {
				t.Errorf("the refused transaction still has %d count deltas", d.Len())
			}
			err := other.Commit(ctx)
			if wrong && !errors.Is(err, index.ErrConstraintViolation) {
				t.Errorf("a wrong transaction beside the %s = %v, want a constraint violation", name, err)
			}
			if !wrong {
				stored++
				if err != nil {
					t.Errorf("a right transaction beside the %s = %v", name, err)
				}
			}
			if n, err := g.Order(ctx); n != stored || err != nil {
				t.Errorf("%d nodes are stored, %v; want %d", n, err, stored)
			}
		}
	}
}
