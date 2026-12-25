package cypher

// panic_operators_4016_test.go — a statement that a panic ends closes its operators
// before its snapshot is released (rmp #4016). The engine recovers the panic; the
// operators used to stay open until the garbage collector ran.
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// watchedTree is the operator tree of a statement that reports its closing.
type watchedTree struct {
	exec.Operator
	onClose func(root exec.Operator)
}

func (w *watchedTree) Close() error {
	err := w.Operator.Close()
	w.onClose(w.Operator)
	return err
}

// openCursors returns the operators below op that hold a store cursor.
func openCursors(op exec.Operator) (open []string) {
	if v := reflect.ValueOf(op); v.Kind() == reflect.Pointer && v.Elem().Kind() == reflect.Struct {
		for i := range v.Elem().NumField() {
			f := v.Elem().Field(i)
			if f.Kind() == reflect.Pointer && strings.HasSuffix(f.Type().Elem().Name(), "Cursor") && !f.IsNil() {
				open = append(open, fmt.Sprintf("%T.%s", op, v.Elem().Type().Field(i).Name))
			}
		}
	}
	if p, ok := op.(interface{ PlanChildren() []exec.Operator }); ok {
		for _, c := range p.PlanChildren() {
			open = append(open, openCursors(c)...)
		}
	}
	return open
}

// drainAll reads res to its end and closes it.
func drainAll(res *Result, err error) error {
	if err != nil {
		return err
	}
	for res.Next() {
		continue // the rows do not matter
	}
	return errors.Join(res.Err(), res.Close())
}

// panicWays are the ways to run a statement.
var panicWays = map[string]func(ctx context.Context, e *Engine, q string) error{
	"autocommit read":  func(ctx context.Context, e *Engine, q string) error { return drainAll(e.Run(ctx, q, nil)) },
	"streamed":         func(ctx context.Context, e *Engine, q string) error { return drainAll(e.RunStreamed(ctx, q, nil)) },
	"autocommit write": func(ctx context.Context, e *Engine, q string) error { return drainAll(e.RunInTx(ctx, q, nil)) },
	"profile":          func(ctx context.Context, e *Engine, q string) error { return drainAll(e.Run(ctx, "PROFILE "+q, nil)) },
	"explicit": func(ctx context.Context, e *Engine, q string) error {
		tx, err := e.BeginTx(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		return drainAll(tx.Exec(q, nil))
	},
}

// panicEngine returns an engine over 20 nodes with a function host.panic.
func panicEngine(t *testing.T) *Engine {
	t.Helper()
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{
		Registry: panickingRegistry{funcs.DefaultRegistry}, MemoryBudget: 256 << 20, MemoryAdmissionWait: -1,
	})
	if err := drainAll(e.RunInTx(context.Background(), "UNWIND range(1, 20) AS i CREATE (:A {v: i})", nil)); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestPanicClosesTheOperatorsBeforeTheSnapshot(t *testing.T) {
	testfw.Begin(t).Parallel()
	for name, q := range map[string]string{
		"projection": "MATCH (n:A) RETURN host.panic(n.v) AS x",
		"predicate":  "MATCH (n:A) WHERE host.panic(n.v) RETURN n.v AS x",
		"sort":       "MATCH (n:A) RETURN n.v AS x ORDER BY host.panic(n.v)",
		"aggregate":  "MATCH (n:A) RETURN sum(host.panic(n.v)) AS x",
		"join":       "MATCH (n:A), (m:A) WHERE host.panic(n.v + m.v) RETURN n.v AS x",
		"write":      "MATCH (n:A) SET n.w = host.panic(n.v)",
		"after CALL": "MATCH (n:A) CALL { WITH n SET n.w = 1 } IN TRANSACTIONS OF 10 ROWS RETURN host.panic(n.v) AS x",
	} {
		for way, run := range panicWays {
			switch {
			case name == "write" && way != "autocommit write" && way != "explicit",
				name == "after CALL" && way != "autocommit write":
				continue // the engine refuses it
			}
			for _, closePanics := range []bool{false, true} {
				if closePanics && name == "after CALL" {
					continue // the trees of its batches end without a panic
				}
				t.Run(fmt.Sprintf("%s/%s/close panics=%t", name, way, closePanics), func(t *testing.T) {
					t.Parallel()
					e := panicEngine(t)
					horizon := pagedGraphOf(e.g).Components().Horizon
					trees, closed := 0, 0
					var over atomic.Bool
					e.treeForTest = func(op exec.Operator) exec.Operator {
						trees++
						return &watchedTree{Operator: op, onClose: func(root exec.Operator) {
							if over.Load() {
								return // a finalizer closes what was left open
							}
							closed++
							if horizon.Active() == 0 {
								t.Error("the tree was closed after its snapshot was released")
							}
							if open := openCursors(root); open != nil {
								t.Errorf("operators left open: %v", open)
							}
							if closePanics {
								panic("the second panic")
							}
						}}
					}
					err := run(context.Background(), e, q)
					over.Store(true)
					if !errors.Is(err, ErrInternalPanic) || strings.Contains(err.Error(), "the second panic") {
						t.Fatalf("%v, want the first panic", err)
					}
					if trees == 0 || closed < trees {
						t.Errorf("%d of %d operator trees closed", closed, trees)
					}
					if n := horizon.Active(); n != 0 {
						t.Errorf("%d snapshots still held", n)
					}
				})
			}
		}
	}
}

// TestPanicsBesideOtherStatements runs statements that panic beside statements that
// read and write the same nodes: these return what they should, and nothing stays held.
func TestPanicsBesideOtherStatements(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := panicEngine(t)
	ctx := context.Background()
	const rounds = 40
	var wg sync.WaitGroup
	for w := range 2 {
		wg.Go(func() {
			for i := range rounds {
				for way, run := range panicWays {
					q := "MATCH (n:A) WHERE EXISTS { MATCH (m:A) WHERE host.panic(m.v) RETURN m } RETURN n.v AS x"
					if way == "explicit" || way == "autocommit write" {
						q = "MATCH (n:A) SET n.lost = 1 WITH n WHERE n.v > 5 RETURN host.panic(n.v) AS x"
					}
					// A statement beside may have changed the nodes first.
					if err := run(ctx, e, q); !errors.Is(err, ErrInternalPanic) && !errors.Is(err, mvcc.ErrSerializationConflict) {
						t.Errorf("worker %d, round %d, %s: %v, want the recovered panic", w, i, way, err)
						return
					}
				}
			}
		})
	}
	wg.Go(func() {
		for i := range rounds {
			if err := drainAll(e.RunInTx(ctx, fmt.Sprintf("CREATE (:B {v: %d})", i), nil)); err != nil {
				t.Errorf("write %d: %v", i, err)
				return
			}
		}
	})
	wg.Go(func() {
		for i := range rounds {
			res, err := e.Run(ctx, "MATCH (n:A) RETURN sum(n.v) AS s, count(n.lost) AS lost", nil)
			if err != nil {
				t.Errorf("read %d: %v", i, err)
				return
			}
			if !res.Next() || fmt.Sprint(res.Record()["s"], res.Record()["lost"]) != "210 0" {
				t.Errorf("read %d: %v, %v", i, res.Record(), res.Err())
			}
			_ = res.Close()
		}
	})
	wg.Wait()
	res, err := e.Run(ctx, "MATCH (n:B) RETURN count(n) AS c", nil)
	if err != nil || !res.Next() || fmt.Sprint(res.Record()["c"]) != fmt.Sprint(rounds) {
		t.Errorf("%d nodes were created: %v, %v", rounds, res, err)
	}
	if err == nil {
		_ = res.Close()
	}
	if n := pagedGraphOf(e.g).Components().Horizon.Active(); n != 0 {
		t.Errorf("%d snapshots still held", n)
	}
	if n := e.memPool.Used(); n != 0 {
		t.Errorf("%d bytes still reserved", n)
	}
}
