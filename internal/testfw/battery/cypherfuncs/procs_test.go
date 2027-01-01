package cypherfuncs_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
)

func q(name string) string { return "`" + strings.ReplaceAll(name, "`", "``") + "`" }

// run runs a statement to completion and returns its rows.
func run(t *testing.T, eng *cypher.Engine, stmt string, params map[string]any) ([][]any, error) {
	t.Helper()
	res, err := eng.RunInTxAny(context.Background(), stmt, params)
	if err != nil {
		return nil, err
	}
	var rows [][]any
	for res.Next() {
		row := make([]any, len(res.Columns()))
		for i := range row {
			row[i] = cyphergen.FromEngine(res.ValueAt(i))
		}
		rows = append(rows, row)
	}
	return rows, errors.Join(res.Err(), res.Close())
}

func mustRun(t *testing.T, eng *cypher.Engine, stmt string, params map[string]any) [][]any {
	t.Helper()
	rows, err := run(t, eng, stmt, params)
	if err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
	return rows
}

// propAny converts a stored value to the evaluator's domain, ok false for a
// value whose equality is not plain (NaN, a list).
func propAny(v value.PropertyValue) (any, bool) {
	switch v.Kind() {
	case value.PropString:
		s, _ := v.String()
		return s, true
	case value.PropInt64:
		i, _ := v.Int64()
		return i, true
	case value.PropFloat64:
		f, _ := v.Float64()
		return f, !math.IsNaN(f)
	case value.PropBool:
		b, _ := v.Bool()
		return b, true
	}
	return nil, false
}

// catalogue is the model of the schema: indexes and constraints by name.
type catalogue struct {
	indexes     map[string][3]string // name -> label, key, kind
	constraints map[string][3]string // name -> label, key, type
}

func (c *catalogue) pairUsed(label, key string) bool {
	for _, v := range c.indexes {
		if v[0] == label && v[1] == key {
			return true
		}
	}
	for _, v := range c.constraints {
		if v[0] == label && v[1] == key {
			return true
		}
	}
	return false
}

// TestProcedures checks the db.* procedures against a model of the data and
// the schema after random writes and random DDL (docs/cypher.md "Built-in
// procedures", "SHOW CONSTRAINTS / SHOW INDEXES").
func TestProcedures(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for round := range 6 {
		t.Run(fmt.Sprintf("round%d", round), func(t *testing.T) {
			testfw.Begin(t)
			proceduresRound(t, r)
		})
	}
}

type pnode struct {
	labels []string
	props  map[string]value.PropertyValue
	live   bool
}

func proceduresRound(t *testing.T, r *rand.Rand) {
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	data := cyphergen.DomainGraph(r, 10)
	nodes := make([]pnode, len(data.Nodes))
	for i, n := range data.Nodes {
		props := map[string]any{"ix": int64(i)}
		nodes[i] = pnode{labels: n.Labels, props: map[string]value.PropertyValue{"ix": value.Int64Value(int64(i))}, live: true}
		for _, p := range n.Props {
			if a, ok := propAny(p.Value); ok {
				props[p.Key] = a
				nodes[i].props[p.Key] = p.Value
			}
		}
		var lt string
		for _, l := range n.Labels {
			lt += ":" + q(l)
		}
		mustRun(t, eng, "CREATE (n"+lt+" $p)", map[string]any{"p": props})
	}
	type prel struct {
		src, dst int
		typ      string
		keys     []string
	}
	rels := make([]prel, 0, len(data.Rels))
	for _, rel := range data.Rels {
		props := map[string]any{}
		var keys []string
		for _, p := range rel.Props {
			if a, ok := propAny(p.Value); ok {
				props[p.Key] = a
				keys = append(keys, p.Key)
			}
		}
		mustRun(t, eng, "MATCH (a {ix: $a}), (b {ix: $b}) CREATE (a)-[:"+q(rel.Type)+" $p]->(b)", map[string]any{"a": int64(rel.Src), "b": int64(rel.Dst), "p": props})
		rels = append(rels, prel{src: rel.Src, dst: rel.Dst, typ: rel.Type, keys: keys})
	}
	for i := range nodes {
		if r.IntN(4) == 0 {
			mustRun(t, eng, "MATCH (n {ix: $i}) DETACH DELETE n", map[string]any{"i": int64(i)})
			nodes[i].live = false
		}
	}
	// The data side of the model.
	labels, keys := map[string]bool{}, map[string]bool{}
	types := map[string]bool{}
	triples := map[string]bool{}
	for _, n := range nodes {
		if !n.live {
			continue
		}
		for _, l := range n.labels {
			labels[l] = true
		}
		for k := range n.props {
			keys[k] = true
		}
	}
	for _, rel := range rels {
		if nodes[rel.src].live && nodes[rel.dst].live {
			types[rel.typ] = true
			addTriples(triples, nodes[rel.src].labels, rel.typ, nodes[rel.dst].labels)
			for _, k := range rel.keys {
				keys[k] = true
			}
		}
	}
	// Random DDL, with the outcome each statement must have.
	cat := &catalogue{indexes: map[string][3]string{}, constraints: map[string][3]string{}}
	labelList := slices.Sorted(maps.Keys(labels))
	keyList := slices.Sorted(maps.Keys(keys))
	for i := range r.IntN(8) {
		if len(labelList) == 0 || len(keyList) == 0 {
			break
		}
		l, k := testfw.Pick(r, labelList), testfw.Pick(r, keyList)
		switch op := r.IntN(5); {
		case op <= 1 && !cat.pairUsed(l, k):
			name, kind, opt := fmt.Sprintf("ix%d", i), "hash", ""
			if op == 1 {
				kind, opt = "btree", " OPTIONS {indexType: 'btree'}"
			}
			mustRun(t, eng, fmt.Sprintf("CREATE INDEX %s FOR (n:%s) ON (n.%s)%s", name, q(l), q(k), opt), nil)
			cat.indexes[name] = [3]string{l, k, kind}
		case op == 2 && !cat.pairUsed(l, k):
			name := fmt.Sprintf("cu%d", i)
			ok, decidable := uniqueHolds(nodes, l, k)
			if !decidable {
				continue
			}
			_, err := run(t, eng, fmt.Sprintf("CREATE CONSTRAINT %s FOR (n:%s) REQUIRE n.%s IS UNIQUE", name, q(l), q(k)), nil)
			if ok != (err == nil) {
				t.Fatalf("UNIQUE on :%s(%s): model says holds=%v, engine error %v", l, k, ok, err)
			}
			if ok {
				cat.constraints[name] = [3]string{l, k, "UNIQUE"}
			}
		case op == 3 && !cat.pairUsed(l, k):
			name := fmt.Sprintf("cn%d", i)
			ok := notNullHolds(nodes, l, k)
			_, err := run(t, eng, fmt.Sprintf("CREATE CONSTRAINT %s FOR (n:%s) REQUIRE n.%s IS NOT NULL", name, q(l), q(k)), nil)
			if ok != (err == nil) {
				t.Fatalf("NOT NULL on :%s(%s): model says holds=%v, engine error %v", l, k, ok, err)
			}
			if ok {
				cat.constraints[name] = [3]string{l, k, "NOT_NULL"}
			}
		case op == 4:
			if names := slices.Sorted(maps.Keys(cat.indexes)); len(names) > 0 {
				name := testfw.Pick(r, names)
				mustRun(t, eng, "DROP INDEX "+name, nil)
				delete(cat.indexes, name)
			}
			if names := slices.Sorted(maps.Keys(cat.constraints)); len(names) > 0 {
				name := testfw.Pick(r, names)
				mustRun(t, eng, "DROP CONSTRAINT "+name, nil)
				delete(cat.constraints, name)
			}
		}
	}
	single := func(stmt string) []string {
		rows := mustRun(t, eng, stmt, nil)
		out := make([]string, 0, len(rows))
		for _, row := range rows {
			out = append(out, fmt.Sprint(row[0]))
		}
		slices.Sort(out)
		return out
	}
	check := func(what string, got, want []string) {
		if !slices.Equal(got, want) {
			t.Errorf("%s = %q, want %q", what, got, want)
		}
	}
	check("db.labels", single("CALL db.labels() YIELD label RETURN label"), slices.Sorted(maps.Keys(labels)))
	check("db.relationshipTypes", single("CALL db.relationshipTypes() YIELD relationshipType RETURN relationshipType"), slices.Sorted(maps.Keys(types)))
	check("db.propertyKeys", single("CALL db.propertyKeys() YIELD propertyKey RETURN propertyKey"), slices.Sorted(maps.Keys(keys)))
	var wantIdx []string
	for name, ix := range cat.indexes {
		wantIdx = append(wantIdx, name+"|"+ix[2])
	}
	for _, c := range cat.constraints {
		if c[2] == "UNIQUE" {
			wantIdx = append(wantIdx, "__uniq__"+c[0]+"."+c[1]+"|*")
		}
	}
	slices.Sort(wantIdx)
	idxRows := mustRun(t, eng, "CALL db.indexes() YIELD name, type RETURN name, type", nil)
	gotIdx := make([]string, 0, len(idxRows))
	for _, row := range idxRows {
		name := fmt.Sprint(row[0])
		kind := fmt.Sprint(row[1])
		if strings.HasPrefix(name, "__uniq__") {
			kind = "*" // a backing index's kind is the engine's choice
		}
		gotIdx = append(gotIdx, name+"|"+kind)
	}
	slices.Sort(gotIdx)
	check("db.indexes", gotIdx, wantIdx)
	wantCons := make([]string, 0, len(cat.constraints))
	for name, c := range cat.constraints {
		wantCons = append(wantCons, strings.Join([]string{name, c[2], c[0], c[1], "null"}, "|"))
	}
	slices.Sort(wantCons)
	consRows := mustRun(t, eng, "CALL db.constraints() YIELD name, type, label, property, propertyType RETURN name, type, label, property, propertyType", nil)
	gotCons := make([]string, 0, len(consRows))
	for _, row := range consRows {
		parts := make([]string, len(row))
		for i, c := range row {
			if c == nil {
				parts[i] = "null"
			} else {
				parts[i] = fmt.Sprint(c)
			}
		}
		gotCons = append(gotCons, strings.Join(parts, "|"))
	}
	slices.Sort(gotCons)
	check("db.constraints", gotCons, wantCons)
	check("nodes of db.schema.visualization", single("CALL db.schema.visualization() YIELD nodes UNWIND nodes AS n RETURN head(labels(n))"), slices.Sorted(maps.Keys(labels)))
	check("relationships of db.schema.visualization", schemaTriples(t, eng), slices.Sorted(maps.Keys(triples)))
	rows := mustRun(t, eng, "CALL db.stats.refresh() YIELD ok, detail RETURN ok, detail", nil)
	if len(rows) != 1 {
		t.Errorf("db.stats.refresh() returned %d rows, want one", len(rows))
	} else if _, isBool := rows[0][0].(bool); !isBool {
		t.Errorf("db.stats.refresh() ok = %v, want a boolean", rows[0][0])
	}
}

// addTriples adds to triples what a relationship of type typ gives: one for each pair of
// labels of its nodes, in the form of schemaTriples.
func addTriples(triples map[string]bool, starts []string, typ string, ends []string) {
	for _, a := range starts {
		for _, b := range ends {
			triples[fmt.Sprintf("%q %q %q", a, typ, b)] = true
		}
	}
}

// schemaTriples returns the relationships of db.schema.visualization(), each as its start
// label, type and end label, in order.
func schemaTriples(t *testing.T, eng *cypher.Engine) []string {
	t.Helper()
	schemaRels := mustRun(t, eng, `CALL db.schema.visualization() YIELD nodes, relationships UNWIND relationships AS r
		RETURN [n IN nodes WHERE id(n) = id(startNode(r)) | n.name][0], type(r), [n IN nodes WHERE id(n) = id(endNode(r)) | n.name][0]`, nil)
	gotTriples := make([]string, 0, len(schemaRels))
	for _, row := range schemaRels {
		gotTriples = append(gotTriples, fmt.Sprintf("%q %q %q", row...))
	}
	slices.Sort(gotTriples)
	return gotTriples
}

// uniqueHolds reports whether no two live nodes labelled l hold equal values
// under k (openCypher equality, 1 = 1.0), and false for decidable when a value
// has no plain equality.
func uniqueHolds(nodes []pnode, l, k string) (holds, decidable bool) {
	seen := map[string]bool{}
	for _, n := range nodes {
		if !n.live || !slices.Contains(n.labels, l) {
			continue
		}
		pv, ok := n.props[k]
		if !ok {
			continue
		}
		a, plain := propAny(pv)
		if !plain {
			return false, false
		}
		key := cyphergen.EquivKey(a)
		if seen[key] {
			return false, true
		}
		seen[key] = true
	}
	return true, true
}

// notNullHolds reports whether every live node labelled l holds k.
func notNullHolds(nodes []pnode, l, k string) bool {
	for _, n := range nodes {
		if !n.live || !slices.Contains(n.labels, l) {
			continue
		}
		if _, ok := n.props[k]; !ok {
			return false
		}
	}
	return true
}
