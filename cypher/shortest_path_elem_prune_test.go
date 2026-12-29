package cypher_test

// shortest_path_elem_prune_test.go — regression gate for rmp #3315: a
// shortestPath()/allShortestPaths() WHERE made of per-element conjuncts
// (`all/none(x IN nodes(p)|relationships(p) WHERE φ(x))`) is applied during the
// BFS, so a far or unreachable target no longer enumerates every path up to the
// bound and trips the variable-length safety cap.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// pruneCapGraph seeds a graph whose exhaustive path enumeration exceeds the
// default per-row edge-traversal budget within six hops, while every qualifying
// path is short:
//
//   - a 12-clique c0..c11, both directions per pair (:R, no w);
//   - two disjoint chains c0->h1->…->h5->t and c0->g1->…->g5->t (length 6);
//   - a bypass c0->u->t with u.key = 'unidentified' (w: 9 on both edges);
//   - a bypass c0->m->t with m carrying no key (w: 9 on both edges);
//   - an isolated node z.
func pruneCapGraph(t *testing.T) *cypher.Engine {
	t.Helper()
	eng := scNewEng(t, true)
	scSeed(t, eng,
		`UNWIND range(0, 11) AS i CREATE (:N {key: 'c' + toString(i)})`,
		`MATCH (x:N), (y:N) WHERE x <> y CREATE (x)-[:R]->(y)`,
		`MATCH (c:N {key: 'c0'})
		 CREATE (c)-[:R]->(:H {key: 'h1'})-[:R]->(:H {key: 'h2'})-[:R]->(:H {key: 'h3'})-[:R]->(:H {key: 'h4'})-[:R]->(:H {key: 'h5'})-[:R]->(t:T {key: 't'}),
		        (c)-[:R]->(:H {key: 'g1'})-[:R]->(:H {key: 'g2'})-[:R]->(:H {key: 'g3'})-[:R]->(:H {key: 'g4'})-[:R]->(g5:H {key: 'g5'}),
		        (g5)-[:R]->(t),
		        (c)-[:R {w: 9}]->(:U {key: 'unidentified'})-[:R {w: 9}]->(t),
		        (c)-[:R {w: 9}]->(:M)-[:R {w: 9}]->(t),
		        (:Z {key: 'z'})`,
	)
	return eng
}

// pruneRun runs q and returns its rows, or the error.
func pruneRun(eng *cypher.Engine, q string) ([]map[string]expr.Value, error) {
	res, err := eng.RunAny(context.Background(), q, nil)
	if err != nil {
		return nil, err
	}
	defer res.Close()
	var out []map[string]expr.Value
	for res.Next() {
		cp := map[string]expr.Value{}
		for k, v := range res.Record() {
			if ev, ok := v.(expr.Value); ok {
				cp[k] = ev
			}
		}
		out = append(out, cp)
	}
	return out, res.Err()
}

func TestShortestPathElemPrune_CapRepros(t *testing.T) {
	t.Parallel()
	eng := pruneCapGraph(t)
	const (
		noneUnid    = `none(n IN nodes(p) WHERE coalesce(n.key, '') = 'unidentified')`
		noneUnidRaw = `none(n IN nodes(p) WHERE n.key = 'unidentified')` // null on m
		relW        = `all(r IN relationships(p) WHERE r.w IS NULL)`
	)
	type tc struct {
		name, fn, arrow, src, dst, where string
		wantRows                         int
		wantLen                          int64
	}
	cases := make([]tc, 0, 2*2*7)
	for _, arrow := range []string{"->", "-"} {
		dir := map[string]string{"->": "directed", "-": "undirected"}[arrow]
		for _, fn := range []string{"shortestPath", "allShortestPaths"} {
			chains := 1
			if fn == "allShortestPaths" {
				chains = 2
			}
			cases = append(cases,
				// The unfiltered shortest is c0->u->t / c0->m->t (length 2); with
				// coalesce, m qualifies.
				tc{dir + "/" + fn + "/coalesce-reachable-via-m", fn, arrow, "c0", "t", noneUnid, 1, 2},
				// Without coalesce, m's null key makes none() null: m is excluded
				// and only the two length-6 chains qualify.
				tc{dir + "/" + fn + "/null-phi-excludes-m", fn, arrow, "c0", "t", noneUnidRaw, chains, 6},
				tc{dir + "/" + fn + "/rel-predicate", fn, arrow, "c0", "t", relW, chains, 6},
				tc{dir + "/" + fn + "/node-and-rel", fn, arrow, "c0", "t", noneUnidRaw + " AND " + relW, chains, 6},
				tc{dir + "/" + fn + "/unreachable", fn, arrow, "c0", "z", noneUnid, 0, 0},
				tc{dir + "/" + fn + "/target-excluded", fn, arrow, "c0", "unidentified", noneUnid, 0, 0},
				tc{dir + "/" + fn + "/source-excluded", fn, arrow, "unidentified", "t", noneUnid, 0, 0},
			)
		}
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := fmt.Sprintf(
				`MATCH (a {key: '%s'}), (b {key: '%s'}) MATCH p = %s((a)-[:R*..8]%s(b)) WHERE %s RETURN length(p) AS len`,
				c.src, c.dst, c.fn, c.arrow, c.where)
			rows, err := pruneRun(eng, q)
			if err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			if len(rows) != c.wantRows {
				t.Fatalf("%s: got %d rows %v, want %d", q, len(rows), dumpLens(rows), c.wantRows)
			}
			for _, r := range rows {
				if got := scLen(t, r["len"]); got != c.wantLen {
					t.Fatalf("%s: length %d, want %d", q, got, c.wantLen)
				}
			}
		})
	}

	// The reference formulation used by the differential test below — the same
	// predicate wrapped as `(P) OR false`, which is not a per-element conjunct —
	// still takes the unpruned exhaustive search and still trips the cap. This
	// pins that the differential reference really is the #1786 search.
	_, err := pruneRun(eng, `MATCH (a {key: 'c0'}), (b {key: 'z'}) MATCH p = shortestPath((a)-[:R*..8]->(b)) WHERE (`+noneUnid+`) OR false RETURN p`)
	if err == nil || !strings.Contains(err.Error(), "variable-length expand safety cap exceeded") {
		t.Fatalf("reference formulation: err = %v, want the safety-cap error", err)
	}
}

// TestShortestPathElemPrune_Differential compares the pruned search with the
// unpruned exhaustive search (#1786) on small seeded random multigraphs, over
// every endpoint pair, both operators, several patterns and predicates. The
// reference wraps the WHERE as `(P) OR false`: the same truth value under
// three-valued logic, but not a per-element conjunct, so it is fused whole and
// searched exhaustively.
func TestShortestPathElemPrune_Differential(t *testing.T) {
	t.Parallel()
	preds := []string{
		`none(n IN nodes(p) WHERE n.key = 'unidentified')`,
		`all(n IN nodes(p) WHERE n.key <> 'unidentified')`,
		`all(r IN relationships(p) WHERE r.w < 5)`,
		`none(r IN relationships(p) WHERE r.w = 9) AND none(n IN nodes(p) WHERE coalesce(n.key, '') = 'unidentified')`,
		`none(n IN nodes(p) WHERE n.key = 'unidentified') AND length(p) >= 2`,
		`none(n IN nodes(p) WHERE n.key = 'unidentified' AND n <> a)`,
		`any(n IN nodes(p) WHERE n.key = 'ok')`,
	}
	patterns := []string{`-[*..5]->`, `-[*..5]-`, `-[:R*0..5]-`, `<-[:R|S*..5]-`}
	keys := []string{`'ok'`, `'unidentified'`, ``}
	ws := []string{`1`, `9`, ``}

	for _, seed := range []uint64{3315, 20261209} {
		rng := rand.New(rand.NewPCG(seed, seed)) //nolint:gosec // G404: seeded test-graph generator, not security-relevant
		eng := scNewEng(t, true)
		const nodes, edges = 6, 11
		for i := range nodes {
			props := fmt.Sprintf("id: %d", i)
			if k := keys[rng.IntN(len(keys))]; k != "" {
				props += ", key: " + k
			}
			scSeed(t, eng, "CREATE (:N {"+props+"})")
		}
		for range edges {
			x, y := rng.IntN(nodes), rng.IntN(nodes)
			typ := []string{"R", "S"}[rng.IntN(2)]
			props := ""
			if w := ws[rng.IntN(len(ws))]; w != "" {
				props = " {w: " + w + "}"
			}
			scSeed(t, eng, fmt.Sprintf("MATCH (x:N {id: %d}), (y:N {id: %d}) CREATE (x)-[:%s%s]->(y)", x, y, typ, props))
		}
		for _, fn := range []string{"shortestPath", "allShortestPaths"} {
			for _, pat := range patterns {
				for _, pred := range preds {
					base := fmt.Sprintf(
						`MATCH (a:N), (b:N) MATCH p = %s((a)%s(b)) WHERE %%s
						 RETURN a.id AS a, b.id AS b, length(p) AS len,
						        [x IN nodes(p) | id(x)] AS ns, [r IN relationships(p) | id(r)] AS rs,
						        (%s) AS ok`, fn, pat, pred)
					got := pruneSigs(t, eng, fmt.Sprintf(base, pred))
					want := pruneSigs(t, eng, fmt.Sprintf(base, "("+pred+") OR false"))
					name := fmt.Sprintf("seed=%d %s %s WHERE %s", seed, fn, pat, pred)
					if fn == "allShortestPaths" {
						if !slices.Equal(got.paths, want.paths) {
							t.Errorf("%s:\npruned    %v\nreference %v", name, got.paths, want.paths)
						}
					} else if !slices.Equal(got.lens, want.lens) {
						// shortestPath returns one arbitrary minimum path: compare
						// the per-pair length; the path's validity is checked by ok.
						t.Errorf("%s:\npruned    %v\nreference %v", name, got.lens, want.lens)
					}
				}
			}
		}
	}
}

type pruneResult struct {
	lens  []string // sorted "a>b:len"
	paths []string // sorted "a>b:ns/rs"
}

func pruneSigs(t *testing.T, eng *cypher.Engine, q string) pruneResult {
	t.Helper()
	rows, err := pruneRun(eng, q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	var r pruneResult
	for _, row := range rows {
		if row["ok"] != expr.BoolValue(true) {
			t.Fatalf("%s: returned a path whose predicate is %v", q, row["ok"])
		}
		pair := sprintfV(row["a"]) + ">" + sprintfV(row["b"])
		r.lens = append(r.lens, pair+":"+sprintfV(row["len"]))
		r.paths = append(r.paths, pair+":"+sprintfV(row["ns"])+"/"+sprintfV(row["rs"]))
	}
	slices.Sort(r.lens)
	slices.Sort(r.paths)
	return r
}

// TestShortestPathElemPrune_ErrorFallback pins that an element predicate that
// raises an error behaves as the unpruned search does: the pruned search
// abandons and replays the #1786 search with the full predicate.
func TestShortestPathElemPrune_ErrorFallback(t *testing.T) {
	t.Parallel()
	eng := scNewEng(t, true)
	scSeed(t, eng, `CREATE (:N {k: 1})-[:R]->(:N {k: 2})-[:R]->(:N {k: 3})`)
	for _, fn := range []string{"shortestPath", "allShortestPaths"} {
		const q = `MATCH (a:N {k: 1}), (b:N {k: 3}) MATCH p = %s((a)-[*]->(b)) WHERE %s RETURN length(p) AS len`
		const pred = `none(n IN nodes(p) WHERE n.k / 0 = 1)`
		_, gotErr := pruneRun(eng, fmt.Sprintf(q, fn, pred))
		_, wantErr := pruneRun(eng, fmt.Sprintf(q, fn, "("+pred+") OR false"))
		if wantErr == nil || gotErr == nil || gotErr.Error() != wantErr.Error() {
			t.Fatalf("%s: pruned err = %v, reference err = %v; want the same non-nil error", fn, gotErr, wantErr)
		}
	}
}
