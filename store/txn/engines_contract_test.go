package txn_test

// engines_contract_test.go — the behavioural Tx contract, run on both commit
// paths (task 3498). Each test ports the observable assertions of an existing
// v4-only test of this package (named in its comment) to the engine harness of
// engines_test.go; the v4-only originals stay, because they also pin v4
// internals (WAL frame counts, the mapper, the apply gate) that the paged
// engine does not have.

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// must fails the test on a non-nil error of a buffering call.
func must(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

// commit begins a transaction, runs fn on it and commits it.
func commit(t *testing.T, s *eStore, fn func(tx *txn.Tx[string, int64])) {
	t.Helper()
	tx := s.Begin()
	fn(tx)
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}

// Ports TestTx_CommitApplies and TestTx_SetEdgeLabel_AppliedOnCommit: a
// committed buffer is visible, and nothing of it is visible before Commit.
func TestEngines_CommitApplies(t *testing.T) {
	t.Parallel()
	eachEngine(t, func(t *testing.T, e engine) {
		f := e.open(t, 0)
		tx := f.s.Begin()
		must(t, "SetNodeLabel", tx.SetNodeLabel("alice", "Person"))
		must(t, "AddEdge", tx.AddEdge("alice", "bob", 0))
		must(t, "SetEdgeLabel", tx.SetEdgeLabel("alice", "bob", "KNOWS"))
		f.read(t, func(v engineView) {
			if v.labels("alice") != nil || v.edges("alice", "bob") != nil {
				t.Fatal("a buffered, uncommitted op is visible")
			}
		})
		if err := tx.Commit(); err != nil {
			t.Fatalf("Commit: %v", err)
		}
		f.read(t, func(v engineView) {
			if got := v.labels("alice"); !slices.Equal(got, []string{"Person"}) {
				t.Fatalf("labels(alice) = %v, want [Person]", got)
			}
			got := v.edges("alice", "bob")
			if len(got) != 1 || got[0].typ != "KNOWS" {
				t.Fatalf("edges(alice, bob) = %+v, want one KNOWS", got)
			}
		})
	})
}

// Ports TestTx_Rollback and TestTx_Rollback_DiscardsAllOps: Rollback discards
// every buffered op of every kind.
func TestEngines_RollbackDiscardsEveryOp(t *testing.T) {
	t.Parallel()
	eachEngine(t, func(t *testing.T, e engine) {
		f := e.open(t, 0)
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			must(t, "SetNodeProperty", tx.SetNodeProperty("keep", "v", lpg.Int64Value(1)))
		})
		tx := f.s.Begin()
		must(t, "AddNode", tx.AddNode("ghost"))
		must(t, "SetNodeLabel", tx.SetNodeLabel("ghost", "Forgotten"))
		must(t, "SetNodeProperty", tx.SetNodeProperty("keep", "v", lpg.Int64Value(2)))
		must(t, "AddEdge", tx.AddEdge("ghost", "keep", 3))
		must(t, "SetEdgeProperty", tx.SetEdgeProperty("ghost", "keep", "p", lpg.BoolValue(true)))
		must(t, "DelNodeProperty", tx.DelNodeProperty("keep", "v"))
		if err := tx.Rollback(); err != nil {
			t.Fatalf("Rollback: %v", err)
		}
		f.read(t, func(v engineView) {
			if v.labels("ghost") != nil || v.edges("ghost", "keep") != nil {
				t.Fatal("Rollback left a buffered write visible")
			}
			if got := fmtProps(v.props("keep")); got != "{v=i1}" {
				t.Fatalf("props(keep) = %s, want {v=i1}", got)
			}
		})
	})
}

// Ports TestTx_FinishedErrors, TestTx_AllMutationKinds_FinishedErrors and
// TestTx_SetEdgeLabel_AfterFinished: after Commit or Rollback every method
// returns ErrTxFinished and changes nothing.
func TestEngines_FinishedTransactionRefusesEverything(t *testing.T) {
	t.Parallel()
	calls := []struct {
		name string
		call func(tx *txn.Tx[string, int64]) error
	}{
		{"AddNode", func(tx *txn.Tx[string, int64]) error { return tx.AddNode("a") }},
		{"AddEdge", func(tx *txn.Tx[string, int64]) error { return tx.AddEdge("a", "b", 0) }},
		{"AddEdgeWithHandle", func(tx *txn.Tx[string, int64]) error { return tx.AddEdgeWithHandle("a", "b", 0, 7) }},
		{"RemoveEdge", func(tx *txn.Tx[string, int64]) error { return tx.RemoveEdge("a", "b") }},
		{"RemoveNode", func(tx *txn.Tx[string, int64]) error { return tx.RemoveNode("a") }},
		{"SetNodeLabel", func(tx *txn.Tx[string, int64]) error { return tx.SetNodeLabel("a", "L") }},
		{"RemoveNodeLabel", func(tx *txn.Tx[string, int64]) error { return tx.RemoveNodeLabel("a", "L") }},
		{"SetNodeProperty", func(tx *txn.Tx[string, int64]) error {
			return tx.SetNodeProperty("a", "k", lpg.Int64Value(1))
		}},
		{"DelNodeProperty", func(tx *txn.Tx[string, int64]) error { return tx.DelNodeProperty("a", "k") }},
		{"SetEdgeLabel", func(tx *txn.Tx[string, int64]) error { return tx.SetEdgeLabel("a", "b", "T") }},
		{"SetEdgeProperty", func(tx *txn.Tx[string, int64]) error {
			return tx.SetEdgeProperty("a", "b", "k", lpg.Int64Value(1))
		}},
		{"DelEdgeProperty", func(tx *txn.Tx[string, int64]) error { return tx.DelEdgeProperty("a", "b", "k") }},
		{"Commit", func(tx *txn.Tx[string, int64]) error { return tx.Commit() }},
		{"Rollback", func(tx *txn.Tx[string, int64]) error { return tx.Rollback() }},
	}
	ends := []struct {
		name string
		end  func(tx *txn.Tx[string, int64]) error
	}{
		{"after-commit", func(tx *txn.Tx[string, int64]) error { return tx.Commit() }},
		{"after-rollback", func(tx *txn.Tx[string, int64]) error { return tx.Rollback() }},
	}
	eachEngine(t, func(t *testing.T, e engine) {
		f := e.open(t, 0)
		for _, end := range ends {
			for _, c := range calls {
				t.Run(end.name+"/"+c.name, func(t *testing.T) {
					tx := f.s.Begin()
					if err := end.end(tx); err != nil {
						t.Fatalf("end: %v", err)
					}
					if err := c.call(tx); !errors.Is(err, txn.ErrTxFinished) {
						t.Fatalf("%s %s = %v, want ErrTxFinished", c.name, end.name, err)
					}
				})
			}
		}
		f.read(t, func(v engineView) {
			if v.labels("a") != nil || len(v.props("a")) != 0 || v.edges("a", "b") != nil {
				t.Fatal("a call on a finished transaction changed the store")
			}
		})
	})
}

// Ports TestTx_AddNode_Idempotence (observable half): two AddNode of one key
// in one transaction create one node.
func TestEngines_AddNodeIsIdempotent(t *testing.T) {
	t.Parallel()
	eachEngine(t, func(t *testing.T, e engine) {
		f := e.open(t, 0)
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			must(t, "AddNode #1", tx.AddNode("alice"))
			must(t, "AddNode #2", tx.AddNode("alice"))
		})
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			must(t, "AddNode #3", tx.AddNode("alice"))
		})
		n, err := f.s.Graph().Order(t.Context())
		if err != nil {
			t.Fatalf("Order: %v", err)
		}
		if n != 1 {
			t.Fatalf("Order = %d, want 1 (AddNode must be idempotent)", n)
		}
	})
}

// Ports TestTx_MultipleLabelsPerNode and TestTx_RemoveNodeLabel_Single.
func TestEngines_NodeLabels(t *testing.T) {
	t.Parallel()
	eachEngine(t, func(t *testing.T, e engine) {
		f := e.open(t, 0)
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			for _, l := range []string{"Person", "Admin", "User", "VIP", "Person"} {
				must(t, "SetNodeLabel "+l, tx.SetNodeLabel("alice", l))
			}
		})
		f.read(t, func(v engineView) {
			if got := v.labels("alice"); !slices.Equal(got, []string{"Admin", "Person", "User", "VIP"}) {
				t.Fatalf("labels = %v, want [Admin Person User VIP]", got)
			}
		})
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			must(t, "RemoveNodeLabel", tx.RemoveNodeLabel("alice", "Admin"))
			must(t, "RemoveNodeLabel absent", tx.RemoveNodeLabel("alice", "Nope"))
			must(t, "RemoveNodeLabel absent node", tx.RemoveNodeLabel("nobody", "Person"))
		})
		f.read(t, func(v engineView) {
			if got := v.labels("alice"); !slices.Equal(got, []string{"Person", "User", "VIP"}) {
				t.Fatalf("labels = %v, want [Person User VIP]", got)
			}
		})
	})
}

// propertyCases are one value of every scalar property kind both engines
// store.
func propertyCases() []struct {
	key string
	val lpg.PropertyValue
} {
	return []struct {
		key string
		val lpg.PropertyValue
	}{
		{"name", lpg.StringValue("Alice")},
		{"age", lpg.Int64Value(30)},
		{"score", lpg.Float64Value(99.5)},
		{"active", lpg.BoolValue(true)},
		{"joined", lpg.TimeValue(time.Date(2026, 5, 22, 10, 0, 0, 0, time.UTC))},
		{"blob", lpg.BytesValue([]byte{0x01, 0x02, 0x03})},
		{"list", lpg.ListValue([]lpg.PropertyValue{lpg.Int64Value(1), lpg.StringValue("x")})},
	}
}

// Ports TestTx_NodeProperty_SetThenDelete: every kind round-trips; a delete
// removes one key and keeps the rest; a later set overwrites.
func TestEngines_NodeProperties(t *testing.T) {
	t.Parallel()
	eachEngine(t, func(t *testing.T, e engine) {
		f := e.open(t, 0)
		want := map[string]lpg.PropertyValue{}
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			for _, c := range propertyCases() {
				must(t, "SetNodeProperty "+c.key, tx.SetNodeProperty("alice", c.key, c.val))
				want[c.key] = c.val
			}
		})
		f.read(t, func(v engineView) {
			if got, w := fmtProps(v.props("alice")), fmtProps(want); got != w {
				t.Fatalf("props = %s, want %s", got, w)
			}
		})
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			must(t, "DelNodeProperty", tx.DelNodeProperty("alice", "age"))
			must(t, "DelNodeProperty absent", tx.DelNodeProperty("alice", "nope"))
			must(t, "DelNodeProperty absent node", tx.DelNodeProperty("nobody", "age"))
			must(t, "SetNodeProperty overwrite", tx.SetNodeProperty("alice", "name", lpg.StringValue("Al")))
		})
		delete(want, "age")
		want["name"] = lpg.StringValue("Al")
		f.read(t, func(v engineView) {
			if got, w := fmtProps(v.props("alice")), fmtProps(want); got != w {
				t.Fatalf("props after delete = %s, want %s", got, w)
			}
		})
	})
}

// Ports TestTx_EdgeProperty_SetThenDelete.
func TestEngines_EdgeProperties(t *testing.T) {
	t.Parallel()
	eachEngine(t, func(t *testing.T, e engine) {
		f := e.open(t, 0)
		want := map[string]lpg.PropertyValue{}
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			must(t, "AddEdge", tx.AddEdge("alice", "bob", 0))
			for _, c := range propertyCases() {
				must(t, "SetEdgeProperty "+c.key, tx.SetEdgeProperty("alice", "bob", c.key, c.val))
				want[c.key] = c.val
			}
		})
		f.read(t, func(v engineView) {
			got := v.edges("alice", "bob")
			if len(got) != 1 || got[0].props != fmtProps(want) {
				t.Fatalf("edges = %+v, want one with %s", got, fmtProps(want))
			}
		})
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			must(t, "DelEdgeProperty", tx.DelEdgeProperty("alice", "bob", "age"))
			must(t, "SetEdgeProperty overwrite", tx.SetEdgeProperty("alice", "bob", "name", lpg.StringValue("B")))
		})
		delete(want, "age")
		want["name"] = lpg.StringValue("B")
		f.read(t, func(v engineView) {
			got := v.edges("alice", "bob")
			if len(got) != 1 || got[0].props != fmtProps(want) {
				t.Fatalf("edges after delete = %+v, want one with %s", got, fmtProps(want))
			}
		})
	})
}

// Ports TestTx_RemoveEdge: removing one edge keeps the endpoints and the
// other edges.
func TestEngines_RemoveEdge(t *testing.T) {
	t.Parallel()
	eachEngine(t, func(t *testing.T, e engine) {
		f := e.open(t, 0)
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			must(t, "SetNodeLabel", tx.SetNodeLabel("bob", "Person"))
			must(t, "AddEdge", tx.AddEdge("alice", "bob", 0))
			must(t, "AddEdge", tx.AddEdge("alice", "carol", 0))
		})
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			must(t, "RemoveEdge", tx.RemoveEdge("alice", "bob"))
			must(t, "RemoveEdge absent", tx.RemoveEdge("carol", "alice"))
		})
		f.read(t, func(v engineView) {
			if v.edges("alice", "bob") != nil {
				t.Fatal("alice->bob survived RemoveEdge")
			}
			if len(v.edges("alice", "carol")) != 1 {
				t.Fatal("alice->carol dropped")
			}
			if !slices.Equal(v.labels("bob"), []string{"Person"}) {
				t.Fatal("an endpoint lost its label")
			}
		})
	})
}

// Ports TestTx_RemoveNode_StripsLabelsAndProperties (observable half): a
// removed node, without relationships, has no label and no property.
func TestEngines_RemoveNode(t *testing.T) {
	t.Parallel()
	eachEngine(t, func(t *testing.T, e engine) {
		f := e.open(t, 0)
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			must(t, "SetNodeLabel", tx.SetNodeLabel("alice", "Person"))
			must(t, "SetNodeLabel", tx.SetNodeLabel("alice", "Admin"))
			must(t, "SetNodeProperty", tx.SetNodeProperty("alice", "name", lpg.StringValue("Alice")))
			must(t, "SetNodeLabel", tx.SetNodeLabel("bob", "Person"))
		})
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			must(t, "RemoveNode", tx.RemoveNode("alice"))
			must(t, "RemoveNode absent", tx.RemoveNode("nobody"))
		})
		f.read(t, func(v engineView) {
			if v.labels("alice") != nil || len(v.props("alice")) != 0 {
				t.Fatalf("removed node kept labels %v / props %s", v.labels("alice"), fmtProps(v.props("alice")))
			}
			if !slices.Equal(v.labels("bob"), []string{"Person"}) {
				t.Fatal("another node was touched")
			}
		})
	})
}

// Ports TestTx_WeightedStore_AddEdgeWeighted_RoundTrip and
// TestTxn_RoundtripWeightedEdge: an edge's weight round-trips, parallel edges
// are distinct.
func TestEngines_WeightedParallelEdges(t *testing.T) {
	t.Parallel()
	eachEngine(t, func(t *testing.T, e engine) {
		f := e.open(t, 0)
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			must(t, "AddEdge", tx.AddEdge("a", "b", -7))
			must(t, "AddEdge", tx.AddEdge("a", "b", 1<<40))
			must(t, "AddEdge", tx.AddEdge("b", "a", 3))
		})
		f.read(t, func(v engineView) {
			ab := v.edges("a", "b")
			ws := make([]int64, 0, len(ab))
			for _, e := range ab {
				ws = append(ws, e.weight)
			}
			slices.Sort(ws)
			if !slices.Equal(ws, []int64{-7, 1 << 40}) {
				t.Fatalf("weights a->b = %v, want [-7 %d]", ws, int64(1<<40))
			}
			if got := v.edges("b", "a"); len(got) != 1 || got[0].weight != 3 {
				t.Fatalf("edges b->a = %+v, want one of weight 3", got)
			}
		})
	})
}

// Ports TestTx_Commit_RejectsOverCapTransaction and
// TestTx_Commit_ExactlyCapSucceeds_RoundTripsThroughRecovery (observable
// half): a buffer over the cap is refused with ErrTransactionTooLarge and
// writes nothing; one at the cap commits.
func TestEngines_TransactionCap(t *testing.T) {
	t.Parallel()
	const capOps = 4
	eachEngine(t, func(t *testing.T, e engine) {
		f := e.open(t, capOps)
		tx := f.s.Begin()
		for i := range capOps + 1 {
			must(t, "SetNodeLabel", tx.SetNodeLabel("over", string(rune('A'+i))))
		}
		if err := tx.Commit(); !errors.Is(err, txn.ErrTransactionTooLarge) {
			t.Fatalf("over-cap Commit = %v, want ErrTransactionTooLarge", err)
		}
		if err := tx.Commit(); !errors.Is(err, txn.ErrTxFinished) {
			t.Fatalf("Commit after a refused commit = %v, want ErrTxFinished", err)
		}
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			for i := range capOps {
				must(t, "SetNodeLabel", tx.SetNodeLabel("at", string(rune('A'+i))))
			}
		})
		f.read(t, func(v engineView) {
			if v.labels("over") != nil {
				t.Fatal("a refused over-cap transaction wrote")
			}
			if got := v.labels("at"); len(got) != capOps {
				t.Fatalf("labels(at) = %v, want %d labels", got, capOps)
			}
		})
	})
}

// Ports TestTx_BeginCtx_Cancellation and
// TestCommitCtx_CancelledWhileWaitingLogsNothing (observable half): BeginCtx
// with a cancelled context refuses; CommitCtx with a cancelled context
// refuses with the context's error and writes nothing.
func TestEngines_CancelledContext(t *testing.T) {
	t.Parallel()
	eachEngine(t, func(t *testing.T, e engine) {
		f := e.open(t, 0)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := f.s.BeginCtx(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("BeginCtx(cancelled) = %v, want context.Canceled", err)
		}
		tx := f.s.Begin()
		must(t, "SetNodeLabel", tx.SetNodeLabel("alice", "Person"))
		must(t, "AddEdge", tx.AddEdge("alice", "bob", 0))
		if err := tx.CommitCtx(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("CommitCtx(cancelled) = %v, want context.Canceled", err)
		}
		f.read(t, func(v engineView) {
			if v.labels("alice") != nil || v.edges("alice", "bob") != nil {
				t.Fatal("a commit refused by its cancelled context wrote")
			}
		})
		// The store stays usable.
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			must(t, "SetNodeLabel", tx.SetNodeLabel("alice", "Person"))
		})
	})
}

// Ports TestTx_SerialisedConcurrent, tightened: concurrent transactions on one
// node all commit (the paged engine waits out and reruns first-updater
// conflicts; the v4 engine reruns its apply) and the final state reflects every
// one of them.
func TestEngines_ConcurrentWritersOnOneNodeAllCommit(t *testing.T) {
	t.Parallel()
	const writers = 16
	eachEngine(t, func(t *testing.T, e engine) {
		f := e.open(t, 0)
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			must(t, "SetNodeLabel", tx.SetNodeLabel("hot", "Hot"))
		})
		var (
			wg     sync.WaitGroup
			failed atomic.Int64
			first  atomic.Pointer[error]
		)
		for i := range writers {
			wg.Go(func() {
				tx := f.s.Begin()
				key := string(rune('a' + i))
				err := errors.Join(
					tx.SetNodeProperty("hot", key, lpg.Int64Value(int64(i))),
					tx.SetNodeLabel(key, "W"),
				)
				if err == nil {
					err = tx.Commit()
				} else {
					_ = tx.Rollback() // the buffering error is reported below
				}
				if err != nil {
					failed.Add(1)
					first.CompareAndSwap(nil, &err)
				}
			})
		}
		wg.Wait()
		if n := failed.Load(); n != 0 {
			t.Fatalf("%d of %d concurrent writers failed; first: %v", n, writers, *first.Load())
		}
		f.read(t, func(v engineView) {
			if got := len(v.props("hot")); got != writers {
				t.Fatalf("hot has %d properties, want %d (a commit was lost)", got, writers)
			}
		})
	})
}

// Ports TestIsolation_Commit_NoPartialTransactionObservable: a snapshot never
// observes half of a committed transaction.
func TestEngines_NoPartialTransactionObservable(t *testing.T) {
	t.Parallel()
	const (
		commits = 100
		readers = 4
	)
	eachEngine(t, func(t *testing.T, e engine) {
		f := e.open(t, 0)
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			must(t, "seed a", tx.SetNodeProperty("a", "v", lpg.Int64Value(0)))
			must(t, "seed b", tx.SetNodeProperty("b", "v", lpg.Int64Value(0)))
		})
		var (
			wg         sync.WaitGroup
			done       atomic.Bool
			violations atomic.Int64
			reads      atomic.Int64
			writeErr   atomic.Pointer[error]
		)
		wg.Go(func() {
			defer done.Store(true)
			for i := int64(1); i <= commits; i++ {
				tx := f.s.Begin()
				err := errors.Join(
					tx.SetNodeProperty("a", "v", lpg.Int64Value(i)),
					tx.SetNodeProperty("b", "v", lpg.Int64Value(i)),
				)
				if err == nil {
					err = tx.Commit()
				}
				if err != nil {
					writeErr.Store(&err)
					return
				}
			}
		})
		for range readers {
			wg.Go(func() {
				for !done.Load() {
					v := f.view(t)
					a, b := v.props("a")["v"], v.props("b")["v"]
					v.close()
					reads.Add(1)
					if fmtValue(a) != fmtValue(b) {
						violations.Add(1)
					}
				}
			})
		}
		wg.Wait()
		if p := writeErr.Load(); p != nil {
			t.Fatalf("writer: %v", *p)
		}
		if n := violations.Load(); n != 0 {
			t.Fatalf("%d of %d snapshots observed a partial transaction", n, reads.Load())
		}
	})
}

// Ports TestCommitRefusesNestedPropertyList_NothingDurable_2783 (observable
// half): a nested list is not a property value; its commit is refused with an
// error wrapping txn.ErrNestedPropertyList on both engines (coordinator
// decision on task 3498) and writes nothing.
func TestEngines_NestedListRefused(t *testing.T) {
	t.Parallel()
	nested := lpg.ListValue([]lpg.PropertyValue{lpg.ListValue([]lpg.PropertyValue{lpg.Int64Value(1)})})
	eachEngine(t, func(t *testing.T, e engine) {
		f := e.open(t, 0)
		for _, edge := range []bool{false, true} {
			tx := f.s.Begin()
			must(t, "SetNodeLabel", tx.SetNodeLabel("a", "L"))
			var err error
			if edge {
				must(t, "AddEdge", tx.AddEdge("a", "b", 0))
				err = tx.SetEdgeProperty("a", "b", "k", nested)
			} else {
				err = tx.SetNodeProperty("a", "k", nested)
			}
			if err == nil {
				err = tx.Commit()
			} else {
				_ = tx.Rollback() // refused at buffering: nothing to commit
			}
			if err == nil {
				t.Fatalf("edge=%v: a nested list property was accepted", edge)
			}
			if !errors.Is(err, txn.ErrNestedPropertyList) {
				t.Fatalf("edge=%v: error = %v, want ErrNestedPropertyList", edge, err)
			}
			f.read(t, func(v engineView) {
				if v.labels("a") != nil || v.edges("a", "b") != nil {
					t.Fatalf("edge=%v: a refused commit wrote", edge)
				}
			})
		}
	})
}

// Ports TestTx_SetEdgeLabel_NoEdge: an edge label or property op on a pair
// with no relationship — endpoints absent, or present and unlinked — commits
// as a no-op with the rest of its buffer on both engines (coordinator decision
// on task 3498).
func TestEngines_EdgeOpOnAbsentPairIsNoOp(t *testing.T) {
	t.Parallel()
	eachEngine(t, func(t *testing.T, e engine) {
		f := e.open(t, 0)
		commit(t, f.s, func(tx *txn.Tx[string, int64]) {
			must(t, "SetNodeLabel a", tx.SetNodeLabel("a", "L"))
			must(t, "SetNodeLabel b", tx.SetNodeLabel("b", "L"))
		})
		cases := []struct {
			name string
			op   func(tx *txn.Tx[string, int64]) error
		}{
			{"label-absent-endpoints", func(tx *txn.Tx[string, int64]) error { return tx.SetEdgeLabel("ghost", "phantom", "KNOWS") }},
			{"label-unlinked-endpoints", func(tx *txn.Tx[string, int64]) error { return tx.SetEdgeLabel("a", "b", "KNOWS") }},
			{"property-absent-endpoints", func(tx *txn.Tx[string, int64]) error {
				return tx.SetEdgeProperty("ghost", "phantom", "k", lpg.Int64Value(1))
			}},
			{"property-unlinked-endpoints", func(tx *txn.Tx[string, int64]) error {
				return tx.SetEdgeProperty("a", "b", "k", lpg.Int64Value(1))
			}},
		}
		for i, c := range cases {
			commit(t, f.s, func(tx *txn.Tx[string, int64]) {
				must(t, c.name, c.op(tx))
				must(t, "SetNodeProperty", tx.SetNodeProperty("a", "n", lpg.Int64Value(int64(i))))
			})
			f.read(t, func(v engineView) {
				if v.edges("a", "b") != nil || v.edges("ghost", "phantom") != nil {
					t.Fatalf("%s: a relationship appeared", c.name)
				}
				if v.labels("ghost") != nil || len(v.props("ghost")) != 0 {
					t.Fatalf("%s: an absent endpoint was written", c.name)
				}
				if got := v.props("a")["n"]; got != lpg.Int64Value(int64(i)) {
					t.Fatalf("%s: the rest of the buffer did not commit: n = %v", c.name, got)
				}
			})
		}
	})
}
