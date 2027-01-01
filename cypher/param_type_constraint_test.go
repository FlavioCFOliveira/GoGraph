package cypher_test

// param_type_constraint_test.go — D655 (sprint 382, rmp #3532): a parameter
// compared with a property is refused for its type only when a property-type
// constraint (IS :: T) fixes the property's type. Without one the comparison
// follows openCypher: a value of another type compares false and yields no row.
// The signal is schema, so a cached plan follows every constraint change.

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// paramTypeRows runs q with $p = v and returns the row count, or the error.
func paramTypeRows(eng *cypher.Engine, q string, v expr.Value) (int, error) {
	res, err := eng.Run(context.Background(), q, map[string]expr.Value{"p": v})
	if err != nil {
		return 0, err
	}
	n := 0
	for res.Next() {
		n++
	}
	err = res.Err()
	if cerr := res.Close(); err == nil {
		err = cerr
	}
	return n, err
}

func paramTypeEngine(t *testing.T) *cypher.Engine {
	t.Helper()
	eng, _ := paramTypeEngines(t)
	return eng
}

// paramTypeEngines returns two engines over one seeded store.
func paramTypeEngines(t *testing.T) (*cypher.Engine, *cypher.Engine) {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngine(g)
	for _, q := range []string{
		`CREATE (:Person {name: 'Alice', age: 30}), (:Person {name: 'Bob', age: 25})`,
		`CREATE INDEX person_name FOR (n:Person) ON (n.name)`,
	} {
		if err := drainWrite(eng.RunInTx(context.Background(), q, nil)); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return eng, cypher.NewEngine(g)
}

func mustDDL(t *testing.T, eng *cypher.Engine, q string) {
	t.Helper()
	if err := drainWrite(eng.Run(context.Background(), q, nil)); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func wantParamTypeError(t *testing.T, err error, want expr.Kind) {
	t.Helper()
	var pte *sema.ParamTypeError
	if !errors.As(err, &pte) {
		t.Fatalf("got %v, want a *sema.ParamTypeError", err)
	}
	if pte.Name != "p" || pte.Expected != want {
		t.Fatalf("ParamTypeError = %+v, want $p expected %v", pte, want)
	}
}

const (
	byName = `MATCH (n:Person) WHERE n.name = $p RETURN n.name`
	byAge  = `MATCH (n:Person) WHERE n.age = $p RETURN n.name`
)

// TestParamType_NoConstraintFollowsOpenCypher: an index proves no type, so an
// integer parameter against string data is accepted and matches nothing.
func TestParamType_NoConstraintFollowsOpenCypher(t *testing.T) {
	t.Parallel()
	eng := paramTypeEngine(t)
	if n, err := paramTypeRows(eng, byName, expr.IntegerValue(42)); err != nil || n != 0 {
		t.Fatalf("integer against an indexed, unconstrained string property = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := paramTypeRows(eng, byAge, expr.StringValue("30")); err != nil || n != 0 {
		t.Fatalf("string against an unconstrained integer property = (%d, %v), want (0, nil)", n, err)
	}
}

// TestParamType_ConstraintRefusesOnlyIncompatibleKinds: under IS :: STRING an
// integer is refused and a string or NULL accepted; under IS :: INTEGER a float
// is accepted (5 = 5.0 is true) and matches.
func TestParamType_ConstraintRefusesOnlyIncompatibleKinds(t *testing.T) {
	t.Parallel()
	eng := paramTypeEngine(t)
	mustDDL(t, eng, `CREATE CONSTRAINT person_name_str FOR (n:Person) REQUIRE n.name IS :: STRING`)
	mustDDL(t, eng, `CREATE CONSTRAINT person_age_int FOR (n:Person) REQUIRE n.age IS :: INTEGER`)

	_, err := paramTypeRows(eng, byName, expr.IntegerValue(42))
	wantParamTypeError(t, err, expr.KindString)
	if n, err := paramTypeRows(eng, byName, expr.StringValue("Alice")); err != nil || n != 1 {
		t.Fatalf("string under IS :: STRING = (%d, %v), want (1, nil)", n, err)
	}
	if n, err := paramTypeRows(eng, byName, expr.Null); err != nil || n != 0 {
		t.Fatalf("NULL under IS :: STRING = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := paramTypeRows(eng, byAge, expr.FloatValue(30)); err != nil || n != 1 {
		t.Fatalf("float 30.0 under IS :: INTEGER = (%d, %v), want (1, nil)", n, err)
	}
	_, err = paramTypeRows(eng, byAge, expr.StringValue("30"))
	wantParamTypeError(t, err, expr.KindInteger)
}

// TestParamType_PlanCacheFollowsConstraintChanges: the same cached query is
// accepted, refused once the constraint exists, and accepted again after DROP,
// including when another engine over the same store makes the change.
func TestParamType_PlanCacheFollowsConstraintChanges(t *testing.T) {
	t.Parallel()
	eng, other := paramTypeEngines(t)
	check := func(step string, refused bool) {
		t.Helper()
		n, err := paramTypeRows(eng, byName, expr.IntegerValue(42))
		if refused {
			if err == nil {
				t.Fatalf("%s: accepted, want a *sema.ParamTypeError", step)
			}
			wantParamTypeError(t, err, expr.KindString)
			return
		}
		if err != nil || n != 0 {
			t.Fatalf("%s: (%d, %v), want (0, nil)", step, n, err)
		}
	}
	check("before any constraint (plan cached)", false)
	mustDDL(t, eng, `CREATE CONSTRAINT person_name_str FOR (n:Person) REQUIRE n.name IS :: STRING`)
	check("after CREATE CONSTRAINT", true)
	mustDDL(t, eng, `DROP CONSTRAINT person_name_str`)
	check("after DROP CONSTRAINT", false)
	mustDDL(t, other, `CREATE CONSTRAINT person_name_str2 FOR (n:Person) REQUIRE n.name IS :: STRING`)
	check("after CREATE CONSTRAINT through another engine", true)
	mustDDL(t, other, `DROP CONSTRAINT person_name_str2`)
	check("after DROP CONSTRAINT through another engine", false)
}
