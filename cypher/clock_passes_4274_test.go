package cypher

// clock_passes_4274_test.go — no pass of the planner takes a clock that moves for constant, a zone has
// its offset at the instant of the statement, and a repeated attempt keeps its instants (rmp #4274).
//
// Layer: short.

import (
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestPassesKnowTheClocks_4274 asks each pass about every clock, and every function of the registry
// that reads one must be known to the list of package ir.
func TestPassesKnowTheClocks_4274(t *testing.T) {
	testfw.Begin(t)
	any := func(string) bool { return true }
	for _, c := range []struct {
		calls  []string
		moving bool // gives another value in the next row
		bare   bool // without an argument: [ir.IsNonDeterministicCall] refuses it
	}{
		{clocks4274(".realtime"), true, true},
		{[]string{"rand()", "randomUUID()", "DATETIME.RealTime()"}, true, true},
		{[]string{"date()", "time.statement()", "localtime.transaction()", "localdatetime()", "datetime.statement()", "timestamp()"}, false, true},
		{[]string{"datetime({timezone: 'UTC'})", "datetime.statement({timezone: 'UTC'})", "date('2020-01-01')", "abs(1)", "duration.between(date('2020-01-01'), date('2020-01-02'))"}, false, false},
	} {
		for _, text := range c.calls {
			e := parseExpr(t, text)
			for pass, takes := range map[string]bool{
				"the seek beside it":     leavesNodesOut(e),
				"the search of paths":    elemExprOK(e, any) || !c.moving && refusedElse4274(e),
				"the kept part of joins": repeatable4274(e, any),
			} {
				if takes == c.moving {
					t.Errorf("%s: %s takes it for constant: %v", text, pass, takes)
				}
			}
			refused := c.moving || c.bare
			for pass, refuses := range map[string]bool{
				"IsNonDeterministicCall": ir.IsNonDeterministicCall(e.(*ast.FunctionInvocation)),
				"ExprIsDeterministic":    !ir.ExprIsDeterministic(e),
			} {
				if refuses != refused {
					t.Errorf("%s: %s refuses it: %v, want %v", text, pass, refuses, refused)
				}
			}
			if refused && (!exprHasNonScalar(e) || pruneExprSafe(e, "")) {
				t.Errorf("%s: a parallel scan or the pruning of paths takes it", text)
			}
		}
	}
}

func repeatable4274(e ast.Expression, reads func(string) bool) bool {
	_, ok := repeatableOver(e, reads, "h")
	return ok
}

// refusedElse4274 reports whether the search of paths refuses e for another reason: it takes no map and
// no function with a namespace.
func refusedElse4274(e ast.Expression) bool {
	for n := range ast.Walk(e) {
		switch x := n.(type) {
		case *ast.MapLiteral:
			return true
		case *ast.FunctionInvocation:
			if len(x.Namespace) != 0 {
				return true
			}
		}
	}
	return false
}

// TestZoneOffsetOfTheStatement_4274: a time without a date takes the offset that a named zone has at the
// instant of the statement, or of the transaction, in the winter and in the summer.
func TestZoneOffsetOfTheStatement_4274(t *testing.T) {
	testfw.Begin(t)
	summer, winter := time.Date(2024, 7, 1, 23, 30, 0, 0, time.UTC), time.Date(2024, 1, 1, 23, 30, 0, 0, time.UTC)
	zone := expr.StringValue("Europe/Lisbon")
	noon := expr.MapValue{"hour": expr.IntegerValue(12), "timezone": zone}
	for _, c := range []struct {
		name string
		args []expr.Value
		want string // in a statement of the summer, in a transaction of the winter
	}{
		{"time", []expr.Value{noon}, "12:00+01:00"},
		{"time.statement", []expr.Value{noon}, "12:00+01:00"},
		{"time.transaction", []expr.Value{noon}, "12:00Z"},
		{"time.truncate", []expr.Value{expr.StringValue("hour"), expr.NewLocalTime(12, 30, 0, 0), expr.MapValue{"timezone": zone}}, "12:00+01:00"},
		{"date.statement", nil, "2024-07-01"},
		{"date.statement", []expr.Value{expr.MapValue{"timezone": zone}}, "2024-07-02"},
		{"date.transaction", []expr.Value{expr.MapValue{"timezone": zone}}, "2024-01-01"},
	} {
		fn, ok := newClockRegistry(funcs.DefaultRegistry, instants{stmt: summer, tx: winter}).Resolve(c.name)
		if !ok {
			t.Fatalf("%s is not resolved", c.name)
		}
		v, err := fn(c.args)
		if err != nil || expr.IsNull(v) {
			t.Fatalf("%s: %v (%v)", c.name, v, err)
		}
		if got := v.String(); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

// TestRepeatedAttemptKeepsItsInstants_4274: an autocommit statement that runs again after a conflict
// has the instants of its first attempt.
func TestRepeatedAttemptKeepsItsInstants_4274(t *testing.T) {
	testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	e, other := NewEngine(g), NewEngine(g)
	if _, err := rows4171(t.Context(), e, "CREATE (:C {v: 0})"); err != nil {
		t.Fatal(err)
	}
	const q = "MATCH (n:C) SET n.v = n.v + 1, n.st = datetime.statement(), n.tx = datetime.transaction()"
	entry, hoisted, err := e.parseAndAnalyse(q)
	if err != nil {
		t.Fatal(err)
	}
	at := startOf()
	attempts := 0
	done, err := e.runPagedAttempts(t.Context(), pagedGraphOf(g), nil, at, "test",
		func(a *pagedMutatorAdapter, reg expr.FunctionRegistry) (*Result, []Notification, error) {
			attempts++
			if attempts < 2 { // a commit after the snapshot of this attempt
				if _, err := rows4171(t.Context(), other, "MATCH (n:C) SET n.v = 10"); err != nil {
					return nil, nil, err
				}
				time.Sleep(time.Millisecond)
			}
			return e.execPagedStatement(t.Context(), a, entry.plan, reg, mergeAutoParams(nil, hoisted), nil, nil, nil, entry.scalarUse.nodeUses(entry.plan), nil, entry, 0, 0)
		}, nil)
	if err != nil || attempts != 2 {
		t.Fatalf("%d attempts, want 2: %v", attempts, err)
	}
	done.discard()
	want := expr.DateTimeValue{T: at.stmt.UTC()}.String()
	res, err := e.Run(t.Context(), "MATCH (n:C) RETURN n.v AS v, n.st AS st, n.tx AS tx", nil)
	if err != nil || !res.Next() {
		t.Fatal(err)
	}
	if v, st, tx := res.ValueAt(0).String(), res.ValueAt(1).String(), res.ValueAt(2).String(); v != "11" || st != want || tx != want {
		t.Errorf("v = %s, statement %s, transaction %s, want 11 and twice %s", v, st, tx, want)
	}
	if err := res.Close(); err != nil {
		t.Error(err)
	}
}
