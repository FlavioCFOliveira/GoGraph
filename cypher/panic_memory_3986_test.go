package cypher

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// panickingRegistry adds to the built-in functions one of the host that panics.
type panickingRegistry struct{ expr.FunctionRegistry }

func (r panickingRegistry) Resolve(name string) (expr.BuiltinFn, bool) {
	if name == "host.panic" {
		return func([]expr.Value) (expr.Value, error) { panic("the function of the host") }, true
	}
	return r.FunctionRegistry.Resolve(name)
}

// TestPanicReturnsTheMemoryOfTheStatement pins that a panic below an evaluation, which
// the engine recovers, leaves nothing reserved: neither by an evaluation with an account
// of its own, nor by the account of a statement, nor by the charge of a long plan.
func TestPanicReturnsTheMemoryOfTheStatement(t *testing.T) {
	testfw.Begin(t).Parallel()
	const big = "reduce(s = 'a', i IN range(1, 20) | s + s)"
	// Long enough to be charged, and no longer: a panic leaves the operators to a
	// finalizer, and the leak check cannot read a stack of more than 100 frames.
	long := "MATCH ()" + strings.Repeat("-->()", 80)
	ctx := context.Background()
	drain := func(res *Result, err error) error {
		if err != nil {
			return err
		}
		for res.Next() {
		}
		return errors.Join(res.Err(), res.Close())
	}
	for name, q := range map[string]string{
		"evaluation":         "RETURN host.panic(" + big + ") AS x",
		"predicate":          "MATCH (n) WHERE host.panic(" + big + ") RETURN n AS x",
		"accounted":          "UNWIND [1, 2] AS i RETURN host.panic(" + big + ") AS x ORDER BY x",
		"subquery":           "RETURN EXISTS { MATCH (n) WHERE host.panic(" + big + ") RETURN n } AS x",
		"long plan":          long + " RETURN 1 AS x LIMIT host.panic(" + big + ")",
		"limit":              "RETURN 1 AS x LIMIT host.panic(" + big + ")",
		"nested evaluations": "MATCH (n) RETURN [i IN [1] | [(n)-->() | host.panic(" + big + ")]] + host.panic(" + big + ") AS x",
	} {
		for way, run := range map[string]func(e *Engine) error{
			"Run":         func(e *Engine) error { return drain(e.Run(ctx, q, nil)) },
			"RunStreamed": func(e *Engine) error { return drain(e.RunStreamed(ctx, q, nil)) },
			"RunInTx":     func(e *Engine) error { return drain(e.RunInTx(ctx, q, nil)) },
			"Exec": func(e *Engine) error {
				tx, err := e.BeginTx(ctx)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				return drain(tx.Exec(q, nil))
			},
			"PROFILE": func(e *Engine) error { return drain(e.Run(ctx, "PROFILE "+q, nil)) },
		} {
			t.Run(name+"/"+way, func(t *testing.T) {
				t.Parallel()
				e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{
					Registry: panickingRegistry{funcs.DefaultRegistry}, MemoryBudget: 256 << 20, MemoryAdmissionWait: -1,
				})
				if err := drain(e.RunInTx(ctx, "CREATE (:A)", nil)); err != nil {
					t.Fatal(err)
				}
				for range 3 {
					if err := run(e); !errors.Is(err, ErrInternalPanic) {
						t.Fatalf("%v, want the recovered panic", err)
					}
				}
				if used := e.memPool.Used(); used != 0 {
					t.Errorf("%d KiB stay reserved after 3 panics", used>>10)
				}
			})
		}
	}
}
