package cypher

// intx_committed_4034_test.go — a CALL { … } IN TRANSACTIONS that ends after a batch has
// committed tells the caller so, whatever ended it (rmp #4034).
//
// Layer: short.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// stepRegistry adds the function host.step() to the built-in ones.
type stepRegistry struct {
	expr.FunctionRegistry
	step func() (int64, error)
}

func (r stepRegistry) Resolve(name string) (expr.BuiltinFn, bool) {
	if name == "host.step" {
		return func([]expr.Value) (expr.Value, error) {
			v, err := r.step()
			return expr.IntegerValue(v), err
		}, true
	}
	return r.FunctionRegistry.Resolve(name)
}

// stepEngine returns an engine with the procedure t.step() and the function host.step(),
// which give 1 and call act instead at their call number at. act returns the value of that
// call.
func stepEngine(t *testing.T, maxMemory int64, at int, act func() (int64, error)) *Engine {
	t.Helper()
	calls := 0
	step := func() (int64, error) {
		calls++
		if calls == at {
			return act()
		}
		return 1, nil
	}
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{
		MaxStatementMemory: maxMemory,
		Registry:           stepRegistry{funcs.DefaultRegistry, step},
	})
	err := e.Procs().Register(procs.Signature{Namespace: []string{"t"}, Name: "step", Outputs: []procs.NamedType{{Name: "a", Kind: expr.KindInteger}}},
		func(context.Context, []expr.Value) ([][]expr.Value, error) {
			v, err := step()
			if err != nil {
				return nil, err
			}
			return [][]expr.Value{{expr.IntegerValue(v)}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestInTransactions_ReportsCommittedBatchesHoweverItEnds(t *testing.T) {
	testfw.Begin(t).Parallel()
	const work = " size([z IN range(1, a) | toString(z)]) AS s " // needs memory for a large a
	statements := []struct {
		name, query string
		at          int   // the call of t.step() that ends the statement
		batch       int64 // the batch it is reported in
		committed   int64
	}{
		// A function is called as the batches take their rows; a procedure for all rows
		// before the first batch.
		{"function before the call", "UNWIND [1, 2, 3, 4] AS i WITH i, host.step() AS a WITH i," + work + "CALL { WITH i CREATE (:X {i: i}) } IN TRANSACTIONS OF 1 ROW RETURN count(*) AS c", 3, 3, 2},
		{"function before a call that ends the statement", "UNWIND [1, 2, 3, 4] AS i WITH i, host.step() AS a WITH i," + work + "CALL { WITH i CREATE (:X {i: i}) } IN TRANSACTIONS OF 1 ROW", 3, 3, 2},
		{"procedure before the call", "UNWIND [1, 2, 3, 4] AS i CALL t.step() YIELD a WITH i," + work + "CALL { WITH i CREATE (:X {i: i}) } IN TRANSACTIONS OF 1 ROW RETURN count(*) AS c", 3, 1, 0},
		{"in the call", "UNWIND [1, 2, 3, 4] AS i CALL { WITH i CALL t.step() YIELD a WITH i," + work + "CREATE (:X {i: i}) } IN TRANSACTIONS OF 1 ROW RETURN count(*) AS c", 3, 3, 2},
		{"after the call", "UNWIND [1, 2] AS i CALL { WITH i CREATE (:X {i: i}) } IN TRANSACTIONS OF 1 ROW CALL t.step() YIELD a RETURN" + work, 2, 0, 2},
	}
	failure := errors.New("the host failed")
	ends := []struct {
		name   string
		memory int64 // the limit of the statement, 0 for none
		act    func(cancel func()) (int64, error)
		want   error
	}{
		{"panic", 0, func(func()) (int64, error) { panic("the host") }, ErrInternalPanic},
		{"error", 0, func(func()) (int64, error) { return 0, failure }, failure},
		{"context", 0, func(cancel func()) (int64, error) { cancel(); return 1, nil }, context.Canceled},
		{"memory", 2 << 20, func(func()) (int64, error) { return 200_000, nil }, ErrStatementMemoryExceeded},
	}
	for _, s := range statements {
		for _, end := range ends {
			t.Run(s.name+"/"+end.name, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				e := stepEngine(t, end.memory, s.at, func() (int64, error) { return end.act(cancel) })
				res, err := e.RunInTx(ctx, s.query, nil)
				if err == nil {
					_ = res.Close()
					t.Fatal("the statement succeeded")
				}
				var ite *InTransactionsError
				if !errors.As(err, &ite) {
					t.Fatalf("%v: no *InTransactionsError", err)
				}
				if ite.Batch != s.batch || ite.CommittedBatches != s.committed || !errors.Is(err, end.want) {
					t.Errorf("%v, want batch %d, %d committed, and the cause %v", err, s.batch, s.committed, end.want)
				}
				if got := itxCount(t, e, "MATCH (n:X) RETURN count(n)"); got != s.committed {
					t.Errorf("%d nodes in the graph, want one for each of the %d batches", got, s.committed)
				}
				// The engine holds nothing back: the statement runs again.
				if res, err = e.RunInTx(t.Context(), s.query, nil); err != nil {
					t.Errorf("the next statement: %v", err)
				} else if err := res.Close(); err != nil {
					t.Error(err)
				}
			})
		}
	}
}

// TestInTransactions_ResultClosedEarly pins that a result closed without a row read has
// neither lost a batch nor an error: the statement had ended before it was returned.
func TestInTransactions_ResultClosedEarly(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := NewEngine(lpgtest.StringFloat64(t))
	res, err := e.RunInTx(t.Context(), "UNWIND range(1, 5) AS i CALL { WITH i CREATE (:X) } IN TRANSACTIONS OF 2 ROWS RETURN i", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(res.Close(), res.Err()); err != nil {
		t.Error(err)
	}
	if got := itxCount(t, e, "MATCH (n:X) RETURN count(n)"); got != 5 {
		t.Errorf("%d nodes, want 5", got)
	}
}

// TestInTransactions_StoreClosed pins the report when the store closes between two
// batches. After the last one the statement may still end well: Close waits for it.
func TestInTransactions_StoreClosed(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := NewEngine(lpgtest.StringFloat64(t))
	closed := make(chan error, 1)
	e.inTxBatchCommittedHookForTest = func(int64) {
		go func() { closed <- e.Close() }()
		for e.refuseClosed() == nil {
			time.Sleep(time.Millisecond)
		}
	}
	_, err := e.RunInTx(t.Context(), "UNWIND [1, 2] AS i CALL { WITH i CREATE (:X) } IN TRANSACTIONS OF 1 ROW", nil)
	var ite *InTransactionsError
	if !errors.As(err, &ite) || ite.CommittedBatches != 1 || ite.Batch != 2 || !errors.Is(err, lpg.ErrClosed) {
		t.Errorf("%v, want batch 2, 1 committed, and lpg.ErrClosed", err)
	}
	if err := <-closed; err != nil {
		t.Errorf("close: %v", err)
	}
}
