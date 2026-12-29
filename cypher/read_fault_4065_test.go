package cypher_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

var faultReads = []string{
	"MATCH (n:N) RETURN n",
	"MATCH (n:N) RETURN n.i, n.t",
	"MATCH (n) RETURN labels(n), n.i",
	"MATCH (n:N) RETURN properties(n), keys(n)",
	"MATCH (n:N) WHERE n.t IS NULL RETURN n.i",
	"MATCH (n:N) RETURN coalesce(n.t, 'none'), n.missing IS NULL",
	"MATCH ()-[r:R]->() RETURN r",
	"MATCH (a)-[r]->(b) RETURN a.i, type(r), r.w, b.t",
	"MATCH (a:N)-[r]->(b) WHERE r.w > 5 RETURN r.w, labels(b)",
	"MATCH (a:N)-[r]->() RETURN startNode(r).i, endNode(r)",
	"MATCH (a:N) OPTIONAL MATCH (a)-[r:S]->(b) RETURN a.i, r, b",
	"MATCH (a:N) WHERE EXISTS { MATCH (a)-[:S]->(m) WHERE m.t IS NOT NULL } RETURN a.i",
	"MATCH (a:N) WHERE NOT (a)-[:S]->(:M) RETURN a.i",
	"MATCH (a:N) RETURN a.i, COUNT { (a)-[:R]->() }, COLLECT { MATCH (a)-[r:R]->(b) RETURN b.i }",
	"MATCH (a:N) RETURN a.i, [(a)-[r:R]->(b) | r.w + b.i]",
	"MATCH (a:N) CALL { WITH a MATCH (a)-[r]->(b) RETURN sum(r.w) AS s, collect(b.t) AS ts } RETURN a.i, s, size(ts)",
	"MATCH (a:N) CALL { WITH a MATCH (a)-[r]->(b) RETURN b LIMIT 1 } RETURN a.i, b",
	"MATCH (n:N) RETURN n LIMIT 9",
	"MATCH (n:N) RETURN n.i, n.t SKIP 100",
	"MATCH (n:N) RETURN n.i ORDER BY n.t DESC LIMIT 5",
	"MATCH (n:N) RETURN n.z, count(*), min(n.t), collect(n.i)",
	"MATCH (n:N) RETURN DISTINCT n.z",
	"MATCH (n:N) RETURN count(n.t), sum(n.i)",
	"MATCH (n) RETURN count(n)",
	"MATCH ()-[r]->() RETURN count(r), count(r.w)",
	"MATCH (n:N) WITH collect(n) AS ns UNWIND ns AS n RETURN n.i, n",
	"MATCH (n:N) WHERE n.i > 10 AND n.i < 90 RETURN n.i, n.t",
	"UNWIND range(1, 120, 9) AS i MATCH (n:N {i: i}) RETURN n",
	"MATCH (a:N), (b:M) WHERE a.i = b.i RETURN a.i, b.t",
	"MATCH p = (a:N {i: 3})-[:R*1..3]->(b) RETURN length(p), nodes(p), [r IN relationships(p) | r.w]",
	"MATCH p = shortestPath((a:N {i: 1})-[:R*]->(b:N {i: 60})) RETURN [n IN nodes(p) | n.i]",
	"MATCH (a:N {i: 1}), (b:N {i: 44}) MATCH p = allShortestPaths((a)-[:R*]->(b)) RETURN [n IN nodes(p) | n.i]",
	"MATCH (n:N) RETURN n {.i, .t, x: n.z}",
	"MATCH (n:N) WHERE n.i < 30 RETURN n.i AS i UNION ALL MATCH (m:M) RETURN m.i AS i",
	"MATCH (a:N)-[:R]->(b)-[:R]->(c) RETURN a.i, b.i, c.i",
	"MATCH (a:N) RETURN CASE WHEN a:M THEN 'm' WHEN a.t STARTS WITH '1' THEN 'one' ELSE 'other' END",
	"MATCH (n:N) RETURN any(x IN [1, 2] WHERE n.i = x), n.z IN [1, 2], reduce(s = 0, x IN [n.i, n.z] | s + x)",
}

// TestRowsAfterFailedPageRead_4065: one page read of a statement fails, each in turn, and the
// next ones succeed. No row that a caller reads, by any of the ways to read, may differ from the
// row of the same statement without a failure, and a result that reports no error is complete.
func TestRowsAfterFailedPageRead_4065(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	ctx := t.Context()
	// The short layer takes a random third of the pairs of a statement and a way to read, in
	// which every statement still meets two ways, and every way a third of the statements, with
	// one worker and with several.
	tries, every := 2, 3
	if testfw.Layer() != testfw.Short {
		tries, every = 60, 1
	}
	shift := env.Rand().IntN(every)
	for _, mode := range []struct {
		name string
		opts cypher.EngineOptions
	}{
		{"one worker", cypher.EngineOptions{DisableParallelScan: true}},
		{"parallel", cypher.EngineOptions{ParallelScanThreshold: 1}},
	} {
		s := openReadFault(t, filepath.Join(env.TempDir(), mode.name), 64*pagefile.PageSize, &mode.opts)
		fillReadFault(t, s)
		ways := map[string]func(q string) ([]string, bool, error){
			"Run":         func(q string) ([]string, bool, error) { return drainFault(s.eng.Run(ctx, q, nil)) },
			"RunInTx":     func(q string) ([]string, bool, error) { return drainFault(s.eng.RunInTx(ctx, q, nil)) },
			"RunStreamed": func(q string) ([]string, bool, error) { return drainFault(s.eng.RunStreamed(ctx, q, nil)) },
			"direct":      func(q string) ([]string, bool, error) { return drainDirect(s.eng.RunStreamed(ctx, q, nil)) },
			"read transaction": func(q string) ([]string, bool, error) {
				tx, err := s.eng.BeginReadTx(ctx)
				if err != nil {
					return nil, false, err
				}
				defer func() { _ = tx.Rollback() }()
				return drainFault(tx.Exec(q, nil))
			},
			"transaction": func(q string) ([]string, bool, error) {
				tx, err := s.eng.BeginTx(ctx)
				if err != nil {
					return nil, false, err
				}
				defer func() { _ = tx.Rollback() }()
				return drainFault(tx.Exec(q, nil))
			},
		}
		var names []string
		for n := range ways {
			names = append(names, n)
		}
		slices.Sort(names)
		struck, refused, partial := 0, 0, 0
		for i, q := range faultReads {
			for j, n := range names {
				if (i+j+shift)%every != 0 {
					continue
				}
				want, _, err := ways[n](q)
				if err != nil {
					t.Fatalf("%s: %s: %v", n, q, err)
				}
				s.chill(t)
				s.fs.reads.Store(0)
				if again, _, err := ways[n](q); err != nil || !slices.Equal(again, want) {
					t.Fatalf("%s: %s: not the same rows twice (%v)", n, q, err)
				}
				total := s.fs.reads.Load()
				for range tries {
					k := env.Rand().Int64N(total + 1)
					s.chill(t)
					s.fs.hits.Store(0)
					s.fs.left.Store(k)
					rows, complete, err := ways[n](q)
					s.fs.left.Store(-1)
					if s.fs.hits.Load() > 0 {
						struck++
					}
					if err != nil {
						refused++
						if len(rows) > 0 {
							partial++
						}
						if !errors.Is(err, syscall.EIO) {
							t.Errorf("%s: %s: read %d of %d failed: the error hides it: %v", n, q, k, total, err)
						}
					}
					if len(rows) > len(want) || !slices.Equal(rows, want[:min(len(rows), len(want))]) {
						t.Errorf("WRONG ROW: %s: %s: read %d of %d failed, err %v\n got %.300s\nwant %.300s", n, q, k, total, err, firstOther(rows, want), firstOther(want, rows))
					} else if complete && len(rows) != len(want) {
						t.Errorf("ROWS MISSING without an error: %s: %s: read %d of %d failed: %d rows, want %d", n, q, k, total, len(rows), len(want))
					}
				}
			}
		}
		env.Logf("%s: %d faults struck, %d statements refused, %d of them after rows", mode.name, struck, refused, partial)
	}
}

func firstOther(a, b []string) string {
	for i := range a {
		if i >= len(b) || a[i] != b[i] {
			return fmt.Sprintf("row %d: %s", i, a[i])
		}
	}
	return "(no such row)"
}

// drainDirect reads the entities of each row from the store, as the Bolt server does.
func drainDirect(r *cypher.Result, err error) (rows []string, complete bool, _ error) {
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = r.Close() }()
	r.ReadEntitiesDirectly()
	for r.Next() {
		var row strings.Builder
		for i := range r.Columns() {
			e, ok := r.EntityAt(i)
			if !ok {
				fmt.Fprintf(&row, "|%#v", r.ValueAt(i))
				continue
			}
			fmt.Fprintf(&row, "|%d %d %d %s %v", e.ID(), e.StartID(), e.EndID(), e.Type(), e.Labels())
			if err := e.Properties(func(k string, v lpg.PropertyValue) { fmt.Fprintf(&row, " %s=%#v", k, v) }); err != nil {
				return rows, false, err
			}
		}
		if r.CheckRow() != nil {
			break
		}
		rows = append(rows, row.String())
	}
	return rows, r.Err() == nil, r.Err()
}

var faultWrites = []string{
	"MATCH (n:N) SET n.c = n.t",
	"MATCH (n:N) WHERE n.t IS NULL SET n.lost = true",
	"MATCH (n:N) SET n.k = coalesce(n.t, 'none')",
	"MATCH (n:N) SET n += {c: n.t, d: n.z}",
	"MATCH (n:N) REMOVE n.t",
	"MATCH (n:N) SET n:X REMOVE n.z",
	"MATCH ()-[r:R]->() SET r.c = r.w",
	"MATCH (a)-[r:R]->(b) SET a.c = b.i, r.t = labels(b)[0]",
	"MATCH (a:N)-[r:S]->(b:M) SET b = properties(a)",
	"MATCH ()-[r:R]->() WHERE r.w > 50000 DELETE r",
	"MATCH (n:N) WHERE n.i > 60 DETACH DELETE n",
	"MATCH (n:N) WHERE NOT (n)-[:S]->() DETACH DELETE n",
	"MATCH (n:N) CREATE (:C {i: n.i, t: n.t})",
	"MATCH (n:N) MERGE (c:C {z: n.z}) ON CREATE SET c.n = 1 ON MATCH SET c.n = c.n + 1",
	"MATCH (a:N), (b:M) WHERE a.i = b.i MERGE (a)-[r:S]->(b) ON CREATE SET r.w = b.i",
	"UNWIND range(100, 140) AS i MERGE (n:N {i: i}) SET n.seen = n.t",
	"MATCH (n:N) WITH n.z AS z, collect(n.t) AS ts CREATE (:G {z: z, n: size(ts)})",
	"MATCH (n:N) WHERE EXISTS { MATCH (n)-[r:S]->(m) WHERE m.t IS NOT NULL } SET n.has = true",
	"MATCH (n:N) CALL { WITH n MATCH (n)-[r:R]->(b) RETURN sum(b.i) AS s } SET n.s = s",
	"MATCH (n:N) WITH collect(n) AS ns FOREACH (x IN ns | SET x.c = x.t)",
	"MATCH (n:N) SET n.p = [(n)-[r:R]->(b) | b.i]",
}

// TestGraphAfterFailedPageRead_4065: one page read of a writing statement fails, each in turn.
// The graph is then the one before the statement, or the one it makes without a failure if it
// reports success.
func TestGraphAfterFailedPageRead_4065(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	ctx := t.Context()
	tries := 3
	if testfw.Layer() != testfw.Short {
		tries = 60
	}
	s := openReadFault(t, filepath.Join(env.TempDir(), "s"), 64*pagefile.PageSize, &cypher.EngineOptions{})
	fillReadFault(t, s)
	type exec func(q string, p map[string]expr.Value) (*cypher.Result, error)
	dump := func(run exec) []string {
		t.Helper()
		var all []string
		for _, q := range []string{
			"MATCH (n) WHERE NOT n:F RETURN labels(n), properties(n) ORDER BY id(n)",
			"MATCH (a)-[r]->(b) RETURN a.i, type(r), properties(r), b.i ORDER BY id(r)",
		} {
			rows, _, err := drainFault(run(q, nil))
			if err != nil {
				t.Fatal(err)
			}
			all = append(all, rows...)
		}
		slices.Sort(all) // new entities have no fixed order
		return all
	}
	committed := func() []string {
		return dump(func(q string, p map[string]expr.Value) (*cypher.Result, error) { return s.eng.Run(ctx, q, p) })
	}
	struck, refused, commitRefused := 0, 0, 0
	for _, q := range faultWrites {
		// attempt runs q in a transaction whose k-th page read fails, looks at the graph it
		// leaves, and rolls back, so that every attempt begins with the same graph.
		attempt := func(k int64) (after []string, reads int64, err error) {
			tx, err := s.eng.BeginTx(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			s.fs.hits.Store(0)
			s.fs.reads.Store(0)
			s.fs.left.Store(k)
			_, _, err = drainFault(tx.Exec(q, nil))
			s.fs.left.Store(-1)
			reads = s.fs.reads.Load()
			if err != nil {
				if cerr := tx.Commit(); cerr == nil {
					t.Errorf("%s: read %d failed, the statement was refused and its transaction committed", q, k)
				} else {
					commitRefused++
				}
				return nil, reads, err
			}
			return dump(tx.Exec), reads, nil
		}
		s.chill(t)
		want, total, err := attempt(-1)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		for range tries {
			k := env.Rand().Int64N(total + 1)
			s.chill(t)
			after, _, err := attempt(k)
			if s.fs.hits.Load() > 0 {
				struck++
			}
			if err != nil {
				refused++
			} else if !slices.Equal(after, want) {
				t.Errorf("WRONG DATA WRITTEN: %s: read %d of %d failed, no error\n got %.300s\nwant %.300s", q, k, total, firstOther(after, want), firstOther(want, after))
			}
		}
	}
	// Autocommit, which decides alone whether to commit. Each statement makes the same change
	// again after it is undone.
	auto := [][2]string{
		{"MATCH (n:N) SET n.c = n.t", "MATCH (n:N) REMOVE n.c"},
		{"MATCH ()-[r:R]->() SET r.c = r.w", "MATCH ()-[r:R]->() REMOVE r.c"},
		{"MATCH (n:N) CREATE (:C {i: n.i, t: n.t})", "MATCH (c:C) DELETE c"},
	}
	before := committed()
	for _, q := range auto {
		must := func(q string) {
			t.Helper()
			if _, _, err := drainFault(s.eng.RunInTx(ctx, q, nil)); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		must(q[0])
		after := committed()
		must(q[1])
		for range tries {
			s.chill(t)
			s.fs.hits.Store(0)
			s.fs.left.Store(env.Rand().Int64N(60))
			_, _, err := drainFault(s.eng.RunInTx(ctx, q[0], nil))
			s.fs.left.Store(-1)
			if s.fs.hits.Load() > 0 {
				struck++
			}
			want := after
			if err != nil {
				refused++
				want = before
			}
			if got := committed(); !slices.Equal(got, want) {
				t.Fatalf("WRONG DATA WRITTEN: %s: error %v\n got %.300s\nwant %.300s", q[0], err, firstOther(got, want), firstOther(want, got))
			}
			if err == nil {
				must(q[1])
			}
		}
	}
	// Batches commit one by one: what a refused statement leaves is whole batches, right values.
	for range 2 * tries {
		s.chill(t)
		s.fs.hits.Store(0)
		s.fs.left.Store(env.Rand().Int64N(90))
		rows, _, err := drainFault(s.eng.RunInTx(ctx, "MATCH (n:N) CALL { WITH n SET n.c = n.t RETURN n.i * 2 AS d } IN TRANSACTIONS OF 10 ROWS RETURN n.i, d", nil))
		s.fs.left.Store(-1)
		if s.fs.hits.Load() > 0 {
			struck++
		}
		if err != nil {
			refused++
		}
		got, _, cerr := drainFault(s.eng.Run(ctx, "MATCH (n:N) WITH count(n.c) AS c, count(CASE WHEN n.c <> n.t THEN 1 END) AS other RETURN c % 10, other, c = 120", nil))
		if cerr != nil {
			t.Fatal(cerr)
		}
		whole := fmt.Sprintf("|%#v|%#v|%#v", expr.IntegerValue(0), expr.IntegerValue(0), expr.BoolValue(true))
		part := fmt.Sprintf("|%#v|%#v|%#v", expr.IntegerValue(0), expr.IntegerValue(0), expr.BoolValue(false))
		if got[0] != whole && (err == nil || got[0] != part) || err == nil && len(rows) != 120 {
			t.Fatalf("WRONG DATA WRITTEN by batches: error %v, %d rows, (rest, other values, all) = %s", err, len(rows), got[0])
		}
		if _, _, err := drainFault(s.eng.RunInTx(ctx, "MATCH (n:N) REMOVE n.c", nil)); err != nil {
			t.Fatal(err)
		}
	}
	env.Logf("%d faults struck, %d statements refused, %d commits after one refused", struck, refused, commitRefused)
}

// TestStatementEndsAtFailedPageRead_4065: once a page read of a statement has failed, the
// statement tries hardly any other, whatever it was doing. On a full disk each one waits for a
// page frame; a scan went on like that for minutes and kept its snapshot.
func TestStatementEndsAtFailedPageRead_4065(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	ctx := t.Context()
	// A worker of a parallel scan may be in a read when another one's fails.
	const most = 12
	// The short layer fails the reads of a statement from one of the three places on, another
	// one for the next statement and for each seed.
	from := []int64{0, 6, 12}
	every := len(from)
	if testfw.Layer() != testfw.Short {
		every = 1
	}
	shift := env.Rand().IntN(every)
	for _, mode := range []struct {
		name string
		opts cypher.EngineOptions
	}{
		{"one worker", cypher.EngineOptions{DisableParallelScan: true}},
		{"parallel", cypher.EngineOptions{ParallelScanThreshold: 1}},
	} {
		s := openReadFault(t, filepath.Join(env.TempDir(), mode.name), 64*pagefile.PageSize, &mode.opts)
		fillReadFault(t, s)
		worst := int64(0)
		ways := []struct {
			name    string
			run     func(ctx context.Context, q string, p map[string]expr.Value) (*cypher.Result, error)
			queries []string
		}{
			{"Run", s.eng.Run, append(slices.Clone(faultReads),
				"MATCH (n:N) WITH collect(n) AS ns RETURN [n IN ns | n.t]",
				"MATCH (n:N) WITH collect(n) AS ns RETURN reduce(s = 0, n IN ns | s + size(n.t))",
				"MATCH ()-[r]->() WITH collect(r) AS rs RETURN size([r IN rs WHERE r.t IS NULL])",
			)},
			{"RunStreamed", s.eng.RunStreamed, faultReads},
			{"RunInTx", s.eng.RunInTx, append(slices.Clone(faultWrites), batches4072...)},
		}
		for _, w := range ways {
			for i, q := range w.queries {
				var want []string
				if w.name != "RunInTx" {
					rows, _, err := drainFault(w.run(ctx, q, nil))
					if err != nil {
						t.Fatalf("%s: %s: %v", w.name, q, err)
					}
					want = slices.Sorted(slices.Values(rows)) // another plan gives another order
				}
				for j, k := range from {
					if (i+j+shift)%every != 0 {
						continue
					}
					s.chill(t)
					_, _ = s.failedReads() // of an earlier statement
					s.fs.hits.Store(0)
					s.fs.all.Store(true)
					s.fs.left.Store(k)
					rows, _, err := drainFault(w.run(ctx, q, nil))
					s.fs.left.Store(-1)
					s.fs.all.Store(false)
					hits := s.fs.hits.Load()
					who, needed := s.failedReads()
					worst = max(worst, hits)
					// A statement before may still be rolling back, since its reads failed too.
					if (needed > 0 || err != nil && w.name != "RunInTx") && !errors.Is(err, syscall.EIO) && !errors.Is(err, cypher.ErrSerializationConflict) {
						t.Errorf("%s: %s: from read %d on all failed: %v; the reads:%s", w.name, q, k, err, who)
					}
					if err == nil && w.name != "RunInTx" && !slices.Equal(slices.Sorted(slices.Values(rows)), want) {
						t.Errorf("WRONG ROWS without an error: %s: %s: from read %d on all failed; the reads:%s", w.name, q, k, who)
					}
					if hits > most {
						t.Errorf("%s: %s: tried %d reads after read %d had failed, want at most %d; the reads:%s", w.name, q, hits, k, most, who)
					}
				}
			}
		}
		env.Logf("%s: at most %d failed reads in a statement", mode.name, worst)
	}
}
