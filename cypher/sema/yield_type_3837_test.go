package sema_test

// yield_type_3837_test.go — rmp #3837: a variable from YIELD has the type the
// procedure declares for its column.
//
// Layer: short.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestYieldTypes_3837(t *testing.T) {
	testfw.Begin(t)
	const (
		asNode = "CALL p.q() YIELD c AS x MATCH (x) RETURN 1"
		asRel  = "CALL p.q() YIELD c AS x MATCH ()-[x]->() RETURN 1"
		asRels = "CALL p.q() YIELD c AS x MATCH ()-[x*]->() RETURN 1"
		asList = "CALL p.q() YIELD c AS x RETURN [e IN x | e] AS l"
		access = "CALL p.q() YIELD c AS x RETURN x.k AS k"
	)
	accepted := map[expr.Kind][]string{
		expr.KindNull:         {asNode, asRel, asRels, asList, access},
		expr.KindNode:         {asNode, access},
		expr.KindRelationship: {asRel, asRels, access},
		expr.KindPath:         {},
		expr.KindList:         {asRels, asList},
		expr.KindMap:          {access},
		expr.KindString:       {},
		expr.KindInteger:      {},
		expr.KindFloat:        {},
		expr.KindBool:         {},
		expr.KindDate:         {access},
		expr.KindDuration:     {access},
	}
	for kind, ok := range accepted {
		want := map[string]bool{}
		for _, q := range ok {
			want[q] = true
		}
		for _, q := range []string{asNode, asRel, asRels, asList, access} {
			tree, err := parser.Parse(q)
			if err != nil {
				t.Fatal(err)
			}
			errs := sema.AnalyseWith(tree, sema.Catalogue{ProcedureOutput: func(ns []string, name, column string) (expr.Kind, bool) {
				return kind, len(ns) == 1 && ns[0] == "p" && name == "q" && column == "c"
			}})
			// A temporal value is no List either, but that is found at run time, and so
			// is one that fills a variable-length pattern.
			if temporal := kind == expr.KindDate || kind == expr.KindDuration; temporal && (q == asList || q == asRels) {
				continue
			}
			if (len(errs) == 0) != want[q] {
				t.Errorf("%v: %s: errors %v, want accepted %v", kind, q, errs, want[q])
			}
			// Without the declaration nothing is known.
			if errs := sema.Analyse(tree); len(errs) != 0 {
				t.Errorf("%s without a catalogue: %v", q, errs)
			}
		}
	}
}
