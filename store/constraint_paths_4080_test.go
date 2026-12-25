package store_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/graphml"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// kinds4080 are the constraints on (:L).p, and a value that violates each beside the node
// "good", which holds 7. A value of nil is a node without the property.
var kinds4080 = map[string]struct {
	kind index.ConstraintKind
	typ  string
	bad  any
}{
	"NOT NULL": {index.ConstraintNotNull, "", nil},
	"TYPE":     {index.ConstraintPropertyType, "INTEGER", "x"},
	"UNIQUE":   {index.ConstraintUnique, "", 7},
}

func prop4080(v any) (lpg.PropertyValue, bool) {
	switch v := v.(type) {
	case int:
		return lpg.Int64Value(int64(v)), true
	case string:
		return lpg.StringValue(v), true
	}
	return lpg.PropertyValue{}, false
}

// writers4080 are the write paths that take any weight. Each makes the node key with label L and
// property p = v.
func writers4080[W any]() map[string]func(ctx context.Context, o *store.Opened[string, W], key string, v any) error {
	type O = *store.Opened[string, W]
	create := func(ctx context.Context, tx *paged.Tx[string, W], key string, v any) error {
		var ps []paged.Property
		if pv, ok := prop4080(v); ok {
			ps = append(ps, paged.Property{Key: "p", Value: pv})
		}
		_, _, err := tx.CreateKeyedNode(ctx, key, []string{"L"}, ps)
		return err
	}
	edit := func(ctx context.Context, tx *paged.Tx[string, W], key string, v any) error {
		id, _, err := tx.MergeNode(ctx, key)
		if err != nil {
			return err
		}
		if _, err := tx.AddLabels(ctx, id, []string{"L", "M"}); err != nil {
			return err
		}
		if pv, ok := prop4080(v); ok {
			return tx.SetNodeProperties(ctx, id, []paged.Property{{Key: "p", Value: pv}})
		}
		return nil
	}
	return map[string]func(ctx context.Context, o O, key string, v any) error{
		"lpg one write at a time": func(_ context.Context, o O, key string, v any) error {
			if pv, ok := prop4080(v); ok {
				if err := o.Graph().SetNodeProperty(key, "p", pv); err != nil {
					return err
				}
			}
			return o.Graph().SetNodeLabel(key, "L")
		},
		"lpg.ApplyVersionedCtx": func(ctx context.Context, o O, key string, v any) error {
			return o.Graph().ApplyVersionedCtx(ctx, func(tx lpg.WriteTx) error {
				w := o.Graph().Writer(tx)
				if pv, ok := prop4080(v); ok {
					if err := w.SetNodeProperty(key, "p", pv); err != nil {
						return err
					}
				}
				return w.SetNodeLabel(key, "L")
			})
		},
		"txn.Store": func(ctx context.Context, o O, key string, v any) error {
			tx := o.Store().Begin()
			err := tx.SetNodeLabel(key, "L")
			if pv, ok := prop4080(v); ok && err == nil {
				err = tx.SetNodeProperty(key, "p", pv)
			}
			return cmp.Or(err, tx.CommitCtx(ctx))
		},
		"paged.Update": func(ctx context.Context, o O, key string, v any) error {
			return o.Paged().Update(ctx, func(tx *paged.Tx[string, W]) error { return create(ctx, tx, key, v) })
		},
		"paged.Update, edits": func(ctx context.Context, o O, key string, v any) error {
			return o.Paged().Update(ctx, func(tx *paged.Tx[string, W]) error { return edit(ctx, tx, key, v) })
		},
		"paged.Begin": func(ctx context.Context, o O, key string, v any) error {
			tx, err := o.Paged().Begin(ctx)
			if err != nil {
				return err
			}
			if err := create(ctx, tx, key, v); err != nil {
				return errors.Join(err, tx.Rollback(ctx))
			}
			return tx.Commit(ctx)
		},
	}
}

// refused4080 runs write on a new store with the constraint and the node "good", and demands
// that it is refused with a constraint error that says each of say, stores nothing and leaves
// a sound store. A write of a right value after it must pass.
func refused4080[W any](t *testing.T, opts store.Options[string, W], kind string, write func(o *store.Opened[string, W], key string, v any) error, say ...string) {
	t.Helper()
	k, dir, ctx := kinds4080[kind], t.TempDir(), t.Context()
	open := func() *store.Opened[string, W] {
		t.Helper()
		o, err := store.OpenCtx(ctx, dir, opts)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	o := open()
	if _, err := o.Paged().CreateConstraint(ctx, paged.ConstraintSpec{Name: "c", Kind: k.kind, Entity: record.SchemaNodes, Token: "L", PropKey: "p", TypeText: k.typ}); err != nil {
		t.Fatal(err)
	}
	if err := writers4080[W]()["paged.Update"](ctx, o, "good", 7); err != nil {
		t.Fatal(err)
	}
	err := write(o, "bad", k.bad)
	if !errors.Is(err, index.ErrConstraintViolation) && !errors.Is(err, exec.ErrConstraintViolation) {
		t.Errorf("the write = %v, want a constraint violation", err)
	}
	for _, s := range say {
		if err != nil && !strings.Contains(err.Error(), s) {
			t.Errorf("the error %q does not say %q", err, s)
		}
	}
	if err := write(o, "right", 8); err != nil {
		t.Errorf("a right write = %v", err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	o = open()
	labels, lerr := o.Graph().NodeLabelsCtx(ctx, "bad")
	if err := errors.Join(lerr, o.Close()); err != nil {
		t.Fatal(err)
	}
	if len(labels) > 0 {
		t.Errorf("the refused node is stored with labels %v", labels)
	}
	if rep, err := check.Verify(ctx, dir, check.VerifyOptions{CrossReferences: true}); err != nil || !rep.OK() || rep.StaleIndexEntries != 0 {
		t.Errorf("the store is not sound: %v, %v", rep, err)
	}
}

// TestEveryWritePathChecksConstraints_4080: every public way to write into a store refuses what
// violates a constraint of it. Two ways are not here, as they cannot violate one: a row of
// csv.ImportStore has neither a label nor a relationship type, and gograph-import makes a new
// store without constraints.
func TestEveryWritePathChecksConstraints_4080(t *testing.T) {
	testfw.Begin(t)
	f64 := store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()}
	i64 := store.Options[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec()}
	literal := func(v any) string {
		if v == nil {
			return "null"
		}
		return strings.ReplaceAll(fmt.Sprintf("%#v", v), `"`, "'")
	}
	for kind := range kinds4080 {
		for name, w := range writers4080[float64]() {
			t.Run(kind+"/"+name, func(t *testing.T) {
				testfw.Begin(t)
				refused4080(t, f64, kind, func(o *store.Opened[string, float64], key string, v any) error { return w(t.Context(), o, key, v) }, `"bad"`)
			})
		}
		t.Run(kind+"/Cypher", func(t *testing.T) {
			testfw.Begin(t)
			refused4080(t, f64, kind, func(o *store.Opened[string, float64], _ string, v any) error {
				res, err := cypher.NewEngineWithOpened(o).RunInTx(t.Context(), "CREATE (n:L) SET n.p = "+literal(v), nil)
				if err != nil {
					return err
				}
				return errors.Join(res.Err(), res.Close())
			}, "(L).p")
		})
		t.Run(kind+"/Cypher, explicit", func(t *testing.T) {
			testfw.Begin(t)
			refused4080(t, f64, kind, func(o *store.Opened[string, float64], _ string, v any) error {
				tx, err := cypher.NewEngineWithOpened(o).BeginTx(t.Context())
				if err != nil {
					return err
				}
				res, err := tx.Exec("CREATE (n:L) SET n.p = "+literal(v), nil)
				if err != nil {
					return errors.Join(err, tx.Rollback())
				}
				return errors.Join(res.Err(), res.Close(), tx.Commit())
			}, "(L).p")
		})
		t.Run(kind+"/jsonl.ImportStore", func(t *testing.T) {
			testfw.Begin(t)
			refused4080(t, i64, kind, func(o *store.Opened[string, int64], key string, v any) error {
				in := fmt.Sprintf(`{"type":"node","id":%q,"labels":["L"]}`+"\n", key)
				if v != nil {
					in += fmt.Sprintf(`{"type":"property","id":%q,"key":"p","value":"%v","kind":%q}`+"\n", key, v, map[bool]string{true: "string", false: "int64"}[v == "x"])
				}
				_, err := jsonl.ImportStore(t.Context(), strings.NewReader(in), o.Paged(), 0)
				return err
			}, `"bad"`)
		})
		t.Run(kind+"/graphml.ImportStore", func(t *testing.T) {
			testfw.Begin(t)
			refused4080(t, i64, kind, func(o *store.Opened[string, int64], key string, v any) error {
				// The document that the writer makes of the same node.
				src, err := lpg.New[string, int64](lpg.Config{}, txn.NewStringCodec(), txn.NewInt64WeightCodec())
				if err != nil {
					return err
				}
				defer func() { _ = src.Close() }()
				if err := src.SetNodeLabel(key, "L"); err != nil {
					return err
				}
				if pv, ok := prop4080(v); ok {
					if err := src.SetNodeProperty(key, "p", pv); err != nil {
						return err
					}
				}
				var doc strings.Builder
				if err := graphml.WriteWithProps(&doc, src); err != nil {
					return err
				}
				_, err = graphml.ImportStore(t.Context(), strings.NewReader(doc.String()), o.Paged(), 0)
				return err
			}, `"bad"`)
		})
	}
}
