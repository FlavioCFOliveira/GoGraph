package cypher

// anchor_swap_anonymous_head_test.go — rmp #2604: the anchor swap recovered for a
// pattern whose HEAD is anonymous. The collector mints the name the mirror binds
// the head under (`__anon_N`, free of the plan's namespace), so the mirror can
// re-check the head's label as the translator's own plan for the mirror pattern
// does.
//
// Layer: short. Engines and graphs are local, so the suite is goleak-clean.

import (
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// normaliseAnon replaces a synthetic `__anon_N` name by `__anon_#`, so two plans
// that differ only in the index of one synthetic name compare equal.
func normaliseAnon(name string) string {
	if strings.HasPrefix(name, "__anon_") {
		return "__anon_#"
	}
	return name
}

// TestReverseSingleEdge_Structural_AnonymousHead replaces the byte-identity claim
// for an anonymous head with the stated alternative: the mirror equals the plan
// the translator emits for the mirror pattern up to the index of the one
// synthetic name, in both directions.
func TestReverseSingleEdge_Structural_AnonymousHead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, written, mirror string }{
		{"IncomingToOutgoing", "MATCH (:A)<-[r:R]-(b:B) RETURN b, r", "MATCH (b:B)-[r:R]->(:A) RETURN b, r"},
		{"OutgoingToIncoming", "MATCH (:A)-[r:R]->(b:B) RETURN b, r", "MATCH (b:B)<-[r:R]-(:A) RETURN b, r"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sites := collectAnchorSwapCandidates(translateForTest(t, tc.written))
			if len(sites) != 1 {
				t.Fatalf("collector kept %d site(s), want 1", len(sites))
			}
			src := sites[0]
			if src.fromVar != "" || !strings.HasPrefix(src.mirrorFrom, "__anon_") {
				t.Fatalf("site fromVar=%q mirrorFrom=%q, want an anonymous head with a minted __anon_N", src.fromVar, src.mirrorFrom)
			}
			mirror := mirrorAnchorSite(&src)
			if sel, isSel := mirror.(*ir.Selection); !isSel || sel.Predicate != sel.PredicateExpr.String() {
				t.Fatalf("mirror Selection text %q does not render its predicate %q", sel.Predicate, sel.PredicateExpr.String())
			}
			got, ok := firstAnchorSite(t, mirror)
			if !ok {
				t.Fatal("mirror plan has no matchable single-edge site")
			}
			want, ok := firstAnchorSite(t, translateForTest(t, tc.mirror))
			if !ok {
				t.Fatal("the translator's mirror pattern has no matchable single-edge site")
			}
			fp := func(s *anchorSite) string {
				return fmt.Sprintf("from=%s:%s|to=%s:%s|rel=%s:%s|dir=%s|path=%q|sib=%d",
					normaliseAnon(s.fromVar), s.fromLabel, normaliseAnon(s.toVar), s.toLabel,
					s.exp.RelVar, s.relType, dirName(s.exp.Direction), s.exp.PathVar, len(s.exp.SiblingRelVars))
			}
			if fp(&got) != fp(&want) {
				t.Fatalf("mirror != translator's mirror pattern (up to the synthetic index):\n  mirror = %s\n  want   = %s", fp(&got), fp(&want))
			}
			if got.toVar != src.mirrorFrom {
				t.Fatalf("mirror binds the head under %q, want the minted %q", got.toVar, src.mirrorFrom)
			}
		})
	}
}

// TestAnchorSwap_MintedNameAvoidsTheNamespace pins that the minted name never
// collides with a name the query uses — here a user variable spelled exactly like
// the first synthetic name, and a second anonymous head in the same plan.
func TestAnchorSwap_MintedNameAvoidsTheNamespace(t *testing.T) {
	t.Parallel()
	plan := translateForTest(t,
		"MATCH (:A)-[r:R]->(b:B) MATCH (:A)-[s:R]->(c:B) WITH b, c, 1 AS `__anon_0` RETURN b, c, `__anon_0`")
	sites := collectAnchorSwapCandidates(plan)
	ns := planNamespace(plan)
	seen := map[string]bool{}
	for _, s := range sites {
		if s.fromVar != "" {
			continue
		}
		if s.mirrorFrom == "" || s.mirrorFrom == "__anon_0" || seen[s.mirrorFrom] {
			t.Fatalf("minted %q: empty, colliding with a user variable, or reused (%v)", s.mirrorFrom, seen)
		}
		if _, taken := ns[s.mirrorFrom]; taken {
			t.Fatalf("minted %q is already a name in the plan", s.mirrorFrom)
		}
		seen[s.mirrorFrom] = true
	}
	if len(seen) == 0 {
		t.Fatal("no anonymous-head site was collected, so the test exercised nothing")
	}
}

// randomHubGraph seeds a skewed graph the swap engages on: a few :Hub nodes with
// many :Other neighbours over R, and :Leaf nodes of which a random few touch a
// hub, in both directions, with parallel edges, extra labels and a T type.
func randomHubGraph(t *testing.T, seed uint64) (stmts []string) {
	t.Helper()
	r := rand.New(rand.NewPCG(seed, seed^0x2604)) //nolint:gosec // a reproducible fixture, not a secret
	hubs := 1 + r.IntN(3)
	stmts = append(stmts,
		fmt.Sprintf("UNWIND range(1,%d) AS h CREATE (:Hub {h:h})", hubs),
		fmt.Sprintf("MATCH (h:Hub) UNWIND range(1,%d) AS i CREATE (:Other {i:i})-[:R]->(h), (h)-[:R]->(:Other {i:-i})", 200+r.IntN(400)),
		fmt.Sprintf("UNWIND range(1,%d) AS i CREATE (:Leaf {i:i})", 30+r.IntN(30)))
	for range 3 + r.IntN(6) {
		dir := []string{"(l)-[:R]->(h)", "(h)-[:R]->(l)", "(l)-[:T]->(h)"}[r.IntN(3)]
		stmts = append(stmts, fmt.Sprintf("MATCH (h:Hub {h:%d}), (l:Leaf {i:%d}) CREATE %s",
			1+r.IntN(hubs), 1+r.IntN(30), dir))
	}
	stmts = append(stmts, fmt.Sprintf("MATCH (l:Leaf {i:%d}) SET l:Hub", 1+r.IntN(30)))
	return stmts
}

// TestAnchorSwap_Differential_AnonymousHeadRandomGraphs is the #2604 differential
// gate: for anonymous-head shapes over randomised skewed graphs, the swap-enabled
// engine returns the same multiset as the written order, and the swap fires.
func TestAnchorSwap_Differential_AnonymousHeadRandomGraphs(t *testing.T) {
	t.Parallel()
	if !InOwnProcess(t) {
		return
	}
	queries := []string{
		"MATCH (:Hub)<-[:R]-(b:Leaf) RETURN b.i AS bi",
		"MATCH (:Hub)-[:R]->(b:Leaf) RETURN b.i AS bi",
		"MATCH (:Hub)<-[:R]-(b:Leaf) RETURN count(*) AS n",
		"MATCH (:Hub)-[:R]->(:Leaf) RETURN count(*) AS n",
		"MATCH (:Hub)<-[r:R]-(:Leaf) RETURN count(r) AS n",
		"MATCH (:Hub)-[r:R]->(b:Leaf) WHERE b.i > 5 RETURN b.i AS bi, type(r) AS t",
		"MATCH (:Hub)<-[:R]-(b:Leaf) WITH b RETURN b.i AS bi, labels(b) AS l",
		"MATCH (:Hub)-[:R]->(b:Leaf) RETURN b.i AS bi, COUNT { MATCH (b)-[:R]-(x) } AS c",
	}
	fired := 0
	for seed := range uint64(5) {
		g := buildAnchorGraph(t, randomHubGraph(t, seed+1)...)
		on := swapEngine(t, g)
		off := NewEngineWithOptions(g, EngineOptions{DisableAnchorSwap: true})
		for _, q := range queries {
			t.Run(fmt.Sprintf("seed%d/%s", seed, q), func(t *testing.T) {
				before := anchorSwapBuildCount.Load()
				gotOn := drainRows(t, on, q)
				if anchorSwapBuildCount.Load() > before {
					fired++
				}
				gotOff := drainRows(t, off, q)
				sort.Strings(gotOn)
				sort.Strings(gotOff)
				if strings.Join(gotOn, "\n") != strings.Join(gotOff, "\n") {
					t.Fatalf("swap and written order disagree for %q\n  swap    = %v\n  written = %v", q, gotOn, gotOff)
				}
			})
		}
	}
	// Non-vacuity: a differential the swap never reaches compares the written order
	// with itself.
	if fired < len(queries) {
		t.Fatalf("the anchor swap fired on only %d of %d runs; the fixture no longer exercises it", fired, 5*len(queries))
	}
}
