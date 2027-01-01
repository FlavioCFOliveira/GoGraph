package cypher_test

// list_nonlist_source_3325_test.go — rmp #3325: `[x IN 1 | x]` returned []
// instead of an error. The iteration source of a list comprehension, a
// quantifier (all/any/none/single) or reduce must be a List:
//
//   - statically known not to be one → compile-time SyntaxError
//     InvalidArgumentType (as `1 IN true`, TCK List5 [42]);
//   - otherwise a non-null non-list value at run time → TypeError
//     InvalidArgumentType (as indexing a non-list, TCK List1 [6]).
//
// A String, a Map, a Node, a Relationship and a Path are not Lists. A null
// source keeps its null result (rmp #3324).
//
// Layer: short.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
)

func TestNonListIterationSource3325(t *testing.T) {
	t.Parallel()

	eng := newEngine3040(t)
	mustRun3040(t, eng, "CREATE (:A {k: 1})-[:R]->(:A {k: 2})")
	ctx := context.Background()

	compileTime := []string{
		"RETURN [x IN 1 | x] AS v",
		"RETURN [x IN 'abc' | x] AS v",
		"RETURN [x IN {a: 1} WHERE true] AS v",
		"MATCH (n:A {k: 1}) RETURN [x IN n | x] AS v",
		"MATCH ()-[r:R]->() RETURN [x IN r | x] AS v",
		"MATCH p = (:A)-[:R]->() RETURN [x IN p | x] AS v",
		// WITH keeps the kind of the variable it forwards (rmp #3801).
		"MATCH (n:A {k: 1}) WITH n AS m RETURN [x IN m | x] AS v",
		"MATCH p = (:A)-[:R]->() WITH p AS q RETURN [x IN q | x] AS v",
		"RETURN any(x IN 1 WHERE x > 0) AS v",
		"RETURN reduce(s = 0, x IN 'abc' | s) AS v",
	}
	for _, q := range compileTime {
		t.Run("compile/"+q, func(t *testing.T) {
			res, err := eng.Run(ctx, q, nil)
			if err == nil {
				_ = res.Close() // the assertion below reports the defect; the close error is irrelevant
				t.Fatalf("%s: accepted at compile time; want SyntaxError InvalidArgumentType", q)
			}
			var se *sema.ScopeError
			if !errors.As(err, &se) || se.Kind != sema.KindInvalidArgumentType {
				t.Fatalf("%s: got %T %v; want a sema InvalidArgumentType", q, err, err)
			}
		})
	}

	// The source's type is known only at run time: a parameter, a property, a
	// graph element a function returns, or another function result.
	runtime := []struct {
		name, query string
		params      map[string]expr.Value
	}{
		{"param integer", "RETURN [x IN $p | x] AS v", map[string]expr.Value{"p": expr.IntegerValue(1)}},
		{"param string", "RETURN [x IN $p | x] AS v", map[string]expr.Value{"p": expr.StringValue("abc")}},
		{"param map", "RETURN [x IN $p | x] AS v", map[string]expr.Value{"p": expr.MapValue{"a": expr.IntegerValue(1)}}},
		{"property", "MATCH (n:A {k: 1}) RETURN [x IN n.k | x] AS v", nil},
		{"computed node", "MATCH (n:A {k: 1}) WITH coalesce(n, n) AS m RETURN [x IN m | x] AS v", nil},
		{"computed path", "MATCH p = (:A)-[:R]->() WITH coalesce(p, p) AS q RETURN [x IN q | x] AS v", nil},
		{"function result", "RETURN [x IN toString(1) | x] AS v", nil},
		{"all", "RETURN all(x IN $p WHERE true) AS v", map[string]expr.Value{"p": expr.IntegerValue(1)}},
		{"any", "RETURN any(x IN $p WHERE true) AS v", map[string]expr.Value{"p": expr.IntegerValue(1)}},
		{"none", "RETURN none(x IN $p WHERE true) AS v", map[string]expr.Value{"p": expr.IntegerValue(1)}},
		{"single", "RETURN single(x IN $p WHERE true) AS v", map[string]expr.Value{"p": expr.IntegerValue(1)}},
		{"reduce", "RETURN reduce(s = 0, x IN $p | s) AS v", map[string]expr.Value{"p": expr.IntegerValue(1)}},
		{"quantifier in WHERE", "MATCH (n:A) WHERE any(x IN n.k WHERE x > 0) RETURN n", nil},
	}
	for _, tc := range runtime {
		t.Run("runtime/"+tc.name, func(t *testing.T) {
			res, err := eng.Run(ctx, tc.query, tc.params)
			if err != nil {
				t.Fatalf("%s: compile-time error %v; want a runtime TypeError", tc.query, err)
			}
			for res.Next() { // drain: the error surfaces during iteration
			}
			err = res.Err()
			if cerr := res.Close(); err == nil {
				err = cerr
			}
			if err == nil {
				t.Fatalf("%s: no error; want TypeError InvalidArgumentType", tc.query)
			}
			var ee *expr.EvalError
			if !errors.As(err, &ee) || !strings.HasPrefix(ee.Msg, "InvalidArgumentType:") {
				t.Fatalf("%s: got %T %v; want an InvalidArgumentType EvalError", tc.query, err, err)
			}
		})
	}

	// Unchanged: List and null sources.
	unchanged := []struct {
		name, query string
		params      map[string]expr.Value
		wantNull    bool
	}{
		{"list param", "RETURN [x IN $p | x] AS v", map[string]expr.Value{"p": expr.ListValue{expr.IntegerValue(1)}}, false},
		{"null param", "RETURN [x IN $p | x] AS v", map[string]expr.Value{"p": expr.Null}, true},
		{"null quantifier", "RETURN any(x IN $p WHERE true) AS v", map[string]expr.Value{"p": expr.Null}, true},
		{"null reduce", "RETURN reduce(s = 0, x IN $p | s) AS v", map[string]expr.Value{"p": expr.Null}, true},
		{"path nodes", "MATCH p = (:A)-[:R]->() RETURN [x IN nodes(p) | x.k] AS v", nil, false},
		{"var-length relationships", "MATCH (:A)-[r:R*]->() RETURN [x IN r | type(x)] AS v", nil, false},
	}
	for _, tc := range unchanged {
		t.Run("unchanged/"+tc.name, func(t *testing.T) {
			res, err := eng.Run(ctx, tc.query, tc.params)
			if err != nil {
				t.Fatalf("%s: %v", tc.query, err)
			}
			defer func() { _ = res.Close() }() // read-only result; a close error is irrelevant here
			if !res.Next() {
				t.Fatalf("%s: no row (err %v)", tc.query, res.Err())
			}
			v, ok := res.Record()["v"].(expr.Value)
			if !ok {
				t.Fatalf("%s: column v is %T", tc.query, res.Record()["v"])
			}
			if expr.IsNull(v) != tc.wantNull {
				t.Fatalf("%s: got %v, want null=%v", tc.query, v, tc.wantNull)
			}
			if !tc.wantNull {
				if _, isList := v.(expr.ListValue); !isList {
					t.Fatalf("%s: got %v (%T), want a List", tc.query, v, v)
				}
			}
		})
	}
}
