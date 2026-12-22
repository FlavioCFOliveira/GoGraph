package selftest_test

import (
	"errors"
	"math"
	"math/rand/v2"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/anomaly"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/datasets"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// checkerRows cover the comparators and the checkers of results.
func checkerRows() []row {
	return []row{
		{name: "model/dropped-write", run: droppedWriteRow, want: []string{"node ", `"k"`}},
		{name: "stress/scheduling-dependent-result", run: schedulingRow, want: []string{"SameAsSerial: part", "differs from the serial result"}},
		{name: "datasets/exact-match", run: labelsRow(datasets.ExactMatch), want: []string{datasets.ErrMismatch.Error()}},
		{name: "datasets/equivalence-match", run: labelsRow(datasets.EquivalenceMatch), want: []string{datasets.ErrMismatch.Error()}},
		{name: "datasets/epsilon-match", run: epsilonRow, want: []string{datasets.ErrMismatch.Error()}},
		{name: "isolation/non-snapshot-read", run: isolationRow, want: []string{"snapshot isolation violated"}},
	}
}

// droppedWriteRow compares a store with a model that holds one property write
// the store never received.
func droppedWriteRow(t *testing.T, env *testfw.Env, isFaulty bool) outcome {
	return recorded(t, func(tb testing.TB) {
		ctx := ctxFor(tb)
		s := storetest.Open[string, int64](tb, env)
		g, m := s.Graph(), model.New[string, int64]()
		var id uint64
		seven := value.Int64Value(7)
		err := g.Update(ctx, func(tx *paged.Tx[string, int64]) (err error) {
			if id, err = tx.CreateNode(ctx, []string{"L"}, nil); err != nil || isFaulty {
				return err
			}
			return tx.SetNodeProperty(ctx, id, "k", seven)
		})
		mt := m.Begin()
		if err = errors.Join(err, mt.CreateNode(id, []string{"L"}, nil), mt.SetNodeProperty(id, "k", seven)); err != nil {
			tb.Fatalf("write: %v", err)
		}
		snap := g.BeginRead()
		model.AssertEqual(ctx, tb, m, mt.Commit(), g, snap)
		g.EndRead(snap)
		if err := s.Close(ctx); err != nil {
			tb.Fatalf("close: %v", err)
		}
	})
}

// schedulingRow returns a counter the parts share, or a value of the part's own
// generator.
func schedulingRow(t *testing.T, env *testfw.Env, isFaulty bool) outcome {
	return recorded(t, func(tb testing.TB) {
		var shared atomic.Uint64
		stress.SameAsSerial(tb, env, 4, func(r *rand.Rand, _ int) uint64 {
			if isFaulty {
				return shared.Add(1)
			}
			return r.Uint64()
		}, func(a, b uint64) bool { return a == b })
	})
}

// labelsRow perturbs one label of a vertex that shares it with others.
func labelsRow(match func(got, want []int64) error) func(*testing.T, *testfw.Env, bool) outcome {
	return func(t *testing.T, env *testfw.Env, isFaulty bool) outcome {
		return recorded(t, func(tb testing.TB) {
			want := []int64{4, 4, 4, 9, 9, 9}
			got := append([]int64(nil), want...)
			if isFaulty {
				got[env.Rand().IntN(len(got))] = -1
			}
			if err := match(got, want); err != nil {
				tb.Error(err)
			}
		})
	}
}

// epsilonRow perturbs one value by ten times the tolerance.
func epsilonRow(t *testing.T, env *testfw.Env, isFaulty bool) outcome {
	return recorded(t, func(tb testing.TB) {
		want := []float64{0.25, 1, 1e-9, math.Inf(1)}
		got := append([]float64(nil), want...)
		if isFaulty {
			got[env.Rand().IntN(3)] *= 1 + 10*datasets.Epsilon
		}
		if _, err := datasets.EpsilonMatch(got, want); err != nil {
			tb.Error(err)
		}
	})
}

// isolationRow records a reader that reads two keys, both rewritten by one
// writer in between: through its snapshot, or the second key through a newer
// one. The checker judges the recorded history.
func isolationRow(t *testing.T, env *testfw.Env, isFaulty bool) outcome {
	return recorded(t, func(tb testing.TB) {
		ctx := ctxFor(tb)
		s := storetest.Open[string, int64](tb, env)
		g := s.Graph()
		keys := []string{"x", "y"}
		ids := make([]uint64, len(keys))
		var history anomaly.History
		// write installs version ver of both keys and records the writer.
		write := func(ver int64) {
			tx, err := g.Begin(ctx)
			if err != nil {
				tb.Fatalf("begin: %v", err)
			}
			w := anomaly.Txn{ID: anomaly.TxID(ver), Start: tx.StartTS()}
			for i, k := range keys {
				if ver == 1 {
					ids[i], err = tx.CreateNode(ctx, nil, []paged.Property{{Key: "ver", Value: value.Int64Value(ver)}})
				} else {
					err = tx.SetNodeProperty(ctx, ids[i], "ver", value.Int64Value(ver))
				}
				if err != nil {
					tb.Fatalf("write %s: %v", k, errors.Join(err, tx.Rollback(ctx)))
				}
				w.Ops = append(w.Ops, anomaly.Op{Kind: anomaly.Write, Key: k, Ver: anomaly.Version(ver)})
			}
			if w.Commit, err = tx.CommitTS(ctx); err == nil {
				err = g.AwaitVisible(ctx, w.Commit)
			}
			if err != nil {
				tb.Fatalf("commit: %v", err)
			}
			history.Txns = append(history.Txns, w)
		}
		read := func(snap *paged.Snapshot, i int) anomaly.Op {
			v, ok := g.PagedView(snap).(*paged.ReadView[string, int64])
			if !ok {
				tb.Fatalf("PagedView is %T", g.PagedView(snap))
			}
			p, _, err := v.NodePropertyOf(ctx, graph.NodeID(ids[i]), "ver")
			n, ok := p.Int64()
			if err != nil || !ok {
				tb.Fatalf("read %s: %v, %v", keys[i], p, err)
			}
			return anomaly.Op{Kind: anomaly.Read, Key: keys[i], Ver: anomaly.Version(n)}
		}

		write(1)
		snap := g.BeginRead()
		reader := anomaly.Txn{ID: 3, Start: snap.StartTS(), Commit: snap.StartTS()}
		reader.Ops = append(reader.Ops, read(snap, 0))
		write(2)
		second := snap
		if isFaulty {
			second = g.BeginRead()
		}
		reader.Ops = append(reader.Ops, read(second, 1))
		if isFaulty {
			g.EndRead(second)
		}
		g.EndRead(snap)
		history.Txns = append(history.Txns, reader)

		rep, err := anomaly.Check(&history, anomaly.SnapshotIsolation)
		if err != nil {
			tb.Fatalf("check the history: %v", err)
		}
		if len(rep.Violations) > 0 || rep.Truncated {
			tb.Errorf("snapshot isolation violated:\n%s", rep)
		}
		if err := s.Close(ctx); err != nil {
			tb.Fatalf("close: %v", err)
		}
	})
}
