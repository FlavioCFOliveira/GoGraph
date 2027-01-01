package cypher

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// sync4029 runs one statement and returns its rows as text.
func sync4029(e *Engine, query string, params map[string]expr.Value) ([]string, error) {
	res, err := e.RunInTx(context.Background(), query, params)
	if err != nil {
		return nil, err
	}
	var rows []string
	for res.Next() {
		var b strings.Builder
		for i := range res.Columns() {
			fmt.Fprintf(&b, "%v|", res.ValueAt(i))
		}
		rows = append(rows, b.String())
	}
	slices.Sort(rows)
	return rows, errors.Join(res.Err(), res.Close())
}

func must4029(t *testing.T, e *Engine, query string) []string {
	t.Helper()
	rows, err := sync4029(e, query, nil)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return rows
}

// late4029 runs query on e while something holds the schema gate of e shared for longer
// than a reconciliation waits for it, as an open streamed result does.
func late4029(t *testing.T, e *Engine, query string) error {
	t.Helper()
	tok := e.schemaGate.WeakLockAuto()
	done := make(chan error, 1)
	go func() {
		_, err := sync4029(e, query, nil)
		done <- err
	}()
	var err error
	select {
	case err = <-done:
		e.schemaGate.WeakUnlock(tok)
	case <-time.After(5 * pagedSchemaSyncGateWait):
		e.schemaGate.WeakUnlock(tok)
		err = <-done
	}
	return err
}

// The definitions the tests use: two shapes of each kind under one name.
var shapes4029 = []struct {
	kind, show        string
	create, other     string // after CREATE <kind> c [IF NOT EXISTS]
	exists, notExists error
	// conflict is the error of CREATE with the first shape, IF NOT EXISTS included, when the
	// name belongs to the other one; nil when the name alone decides.
	conflict error
}{
	{
		"CONSTRAINT", "SHOW CONSTRAINTS YIELD name", "FOR (n:D) REQUIRE n.k IS UNIQUE", "FOR (n:E) REQUIRE n.k IS UNIQUE",
		exec.ErrConstraintAlreadyExists, exec.ErrConstraintNotFound, exec.ErrConstraintNameConflict,
	},
	{
		"CONSTRAINT", "SHOW CONSTRAINTS YIELD name", "FOR (n:D) REQUIRE n.k IS NOT NULL", "FOR (n:D) REQUIRE n.v IS NOT NULL",
		exec.ErrConstraintAlreadyExists, exec.ErrConstraintNotFound, exec.ErrConstraintNameConflict,
	},
	{
		"CONSTRAINT", "SHOW CONSTRAINTS YIELD name", "FOR (n:D) REQUIRE n.k IS :: INTEGER", "FOR (n:D) REQUIRE n.k IS UNIQUE",
		exec.ErrConstraintAlreadyExists, exec.ErrConstraintNotFound, exec.ErrConstraintNameConflict,
	},
	{"INDEX", "SHOW INDEXES YIELD name", "FOR (n:D) ON (n.k)", "FOR (n:E) ON (n.k)", index.ErrIndexExists, index.ErrIndexNotFound, nil},
	{"INDEX", "SHOW INDEXES YIELD name", "FOR ()-[r:R]-() ON (r.k)", "FOR (n:D) ON (n.k) OPTIONS {indexType: 'bsi'}", index.ErrIndexExists, index.ErrIndexNotFound, nil},
}

// TestSchemaStatementOnOldCatalogue_4029: a schema statement decides from the schema of the
// store, not from the catalogue its engine had before another engine changed it.
func TestSchemaStatementOnOldCatalogue_4029(t *testing.T) {
	t.Parallel()
	const (
		none = iota // the store has no definition c
		first
		second
	)
	for _, s := range shapes4029 {
		create := func(ifNot bool, shape string) string {
			if ifNot {
				return "CREATE " + s.kind + " c IF NOT EXISTS " + shape
			}
			return "CREATE " + s.kind + " c " + shape
		}
		drop := "DROP " + s.kind + " c"
		var named error // CREATE of the first shape over the other one
		if named = s.conflict; named == nil {
			named = s.exists
		}
		for _, tc := range []struct {
			name           string
			before, change []string // on the other engine; the engine under test sees before
			statement      string
			want           error
			after          int
		}{
			{"create/dropped", []string{create(false, s.create)}, []string{drop}, create(false, s.create), nil, first},
			{"create if not exists/dropped", []string{create(false, s.create)}, []string{drop}, create(true, s.create), nil, first},
			{"create the other/dropped", []string{create(false, s.create)}, []string{drop}, create(false, s.other), nil, second},
			{"drop/dropped", []string{create(false, s.create)}, []string{drop}, drop, s.notExists, none},
			{"drop if exists/dropped", []string{create(false, s.create)}, []string{drop}, drop + " IF EXISTS", nil, none},
			{"create/created", nil, []string{create(false, s.create)}, create(false, s.create), s.exists, first},
			{"create if not exists/created", nil, []string{create(false, s.create)}, create(true, s.create), nil, first},
			{"drop/created", nil, []string{create(false, s.create)}, drop, nil, none},
			{"drop if exists/created", nil, []string{create(false, s.create)}, drop + " IF EXISTS", nil, none},
			{"create/other shape", []string{create(false, s.create)}, []string{drop, create(false, s.other)}, create(false, s.create), named, second},
			{"create if not exists/other shape", []string{create(false, s.create)}, []string{drop, create(false, s.other)}, create(true, s.create), s.conflict, second},
			{"drop/other shape", []string{create(false, s.create)}, []string{drop, create(false, s.other)}, drop, nil, none},
		} {
			t.Run(s.kind+" "+s.create+"/"+tc.name, func(t *testing.T) {
				g := lpgtest.StringFloat64(t)
				a, b := NewEngine(g), NewEngine(g)
				for _, q := range tc.before {
					must4029(t, a, q)
				}
				must4029(t, b, "MATCH (n:D) RETURN count(*)") // b sees it
				for _, q := range tc.change {
					must4029(t, a, q)
				}
				if err := late4029(t, b, tc.statement); !errors.Is(err, tc.want) {
					t.Errorf("%s: error %v, want %v", tc.statement, err, tc.want)
				}
				must4029(t, b, "MATCH (n:D) RETURN count(*)")
				fresh := NewEngine(g) // reads the store
				var want []string
				if tc.after != none {
					want = []string{`"c"|`}
				}
				if got := must4029(t, fresh, s.show); !slices.Contains(got, `"c"|`) != (want == nil) {
					t.Errorf("the store holds %v, want %v", got, want)
				}
				if got, want := catalogue4029(b), catalogue4029(fresh); got != want {
					t.Errorf("the catalogue is\n%s\nwant\n%s", got, want)
				}
				shape := map[int]string{first: s.create, second: s.other}[tc.after]
				if shape != "" { // the definition is the one asked for
					other := NewEngine(lpgtest.StringFloat64(t))
					must4029(t, other, create(false, shape))
					if got, want := catalogue4029(fresh), catalogue4029(other); got != want {
						t.Errorf("the store holds\n%s\nwant\n%s", got, want)
					}
				}
			})
		}
	}
}

// TestSchemaStatementCannotCatchUp_4029: a CREATE that cannot read the changes of the other
// engine fails and creates nothing.
func TestSchemaStatementCannotCatchUp_4029(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	a, b := NewEngine(g), NewEngine(g)
	const create = "CREATE CONSTRAINT c IF NOT EXISTS FOR (n:D) REQUIRE n.k IS UNIQUE"
	must4029(t, a, create)
	must4029(t, b, "MATCH (n:D) RETURN count(*)")
	must4029(t, a, "DROP CONSTRAINT c")
	tok := b.schemaGate.WeakLockAuto()
	ctx, cancel := context.WithTimeout(context.Background(), 5*pagedSchemaSyncGateWait)
	defer cancel()
	_, err := b.RunInTx(ctx, create, nil)
	b.schemaGate.WeakUnlock(tok)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %v, want one that wraps context.DeadlineExceeded", err)
	}
	if got := must4029(t, a, "SHOW CONSTRAINTS YIELD name"); len(got) > 0 {
		t.Errorf("the store holds %v", got)
	}
}

// TestDropOfADefinitionWithoutCatalogueEntry_4029: DROP removes a definition that no engine
// can catalogue; until then a CREATE reports it instead of deciding without it.
func TestDropOfADefinitionWithoutCatalogueEntry_4029(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	e := NewEngine(g)
	pg := pagedGraphOf(g)
	if err := pg.Update(context.Background(), func(tx *paged.Tx[string, float64]) error {
		_, err := tx.CreateSchema(context.Background(), record.SchemaDef{
			Name: "odd", Kind: record.SchemaIndex, Entity: record.SchemaNodes, SubKind: pagedIndexHash, State: record.SchemaOnline, PropKeyID: record.NoPropKey,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := sync4029(e, "CREATE INDEX x FOR (n:D) ON (n.k)", nil); err == nil || !strings.Contains(err.Error(), "another engine") {
		t.Errorf("CREATE INDEX: error %v, want one that names the changes of another engine", err)
	}
	must4029(t, e, "DROP INDEX odd")
	must4029(t, e, "CREATE INDEX x FOR (n:D) ON (n.k)")
	if got := must4029(t, e, "SHOW INDEXES YIELD name"); !slices.Equal(got, []string{`"x"|`}) {
		t.Errorf("the store holds %v", got)
	}
}

// catalogue4029 renders what the planner of e knows.
func catalogue4029(e *Engine) string {
	var b strings.Builder
	for _, name := range e.indexDefReg.names() {
		def, _ := e.indexDefReg.get(name)
		fmt.Fprintf(&b, "index %s %+v\n", name, def)
	}
	names := e.ListIndexes()
	slices.Sort(names)
	for _, name := range names {
		sub, err := e.idxMgr.GetIndex(name)
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "descriptor %s %s", name, sub.Kind())
		if n, ok := sub.(interface {
			BoundNode() (label, property string, ok bool)
		}); ok {
			label, prop, _ := n.BoundNode()
			fmt.Fprintf(&b, " (:%s).%s", label, prop)
		}
		b.WriteByte('\n')
	}
	for _, c := range e.constraintReg.Constraints() {
		fmt.Fprintf(&b, "constraint %+v\n", c)
	}
	return b.String()
}

// TestReadsAfterOtherShape_4029: after another engine dropped a definition and created
// another one under its name, the plans and the answers are those of an engine that is new.
func TestReadsAfterOtherShape_4029(t *testing.T) {
	t.Parallel()
	queries := []struct {
		text  string
		param expr.Value
	}{
		{"MATCH (n:D) WHERE n.k = $p RETURN n.i", expr.StringValue("x7")},
		{"MATCH (n:D) WHERE n.v = $p RETURN n.i", expr.StringValue("y7")},
		{"MATCH (n:D {k: $p}) RETURN n.i", expr.IntegerValue(7)},
		{"MATCH (n:D) WHERE n.i >= $p RETURN count(*)", expr.IntegerValue(290)},
	}
	for _, tc := range []struct{ name, first, second string }{
		{"index, other property", "CREATE INDEX c FOR (n:D) ON (n.k)", "CREATE INDEX c FOR (n:D) ON (n.v)"},
		{"index, other label", "CREATE INDEX c FOR (n:D) ON (n.k)", "CREATE INDEX c FOR (n:E) ON (n.k)"},
		{"index, other kind", "CREATE INDEX c FOR (n:D) ON (n.i)", "CREATE INDEX c FOR (n:D) ON (n.i) OPTIONS {indexType: 'bsi'}"},
		{"unique, other property", "CREATE CONSTRAINT c FOR (n:D) REQUIRE n.k IS UNIQUE", "CREATE CONSTRAINT c FOR (n:D) REQUIRE n.v IS UNIQUE"},
		{"type, other type", "CREATE CONSTRAINT c FOR (n:D) REQUIRE n.k IS :: STRING", "CREATE CONSTRAINT c FOR (n:D) REQUIRE n.k IS :: STRING | INTEGER"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := lpgtest.StringFloat64(t)
			a, b := NewEngine(g), NewEngine(g)
			must4029(t, a, "UNWIND range(0, 299) AS i CREATE (:D {i: i, k: 'x' + toString(i), v: 'y' + toString(i)})")
			kind, _, _ := strings.Cut(strings.TrimPrefix(tc.first, "CREATE "), " ")
			must4029(t, a, tc.first)
			for _, q := range queries { // b has plans for the first shape
				if _, err := sync4029(b, q.text, map[string]expr.Value{"p": q.param}); err != nil && !strings.Contains(tc.first, "::") {
					t.Fatal(err)
				}
			}
			must4029(t, a, "DROP "+kind+" c")
			must4029(t, a, tc.second)
			if strings.Contains(tc.second, "INTEGER") {
				must4029(t, a, "CREATE (:D {i: 300, k: 7, v: 'z'})")
			}
			fresh := NewEngine(g)
			for _, q := range queries {
				p := map[string]expr.Value{"p": q.param}
				got, gerr := sync4029(b, q.text, p)
				want, werr := sync4029(fresh, q.text, p)
				if !slices.Equal(got, want) || (gerr == nil) != (werr == nil) {
					t.Errorf("%s: %v %v, a new engine %v %v", q.text, got, gerr, want, werr)
				}
				gotPlan, gerr := b.Explain(q.text, p)
				wantPlan, werr := fresh.Explain(q.text, p)
				if err := errors.Join(gerr, werr); err != nil && !strings.Contains(tc.second, "::") {
					t.Fatal(err)
				}
				if gotPlan != wantPlan {
					t.Errorf("%s: plan\n%s\na new engine\n%s", q.text, gotPlan, wantPlan)
				}
			}
		})
	}
}

// TestSchemaStatementsUnderLoad_4029: one goroutine changes the schema through three engines
// in turn while four write through them. No statement is refused for a definition that
// is not there, or that is.
func TestSchemaStatementsUnderLoad_4029(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	engines := []*Engine{NewEngine(g), NewEngine(g), NewEngine(g)}
	const rounds = 12
	var (
		stop atomic.Bool
		next atomic.Int64
		done atomic.Int64
		wg   sync.WaitGroup
	)
	for w := range 4 {
		wg.Go(func() {
			for i := 0; !stop.Load(); i++ {
				p := map[string]expr.Value{"k": expr.IntegerValue(next.Add(1))}
				if _, err := sync4029(engines[(w+i)%len(engines)], "CREATE (n:D {k: $k, v: 1}) WITH n MATCH (m:D {k: $k}) RETURN count(m)", p); err != nil {
					t.Errorf("write: %v", err)
					return
				}
				done.Add(1)
			}
		})
	}
	step := 0
	for r := range rounds {
		for _, q := range []string{
			"CREATE CONSTRAINT c FOR (n:D) REQUIRE n.k IS UNIQUE",
			"CREATE INDEX x FOR (n:D) ON (n.v)",
			"DROP CONSTRAINT c",
			"DROP INDEX x",
			"CREATE CONSTRAINT c IF NOT EXISTS FOR (n:D) REQUIRE n.v IS NOT NULL",
			"DROP CONSTRAINT c",
		} {
			step++
			for from := done.Load(); done.Load() < from+8 && !t.Failed(); { // the writers are at it
				runtime.Gosched()
			}
			if _, err := sync4029(engines[step*7%len(engines)], q, nil); err != nil {
				t.Errorf("round %d: %s: %v", r, q, err)
			}
		}
	}
	stop.Store(true)
	wg.Wait()
	t.Logf("%d schema statements beside %d writes", step, done.Load())
	if got := must4029(t, NewEngine(g), "SHOW CONSTRAINTS YIELD name"); len(got) > 0 {
		t.Errorf("constraints left: %v", got)
	}
}
