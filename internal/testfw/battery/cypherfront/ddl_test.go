package cypherfront_test

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/tck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// ddlForms are the documented schema statements (docs/cypher.md): every form of
// each statement once.
var ddlForms = []string{
	"CREATE INDEX person_email FOR (n:Person) ON (n.email)",
	"CREATE INDEX FOR (n:Person) ON (n.email)",
	"CREATE INDEX IF NOT EXISTS person_email FOR (n:Person) ON (n.email)",
	"CREATE INDEX person_age FOR (n:Person) ON (n.age) OPTIONS {indexType: 'btree'}",
	"CREATE INDEX knows_since FOR ()-[r:KNOWS]-() ON (r.since)",
	"CREATE LOOKUP INDEX rel_types FOR ()-[r]-() ON EACH type(r)",
	"DROP INDEX person_email IF EXISTS",
	"CREATE CONSTRAINT c1 FOR (n:Person) REQUIRE n.email IS UNIQUE",
	"CREATE CONSTRAINT c2 IF NOT EXISTS FOR (n:Person) REQUIRE n.name IS NOT NULL",
	"CREATE CONSTRAINT c3 ON (n:Person) ASSERT n.email IS UNIQUE",
	"CREATE CONSTRAINT c4 FOR (n:Person) REQUIRE n.age IS :: INTEGER",
	"CREATE CONSTRAINT c5 FOR (n:Person) REQUIRE n.age IS TYPED INTEGER",
	"CREATE CONSTRAINT `c 6` FOR (n:`Per son`) REQUIRE n.`e``mail` IS UNIQUE",
	"DROP CONSTRAINT c1 IF EXISTS",
	"SHOW INDEXES", "SHOW CONSTRAINTS",
	"SHOW INDEXES YIELD name AS n, type WHERE type = 'hash' RETURN n",
	"SHOW CONSTRAINTS WHERE type = 'UNIQUE'",
}

// ddlStatements returns the forms and the DDL of the TCK's engine scenarios.
func ddlStatements() []string {
	out := append([]string(nil), ddlForms...)
	for _, s := range tck.DDLScenarios() {
		if !s.WantErr && ir.IsDDL(s.Query) {
			out = append(out, s.Query)
		}
	}
	return out
}

func isShowPlan(p ir.LogicalPlan) bool {
	switch p.(type) {
	case *ir.ShowIndexes, *ir.ShowConstraints:
		return true
	}
	return false
}

// TestDDLPrefixes cuts every schema statement at every byte. Each piece is planned
// or refused, never both, neither, or a panic (rmp #1896), and a piece the
// statement router leaves to the grammar is refused there or is a statement.
func TestDDLPrefixes(t *testing.T) {
	testfw.Begin(t)
	for _, stmt := range ddlStatements() {
		if plan, err := ir.ParseDDL(stmt); err != nil || plan == nil {
			t.Errorf("%s: plan %v, error %v", stmt, plan, err)
			continue
		}
		for i := range stmt {
			cut := stmt[:i]
			plan, err := ir.ParseDDL(cut)
			if noPlan(plan) == (err == nil) {
				t.Errorf("ParseDDL(%q) = %v, %v", cut, plan, err)
			}
			if err != nil && !strings.HasPrefix(err.Error(), "ir: ") {
				t.Errorf("ParseDDL(%q): error %q does not name its origin", cut, err)
			}
			if ir.IsDDL(cut) {
				continue
			}
			if _, err := parser.Parse(cut); err != nil {
				if why := typedParseError(err); why != "" {
					t.Errorf("Parse(%q): %s", cut, why)
				}
			}
		}
	}
}

// noPlan reports whether p is no plan: nil, or a nil pointer in the interface.
func noPlan(p ir.LogicalPlan) bool { return p == nil || reflect.ValueOf(p).IsNil() }

// TestDDLRefusalIsNil checks that ParseDDL returns the nil interface with an error,
// so a caller that compares the plan with nil sees that there is none.
func TestDDLRefusalIsNil(t *testing.T) {
	testfw.Begin(t)
	checkEach(t, source{"refused", []string{"CREATE INDEX", "CREATE LOOKUP INDEX", "DROP INDEX", "CREATE CONSTRAINT", "DROP CONSTRAINT", "SHOW INDEXES BRIEF"}},
		ddlNilKnown, func(q string) string {
			if plan, err := ir.ParseDDL(q); err != nil && plan != nil {
				return fmt.Sprintf("refused with the plan %T(nil), which is not nil", plan)
			}
			return ""
		})
}

// TestDDLTrailingText checks that a schema statement followed by text that belongs
// to no clause of it is refused, not run without that text.
func TestDDLTrailingText(t *testing.T) {
	testfw.Begin(t)
	var src source
	src.name = "ddl"
	for _, s := range ddlForms {
		src.queries = append(src.queries, s+" garbage", s+" RETURN 1", s+" )")
	}
	checkEach(t, src, ddlTrailingKnown, func(q string) string {
		if plan, err := ir.ParseDDL(q); err == nil {
			return fmt.Sprintf("planned as %T", plan)
		}
		return ""
	})
}

// respace replaces the spaces of q outside quotes with other whitespace and draws
// the case of the leading keywords, neither of which has a meaning in Cypher.
func respace(r *rand.Rand, q string) string {
	var b strings.Builder
	quote := rune(0)
	for i, c := range q {
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '`' || c == '\'' || c == '"':
			quote = c
		case c == ' ':
			b.WriteString(testfw.Pick(r, []string{" ", "  ", "\n", "\t", " \r\n "}))
			continue
		case i < 10 && r.IntN(2) == 0:
			b.WriteString(strings.ToLower(string(c)))
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
}

// TestDDLClassification checks IsDDL and IsShow, which route a statement by its
// first words: a schema statement is recognised whatever its case, whitespace and
// leading comments, IsShow holds exactly for the plans that only read, and no
// statement of the grammar is taken for DDL.
func TestDDLClassification(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	classify := func(q string) string {
		if !ir.IsDDL(q) {
			return "IsDDL = false"
		}
		plan, err := ir.ParseDDL(q)
		if err != nil {
			return "ParseDDL: " + err.Error()
		}
		if ir.IsShow(q) != isShowPlan(plan) {
			return fmt.Sprintf("IsShow disagrees with the plan %T", plan)
		}
		return ""
	}
	var plain, spaced source
	plain.name, spaced.name = "leading text", "whitespace"
	for _, s := range ddlStatements() {
		for _, lead := range []string{"", "  \n", "// note\n", "/* CREATE */ ", "/**/// x\n\t"} {
			plain.queries = append(plain.queries, lead+s)
		}
		for range 3 {
			spaced.queries = append(spaced.queries, respace(r, s))
		}
	}
	t.Run("leading", func(t *testing.T) { testfw.Begin(t); checkEach(t, plain, nil, classify) })
	t.Run("whitespace", func(t *testing.T) { testfw.Begin(t); checkEach(t, spaced, ddlSpaceKnown, classify) })
	for _, src := range sources(t, r, 100) {
		for _, q := range src.queries {
			if _, err := parser.Parse(q); err == nil && (ir.IsDDL(q) || ir.IsShow(q)) {
				t.Errorf("%s is a statement of the grammar and classified as DDL", abbreviate(q))
			}
		}
	}
}

// hasNilChild reports whether a plan holds a nil child: a leading CREATE, MERGE or
// CALL has no input operator.
func hasNilChild(p ir.LogicalPlan) bool {
	for _, c := range p.Children() {
		if c == nil || hasNilChild(c) {
			return true
		}
	}
	return false
}

// planOf parses and translates q; it returns nil for a statement either refuses.
func planOf(q string) ir.LogicalPlan {
	tree, err := parser.Parse(q)
	if err != nil {
		return nil
	}
	plan, err := ir.FromAST(tree)
	if err != nil {
		return nil
	}
	return plan
}

// TestExplainDeterministic checks that ir.Explain of one plan is one text, and that
// translating one statement twice gives plans that explain alike.
func TestExplainDeterministic(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	planned := 0
	for _, src := range sources(t, r, 100) {
		t.Run(src.name, func(t *testing.T) {
			testfw.Begin(t)
			checkEach(t, src, explainKnown, func(q string) (msg string) {
				defer func() {
					if p := recover(); p != nil {
						msg = fmt.Sprintf("Explain panics: %v", p)
					}
				}()
				plan := planOf(q)
				if plan == nil {
					return ""
				}
				planned++
				want := ir.Explain(plan)
				if got := ir.Explain(plan); got != want {
					return "one plan explains as\n" + want + "\nand as\n" + got
				}
				if got := ir.Explain(planOf(q)); got != want {
					return "two translations explain as\n" + want + "\nand as\n" + got
				}
				return ""
			})
		})
	}
	if planned < 1000 {
		t.Fatalf("%d plans explained", planned)
	}
}
