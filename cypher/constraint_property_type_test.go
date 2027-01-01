package cypher_test

// constraint_property_type_test.go — property-type constraints (rmp #2202,
// docs/design-schema-indexes-376.md §3): DDL forms, commit-time enforcement,
// pre-existing data, SHOW / db.constraints, DROP, straddling explicit
// transactions, and durability across WAL replay and checkpoint.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

func ptEngine(t *testing.T) *cypher.Engine {
	t.Helper()
	return cypher.NewEngine(lpgtest.StringFloat64(t))
}

func ptMust(t *testing.T, eng *cypher.Engine, q string) {
	t.Helper()
	if err := cdRunOne(t, eng, q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// ptViolation asserts err is a PROPERTY TYPE violation on (label).prop.
func ptViolation(t *testing.T, q string, err error, label, prop string) {
	t.Helper()
	var cv *exec.ConstraintViolationError
	if !errors.As(err, &cv) || !errors.Is(err, exec.ErrConstraintViolation) {
		t.Fatalf("%s: got %v, want a ConstraintViolationError", q, err)
	}
	if cv.Kind != "PROPERTY TYPE" || cv.Label != label || cv.Property != prop {
		t.Fatalf("%s: got %+v, want PROPERTY TYPE on (%s).%s", q, cv, label, prop)
	}
}

func ptRows(t *testing.T, eng *cypher.Engine, q string) [][]expr.Value {
	t.Helper()
	res, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = res.Close() }()
	var out [][]expr.Value
	n := len(res.Columns())
	for res.Next() {
		row := make([]expr.Value, n)
		for i := range row {
			row[i] = res.ValueAt(i)
		}
		out = append(out, row)
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return out
}

func TestPropertyTypeConstraint_DDLFormsAndShow(t *testing.T) {
	t.Parallel()
	forms := []struct{ q, name, typ string }{
		{"CREATE CONSTRAINT c1 FOR (n:A) REQUIRE n.p IS :: INTEGER", "c1", "INTEGER"},
		{"CREATE CONSTRAINT c2 FOR (n:A) REQUIRE n.q :: int | FLOAT", "c2", "INTEGER | FLOAT"},
		{"CREATE CONSTRAINT c3 IF NOT EXISTS FOR (n:A) REQUIRE n.r IS TYPED LIST<STRING NOT NULL>", "c3", "LIST<STRING NOT NULL>"},
		{"CREATE CONSTRAINT c4 ON (n:A) ASSERT n.s IS TYPED BOOL IF NOT EXISTS", "c4", "BOOLEAN"},
		{"CREATE CONSTRAINT FOR (n:`B b`) REQUIRE n.`x y` IS :: TIMESTAMP WITH TIME ZONE", "b b_x y_type", "ZONED DATETIME"},
	}
	eng := ptEngine(t)
	for _, f := range forms {
		ptMust(t, eng, f.q)
	}
	rows := ptRows(t, eng, "SHOW CONSTRAINTS YIELD name, type, propertyType")
	got := map[string]string{}
	for _, r := range rows {
		if string(r[1].(expr.StringValue)) != "PROPERTY_TYPE" {
			t.Fatalf("row %v: want type PROPERTY_TYPE", r)
		}
		got[string(r[0].(expr.StringValue))] = string(r[2].(expr.StringValue))
	}
	for _, f := range forms {
		if got[f.name] != f.typ {
			t.Errorf("constraint %q: SHOW propertyType %q, want %q (all: %v)", f.name, got[f.name], f.typ, got)
		}
	}
	// db.constraints() carries the same fifth column.
	if rows := ptRows(t, eng, "CALL db.constraints() YIELD name, propertyType WHERE name = 'c2' RETURN propertyType"); len(rows) != 1 ||
		string(rows[0][0].(expr.StringValue)) != "INTEGER | FLOAT" {
		t.Fatalf("db.constraints propertyType: %v", rows)
	}
	// NOT NULL / UNIQUE rows report a null propertyType.
	ptMust(t, eng, "CREATE CONSTRAINT nn FOR (n:A) REQUIRE n.z IS NOT NULL")
	if rows := ptRows(t, eng, "SHOW CONSTRAINTS YIELD name, propertyType WHERE name = 'nn' RETURN propertyType"); len(rows) != 1 || rows[0][0] != expr.Null {
		t.Fatalf("NOT NULL propertyType: %v", rows)
	}
}

func TestPropertyTypeConstraint_DDLRejections(t *testing.T) {
	t.Parallel()
	eng := ptEngine(t)
	for _, q := range []string{
		"CREATE CONSTRAINT FOR (n:A) REQUIRE n.p IS :: INTEGER NOT NULL",
		"CREATE CONSTRAINT FOR (n:A) REQUIRE n.p IS :: MAP",
		"CREATE CONSTRAINT FOR (n:A) REQUIRE n.p IS :: LIST<INTEGER>",
		"CREATE CONSTRAINT FOR (n:A) REQUIRE n.p IS :: ANY",
		"CREATE CONSTRAINT FOR (n:A) REQUIRE n.p IS : INTEGER",
		"CREATE CONSTRAINT FOR ()-[r:R]-() REQUIRE r.p IS :: INTEGER",
	} {
		if err := cdRunOne(t, eng, q); err == nil {
			t.Errorf("%s: expected an error", q)
		}
	}
	// One property-type constraint per (label, property), whatever the type (D18).
	ptMust(t, eng, "CREATE CONSTRAINT t1 FOR (n:A) REQUIRE n.p IS :: INTEGER")
	for _, q := range []string{
		"CREATE CONSTRAINT t2 FOR (n:A) REQUIRE n.p IS :: STRING",
		"CREATE CONSTRAINT t1b FOR (n:A) REQUIRE n.p IS :: INTEGER",
		// Success would say that the type is STRING (rmp #4159).
		"CREATE CONSTRAINT t2 IF NOT EXISTS FOR (n:A) REQUIRE n.p IS :: STRING",
	} {
		if err := cdRunOne(t, eng, q); !errors.Is(err, exec.ErrConstraintAlreadyExists) {
			t.Errorf("%s: got %v, want ErrConstraintAlreadyExists", q, err)
		}
	}
	ptMust(t, eng, "CREATE CONSTRAINT t2 IF NOT EXISTS FOR (n:A) REQUIRE n.p IS :: INTEGER")
	// The name t1 is held by the property-type constraint.
	if err := cdRunOne(t, eng, "CREATE CONSTRAINT t1 FOR (n:A) REQUIRE n.other IS UNIQUE"); !errors.Is(err, exec.ErrConstraintNameConflict) {
		t.Fatalf("name conflict: got %v", err)
	}
}

func TestPropertyTypeConstraint_Enforcement(t *testing.T) {
	t.Parallel()
	eng := ptEngine(t)
	ptMust(t, eng, "CREATE CONSTRAINT age FOR (n:P) REQUIRE n.age IS :: INTEGER")
	ptMust(t, eng, "CREATE CONSTRAINT tags FOR (n:P) REQUIRE n.tags IS :: LIST<STRING NOT NULL>")

	// Conforming writes, and an absent property, are accepted.
	for _, q := range []string{
		"CREATE (:P {age: 3})",
		"CREATE (:P)",
		"CREATE (:P {tags: ['a', 'b']})",
		"CREATE (:P {tags: []})",
		"CREATE (:Q {age: 'not constrained here'})",
		"MATCH (n:P {age: 3}) SET n.age = null",
	} {
		ptMust(t, eng, q)
	}
	// Violations through every way a node can reach the final state.
	bad := []string{
		"CREATE (:P {age: 'x'})",
		"CREATE (:P {age: 1.5})",
		"CREATE (:P {tags: ['a', 1]})",
		"CREATE (:P {tags: 'a'})",
		"MATCH (n:P) WHERE n.age IS NULL SET n.age = 'x'",
		"MATCH (n:Q) SET n:P",
		"MERGE (n:P {age: 'm'})",
		"CREATE (n:P) SET n += {age: true}",
	}
	for _, q := range bad {
		err := cdRunOne(t, eng, q)
		var cv *exec.ConstraintViolationError
		if !errors.As(err, &cv) || cv.Kind != "PROPERTY TYPE" {
			t.Errorf("%s: got %v, want a PROPERTY TYPE violation", q, err)
		}
	}
	// A rejected statement leaves nothing behind.
	if rows := ptRows(t, eng, "MATCH (n:P) WHERE n.age IS NOT NULL AND NOT n.age = 3 RETURN count(n)"); rows[0][0] != expr.IntegerValue(0) {
		t.Fatalf("a violating write survived: %v", rows)
	}
	// DROP lifts the constraint.
	ptMust(t, eng, "DROP CONSTRAINT age")
	ptMust(t, eng, "CREATE (:P {age: 'x'})")
	if err := cdRunOne(t, eng, "DROP CONSTRAINT age"); !errors.Is(err, exec.ErrConstraintNotFound) {
		t.Fatalf("second DROP: got %v", err)
	}
	ptMust(t, eng, "DROP CONSTRAINT age IF EXISTS")
}

func TestPropertyTypeConstraint_PreExistingData(t *testing.T) {
	t.Parallel()
	eng := ptEngine(t)
	ptMust(t, eng, "CREATE (:P {age: 1}), (:P {age: 'two'}), (:P)")
	q := "CREATE CONSTRAINT age FOR (n:P) REQUIRE n.age IS :: INTEGER"
	ptViolation(t, q, cdRunOne(t, eng, q), "P", "age")
	if rows := ptRows(t, eng, "SHOW CONSTRAINTS"); len(rows) != 0 {
		t.Fatalf("a rejected CREATE registered a constraint: %v", rows)
	}
	ptMust(t, eng, "CREATE CONSTRAINT age FOR (n:P) REQUIRE n.age IS :: INTEGER | STRING")
}

// TestPropertyTypeConstraint_ExplicitTxStraddler: a transaction that began
// before the constraint and writes a violating value is refused at its commit.
//
// On the paged engine CREATE CONSTRAINT registers the constraint, so every
// commit from then on checks it, and then waits until every transaction that
// began before it has ended (paged.Graph.awaitSnapshotsFrom, ctx-bounded)
// before it validates the committed data. The DDL therefore runs on its own
// goroutine: run on the straddler's goroutine it waited on the straddler, which
// could only end after the DDL returned — the test waited on itself forever
// (rmp #3532, lane E).
func TestPropertyTypeConstraint_ExplicitTxStraddler(t *testing.T) {
	t.Parallel()
	eng := ptEngine(t)
	ptMust(t, eng, "CREATE (:P {id: 1})")
	tx, err := eng.BeginTx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	res, err := tx.ExecAny("MATCH (n:P {id: 1}) SET n.age = 'old'", nil)
	if err != nil {
		t.Fatal(err)
	}
	for res.Next() {
	}
	_ = res.Close()

	const ddl = "CREATE CONSTRAINT age FOR (n:P) REQUIRE n.age IS :: INTEGER"
	done := make(chan error, 1)
	go func() { done <- cdRunOne(t, eng, ddl) }()
	select {
	case err := <-done:
		t.Fatalf("%s completed (%v) while an older transaction was still open", ddl, err)
	case <-time.After(200 * time.Millisecond):
	}
	// Either serial order is legal. The DDL registers the constraint before it
	// waits, so the straddler normally commits after it and is refused; a commit
	// that won the race instead leaves the value, and the DDL's validation then
	// refuses the constraint. Never both.
	commitErr := tx.Commit()
	var ddlErr error
	select {
	case ddlErr = <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not complete after the older transaction ended", ddl)
	}
	rows := ptRows(t, eng, "MATCH (n:P {id: 1}) RETURN n.age")
	shown := ptRows(t, eng, "SHOW CONSTRAINTS")
	if commitErr != nil {
		ptViolation(t, "straddling COMMIT", commitErr, "P", "age")
		if ddlErr != nil || rows[0][0] != expr.Null || len(shown) != 1 {
			t.Fatalf("straddler refused: DDL = %v, n.age = %v, constraints = %v; want nil, null, one", ddlErr, rows, shown)
		}
		return
	}
	ptViolation(t, "CREATE CONSTRAINT after the straddler committed", ddlErr, "P", "age")
	if rows[0][0] != expr.StringValue("old") || len(shown) != 0 {
		t.Fatalf("straddler committed: n.age = %v, constraints = %v; want 'old', none", rows, shown)
	}
}

// TestPropertyTypeConstraint_Durable covers WAL replay and checkpoint+truncate.
func TestPropertyTypeConstraint_Durable(t *testing.T) {
	t.Parallel()
	for _, snap := range []bool{false, true} {
		dir := t.TempDir()
		if err := cdCycle(t, dir, snap,
			`CREATE CONSTRAINT age FOR (n:P) REQUIRE n.age IS :: INT | FLOAT`,
			`CREATE (:P {age: 1})`,
		); err != nil {
			t.Fatalf("snap=%v cycle 1: %v", snap, err)
		}
		err := cdCycle(t, dir, false, `CREATE (:P {age: 'x'})`)
		ptViolation(t, "after reopen", err, "P", "age")
		if err := cdCycle(t, dir, false, `CREATE (:P {age: 2.5})`); err != nil {
			t.Fatalf("snap=%v conforming write after reopen: %v", snap, err)
		}
		// A DROP is durable too.
		if err := cdCycle(t, dir, snap, `DROP CONSTRAINT age`); err != nil {
			t.Fatalf("snap=%v drop: %v", snap, err)
		}
		if err := cdCycle(t, dir, false, `CREATE (:P {age: 'x'})`); err != nil {
			t.Fatalf("snap=%v write after durable drop: %v", snap, err)
		}
	}
}

// TestPropertyTypeConstraint_ConstraintDefs checks the engine's exported view
// of a property-type constraint, which a checkpointer persists.
func TestPropertyTypeConstraint_ConstraintDefs(t *testing.T) {
	t.Parallel()
	eng := ptEngine(t)
	ptMust(t, eng, "CREATE CONSTRAINT age FOR (n:P) REQUIRE n.age IS :: INTEGER")
	defs := eng.Constraints()
	if len(defs) != 1 || defs[0].Kind != cypher.ConstraintKindPropertyType || defs[0].PropertyType != "INTEGER" || defs[0].Unique {
		t.Fatalf("Constraints() = %+v", defs)
	}
	if !strings.Contains(defs[0].Name, "age") {
		t.Fatalf("name %q", defs[0].Name)
	}
}

// TestBacktickQuotedDDLThroughEngine proves a quoted label and key declared by
// DDL are the same names a query uses (rmp #2202 backtick fix).
func TestBacktickQuotedDDLThroughEngine(t *testing.T) {
	t.Parallel()
	eng := ptEngine(t)
	ptMust(t, eng, "CREATE CONSTRAINT `my c` FOR (n:`My Label`) REQUIRE n.`my key` IS UNIQUE")
	ptMust(t, eng, "CREATE (:`My Label` {`my key`: 1})")
	if err := cdRunOne(t, eng, "CREATE (:`My Label` {`my key`: 1})"); !errors.Is(err, exec.ErrConstraintViolation) {
		t.Fatalf("duplicate under quoted names: got %v", err)
	}
	ptMust(t, eng, "DROP CONSTRAINT `my c`")
}
