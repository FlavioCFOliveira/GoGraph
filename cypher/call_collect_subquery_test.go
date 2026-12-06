package cypher_test

// call_collect_subquery_test.go — regression tests for the CALL { … } inline
// subquery clause (rmp #2046) and the COLLECT { … } subquery expression (rmp
// #2047).
//
// Semantics are those of the Neo4j Cypher 5 manual (CALL subqueries; COLLECT
// subqueries); neither construct is part of the openCypher 9 TCK.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// subqueryFixture builds three people and three dogs:
//
//	A -HAS_DOG-> Rex, A -HAS_DOG-> Ace, B -HAS_DOG-> (a dog with no name)
//
// C has no dog.
func subqueryFixture(t *testing.T) *cypher.Engine {
	t.Helper()
	eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
	runSetup(t, eng, `CREATE (a:Person {name: 'A'}), (b:Person {name: 'B'}), (:Person {name: 'C'}),
		(a)-[:HAS_DOG]->(:Dog {name: 'Rex'}), (a)-[:HAS_DOG]->(:Dog {name: 'Ace'}),
		(b)-[:HAS_DOG]->(:Dog)`)
	return eng
}

// render prints one value canonically: a node as its name property, a list
// element by element, anything else through its String method.
func render(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case expr.NodeValue:
		return fmt.Sprintf("node(%s)", render(x.Properties["name"]))
	case expr.RelationshipValue:
		return "rel(" + x.Type + ")"
	case expr.ListValue:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = render(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case expr.Value:
		if expr.IsNull(x) {
			return "null"
		}
		if s, ok := x.(expr.StringValue); ok {
			return string(s)
		}
		return x.String()
	default:
		return fmt.Sprint(v)
	}
}

// rowsOf drains res into one "col=value col=value" line per row.
func rowsOf(t *testing.T, res *cypher.Result) []string {
	t.Helper()
	defer func() { _ = res.Close() }()
	var out []string
	for res.Next() {
		rec := res.Record()
		parts := make([]string, 0, len(res.Columns()))
		for _, c := range res.Columns() {
			parts = append(parts, c+"="+render(rec[c]))
		}
		out = append(out, strings.Join(parts, " "))
	}
	if err := res.Err(); err != nil {
		t.Fatalf("iterate: %v", err)
	}
	return out
}

// read runs a read query through Run and returns its rows.
func read(t *testing.T, eng *cypher.Engine, q string) []string {
	t.Helper()
	res, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("Run(%s): %v", q, err)
	}
	return rowsOf(t, res)
}

// write runs a statement through RunInTx and returns its rows.
func write(t *testing.T, eng *cypher.Engine, q string) []string {
	t.Helper()
	res, err := eng.RunInTx(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("RunInTx(%s): %v", q, err)
	}
	return rowsOf(t, res)
}

// wantRows compares rows exactly, in order.
func wantRows(t *testing.T, q string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s\n got: %q\nwant: %q", q, got, want)
	}
}

// wantError asserts that q fails, through Run or while draining, with an
// error whose text contains every fragment.
func wantError(t *testing.T, eng *cypher.Engine, q string, fragments ...string) {
	t.Helper()
	res, err := eng.Run(context.Background(), q, nil)
	if err == nil {
		for res.Next() {
		}
		err = res.Err()
		_ = res.Close()
	}
	if err == nil {
		t.Fatalf("%s: expected an error, got none", q)
	}
	t.Logf("%s\n  -> %v", q, err)
	for _, f := range fragments {
		if !strings.Contains(err.Error(), f) {
			t.Fatalf("%s: error %q does not contain %q", q, err, f)
		}
	}
}

// ── CALL { … } (rmp #2046) ──────────────────────────────────────────────────

func TestCallSubquery_ReturningImportsAndAggregatesPerRow(t *testing.T) {
	t.Parallel()
	eng := subqueryFixture(t)

	q := `MATCH (p:Person)
		CALL { WITH p MATCH (p)-[:HAS_DOG]->(d:Dog) RETURN count(d) AS dogs }
		RETURN p.name AS name, dogs ORDER BY name`
	// The aggregation runs once per incoming row, so C's empty match still
	// yields one row with 0.
	wantRows(t, q, read(t, eng, q), "name=A dogs=2", "name=B dogs=1", "name=C dogs=0")
}

func TestCallSubquery_RowsMultiplyAndEmptyBodyDropsTheRow(t *testing.T) {
	t.Parallel()
	eng := subqueryFixture(t)

	q := `UNWIND [0, 1, 2] AS x
		CALL { WITH x UNWIND range(1, x) AS y RETURN y }
		RETURN x, y ORDER BY x, y`
	wantRows(t, q, read(t, eng, q), "x=1 y=1", "x=2 y=1", "x=2 y=2")
}

func TestCallSubquery_ImportedEntityDrivesThePattern(t *testing.T) {
	t.Parallel()
	eng := subqueryFixture(t)

	q := `MATCH (p:Person)
		CALL { WITH p MATCH (p)-[:HAS_DOG]->(d:Dog) WHERE d.name IS NOT NULL RETURN d.name AS dog }
		RETURN p.name AS owner, dog ORDER BY dog`
	wantRows(t, q, read(t, eng, q), "owner=A dog=Ace", "owner=A dog=Rex")
}

func TestCallSubquery_BodyWithoutImportSeesNoOuterVariable(t *testing.T) {
	t.Parallel()
	eng := subqueryFixture(t)

	// Uncorrelated: the count is the same for every person.
	q := `MATCH (p:Person) CALL { MATCH (d:Dog) RETURN count(d) AS c } RETURN p.name AS name, c ORDER BY name`
	wantRows(t, q, read(t, eng, q), "name=A c=3", "name=B c=3", "name=C c=3")

	// A non-imported outer name is a fresh variable inside the body: here p
	// binds dogs, not the outer person.
	q = `MATCH (p:Person {name: 'A'}) CALL { MATCH (p:Dog) RETURN count(p) AS c } RETURN p.name AS name, c`
	wantRows(t, q, read(t, eng, q), "name=A c=3")

	wantError(t, eng, `MATCH (p:Person) CALL { RETURN p.name AS n } RETURN n`, `undefined variable "p"`)
}

func TestCallSubquery_ImportingWithIsTheOnlyImport(t *testing.T) {
	t.Parallel()
	eng := subqueryFixture(t)

	// Only q is imported; p is not visible.
	wantError(t, eng, `MATCH (p:Person) WITH p, 1 AS q CALL { WITH q RETURN p.name AS n } RETURN n`, `undefined variable "p"`)
	// A later WITH may descope an import.
	q := `MATCH (p:Person {name: 'A'}) CALL { WITH p WITH p.name AS n RETURN n } RETURN n`
	wantRows(t, q, read(t, eng, q), "n=A")
	// A filtering WITH after the importing one is the documented workaround.
	q = `MATCH (p:Person) CALL { WITH p WITH p WHERE p.name <> 'B' RETURN p.name AS n } RETURN n ORDER BY n`
	wantRows(t, q, read(t, eng, q), "n=A", "n=C")
}

func TestCallSubquery_RejectsMalformedForms(t *testing.T) {
	t.Parallel()
	eng := subqueryFixture(t)

	for _, tc := range []struct {
		q    string
		frag string
	}{
		// Clauses the manual forbids on an importing WITH.
		{`MATCH (p:Person) CALL { WITH p WHERE p.name = 'A' RETURN p.name AS n } RETURN n`, "importing WITH"},
		{`MATCH (p:Person) CALL { WITH DISTINCT p RETURN p.name AS n } RETURN n`, "importing WITH"},
		{`MATCH (p:Person) CALL { WITH p ORDER BY p.name RETURN p.name AS n } RETURN n`, "importing WITH"},
		{`MATCH (p:Person) CALL { WITH p LIMIT 1 RETURN p.name AS n } RETURN n`, "importing WITH"},
		// Aliasing in the leading WITH is not an import: p is undefined there.
		{`MATCH (p:Person) CALL { WITH p AS q RETURN q.name AS n } RETURN n`, `undefined variable "p"`},
		// A returned name may not already exist in the outer scope.
		{`MATCH (p:Person) CALL { WITH p RETURN p } RETURN p`, "outer scope"},
		{`MATCH (p:Person) WITH p, 1 AS n CALL { RETURN 2 AS n } RETURN n`, "outer scope"},
		// A returned expression must be aliased.
		{`CALL { RETURN 1 + 1 } RETURN 1 AS x`, "aliased"},
		// Every UNION branch must return.
		{`CALL { CREATE (:X) UNION CREATE (:Y) } RETURN 1 AS x`, "UNION"},
		// IN TRANSACTIONS runs only as an autocommit statement, which Run is not
		// (rmp #3201), and Neo4j's CONCURRENT option is not supported; the
		// variable scope clause and OPTIONAL CALL are not supported.
		{`UNWIND [1] AS x CALL { WITH x CREATE (:X) } IN TRANSACTIONS RETURN x`, "can only run as an autocommit statement"},
		{`UNWIND [1] AS x CALL { WITH x CREATE (:X) } IN TRANSACTIONS OF 10 ROWS RETURN x`, "can only run as an autocommit statement"},
		{`UNWIND [1] AS x CALL { WITH x CREATE (:X) } in 2 concurrent transactions RETURN x`, "supports only the form"},
		{`MATCH (p:Person) CALL (p) { RETURN p.name AS n } RETURN n`, "parse"},
		{`MATCH (p:Person) OPTIONAL CALL { WITH p RETURN p.name AS n } RETURN n`, "parse"},
		// Inner variables do not leak.
		{`CALL { MATCH (d:Dog) RETURN count(d) AS c } RETURN d`, `undefined variable "d"`},
	} {
		wantError(t, eng, tc.q, tc.frag)
	}
}

func TestCallSubquery_LeadingClauseAndUnionBodies(t *testing.T) {
	t.Parallel()
	eng := subqueryFixture(t)

	q := `CALL { MATCH (d:Dog) WHERE d.name IS NOT NULL RETURN d.name AS name } RETURN name ORDER BY name`
	wantRows(t, q, read(t, eng, q), "name=Ace", "name=Rex")

	q = `CALL { MATCH (d:Dog) WHERE d.name IS NOT NULL RETURN 'dog' AS kind
		UNION MATCH (p:Person) RETURN 'person' AS kind } RETURN kind ORDER BY kind`
	wantRows(t, q, read(t, eng, q), "kind=dog", "kind=person")

	q = `CALL { MATCH (d:Dog) WHERE d.name IS NOT NULL RETURN 'dog' AS kind
		UNION ALL MATCH (p:Person) RETURN 'person' AS kind } RETURN kind, count(*) AS n ORDER BY kind`
	wantRows(t, q, read(t, eng, q), "kind=dog n=2", "kind=person n=3")

	// Each branch imports for itself.
	q = `MATCH (p:Person {name: 'A'})
		CALL { WITH p MATCH (p)-[:HAS_DOG]->(d) RETURN d.name AS x
		       UNION ALL WITH p RETURN p.name AS x }
		RETURN x ORDER BY x`
	wantRows(t, q, read(t, eng, q), "x=A", "x=Ace", "x=Rex")
}

func TestCallSubquery_ReturnedValuesKeepTheirKind(t *testing.T) {
	t.Parallel()
	eng := subqueryFixture(t)

	// A returned node drives a later pattern.
	q := `CALL { MATCH (p:Person {name: 'A'}) RETURN p AS who }
		MATCH (who)-[:HAS_DOG]->(d) RETURN who.name AS owner, d.name AS dog ORDER BY dog`
	wantRows(t, q, read(t, eng, q), "owner=A dog=Ace", "owner=A dog=Rex")

	// A returned integer equal to an existing node id stays an integer.
	q = `MATCH (p:Person {name: 'A'}) CALL { RETURN 0 AS z, 1 AS o } RETURN z, o, p.name AS name`
	wantRows(t, q, read(t, eng, q), "z=0 o=1 name=A")

	// Relationships and nodes are returned as entities.
	q = `MATCH (p:Person {name: 'B'})
		CALL { WITH p MATCH (p)-[r:HAS_DOG]->(d) RETURN r, d }
		RETURN type(r) AS t, labels(d) AS l, r, d`
	wantRows(t, q, read(t, eng, q), "t=HAS_DOG l=[Dog] r=rel(HAS_DOG) d=node(null)")
}

func TestCallSubquery_UnitSubqueryWritesAndKeepsCardinality(t *testing.T) {
	t.Parallel()
	eng := subqueryFixture(t)

	q := `MATCH (p:Person) CALL { WITH p CREATE (:Log {who: p.name}) } RETURN count(*) AS c`
	wantRows(t, q, write(t, eng, q), "c=3")
	q = `MATCH (l:Log) RETURN l.who AS who ORDER BY who`
	wantRows(t, q, read(t, eng, q), "who=A", "who=B", "who=C")

	// A unit body that writes several times per row still emits the row once.
	q = `MATCH (p:Person {name: 'A'}) CALL { WITH p UNWIND range(1, 3) AS i CREATE (:Tick {i: i}) } RETURN p.name AS n`
	wantRows(t, q, write(t, eng, q), "n=A")
	q = `MATCH (t:Tick) RETURN count(t) AS c`
	wantRows(t, q, read(t, eng, q), "c=3")

	// A returning body may write too.
	q = `MATCH (p:Person {name: 'C'}) CALL { WITH p CREATE (p)-[:HAS_DOG]->(d:Dog {name: 'New'}) RETURN d.name AS dog } RETURN dog`
	wantRows(t, q, write(t, eng, q), "dog=New")

	// Run refuses a statement whose CALL body writes.
	if _, err := eng.Run(context.Background(), `CALL { CREATE (:X) RETURN 1 AS one } RETURN one`, nil); err == nil {
		t.Fatal("Run accepted a CALL body that writes")
	}
}

func TestCallSubquery_LaterRowsSeeEarlierRowsWrites(t *testing.T) {
	t.Parallel()
	eng := subqueryFixture(t)

	// The body runs once per incoming row and each run observes the writes of
	// the runs before it (Neo4j Cypher 5 manual, CALL subqueries, "incremental
	// updates").
	q := `UNWIND [1, 2, 3] AS i
		CALL { MATCH (x:Ctr) WITH count(x) AS c CREATE (:Ctr) RETURN c }
		RETURN i, c ORDER BY i`
	wantRows(t, q, write(t, eng, q), "i=1 c=0", "i=2 c=1", "i=3 c=2")
}

func TestCallSubquery_WriteIsAtomicWithTheStatement(t *testing.T) {
	t.Parallel()
	eng := subqueryFixture(t)

	// The second row divides by zero after the first row's CALL has written:
	// the statement fails and nothing it wrote survives.
	res, err := eng.RunInTx(context.Background(),
		`UNWIND [1, 0] AS x CALL { WITH x CREATE (:Atomic {x: x}) } RETURN 10 / x AS q`, nil)
	if err == nil {
		for res.Next() {
		}
		err = res.Err()
		_ = res.Close()
	}
	if err == nil {
		t.Fatal("expected a division-by-zero error")
	}
	q := `MATCH (a:Atomic) RETURN count(a) AS c`
	wantRows(t, q, read(t, eng, q), "c=0")
}

func TestCallSubquery_NestedAndWithExpressionSubqueries(t *testing.T) {
	t.Parallel()
	eng := subqueryFixture(t)

	q := `MATCH (p:Person)
		CALL { WITH p
		       CALL { WITH p MATCH (p)-[:HAS_DOG]->(d) RETURN count(d) AS n }
		       RETURN n * 10 AS tens }
		RETURN p.name AS name, tens ORDER BY name`
	wantRows(t, q, read(t, eng, q), "name=A tens=20", "name=B tens=10", "name=C tens=0")

	q = `MATCH (p:Person)
		CALL { WITH p RETURN COUNT { (p)-[:HAS_DOG]->() } AS n, EXISTS { (p)-[:HAS_DOG]->() } AS has }
		RETURN p.name AS name, n, has ORDER BY name`
	wantRows(t, q, read(t, eng, q), "name=A n=2 has=true", "name=B n=1 has=true", "name=C n=0 has=false")
}

// TestSubqueryExpressions_RejectWritesNestedInCall pins that a read-only
// subquery expression refuses a write at any depth, including inside a nested
// CALL { … } body, at compile time and under both entry points. Before the
// check looked into CALL bodies, `WHERE EXISTS { CALL { CREATE … } … }` ran its
// CREATE once per outer row under RunInTx, and EXISTS/COUNT in a projection
// failed at run time with "unsupported IR node". A write at the top of a COUNT
// body was accepted and silently not executed.
func TestSubqueryExpressions_RejectWritesNestedInCall(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		q, kind string
	}{
		{`MATCH (p:Person) WHERE EXISTS { CALL { CREATE (:Bad) } MATCH (p) RETURN p } RETURN p.name AS n`, "EXISTS"},
		{`MATCH (p:Person) WHERE EXISTS { CALL { CREATE (:Bad) } MATCH (p) } RETURN p.name AS n`, "EXISTS"},
		{`MATCH (p:Person) RETURN EXISTS { CALL { WITH p CREATE (:Bad) RETURN 1 AS x } RETURN x } AS n`, "EXISTS"},
		{`MATCH (p:Person) RETURN EXISTS { CALL { CALL { CREATE (:Bad) } RETURN 1 AS x } RETURN x } AS n`, "EXISTS"},
		{`MATCH (p:Person) RETURN COUNT { CALL { CREATE (:Bad) } MATCH (p) RETURN p } AS n`, "COUNT"},
		{`MATCH (p:Person) WHERE COUNT { CALL { WITH p SET p.bad = true } MATCH (p) } > 0 RETURN p.name AS n`, "COUNT"},
		{`MATCH (p:Person) RETURN COUNT { CREATE (:Bad) RETURN 1 AS x } AS n`, "COUNT"},
		{`MATCH (p:Person) RETURN COLLECT { CALL { CREATE (:Bad) } RETURN 1 AS x } AS n`, "COLLECT"},
		{`MATCH (p:Person) RETURN COLLECT { CALL { WITH p DETACH DELETE p } RETURN 1 AS x } AS n`, "COLLECT"},
	} {
		for _, inTx := range []bool{false, true} {
			eng := subqueryFixture(t)
			run := eng.Run
			if inTx {
				run = eng.RunInTx
			}
			res, err := run(context.Background(), tc.q, nil)
			if err == nil {
				_ = res.Close()
				t.Fatalf("inTx=%v %s: accepted, want a compile-time rejection", inTx, tc.q)
			}
			want := "InvalidClauseComposition: " + tc.kind + " subquery cannot contain update clauses"
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("inTx=%v %s:\n  error %q\n  does not contain %q", inTx, tc.q, err, want)
			}
			q := `MATCH (b:Bad) RETURN count(b) AS c`
			wantRows(t, q, read(t, eng, q), "c=0")
			q = `MATCH (p:Person) WHERE p.bad IS NOT NULL RETURN count(p) AS c`
			wantRows(t, q, read(t, eng, q), "c=0")
		}
	}
}

// ── COLLECT { … } (rmp #2047) ───────────────────────────────────────────────

func TestCollectSubquery_CollectsOneColumnPerOuterRow(t *testing.T) {
	t.Parallel()
	eng := subqueryFixture(t)

	q := `MATCH (p:Person)
		RETURN p.name AS name, COLLECT { MATCH (p)-[:HAS_DOG]->(d:Dog) RETURN d.name ORDER BY d.name } AS dogs
		ORDER BY name`
	// Nulls are kept, unlike collect(); an empty body is an empty list.
	wantRows(t, q, read(t, eng, q), "name=A dogs=[Ace, Rex]", "name=B dogs=[null]", "name=C dogs=[]")
}

func TestCollectSubquery_EntitiesUnionsAndNesting(t *testing.T) {
	t.Parallel()
	eng := subqueryFixture(t)

	q := `MATCH (p:Person {name: 'A'}) RETURN COLLECT { MATCH (p)-[:HAS_DOG]->(d) RETURN d ORDER BY d.name } AS dogs`
	wantRows(t, q, read(t, eng, q), "dogs=[node(Ace), node(Rex)]")

	q = `RETURN COLLECT { MATCH (d:Dog) WHERE d.name IS NOT NULL RETURN 'x' AS v UNION MATCH (p:Person) RETURN 'x' AS v } AS l`
	wantRows(t, q, read(t, eng, q), "l=[x]")

	q = `RETURN size(COLLECT { MATCH (d:Dog) RETURN 1 AS v UNION ALL MATCH (p:Person) RETURN 1 AS v }) AS n`
	wantRows(t, q, read(t, eng, q), "n=6")

	q = `MATCH (p:Person) WHERE size(COLLECT { WITH p MATCH (p)-[:HAS_DOG]->(d) RETURN d }) > 1 RETURN p.name AS name`
	wantRows(t, q, read(t, eng, q), "name=A")

	q = `MATCH (p:Person {name: 'A'})
		RETURN COLLECT { MATCH (p)-[:HAS_DOG]->(d) WITH d ORDER BY d.name
		                 RETURN COLLECT { WITH d RETURN d.name + '!' } } AS l`
	wantRows(t, q, read(t, eng, q), "l=[[Ace!], [Rex!]]")
}

func TestCollectSubquery_ScopingAndRejections(t *testing.T) {
	t.Parallel()
	eng := subqueryFixture(t)

	// Inner variables do not leak.
	wantError(t, eng, `MATCH (p:Person) RETURN COLLECT { MATCH (p)-->(d) RETURN d.name } AS l, d`, `undefined variable "d"`)
	for _, tc := range []struct {
		q    string
		frag string
	}{
		{`RETURN COLLECT { MATCH (d:Dog) } AS l`, ""},
		{`RETURN COLLECT { MATCH (d:Dog) RETURN d.name, d } AS l`, "exactly one column"},
		{`RETURN COLLECT { MATCH (d:Dog) RETURN * } AS l`, "exactly one column"},
		{`RETURN COLLECT { CREATE (d:Dog) RETURN d } AS l`, "update clauses"},
	} {
		wantError(t, eng, tc.q, tc.frag)
	}

	// collect stays usable as the aggregate and as an identifier.
	q := `MATCH (d:Dog) WITH d.name AS collect RETURN collect(collect) AS names`
	got := read(t, eng, q)
	if len(got) != 1 || !strings.Contains(got[0], "Ace") || !strings.Contains(got[0], "Rex") {
		t.Fatalf("%s: got %q", q, got)
	}
	// `collect {` followed by a map projection item is still a map projection.
	q = `WITH {a: 1} AS collect RETURN collect {.a} AS m`
	wantRows(t, q, read(t, eng, q), "m={a: 1}")
}

func TestCollectSubquery_InAWritingStatement(t *testing.T) {
	t.Parallel()
	eng := subqueryFixture(t)

	q := `MATCH (p:Person {name: 'A'})
		CREATE (s:Summary {dogs: COLLECT { MATCH (p)-[:HAS_DOG]->(d) RETURN d.name ORDER BY d.name }})
		RETURN s.dogs AS dogs`
	wantRows(t, q, write(t, eng, q), "dogs=[Ace, Rex]")
}
