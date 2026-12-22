package isolation_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/anomaly"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// graphT is the store-backed graph every engine test drives: string user keys
// and int64 weights, the types storetest and the model driver default to.
type graphT = paged.Graph[string, int64]

// txT is a write transaction of graphT.
type txT = paged.Tx[string, int64]

// viewT is a read view of graphT.
type viewT = paged.ReadView[string, int64]

// opTimeout bounds the engine work of one test.
const opTimeout = 5 * time.Minute

// verKey is the property every history key carries: the version token of the
// write that installed its current value.
const verKey = "ver"

// ctxFor returns a context bounded by opTimeout, cancelled at the test's end.
func ctxFor(tb testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	tb.Cleanup(cancel)
	return ctx
}

// snapView returns the shared read view of s, a snapshot g.BeginRead opened.
func snapView(g *graphT, s *paged.Snapshot) (*viewT, error) {
	v, ok := g.PagedView(s).(*viewT)
	if !ok || v == nil {
		return nil, errors.New("PagedView of a BeginRead snapshot is not a *paged.ReadView")
	}
	return v, nil
}

// readInt reads the int64 property key of node id through v; ok is false when
// the node does not hold it.
func readInt(ctx context.Context, v *viewT, id uint64, key string) (n int64, ok bool, err error) {
	pv, ok, err := v.NodePropertyOf(ctx, graph.NodeID(id), key)
	if err != nil || !ok {
		return 0, ok, err
	}
	n, ok = pv.Int64()
	if !ok {
		return 0, false, fmt.Errorf("node %d property %q is %v, not an int64", id, key, pv.Kind())
	}
	return n, true, nil
}

// prop returns the one-property list key=n.
func prop(key string, n int64) []paged.Property {
	return []paged.Property{{Key: key, Value: value.Int64Value(n)}}
}

// retryable reports an outcome snapshot isolation allows a writer to suffer:
// a first-updater-wins refusal, or the bounded wait for one running out.
func retryable(err error) bool {
	return errors.Is(err, mvcc.ErrSerializationConflict) || errors.Is(err, mvcc.ErrWaitBudgetExceeded)
}

// rollback rolls tx back for a caller that already has its outcome; the
// rollback error is joined to err.
func rollback(ctx context.Context, tx *txT, err error) error {
	if rerr := tx.Rollback(ctx); rerr != nil {
		return errors.Join(err, fmt.Errorf("rollback: %w", rerr))
	}
	return err
}

// verdict is the classification of one history round.
type verdict struct {
	// violations are the anomalies snapshot isolation forbids, from the cycle
	// check over the committed transactions and from the direct (non-cycle)
	// phenomena of the full history.
	violations []anomaly.Anomaly
	// permitted are anomalies present but legal under snapshot isolation
	// (write skew).
	permitted []anomaly.Anomaly
	// truncated reports an inconclusive cycle search.
	truncated bool
	// report is the cycle check's rendered report.
	report string
}

// classify checks h against snapshot isolation. Cycles are searched over the
// committed transactions only: internal/anomaly keeps the versions aborted
// transactions wrote in each key's version order and so drops every ww and rw
// edge that crosses one (task #3661 FINDING); the aborted transactions are
// still given to anomaly.BuildDSG, which names a read of their writes (G1a) and
// an intermediate read (G1b).
func classify(h *anomaly.History) (verdict, error) {
	if err := h.Validate(); err != nil {
		return verdict{}, err
	}
	committed := anomaly.History{Txns: make([]anomaly.Txn, 0, len(h.Txns))}
	for i := range h.Txns {
		if !h.Txns[i].Aborted {
			committed.Txns = append(committed.Txns, h.Txns[i])
		}
	}
	rep, err := anomaly.Check(&committed, anomaly.SnapshotIsolation)
	if err != nil {
		return verdict{}, err
	}
	v := verdict{violations: rep.Violations, permitted: rep.Permitted, truncated: rep.Truncated, report: rep.String()}
	_, direct := anomaly.BuildDSG(h)
	for _, a := range direct {
		if a.Type == anomaly.G1a || a.Type == anomaly.G1b || a.Type == anomaly.Unwritten {
			v.violations = append(v.violations, a)
		}
	}
	return v, nil
}

// failVerdict fails t when v holds a violation or is inconclusive, writing h
// as JSON under env.TempDir (kept because the test fails).
func failVerdict(t *testing.T, env *testfw.Env, label string, h *anomaly.History, v verdict) {
	t.Helper()
	if len(v.violations) == 0 && !v.truncated {
		return
	}
	path := filepath.Join(env.TempDir(), "history-"+label+".json")
	b, err := json.MarshalIndent(h, "", " ")
	if err == nil {
		err = os.WriteFile(path, b, 0o600)
	}
	if err != nil {
		t.Errorf("dump history %s: %v", label, err)
	}
	if v.truncated && len(v.violations) == 0 {
		t.Errorf("%s: the cycle search was truncated, so the verdict is inconclusive (history %s):\n%s", label, path, v.report)
		return
	}
	t.Errorf("%s: snapshot isolation violated (history %s):", label, path)
	for i, a := range v.violations {
		if i == 10 {
			t.Errorf("  … %d more", len(v.violations)-i)
			break
		}
		t.Errorf("  %s", a)
	}
}

// closeStore closes s at the end of a test (storetest fails a test that leaves
// its store open), before the storetest epilogue crashes and checks it.
func closeStore(ctx context.Context, t *testing.T, s *storetest.Store[string, int64]) {
	t.Helper()
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close the store: %v", err)
	}
}

// stopping reports whether a stress worker must stop: its level is stopping
// or its context ended. A worker that stops returns nil (stress.Worker).
func stopping(ctx context.Context, gr *stress.Goroutine) bool {
	return gr.Stopped() || ctx.Err() != nil
}
