package cypher

// plan_cache_ddl_window_test.go — rmp #2854.
//
// A plan-cache entry memoises paramTypes, which is inferred from the schema
// while the entry is compiled: since D655 from the property-type constraints
// ([constrainedPropKind]). A constraint statement registers or drops a
// constraint and then clears the plan cache. The question is whether a
// compilation that read the registry BEFORE the DDL can publish its entry AFTER
// the clear, so that the pre-change inference survives the invalidation.
//
// The interleaving is forced without sleeps. The engine's
// paramTypeResolveHookForTest parks the compiling goroutine just before the
// registry read; the DDL runs to completion while it is parked; the hook is then
// released and the compilation finishes. The verdict is read from a SEQUENTIAL
// control engine that runs the same DDL and the same query with no
// interleaving: the raced engine must give the same answer.
//
// Layer: short. goleak-clean: the compiling goroutine is joined before return.

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

const (
	ddlWindowQuery      = "MATCH (n:P) WHERE n.name = $p RETURN n.name"
	ddlWindowWait       = 10 * time.Second
	ddlWindowCreateType = "CREATE CONSTRAINT p_name_str FOR (n:P) REQUIRE n.name IS :: STRING"
	ddlWindowDropType   = "DROP CONSTRAINT p_name_str"
)

// ddlGate parks the first registry read after arm until release is closed.
type ddlGate struct {
	armed   atomic.Bool
	reached chan struct{}
	release chan struct{}
}

func newDDLGate() *ddlGate {
	return &ddlGate{reached: make(chan struct{}), release: make(chan struct{})}
}

func (g *ddlGate) hook() {
	if g.armed.CompareAndSwap(true, false) {
		close(g.reached)
		<-g.release
	}
}

// ddlWindowEngine returns a seeded engine whose parameter type inference calls
// gate's hook; gate may be nil.
func ddlWindowEngine(t *testing.T, gate *ddlGate) *Engine {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	eng := NewEngine(g)
	if gate != nil {
		eng.paramTypeResolveHookForTest = gate.hook
	}
	ddlWindowExec(t, eng, "CREATE (:P {name: 'a'}), (:P {name: 'b'})")
	return eng
}

func ddlWindowExec(t *testing.T, eng *Engine, stmt string) {
	t.Helper()
	res, err := eng.RunAny(context.Background(), stmt, nil)
	if err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
}

// ddlWindowVerdict runs the query with an INTEGER parameter and reports
// whether the parameter type check rejected it.
func ddlWindowVerdict(t *testing.T, eng *Engine) bool {
	t.Helper()
	res, err := eng.Run(context.Background(), ddlWindowQuery, map[string]expr.Value{"p": expr.IntegerValue(1)})
	if err == nil {
		_ = res.Close()
		return false
	}
	var pte *sema.ParamTypeError
	if !errors.As(err, &pte) {
		t.Fatalf("query: unexpected error %v", err)
	}
	return true
}

// raceCompileAgainstDDL starts the query on a cache miss, parks it inside the
// registry read, runs ddl to completion, releases the compile and joins it.
func raceCompileAgainstDDL(t *testing.T, eng *Engine, gate *ddlGate, ddl string) {
	t.Helper()
	eng.ClearPlanCache() // the query must compile, not hit a cached entry
	gate.armed.Store(true)
	done := make(chan struct{})
	go func() {
		defer close(done)
		res, err := eng.Run(context.Background(), ddlWindowQuery, map[string]expr.Value{"p": expr.IntegerValue(1)})
		if err == nil {
			_ = res.Close()
		}
	}()
	select {
	case <-gate.reached:
	case <-time.After(ddlWindowWait):
		gate.armed.Store(false)
		close(gate.release)
		<-done
		t.Fatal("the compilation never reached the registry read: the fixture does not drive the inference")
	}
	ddlWindowExec(t, eng, ddl)
	close(gate.release)
	select {
	case <-done:
	case <-time.After(ddlWindowWait):
		t.Fatal("the compiling query did not finish after release")
	}
}

func TestPlanCache_CompileOverlappingDDLDoesNotPublishStaleEntry(t *testing.T) {
	t.Parallel()
	t.Run("CREATE CONSTRAINT", func(t *testing.T) {
		// Control: the DDL, then the query, with no interleaving.
		control := ddlWindowEngine(t, nil)
		if ddlWindowVerdict(t, control) {
			t.Fatal("control premise: before the constraint the integer parameter must be accepted")
		}
		ddlWindowExec(t, control, ddlWindowCreateType)
		want := ddlWindowVerdict(t, control)
		if !want {
			t.Fatal("control premise: after IS :: STRING the integer parameter must be rejected")
		}

		gate := newDDLGate()
		eng := ddlWindowEngine(t, gate)
		raceCompileAgainstDDL(t, eng, gate, ddlWindowCreateType)
		if got := ddlWindowVerdict(t, eng); got != want {
			t.Fatalf("after CREATE CONSTRAINT the integer parameter is rejected=%v, want %v: a plan compiled "+
				"from the pre-DDL registry was published after the DDL cleared the plan cache", got, want)
		}
	})

	t.Run("DROP CONSTRAINT", func(t *testing.T) {
		control := ddlWindowEngine(t, nil)
		ddlWindowExec(t, control, ddlWindowCreateType)
		if !ddlWindowVerdict(t, control) {
			t.Fatal("control premise: with the constraint the integer parameter must be rejected")
		}
		ddlWindowExec(t, control, ddlWindowDropType)
		want := ddlWindowVerdict(t, control)
		if want {
			t.Fatal("control premise: after DROP CONSTRAINT the integer parameter must be accepted")
		}

		gate := newDDLGate()
		eng := ddlWindowEngine(t, gate)
		ddlWindowExec(t, eng, ddlWindowCreateType)
		raceCompileAgainstDDL(t, eng, gate, ddlWindowDropType)
		if got := ddlWindowVerdict(t, eng); got != want {
			t.Fatalf("after DROP CONSTRAINT the integer parameter is rejected=%v, want %v: a plan compiled "+
				"from the pre-DDL registry was published after the DDL cleared the plan cache", got, want)
		}
	})
}
