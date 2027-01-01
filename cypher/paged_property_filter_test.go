package cypher_test

// paged_property_filter_test.go — rmp #3483 (defect reported by rmp #3490,
// NOTE 5195): on the paged engine a property or label predicate dropped every
// row. The typed (unboxed) predicate of the columnar and row filters read the
// old engine's in-memory property and label stores, which are empty on a paged
// store, and decided the absent property as a drop. These tests run every
// predicate spelling the defect hid on a real paged store, with and without a
// property index on the filtered keys.

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// openPagedFilterEngine opens a fresh paged store in a test directory, seeds
// it with seed, and returns an engine over it. The store closes at cleanup.
func openPagedFilterEngine(t *testing.T, seed []string) *cypher.Engine {
	t.Helper()
	o, err := store.OpenPaged(filepath.Join(t.TempDir(), "db"),
		store.Options[string, float64]{Codec: txn.NewStringCodec()}, &paged.Options{NoSync: true})
	if err != nil {
		t.Fatalf("open paged store: %v", err)
	}
	t.Cleanup(func() {
		if err := o.CloseCtx(context.Background()); err != nil {
			t.Errorf("close paged store: %v", err)
		}
		lpgtest.ForgetCleanups(t)
	})
	eng := cypher.NewEngineWithOpened(o)
	for _, q := range seed {
		pagedFilterRows(t, eng, q, nil)
	}
	return eng
}

// pagedFilterRows runs q and returns every row rendered as its comma-joined
// cells, and the operator names of its plan (EXPLAIN and PROFILE only).
func pagedFilterRows(t *testing.T, eng *cypher.Engine, q string, params map[string]any) (rows, ops []string) {
	t.Helper()
	res, err := eng.RunAny(t.Context(), q, params)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	for res.Next() {
		cells := make([]string, len(res.Columns()))
		for i := range cells {
			cells[i] = res.ValueAt(i).String()
		}
		rows = append(rows, strings.Join(cells, ","))
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%s: rows: %v", q, err)
	}
	var walk func(p *exec.PlanNode)
	walk = func(p *exec.PlanNode) {
		if p == nil {
			return
		}
		ops = append(ops, p.Name)
		for i := range p.Children {
			walk(&p.Children[i])
		}
	}
	walk(res.Plan())
	if err := res.Close(); err != nil {
		t.Fatalf("%s: close: %v", q, err)
	}
	return rows, ops
}

func TestPagedPropertyFilter_3483(t *testing.T) {
	t.Parallel()
	seed := []string{
		`CREATE (:Own {name: 'x', k: 1}), (:Own {name: 'y', k: 2}), (:Other {name: 'x', k: 1})`,
		`CREATE (:Own {name: 'z', k: 3})-[:R]->(:Dst {name: 'd', k: 1})`,
	}
	indexes := []string{
		`CREATE INDEX own_name FOR (n:Own) ON (n.name)`,
		`CREATE INDEX own_k FOR (n:Own) ON (n.k)`,
	}
	cases := []struct {
		name   string
		query  string
		params map[string]any
		want   []string // sorted
	}{
		{"where string eq", `MATCH (n:Own) WHERE n.name = 'x' RETURN n.k`, nil, []string{"1"}},
		{"where int eq", `MATCH (n:Own) WHERE n.k = 1 RETURN n.name`, nil, []string{`"x"`}},
		{"where float eq int", `MATCH (n:Own) WHERE n.k = 2.0 RETURN n.name`, nil, []string{`"y"`}},
		{"where reversed", `MATCH (n:Own) WHERE 'y' = n.name RETURN n.k`, nil, []string{"2"}},
		{"where ne", `MATCH (n:Own) WHERE n.name <> 'x' RETURN n.name`, nil, []string{`"y"`, `"z"`}},
		{"where range", `MATCH (n:Own) WHERE n.k >= 2 RETURN n.name`, nil, []string{`"y"`, `"z"`}},
		{"where starts with", `MATCH (n:Own) WHERE n.name STARTS WITH 'y' RETURN n.k`, nil, []string{"2"}},
		{"where in", `MATCH (n:Own) WHERE n.k IN [1, 3] RETURN n.name`, nil, []string{`"x"`, `"z"`}},
		{"where and", `MATCH (n:Own) WHERE n.name = 'x' AND n.k = 1 RETURN n.k`, nil, []string{"1"}},
		{"where and false", `MATCH (n:Own) WHERE n.name = 'x' AND n.k = 2 RETURN n.k`, nil, nil},
		{"where absent key", `MATCH (n:Own) WHERE n.missing = 1 RETURN n.k`, nil, nil},
		{"where no match", `MATCH (n:Own) WHERE n.name = 'q' RETURN n.k`, nil, nil},
		{"where param", `MATCH (n:Own) WHERE n.name = $name RETURN n.k`, map[string]any{"name": "y"}, []string{"2"}},
		{"inline string", `MATCH (n:Own {name: 'x'}) RETURN n.k`, nil, []string{"1"}},
		{"inline int", `MATCH (n:Own {k: 2}) RETURN n.name`, nil, []string{`"y"`}},
		{"inline two keys", `MATCH (n:Own {name: 'z', k: 3}) RETURN n.k`, nil, []string{"3"}},
		{"param map string", `MATCH (n:Own {name: $name}) RETURN n.k`, map[string]any{"name": "x"}, []string{"1"}},
		{"param map int", `MATCH (n:Own {k: $k}) RETURN n.name`, map[string]any{"k": int64(3)}, []string{`"z"`}},
		{"label-less inline int", `MATCH (n {k: 1}) RETURN n.name`, nil, []string{`"d"`, `"x"`, `"x"`}},
		{"label-less inline string", `MATCH (n {name: 'x'}) RETURN n.k`, nil, []string{"1", "1"}},
		{"label-less param map", `MATCH (n {name: $name}) RETURN n.k`, map[string]any{"name": "d"}, []string{"1"}},
		{"label-less where", `MATCH (n) WHERE n.k = 2 RETURN n.name`, nil, []string{`"y"`}},
		{"label test", `MATCH (n) WHERE n:Other RETURN n.name`, nil, []string{`"x"`}},
		{"label and prop", `MATCH (n) WHERE n:Own AND n.k = 3 RETURN n.name`, nil, []string{`"z"`}},
		{"with where", `MATCH (n:Own) WITH n.name AS nm WHERE nm = 'y' RETURN nm`, nil, []string{`"y"`}},
		{"with node where", `MATCH (n:Own) WITH n WHERE n.k = 1 RETURN n.name`, nil, []string{`"x"`}},
		{"count", `MATCH (n:Own) WHERE n.k < 3 RETURN count(n)`, nil, []string{"2"}},
		{"expand dst where", `MATCH (a:Own)-[:R]->(b) WHERE b.k = 1 RETURN a.name`, nil, []string{`"z"`}},
		{"expand dst inline", `MATCH (a:Own)-[:R]->(b {name: 'd'}) RETURN a.k`, nil, []string{"3"}},
		{"expand src inline", `MATCH (a:Own {name: 'z'})-[:R]->(b) RETURN b.name`, nil, []string{`"d"`}},
		{"expand dst miss", `MATCH (a:Own)-[:R]->(b) WHERE b.k = 2 RETURN a.name`, nil, nil},
	}
	for _, indexed := range []bool{false, true} {
		t.Run(fmt.Sprintf("indexed=%v", indexed), func(t *testing.T) {
			stmts := seed
			if indexed {
				stmts = append(slices.Clone(seed), indexes...)
			}
			eng := openPagedFilterEngine(t, stmts)
			if indexed {
				// The index path must actually serve the seek, or the indexed run
				// proves nothing beyond the unindexed one.
				_, ops := pagedFilterRows(t, eng, `EXPLAIN MATCH (n:Own {name: 'x'}) RETURN n.k`, nil)
				if !slices.ContainsFunc(ops, func(op string) bool { return strings.Contains(op, "Seek") }) {
					t.Fatalf("indexed equality plan has no index seek: %v", ops)
				}
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					got, _ := pagedFilterRows(t, eng, tc.query, tc.params)
					slices.Sort(got)
					if !slices.Equal(got, tc.want) {
						t.Fatalf("%s\n got  %q\n want %q", tc.query, got, tc.want)
					}
				})
			}
		})
	}
}
