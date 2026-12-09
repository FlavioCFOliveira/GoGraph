package cypher_test

// shortest_path_anchor_test.go — end-to-end differential gate for rmp #3320:
// a shortestPath()/allShortestPaths() whose one endpoint is bound and whose
// other endpoint is produced by a scan (the portal-base Q087 shape) is answered
// by one single-source search per bound node instead of one search per
// candidate. Its rows must equal the per-pair search's.
//
// The reference adds a whole-path conjunct that is TRUE for every path
// (`length(p) >= 0`, or `(P) OR false` around a predicate P). It references the
// path variable and is not per-element, so the operator runs the per-pair
// exhaustive search (#1786) for every row and never a shared tree.

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
)

func TestShortestPathAnchor_Differential(t *testing.T) {
	preds := []string{
		``,
		`none(n IN nodes(p) WHERE n.key = 'unidentified')`, // row-invariant: shared tree
		`all(r IN relationships(p) WHERE r.w < 5)`,         // row-invariant: shared tree
		`none(n IN nodes(p) WHERE n.id = b.id + 1)`,        // reads the far end: per pair
	}
	patterns := []string{`-[*..4]->`, `-[*..4]-`, `<-[:R|S*..4]-`, `-[:R*0..3]-`}
	farEnds := []string{``, `:N`, `:N {key: 'ok'}`}
	keys := []string{`'ok'`, `'unidentified'`, ``}
	ws := []string{`1`, `9`, ``}

	for _, seed := range []uint64{3320, 20261209} {
		rng := rand.New(rand.NewPCG(seed, seed)) //nolint:gosec // G404: seeded test-graph generator
		eng := scNewEng(true)
		const nodes, edges = 7, 13
		for i := range nodes {
			label := "N"
			if i == nodes-1 {
				label = "M" // excluded by a labelled far end
			}
			props := fmt.Sprintf("id: %d", i)
			if k := keys[rng.IntN(len(keys))]; k != "" {
				props += ", key: " + k
			}
			scSeed(t, eng, "CREATE (:"+label+" {"+props+"})")
		}
		for range edges {
			x, y := rng.IntN(nodes), rng.IntN(nodes)
			typ := []string{"R", "S"}[rng.IntN(2)]
			props := ""
			if w := ws[rng.IntN(len(ws))]; w != "" {
				props = " {w: " + w + "}"
			}
			scSeed(t, eng, fmt.Sprintf("MATCH (x {id: %d}), (y {id: %d}) CREATE (x)-[:%s%s]->(y)", x, y, typ, props))
		}
		for _, fn := range []string{"shortestPath", "allShortestPaths"} {
			for _, pat := range patterns {
				for _, far := range farEnds {
					for _, pred := range preds {
						anchorCheck(t, eng, seed, nodes, fn, pat, far, pred)
					}
				}
			}
		}
	}
}

// anchorCheck compares, for every bound node a, the anchored query with the
// per-pair reference restricted to a. The bound node is written on the left:
// a pattern bound on the right only is not planned as a correlated search today
// (recorded on rmp #3320), so its dst-rooted tree is covered at the operator
// level (cypher/exec/shortest_path_tree_test.go).
func anchorCheck(t *testing.T, eng *cypher.Engine, seed uint64, nodes int, fn, pat, far, pred string) {
	t.Helper()
	shape := fmt.Sprintf("((a)%s(b%s))", pat, far)
	where, refWhere := "", "WHERE length(p) >= 0"
	okExpr := "true"
	if pred != "" {
		where, refWhere, okExpr = "WHERE "+pred, "WHERE ("+pred+") OR false", pred
	}
	ret := fmt.Sprintf(`RETURN a.id AS a, b.id AS b, length(p) AS len,
		[x IN nodes(p) | id(x)] AS ns, [r IN relationships(p) | id(r)] AS rs, (%s) AS ok`, okExpr)
	ref := pruneSigsByA(t, eng, fmt.Sprintf("MATCH (a:N) MATCH p = %s%s %s %s", fn, shape, refWhere, ret))
	for i := range nodes - 1 {
		q := fmt.Sprintf("MATCH (a:N {id: %d}) MATCH p = %s%s %s %s", i, fn, shape, where, ret)
		got := dropCycles(pruneSigs(t, eng, q))
		want := dropCycles(ref[fmt.Sprint(i)])
		name := fmt.Sprintf("seed=%d %s", seed, q)
		if fn == "allShortestPaths" {
			if !slices.Equal(got.paths, want.paths) {
				t.Errorf("%s:\nanchored  %v\nper-pair  %v", name, got.paths, want.paths)
			}
		} else if !slices.Equal(got.lens, want.lens) {
			// shortestPath returns one minimum path per pair, chosen differently by
			// the two searches: compare the per-pair length; ok checks validity.
			t.Errorf("%s:\nanchored  %v\nper-pair  %v", name, got.lens, want.lens)
		}
	}
}

// pruneSigsByA runs q (all bound nodes at once) and splits its signatures by
// the a column.
func pruneSigsByA(t *testing.T, eng *cypher.Engine, q string) map[string]pruneResult {
	t.Helper()
	all := pruneSigs(t, eng, q)
	out := map[string]pruneResult{}
	split := func(sigs []string, add func(r *pruneResult, s string)) {
		for _, s := range sigs {
			var a string
			for j := 0; j < len(s) && s[j] != '>'; j++ {
				a += string(s[j])
			}
			r := out[a]
			add(&r, s)
			out[a] = r
		}
	}
	split(all.lens, func(r *pruneResult, s string) { r.lens = append(r.lens, s) })
	split(all.paths, func(r *pruneResult, s string) { r.paths = append(r.paths, s) })
	return out
}

// dropCycles removes the a == b rows. Such a row is a cycle search, which the
// operator never answers from a shared tree, so it is outside this gate; and
// its two per-pair routes disagree today on an undirected multigraph (the BFS
// branch-collision search omits some 2-cycles over parallel edges that the
// exhaustive search returns; recorded on rmp #3320).
func dropCycles(r pruneResult) pruneResult {
	keep := func(sigs []string) []string {
		var out []string
		for _, s := range sigs {
			a, rest, _ := strings.Cut(s, ">")
			if b, _, _ := strings.Cut(rest, ":"); a != b {
				out = append(out, s)
			}
		}
		return out
	}
	return pruneResult{lens: keep(r.lens), paths: keep(r.paths)}
}
