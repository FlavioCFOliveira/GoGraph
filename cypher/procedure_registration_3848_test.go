package cypher

// procedure_registration_3848_test.go — rmp #3848: registering a procedure drops
// what the engine compiled without its signature, a compilation in flight included.
//
// Layer: short.

import (
	"context"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func registerPQ3848(t *testing.T, e *Engine) {
	t.Helper()
	err := e.Procs().Register(procs.Signature{
		Namespace: []string{"p"}, Name: "q",
		Outputs: []procs.NamedType{{Name: "x", Kind: expr.KindString}},
	}, func(context.Context, []expr.Value) ([][]expr.Value, error) {
		return [][]expr.Value{{expr.StringValue("s")}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func run3848(e *Engine, q string) error {
	res, err := e.Run(context.Background(), q, map[string]expr.Value{"v": expr.IntegerValue(1)})
	if err != nil {
		return err
	}
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		_ = res.Close() // the iteration error is the result
		return err
	}
	return res.Close()
}

func TestProcedureRegistrationRecompiles_3848(t *testing.T) {
	testfw.Begin(t).Parallel()
	const q = "CALL p.q() YIELD x MATCH (x) RETURN count(*)"
	e := NewEngine(lpgtest.StringFloat64(t))
	if err := run3848(e, q); err == nil || !strings.Contains(err.Error(), "procedure not found") {
		t.Fatalf("before the registration: %v", err)
	}
	registerPQ3848(t, e)
	if err := run3848(e, q); err == nil || !strings.Contains(err.Error(), "VariableTypeConflict") {
		t.Fatalf("after the registration: %v, want VariableTypeConflict", err)
	}
	if err := run3848(e, "CALL p.q() YIELD x RETURN x"); err != nil {
		t.Fatal(err)
	}
}

func TestProcedureRegistrationDuringCompilation_3848(t *testing.T) {
	testfw.Begin(t).Parallel()
	const q = "CALL p.q() YIELD x MATCH (x), (n:L) WHERE n.k = $v RETURN count(*)"
	e := NewEngine(lpgtest.StringFloat64(t))
	registered := false
	// The hook runs after the analysis and before the entry is stored.
	e.paramTypeResolveHookForTest = func() {
		if !registered {
			registered = true
			registerPQ3848(t, e)
		}
	}
	_ = run3848(e, q) // compiled without the signature; its own outcome does not matter
	if !registered {
		t.Fatal("the compilation did not reach the hook")
	}
	if err := run3848(e, q); err == nil || !strings.Contains(err.Error(), "VariableTypeConflict") {
		t.Fatalf("after the registration: %v, want VariableTypeConflict", err)
	}
}
