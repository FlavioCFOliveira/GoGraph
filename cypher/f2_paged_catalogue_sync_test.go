package cypher

// f2_paged_catalogue_sync_test.go — rmp #3532 FINDING 5776: an index created
// or dropped through another engine over the same paged store reaches this
// engine's catalogue at its next statement without evicting its cached plans.
// The plan's access-path memo then re-resolves the covering hash indexes under
// the catalogue's new epoch. Before the fix the reconciliation cleared the plan
// cache, so the cached entry, and the memo a test holds, were orphaned at the
// epoch of their last resolution.
//
// Layer: short.

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

const f2LookupQuery = `MATCH (c:F2C {cid: $id}) RETURN c.v AS v`

// f2Exec runs q on e and returns its rows, each rendered as "v|".
func f2Exec(t *testing.T, e *Engine, q string, params map[string]expr.Value) []string {
	t.Helper()
	r, err := e.Run(context.Background(), q, params)
	if err != nil {
		t.Fatalf("Run(%q): %v", q, err)
	}
	defer func() { _ = r.Close() }()
	var rows []string
	for r.Next() {
		rows = append(rows, fmt.Sprintf("%v|", r.ValueAt(0)))
	}
	if err := r.Err(); err != nil {
		t.Fatalf("Run(%q): %v", q, err)
	}
	return rows
}

// f2Write runs the write q on e and drains it.
func f2Write(t *testing.T, e *Engine, q string) {
	t.Helper()
	r, err := e.RunInTx(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("RunInTx(%q): %v", q, err)
	}
	for r.Next() { // drained for its effects
	}
	err = r.Err()
	if cerr := r.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatalf("RunInTx(%q): %v", q, err)
	}
}

// f2CachedEntry returns e's cached entry for q.
func f2CachedEntry(t *testing.T, e *Engine, q string) *planCacheEntry {
	t.Helper()
	key := q
	if stripped, _, ok := parser.StripLiterals(q); ok {
		key = stripped
	}
	entry, ok := e.cache.lookup(key)
	if !ok {
		t.Fatalf("%q is not in the plan cache", q)
	}
	return entry
}

func TestF2RemoteIndexDDLKeepsCachedPlanAndAdvancesMemoEpoch(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	e := NewEngine(g)
	ddl := NewEngine(g)
	t.Cleanup(func() { _ = e.Close(); _ = ddl.Close() })
	f2Write(t, e, `UNWIND range(0, 19) AS i CREATE (:F2C {cid: 'c' + toString(i), v: i})`)
	f2Write(t, ddl, `CREATE INDEX f2_cid FOR (n:F2C) ON (n.cid) OPTIONS {indexType: 'hash'}`)

	id := func(i int) map[string]expr.Value {
		return map[string]expr.Value{"id": expr.StringValue(fmt.Sprintf("c%d", i))}
	}
	want := func(i int) string { return fmt.Sprintf("%v|", expr.IntegerValue(int64(i))) }
	check := func(step string, i int) {
		t.Helper()
		if rows := f2Exec(t, e, f2LookupQuery, id(i)); len(rows) != 1 || rows[0] != want(i) {
			t.Fatalf("%s: rows %v, want [%s]", step, rows, want(i))
		}
	}
	check("first execution", 1)
	check("second execution", 2)
	entry := f2CachedEntry(t, e, f2LookupQuery)

	steps := []struct {
		name, ddl string
		covering  int
	}{
		{"remote DROP INDEX", `DROP INDEX f2_cid`, 0},
		{"remote CREATE INDEX", `CREATE INDEX f2_cid2 FOR (n:F2C) ON (n.cid) OPTIONS {indexType: 'hash'}`, 1},
	}
	for i, s := range steps {
		f2Write(t, ddl, s.ddl)
		check(s.name, 3+i)
		if got := f2CachedEntry(t, e, f2LookupQuery); got != entry {
			t.Fatalf("%s: the reconciliation evicted this engine's cached plan", s.name)
		}
		if s.covering == 0 {
			continue
		}
		v, ok := entry.accessPaths.hashSeek.Load(hashSeekKey{label: "F2C", prop: "cid"})
		if !ok {
			t.Fatalf("%s: no memoised covering-index list", s.name)
		}
		vd := v.(*hashSeekCandidates)
		if len(vd.subs) != s.covering || vd.epoch != e.idxMgr.CatalogEpoch() {
			t.Fatalf("%s: %d covering indexes at epoch %d (current %d), want %d at the current epoch",
				s.name, len(vd.subs), vd.epoch, e.idxMgr.CatalogEpoch(), s.covering)
		}
	}

	// Control: a schema statement of this engine still invalidates its plans.
	f2Write(t, e, `DROP INDEX f2_cid2`)
	key := f2LookupQuery
	if stripped, _, ok := parser.StripLiterals(key); ok {
		key = stripped
	}
	if _, ok := e.cache.lookup(key); ok {
		t.Fatal("a local DROP INDEX left the cached plan in place")
	}
	check("after local DROP INDEX", 9)
}
