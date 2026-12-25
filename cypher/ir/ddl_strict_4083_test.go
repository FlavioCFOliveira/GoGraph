package ir

import (
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
)

// refused4083 are statements that name something other than one label or type, one property of the
// declared variable, and the documented clauses.
var refused4083 = []string{
	// Expressions, several labels and properties in the pattern.
	"CREATE CONSTRAINT c FOR (n:N|M) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:N | M) REQUIRE n.i IS NOT NULL",
	"CREATE CONSTRAINT c FOR (n:Q&R) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:!Q) REQUIRE n.i IS NOT NULL",
	"CREATE CONSTRAINT c FOR (n:%) REQUIRE n.i IS :: STRING",
	"CREATE CONSTRAINT c FOR (n:Q:R) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q {a: 1}) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q WHERE n.a) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n IS Q) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (:Q) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:$l) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:'Q') REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q-R) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:``) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:a`b`) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q)-[r:T]-() REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT c ON (n:N|M) ASSERT n.i IS UNIQUE",
	// What is constrained.
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE m.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE N.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n.i.j IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n.i + 1 IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n.i+1 IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE toLower(n.i) IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n['i'] IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n. IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE .i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n.5 IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n.$p IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE (n.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n.i) IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n.i IS NOT UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n.i IS UNIQUE IS NOT NULL",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n.i IS UNIQUE garbage",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n.i IS `UNIQUE`",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n.i IS :: `INTEGER`",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n.i IS :: INTEGER IF NOT EXISTS garbage",
	"CREATE CONSTRAINT c IF NOT EXISTS FOR (n:Q) REQUIRE n.i IS UNIQUE IF NOT EXISTS",
	// Names.
	"CREATE CONSTRAINT a-b FOR (n:Q) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT a.b FOR (n:Q) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT 'c' FOR (n:Q) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT `` FOR (n:Q) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:a\xffb) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:`a\xffb`) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:\u00a0Q) REQUIRE n.i IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n.i /* IS UNIQUE",
	// Indexes.
	"CREATE INDEX x FOR (n:N|M) ON (n.i)",
	"CREATE INDEX x FOR (n:Q:R) ON (n.i)",
	"CREATE INDEX x FOR (n:Q {a: 1}) ON (n.i)",
	"CREATE INDEX x FOR (n:Q) ON (m.i)",
	"CREATE INDEX x FOR (n:Q) ON (n.i.j)",
	"CREATE INDEX x FOR (n:Q) ON (n.i + 1)",
	"CREATE INDEX x FOR (n:Q) ON (toLower(n.i))",
	"CREATE INDEX x FOR (n:Q) ON EACH [n.i]",
	"CREATE INDEX x FOR (n:Q) ON (n.i) garbage",
	"CREATE INDEX x FOR (n:Q) ON (n.i) OPTIONS",
	"CREATE INDEX x FOR (n:Q) ON (n.i) OPTIONS {indexTyp: 'btree'}",
	"CREATE INDEX x FOR (n:Q) ON (n.i) OPTIONS {indexType 'btree'}",
	"CREATE INDEX x FOR (n:Q) ON (n.i) OPTIONS {indexType: btree}",
	"CREATE INDEX x FOR (n:Q) ON (n.i) OPTIONS {indexType: 'btree' 'hash'}",
	"CREATE INDEX x FOR (n:Q) ON (n.i) OPTIONS {indexType: 'btree', indexType: 'hash'}",
	"CREATE INDEX x FOR (n:Q) ON (n.i) OPTIONS {indexType: 'btree',}",
	"CREATE INDEX x FOR ()-[r:A|B]-() ON (r.i)",
	"CREATE INDEX x FOR ()-[r:!A]-() ON (r.i)",
	"CREATE INDEX x FOR ()-[r:A {b: 1}]-() ON (r.i)",
	"CREATE INDEX x FOR ()-[r:A*2]-() ON (r.i)",
	"CREATE INDEX x FOR ()-[r]-() ON (r.i)",
	"CREATE INDEX x FOR ()-[:A]-() ON (r.i)",
	"CREATE INDEX x FOR ()<-[r:A]->() ON (r.i)",
	"CREATE INDEX x FOR ()-[r:A]-(b) ON (r.i)",
	"CREATE INDEX x FOR (a)-[r:A]-() ON (r.i)",
	"CREATE INDEX x FOR ()-[r:A]-() ON (n.i)",
	"CREATE LOOKUP INDEX x FOR ()-[r]-() ON EACH type(q)",
	"CREATE LOOKUP INDEX x FOR ()-[r]-() ON EACH type(r.a)",
	"CREATE LOOKUP INDEX x FOR ()-[r:A]-() ON EACH type(r)",
	"CREATE LOOKUP INDEX x FOR ()-[r]-() ON EACH `type`(r)",
	// DROP and SHOW.
	"DROP INDEX x|y", "DROP INDEX x y", "DROP INDEX x IF EXISTS garbage", "DROP INDEX 'x'", "DROP INDEX $x", "DROP INDEX x IF NOT EXISTS", "DROP INDEX ``",
	"DROP CONSTRAINT x.y", "DROP CONSTRAINT x garbage", "DROP CONSTRAINT IF EXISTS x", "DROP CONSTRAINT x;;",
	"SHOW INDEXES garbage", "SHOW CONSTRAINTS YIELD nam", "SHOW INDEXES YIELD name garbage", "SHOW INDEXES YIELD name RETURN name LIMIT 1", "SHOW INDEXES; garbage",
	"SHOW INDEXES YIELD * MATCH (n) RETURN n",
}

func TestDDLRefusesWhatItDoesNotUnderstand_4083(t *testing.T) {
	t.Parallel()
	for _, q := range refused4083 {
		plan, err := ParseDDL(q)
		if err == nil || plan != nil {
			t.Errorf("accepted: %s\n%+v", q, plan)
		}
	}
}

// TestDDLErrorNamesThePlace_4083: lines from 1 and characters from 0, as the query parser counts.
func TestDDLErrorNamesThePlace_4083(t *testing.T) {
	t.Parallel()
	for q, at := range map[string]string{
		"CREATE CONSTRAINT c FOR (n:N|M) REQUIRE n.i IS UNIQUE":          "at 1:28",
		"CREATE CONSTRAINT c\n  FOR (n:É) // é\n  REQUIRE m.i IS UNIQUE": "at 3:10",
		"CREATE INDEX x FOR (n:Q) ON (n.i) OPTIONS {a: 1}":               "at 1:43",
		"DROP INDEX é ü": "at 1:13",
		"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n.i.j IS UNIQUE":                       "at 1:38",
		"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n.i":                                   "end of input at 1:41",
		"/* a\n b */ CREATE INDEX x FOR (n:Q) ON (n.i) OPTIONS {indexType: 'btreee'}": "at 2:60",
	} {
		if _, err := ParseDDL(q); err == nil || !strings.Contains(err.Error(), at) {
			t.Errorf("%s: %v, want %q in it", q, err, at)
		}
	}
}

// named4083 returns what plan is about.
func named4083(plan LogicalPlan) string {
	switch p := plan.(type) {
	case *CreateIndex:
		return fmt.Sprintf("index %q %d %q.%q %d %v", p.Name, p.Entity, p.Label, p.Property, p.Type, p.IfNotExists)
	case *CreateConstraint:
		return fmt.Sprintf("constraint %q %q.%q %d %q %v", p.Name, p.Label, p.Property, p.Kind, p.PropertyType, p.IfNotExists)
	case *DropIndex:
		return fmt.Sprintf("drop index %q %v", p.Name, p.IfExists)
	case *DropConstraint:
		return fmt.Sprintf("drop constraint %q %v", p.Name, p.IfExists)
	}
	return fmt.Sprintf("%T", plan)
}

func TestDDLAcceptedForms_4083(t *testing.T) {
	t.Parallel()
	index := func(name string, e EntityType, label, prop string, k IndexType) string {
		return named4083(&CreateIndex{Name: name, Entity: e, Label: label, Property: prop, Type: k})
	}
	for q, want := range map[string]string{
		"CREATE INDEX x FOR (n:Q) ON (n.i)":                                      index("x", EntityNode, "Q", "i", IndexTypeHash),
		"create index x for(n:Q)on(n.i);":                                        index("x", EntityNode, "Q", "i", IndexTypeHash),
		"CREATE INDEX x FOR ( n : Q ) ON ( n . i ) OPTIONS { }":                  index("x", EntityNode, "Q", "i", IndexTypeHash),
		"CREATE INDEX x FOR (n:Q) ON n.i":                                        index("x", EntityNode, "Q", "i", IndexTypeHash),
		"CREATE INDEX x FOR (`a b`:Q) ON (`a b`.i)":                              index("x", EntityNode, "Q", "i", IndexTypeHash),
		"CREATE INDEX x FOR (n:Q) ON (`n`.i)":                                    index("x", EntityNode, "Q", "i", IndexTypeHash),
		"CREATE INDEX x FOR (n:`N|M`) ON (n.`i.j`) OPTIONS {INDEXTYPE: \"BSI\"}": index("x", EntityNode, "N|M", "i.j", IndexTypeBSI),
		"CREATE INDEX x FOR (n:MATCH) ON (n.null)":                               index("x", EntityNode, "MATCH", "null", IndexTypeHash),
		"CREATE INDEX x FOR ()<-[r:T]-() ON (r.i) OPTIONS {indexType: 'btree'}":  index("x", EntityRelationship, "T", "i", IndexTypeBTree),
		"CREATE INDEX FOR () - [ r : `a|b` ] - > () ON (r.i)":                    index("a|b_i_rel_hash", EntityRelationship, "a|b", "i", IndexTypeHash),
		"CREATE INDEX x FOR /* (m:R) */ (n:Q) // here\n ON (n.i)":                index("x", EntityNode, "Q", "i", IndexTypeHash),
		"CREATE LOOKUP INDEX FOR ()-[r]->() ON type(r)":                          index("rel_type_lookup", EntityRelationship, "", "", IndexTypeLookup),
		"CREATE CONSTRAINT FOR (n:É) REQUIRE n.`5` IS UNIQUE":                    named4083(&CreateConstraint{Name: "é_5_unique", Label: "É", Property: "5", Kind: ConstraintUnique}),
		"CREATE CONSTRAINT c FOR (n:Q) REQUIRE n.i IS :: LIST<DATE /* x */ NOT NULL> IF NOT EXISTS;": named4083(
			&CreateConstraint{Name: "c", Label: "Q", Property: "i", Kind: ConstraintPropertyType, PropertyType: "LIST<DATE NOT NULL>", IfNotExists: true}),
		"DROP INDEX `a-b` IF EXISTS":      named4083(&DropIndex{Name: "a-b", IfExists: true}),
		"DROP CONSTRAINT `n|m_i_unique`;": named4083(&DropConstraint{Name: "n|m_i_unique"}),
	} {
		plan, err := ParseDDL(q)
		if err != nil {
			t.Errorf("%s: %v", q, err)
		} else if got := named4083(plan); got != want {
			t.Errorf("%s: %s, want %s", q, got, want)
		}
	}
}

// FuzzDDLNamesWhatAQueryNames_4083: a statement that is accepted is about the label and the
// property key that the same text names in a query.
func FuzzDDLNamesWhatAQueryNames_4083(f *testing.F) {
	for _, s := range []string{"Q", "N|M", "a`b", "`a``b`", "1a", "0x1", "5", "é", "\u00a0Q", "Q /* c */", "Q//\n", "a\xff", "`a\xff`", "match", "``", "Q:R", "Q {a:1}", "$l", "'Q'", "Q\v", "Q\u2028", "\U0001F600", "Q)-[r]-(m:R", "`"} {
		f.Add(s, "i")
		f.Add("Q", s)
	}
	f.Fuzz(func(t *testing.T, label, key string) {
		// A comment must not hide what the statement goes on with.
		if strings.Contains(label+key, "/*") {
			t.Skip()
		}
		label, key = label+"\n", key+"\n"
		for _, q := range []string{
			"CREATE CONSTRAINT c FOR (n:" + label + ") REQUIRE n." + key + " IS UNIQUE",
			"CREATE INDEX c FOR (n:" + label + ") ON (n." + key + ")",
		} {
			plan, err := ParseDDL(q)
			if err != nil {
				continue
			}
			var gotLabel, gotKey string
			switch p := plan.(type) {
			case *CreateConstraint:
				gotLabel, gotKey = p.Label, p.Property
			case *CreateIndex:
				gotLabel, gotKey = p.Label, p.Property
			}
			query := "MATCH (n:" + label + ") RETURN n." + key + " AS v"
			tree, err := parser.Parse(query)
			if err != nil {
				t.Fatalf("%q is accepted, but not %q: %v", q, query, err)
			}
			if l, k := names4083(tree); l != gotLabel || k != gotKey {
				t.Fatalf("%q is about %q.%q, and %q about %q.%q", q, gotLabel, gotKey, query, l, k)
			}
		}
	})
}

// names4083 returns the label of the one node pattern of q and the property key that it returns.
func names4083(q ast.Query) (label, key string) {
	sq, ok := q.(*ast.SingleQuery)
	if !ok || len(sq.ReadingClauses) != 1 || sq.Return == nil || len(sq.Return.Projection.Items) != 1 {
		return "no simple query", ""
	}
	m, ok := sq.ReadingClauses[0].(*ast.Match)
	if !ok {
		return "no MATCH", ""
	}
	p := m.Pattern.Paths[0].Head
	if len(m.Pattern.Paths) != 1 || p.Node == nil || p.Next != nil || len(p.Node.Labels) != 1 {
		return "no single label", ""
	}
	prop, ok := sq.Return.Projection.Items[0].Expr.(*ast.Property)
	if !ok {
		return "no property", ""
	}
	return p.Node.Labels[0], prop.Key
}
