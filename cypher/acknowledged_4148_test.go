package cypher_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// held4148 is a store in which an earlier commit is stopped between its fsync and its publication,
// where every commit is for a moment.
type held4148 struct {
	o       *store.Opened[string, float64]
	eng     *cypher.Engine
	armed   atomic.Bool
	in, out chan struct{}
	panics  bool // the earlier commit ends in a panic
	older   chan error
	closing func()
	keys    atomic.Int64
}

func newHeld4148(t *testing.T) *held4148 {
	t.Helper()
	h := &held4148{older: make(chan error, 1)}
	hook := func(uint64, uint64) {
		if h.armed.CompareAndSwap(true, false) {
			close(h.in)
			<-h.out
			if h.panics {
				panic("the earlier commit")
			}
		}
	}
	h.o, h.eng, h.closing = openPanicStore(t, &paged.Options{CommitHooks: &commithold.Hooks{AfterDurable: hook}})
	return h
}

// commits4148 are the ways to commit one node :X.
var commits4148 = map[string]func(context.Context, *held4148) error{
	"RunInTx": func(ctx context.Context, h *held4148) error {
		return failed4147(h.eng.RunInTx(ctx, "CREATE (:X)", nil))
	},
	"IN TRANSACTIONS": func(ctx context.Context, h *held4148) error {
		return failed4147(h.eng.RunInTx(ctx, "CALL { CREATE (:X) } IN TRANSACTIONS", nil))
	},
	"ExplicitTx.Commit": func(ctx context.Context, h *held4148) error {
		tx, err := h.eng.BeginTx(ctx)
		if err != nil {
			return err
		}
		if err := failed4147(tx.Exec("CREATE (:X)", nil)); err != nil {
			return errors.Join(err, tx.Rollback())
		}
		return tx.Commit()
	},
	"Session.BeginTx": func(ctx context.Context, h *held4148) error {
		tx, err := h.eng.NewSession().BeginTx(ctx)
		if err != nil {
			return err
		}
		if err := failed4147(tx.Exec("CREATE (:X)", nil)); err != nil {
			return errors.Join(err, tx.Rollback())
		}
		return tx.Commit()
	},
	"paged.Tx.Commit": func(ctx context.Context, h *held4148) error {
		tx, err := h.o.Paged().Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.CreateNode(ctx, []string{"X"}, nil); err != nil {
			return errors.Join(err, tx.Rollback(ctx))
		}
		return tx.Commit(ctx)
	},
	"lpg.Graph.ApplyVersionedCtx": func(ctx context.Context, h *held4148) error {
		g := h.o.Graph()
		key := fmt.Sprint("lpg ", h.keys.Add(1))
		return g.ApplyVersionedCtx(ctx, func(tx lpg.WriteTx) error {
			return errors.Join(g.Writer(tx).AddNode(key), g.Writer(tx).SetNodeLabel(key, "X"))
		})
	},
	"txn.Store": func(_ context.Context, h *held4148) error {
		tx := h.o.Store().Begin()
		key := fmt.Sprint("txn ", h.keys.Add(1))
		return errors.Join(tx.AddNode(key), tx.SetNodeLabel(key, "X"), tx.Commit())
	},
}

func one4148(res *cypher.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	n := int64(-1)
	for res.Next() {
		v, ok := res.ValueAt(0).(expr.IntegerValue)
		if !ok {
			return 0, fmt.Errorf("%T", res.ValueAt(0))
		}
		n = int64(v)
	}
	return n, errors.Join(res.Err(), res.Close())
}

// snapshots4148 count the nodes :X through every way to a snapshot.
var snapshots4148 = map[string]func(context.Context, *held4148) (int64, error){
	"Engine.Run": func(ctx context.Context, h *held4148) (int64, error) {
		return one4148(h.eng.Run(ctx, "MATCH (n:X) RETURN count(n)", nil))
	},
	"Engine.RunStreamed": func(ctx context.Context, h *held4148) (int64, error) {
		return one4148(h.eng.RunStreamed(ctx, "MATCH (n:X) RETURN count(n)", nil))
	},
	"Engine.RunInTx": func(ctx context.Context, h *held4148) (int64, error) {
		return one4148(h.eng.RunInTx(ctx, "MATCH (n:X) SET n.seen = true RETURN count(n)", nil))
	},
	"BeginTx": func(ctx context.Context, h *held4148) (int64, error) {
		tx, err := h.eng.BeginTx(ctx)
		if err != nil {
			return 0, err
		}
		n, err := one4148(tx.Exec("MATCH (n:X) RETURN count(n)", nil))
		return n, errors.Join(err, tx.Rollback())
	},
	"BeginReadTx": func(ctx context.Context, h *held4148) (int64, error) {
		tx, err := h.eng.BeginReadTx(ctx)
		if err != nil {
			return 0, err
		}
		n, err := one4148(tx.Exec("MATCH (n:X) RETURN count(n)", nil))
		return n, errors.Join(err, tx.Rollback())
	},
	"paged.Graph.Order": func(ctx context.Context, h *held4148) (int64, error) {
		n, err := h.o.Paged().Order(ctx)
		return int64(n), err
	},
	"paged.Graph.Update": func(ctx context.Context, h *held4148) (n int64, err error) {
		err = h.o.Paged().Update(ctx, func(tx *paged.Tx[string, float64]) error {
			v, err := tx.View().Order(ctx)
			n = int64(v)
			return err
		})
		return n, err
	},
}

// TestAcknowledgedCommitIsSeen_4148: a commit is acknowledged, by every way to commit, only once every
// way to a snapshot sees it. So it waits while an earlier commit is under way, also when that one ends
// in a panic; the end of its context does not end the wait and is no failure.
func TestAcknowledgedCommitIsSeen_4148(t *testing.T) {
	quietLogs(t)
	testfw.Begin(t)
	for name, commit := range commits4148 {
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			h := newHeld4148(t)
			defer h.closing()
			clock := h.o.Paged().Components().Clock
			before := h.eng.LastAcknowledged()
			for i, panics := range []bool{false, true} {
				h.panics = panics
				h.in, h.out = make(chan struct{}), make(chan struct{})
				h.armed.Store(true)
				go func() {
					h.older <- failed4147(h.eng.RunInTx(context.Background(), "CREATE (:Earlier)", nil))
				}()
				<-h.in
				ctx, cancel := context.WithCancel(t.Context())
				acked := make(chan error, 1)
				go func() { acked <- commit(ctx, h) }()
				for clock.AwaitingVisible() == 0 && len(acked) == 0 {
					runtime.Gosched()
				}
				cancel()
				if len(acked) != 0 {
					n, err := snapshots4148["Engine.Run"](t.Context(), h)
					t.Errorf("round %d: acknowledged while an earlier commit is under way; a statement that begins now finds %d, %v", i, n, err)
				}
				close(h.out)
				if err := <-acked; err != nil {
					t.Fatalf("round %d: %v", i, err)
				}
				for way, read := range snapshots4148 {
					if n, err := read(t.Context(), h); err != nil || n < int64(i+1) {
						t.Errorf("round %d: the commit was acknowledged, and %s finds %d, %v", i, way, n, err)
					}
				}
				if err := <-h.older; panics != (err != nil) {
					t.Fatalf("the earlier commit: %v", err)
				}
				after := h.eng.LastAcknowledged()
				if after <= before || after > clock.ReadTS() {
					t.Errorf("round %d: the last commit acknowledged is %d, before it was %d, and %d is visible", i, after, before, clock.ReadTS())
				}
				before = after
			}
		})
	}
}
