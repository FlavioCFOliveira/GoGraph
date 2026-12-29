package cypher_test

import (
	"errors"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// batches4072 are statements whose outer rows hand nodes and relationships to the batches: in
// lists, lists of lists, maps and paths. What they create depends on every property, label and
// key the batches read of them.
var batches4072 = []string{
	"MATCH (n:N) WITH n.z AS z, collect(n) AS ns CALL { WITH ns, z CREATE (:G {z: z, all: size(ns), lost: size([y IN ns WHERE y.t IS NULL]), m: size([y IN ns WHERE y:N])}) } IN TRANSACTIONS OF 2 ROWS",
	"MATCH (n:N) WITH collect(n) AS ns CALL { WITH ns CREATE (:G {lost: size([y IN ns WHERE y.t IS NULL]), s: reduce(s = 0, y IN ns | s + y.i)}) } IN TRANSACTIONS",
	"MATCH (n:N) WITH n.z AS z, collect(DISTINCT n) AS ns CALL { WITH ns, z UNWIND ns AS y CREATE (:G {z: z, i: y.i, l: size(y.t)}) } IN TRANSACTIONS OF 3 ROWS",
	"MATCH (n:N) WITH n.z AS z, collect(n) AS ns WITH z, {first: ns[0], some: ns[1..4], in: [[ns]]} AS m CALL { WITH m, z CREATE (:G {z: z, f: size(m.first.t), s: [y IN m.some | y.i], d: [y IN m.in[0][0] | y.z]}) } IN TRANSACTIONS OF 2 ROWS",
	"MATCH (n:N) WITH n.z AS z, collect(n) AS ns WITH z, reverse(tail(ns)) + ns AS ns CALL { WITH ns, z CREATE (:G {z: z, k: size([y IN ns WHERE size(keys(y)) = 3]), l: size([y IN ns WHERE labels(y) = ['N']])}) } IN TRANSACTIONS OF 4 ROWS",
	"MATCH (n:N) WITH n.z AS z, collect(n) AS ns CALL { WITH ns, z WITH z, ns[2] AS y CREATE (g:G) SET g = properties(y), g.z = z } IN TRANSACTIONS OF 2 ROWS",
	"MATCH (n:N) WITH n.z AS z, collect(n) AS ns CALL { WITH ns, z UNWIND ns AS y MATCH (y)-[r:R]->(b) CREATE (:G {i: y.i, b: b.i, w: r.w}) } IN TRANSACTIONS OF 2 ROWS",
	"MATCH (n:N) WITH n.z AS z, collect({n: n, i: n.i}) AS ms CALL { WITH ms, z CREATE (:G {z: z, lost: size([y IN ms WHERE y.n.t IS NULL]), i: [y IN ms | y.i]}) } IN TRANSACTIONS OF 2 ROWS",
	"MATCH (a:N)-[r:R]->() WITH a.z AS z, collect(r) AS rs CALL { WITH rs, z CREATE (:G {z: z, lost: size([y IN rs WHERE y.t IS NULL]), s: reduce(s = 0, y IN rs | s + y.w)}) } IN TRANSACTIONS OF 2 ROWS",
	"MATCH p = (a:N)-[:S]->() WITH a.z AS z, collect(p) AS ps CALL { WITH ps, z CREATE (:G {z: z, lost: size([p IN ps WHERE nodes(p)[1].t IS NULL OR relationships(p)[0].w IS NULL])}) } IN TRANSACTIONS OF 2 ROWS",
	"MATCH (n:N) CALL { WITH n CREATE (:G {i: n.i, l: size(n.t), z: n.z}) } IN TRANSACTIONS OF 30 ROWS",
	"MATCH (n:N) WITH n.z AS z, collect(n) AS ns CALL { WITH ns, z CREATE (g:G {z: z, lost: size([y IN ns WHERE y.t IS NULL])}) RETURN g } IN TRANSACTIONS OF 2 ROWS RETURN z, g, ns, [y IN ns | y.t]",
}

// TestBatchesAfterFailedPageRead_4072: one page read of a `CALL { … } IN TRANSACTIONS` statement
// fails, each in turn. What its batches leave is what the same batches leave without a failure:
// all of it when the statement reports success, a part of it when it reports the failure.
func TestBatchesAfterFailedPageRead_4072(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	ctx := t.Context()
	tries := 10
	if testfw.Layer() != testfw.Short {
		tries = 150
	}
	s := openReadFault(t, filepath.Join(env.TempDir(), "s"), 64*pagefile.PageSize, &cypher.EngineOptions{})
	fillReadFault(t, s)
	made := func() []string {
		t.Helper()
		rows, _, err := drainFault(s.eng.Run(ctx, "MATCH (g:G) RETURN properties(g)", nil))
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(rows)
		if _, _, err := drainFault(s.eng.RunInTx(ctx, "MATCH (g:G) DELETE g", nil)); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	struck, refused := 0, 0
	for _, q := range batches4072 {
		s.chill(t)
		s.fs.reads.Store(0)
		wantRows, _, err := drainFault(s.eng.RunInTx(ctx, q, nil))
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		total := s.fs.reads.Load()
		want := made()
		if len(want) == 0 {
			t.Fatalf("%s: creates nothing", q)
		}
		for range tries {
			k := env.Rand().Int64N(total + 1)
			s.chill(t)
			s.fs.hits.Store(0)
			s.fs.left.Store(k)
			rows, _, err := drainFault(s.eng.RunInTx(ctx, q, nil))
			s.fs.left.Store(-1)
			if s.fs.hits.Load() > 0 {
				struck++
			}
			got := made()
			switch {
			case err != nil:
				refused++
				if !errors.Is(err, syscall.EIO) {
					t.Errorf("%s: read %d of %d failed: the error hides it: %v", q, k, total, err)
				}
				if len(rows) > 0 {
					t.Errorf("%s: read %d of %d failed: refused after %d rows", q, k, total, len(rows))
				}
			case len(rows) != len(wantRows) || len(got) != len(want):
				t.Errorf("%s: read %d of %d failed, no error: %d rows and %d nodes, want %d and %d", q, k, total, len(rows), len(got), len(wantRows), len(want))
			}
			for _, g := range got {
				if _, ok := slices.BinarySearch(want, g); !ok {
					t.Errorf("WRONG DATA COMMITTED: %s: read %d of %d failed, error %v: %.300s", q, k, total, err, g)
					break
				}
			}
		}
	}
	env.Logf("%d faults struck, %d statements refused", struck, refused)
}

// TestBatchesReadTheirOwnState_4072: a batch reads the nodes its outer rows carry in a list as
// it sees them, with what the batches before it wrote, not as they were when the statement began.
func TestBatchesReadTheirOwnState_4072(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	s := openReadFault(t, filepath.Join(t.TempDir(), "s"), 64*pagefile.PageSize, &cypher.EngineOptions{})
	for _, q := range []string{
		"UNWIND range(1, 5) AS i CREATE (:N {i: i, c: 0})",
		"MATCH (n:N) WITH collect(n) AS ns UNWIND [1, 2, 3] AS i CALL { WITH ns, i CREATE (:G {i: i, seen: [y IN ns | y.c], x: size([y IN ns WHERE y:X])}) WITH ns, i MATCH (n:N) SET n.c = i, n:X } IN TRANSACTIONS OF 1 ROWS",
	} {
		if _, _, err := drainFault(s.eng.RunInTx(ctx, q, nil)); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	r, err := s.eng.Run(ctx, "MATCH (g:G) RETURN toString(g.i) + ':' + reduce(s = '', x IN g.seen | s + toString(x)) + ':' + toString(g.x) AS s ORDER BY s", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	var got []string
	for r.Next() {
		v, _ := r.ValueAt(0).(expr.StringValue)
		got = append(got, string(v))
	}
	want := []string{`1:00000:0`, `2:11111:5`, `3:22222:5`}
	if !slices.Equal(got, want) {
		t.Errorf("the batches saw %v, want %v", got, want)
	}
}
