package memory_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

const (
	// stmtCap is the memory bound of TestStatementMemoryLimits, far below what
	// sorting sortRows rows retains.
	stmtCap  = 256 << 10
	sortRows = 50000
)

// TestStatementMemoryLimits: on a store whose budget only tracks, an engine
// with MaxStatementMemory = 256 KiB refuses a sort of 50 000 rows with
// cypher.ErrStatementMemoryExceeded — twice, the second admission using the
// first run's peak — and an engine with MemoryBudget = 256 KiB refuses it with
// cypher.ErrMemoryPoolExhausted. A write statement refused that way leaves
// nothing (its CREATE is rolled back), and each engine then still answers a
// read and commits a write.
func TestStatementMemoryLimits(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	s := storetest.Open[string, float64](t, env, storetest.WithTune(func(o *paged.Options) { o.MemoryBudgetBytes = 0 }))
	base, _ := engcfg.New(t, env).Engine()
	sortQ := fmt.Sprintf("UNWIND range(1, %d) AS x RETURN x ORDER BY x DESC", sortRows)
	writeQ := fmt.Sprintf("CREATE (:Probe) WITH 1 AS one UNWIND range(1, %d) AS x WITH x ORDER BY x DESC RETURN count(x)", sortRows)
	// An engine's Close closes the store-backed graph (rmp #3753):
	// every engine is closed only after the last statement, then the
	// store.
	var engines []*cypher.Engine
	defer func() {
		for _, eng := range engines {
			if err := eng.Close(); err != nil {
				t.Errorf("engine close: %v", err)
			}
		}
		if err := s.Close(ctx); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()
	for _, tc := range []struct {
		name string
		set  func(*cypher.EngineOptions)
		want error
	}{
		{"MaxStatementMemory", func(o *cypher.EngineOptions) { o.MaxStatementMemory = stmtCap }, cypher.ErrStatementMemoryExceeded},
		{"MemoryBudget", func(o *cypher.EngineOptions) { o.MemoryBudget, o.MaxStatementMemory = stmtCap, 0 }, cypher.ErrMemoryPoolExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := base
			opts.MemoryAdmissionWait = -1
			tc.set(&opts)
			eng := cypher.NewEngineWithOptions(s.Opened().Graph(), opts)
			engines = append(engines, eng)
			for run := range 2 {
				if err := drain(ctx, eng, sortQ, false); !errors.Is(err, tc.want) {
					t.Fatalf("run %d of the %d-row sort: %v, want %v", run, sortRows, err, tc.want)
				}
			}
			if err := drain(ctx, eng, writeQ, true); !errors.Is(err, tc.want) {
				t.Fatalf("the memory-heavy write: %v, want %v", err, tc.want)
			}
			if n := count(ctx, t, eng, "MATCH (p:Probe) RETURN count(p)"); n != 0 {
				t.Fatalf("the refused write left %d :Probe nodes", n)
			}
			if n := count(ctx, t, eng, "UNWIND range(1, 100) AS x RETURN sum(x)"); n != 5050 {
				t.Fatalf("a small read after the refusals returned %d, want 5050", n)
			}
			label := "Ok" + tc.name
			if err := drain(ctx, eng, "CREATE (:"+label+")", true); err != nil {
				t.Fatalf("a small write after the refusals: %v", err)
			}
			if n := count(ctx, t, eng, "MATCH (n:"+label+") RETURN count(n)"); n != 1 {
				t.Fatalf("%d :%s nodes after one CREATE", n, label)
			}
		})
	}
}

// drain runs q (in its own transaction when write is set) and drains it.
func drain(ctx context.Context, eng *cypher.Engine, q string, write bool) error {
	run := eng.Run
	if write {
		run = eng.RunInTx
	}
	res, err := run(ctx, q, nil)
	if err != nil {
		return err
	}
	for res.Next() {
	}
	return errors.Join(res.Err(), res.Close())
}

// count runs a one-row, one-column integer read and returns its value.
func count(ctx context.Context, t testing.TB, eng *cypher.Engine, q string) int64 {
	t.Helper()
	res, err := eng.Run(ctx, q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = res.Close() }() // a read result: Close releases its snapshot, its error is Err's
	if !res.Next() {
		t.Fatalf("%s: no row (err %v)", q, res.Err())
	}
	v, ok := res.ValueAt(0).(expr.IntegerValue)
	if !ok {
		t.Fatalf("%s: value %v is not an integer", q, res.ValueAt(0))
	}
	return int64(v)
}
