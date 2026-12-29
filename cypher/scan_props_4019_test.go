package cypher

// A node scan hands on the properties it has read (rmp #4019). The answers are those of a read of
// each node by its id, and the scan reads each node once.

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// byID4019 gives the scan part of a query (up to its first variable n) a form that reads every
// property by the id of the node, after the scan has ended.
func byID4019(scan string) string { return scan + " WITH collect(n) AS ns UNWIND ns AS n WITH n" }

// value4019 draws a property value of any form of storage, some of them longer than a scan
// keeps, stored outside the node, or in lists.
func value4019(r *rand.Rand) any {
	switch r.IntN(14) {
	case 0:
		return nil
	case 1:
		return r.Float64() * 10
	case 2:
		return r.IntN(2) == 0
	case 3:
		return strings.Repeat("s", r.IntN(4)) + fmt.Sprint(r.IntN(6))
	case 4:
		return strings.Repeat("l", 120+r.IntN(20)) // around the longest kept value
	case 5:
		return strings.Repeat("x", 3000+r.IntN(6000)) // a chain
	case 6:
		return []any{int64(r.IntN(3)), "e"}
	case 7:
		return ""
	}
	return int64(r.IntN(12)) - 3
}

func TestScanHandsOnProperties_4019(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	r := env.Rand()
	g := lpgtest.StringFloat64(t)
	eng := NewEngine(g)
	t.Cleanup(func() { _ = eng.Close() })
	props := []string{"a", "b", "c", "d"}
	rowOf := func() map[string]any {
		m := map[string]any{}
		for _, p := range props {
			if v := value4019(r); v != nil {
				m[p] = v
			}
		}
		return m
	}
	const nodes = 700
	rows := make([]any, nodes)
	for i := range rows {
		m := rowOf()
		m["i"] = int64(i)
		if r.IntN(60) == 0 { // a property block in a chain
			for k := range 40 {
				m[fmt.Sprintf("z%d", k)] = strings.Repeat("z", 200)
			}
		}
		rows[i] = m
	}
	rows4019(t, eng, "UNWIND $rows AS m CREATE (n:L) SET n = m", map[string]any{"rows": rows})
	rows4019(t, eng, "MATCH (n:L) WHERE n.i % 3 <> 0 SET n:M", nil)
	rows4019(t, eng, "MATCH (n:L) WHERE n.i % 7 = 0 SET n.day = date('2020-01-01') + duration({days: n.i})", nil)
	rows4019(t, eng, "UNWIND range(1, 40) AS i CREATE (:Other {a: i})", nil)

	scans := []string{"MATCH (n)", "MATCH (n:L)", "MATCH (n:M)", "MATCH (n:L:M)"}
	cond := func() string {
		ops := []string{"=", "<", ">=", "<>"}
		c := fmt.Sprintf("n.%s %s %d", props[r.IntN(4)], ops[r.IntN(4)], r.IntN(8)-2)
		switch r.IntN(6) {
		case 0:
			c = fmt.Sprintf("n.%s = 's%d'", props[r.IntN(4)], r.IntN(6))
		case 1:
			c += " AND " + fmt.Sprintf("n.%s > %d", props[r.IntN(4)], r.IntN(6)-4)
		case 2:
			c = fmt.Sprintf("n.%s IN [1, 'x', 2, 3.5]", props[r.IntN(4)])
		case 3:
			c = "n.never = 1"
		}
		return c
	}
	ends := []string{
		" RETURN n.a, n.b, n.i", " RETURN n.day, n.c, n.a, n.a", " RETURN n.never, n.d",
		" RETURN count(n.a), count(n.never), min(n.i), sum(n.i)",
		" RETURN n.b AS b, count(*) AS k, count(n.c) AS c, sum(n.i) AS s",
		" RETURN n.a AS a, n.b AS b, max(n.i) AS k",
		" RETURN count(*)", " RETURN count(n)",
	}
	old, err := eng.BeginReadTx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Rollback() }()
	inOld := func(q string) []string {
		res, err := old.ExecAny(q, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return drain4019(t, q, res)
	}
	check := func(read func(q string) []string, name string) int {
		scan, end := scans[r.IntN(len(scans))], ends[r.IntN(len(ends))]
		where := ""
		if r.IntN(3) > 0 {
			where = " WHERE " + cond()
		}
		got, want := read(scan+where+end), read(byID4019(scan)+where+end)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("%s: %s%s%s\n got %.2000v\nwant %.2000v", name, scan, where, end, got, want)
		}
		return len(got)
	}
	total := 0
	for range 6 {
		for range 12 {
			total += check(func(q string) []string { return rows4019(t, eng, q, nil) }, "new reader")
			total += check(inOld, "old reader")
		}
		tx, err := eng.BeginTx(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		inTx := func(q string) []string {
			res, err := tx.ExecAny(q, map[string]any{"m": rowOf()})
			if err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			return drain4019(t, q, res)
		}
		for range 3 {
			at := r.IntN(9)
			// The values a statement returns of nodes it has just changed are the new ones.
			for _, row := range inTx(fmt.Sprintf("MATCH (n:L) WHERE n.i %% 9 = %d AND n.i >= 0 SET n.a = 77, n.b = n.i RETURN n.a, n.b - n.i", at)) {
				if row != "77|0|" {
					t.Fatalf("a changed node returns %s", row)
				}
			}
			inTx(fmt.Sprintf("MATCH (n:L) WHERE n.i %% 9 = %d SET n += $m", at))
			inTx(fmt.Sprintf("MATCH (n:L) WHERE n.i %% 40 = %d REMOVE n.c, n:M", r.IntN(40)))
			total += check(inTx, "own writes")
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	if total < 2000 {
		t.Errorf("%d rows: the test shows little", total)
	}
}

func drain4019(t *testing.T, q string, res *Result) []string {
	t.Helper()
	defer func() { _ = res.Close() }()
	var out []string
	for res.Next() {
		var row strings.Builder
		for i := range res.Columns() {
			fmt.Fprintf(&row, "%v|", res.ValueAt(i))
		}
		out = append(out, row.String())
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return out
}

// TestScanReadsEachNodeOnce_4019: more properties of the scanned nodes cost no more page reads.
func TestScanReadsEachNodeOnce_4019(t *testing.T) {
	testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	eng := NewEngine(g)
	t.Cleanup(func() { _ = eng.Close() })
	// More rows than one chunk.
	rows4019(t, eng, "UNWIND range(1, 5000) AS i CREATE (:P {a: i, b: 'text ' + i, c: i % 7})", nil)
	pager := g.Backend().(*paged.Graph[string, float64]).Components().Pager
	pages := func(q string) uint64 {
		fewest := ^uint64(0) // purge and the checkpointer read pages too
		for range 5 {
			before := pager.Stats()
			rows4019(t, eng, q, nil)
			after := pager.Stats()
			fewest = min(fewest, after.Hits+after.Faults-before.Hits-before.Faults)
		}
		return fewest
	}
	for _, q := range []string{
		"MATCH (n:P) RETURN n.a, n.b, n.c",
		"MATCH (n:P) WHERE n.a > 100 RETURN n.b, n.c",
		"MATCH (n:P) WHERE n.c = 3 RETURN count(*)",
		"MATCH (n:P) RETURN n.c AS c, sum(n.a) AS s",
		"MATCH (n) RETURN sum(n.a)",
	} {
		got := pages(q)
		t.Logf("%s: %d pages", q, got)
		if got > 5500 {
			t.Errorf("%s: %d page reads of 5000 nodes", q, got)
		}
	}
}
