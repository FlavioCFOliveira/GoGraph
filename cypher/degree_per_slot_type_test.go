package cypher

// degree_per_slot_type_test.go — the regression gate for rmp #2258: a
// relationship's TYPE is a property of the relationship INSTANCE, so every
// spelling of "how many :K edges leave a" must resolve the type PER SLOT and
// therefore return the same number.
//
// Why the pre-existing suites missed it. cypher/degree_parallel_edges_test.go
// (the #2241 gate) builds every parallel edge through Cypher CREATE, so every
// slot carries a stable per-edge handle and the type is resolved from the
// handle-keyed store; the adjacency label column is never the deciding source
// there. graph/lpg's differentials build through the Go API but never place two
// parallel edges of DIFFERENT typing on one pair. The defect lived exactly in the
// gap: a pair with several HANDLE-LESS slots, where the label column was written
// per-PAIR (first matching slot only) and read per-SLOT.
//
// Every case below carries a HAND-COMPUTED ABSOLUTE count. A differential between
// two spellings is not enough on its own: in this repository a differential has
// twice gone green over a real defect because both arms shared the broken code —
// here, for instance, the typed rewrite and the enumeration agreed on 2 for a
// pair holding one typed and one untyped edge, and both were wrong.
//
// Paged engine (rmp #3532): a relationship's type is fixed at creation, and
// SetEdgeLabel/RemoveEdgeLabel cannot retype an existing relationship. The
// cases that typed handle-less slots by naming the pair, gave one relationship
// two types, or cleared every slot's type were deleted; the pair-naming cases
// that only stood for "N parallel typed edges" now build them with
// AddEdgeLabeled.

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// perSlotFixture returns an empty directed multigraph holding three :P nodes with
// Go-API keys "a", "b", "c" and id properties 0, 1, 2. "b" also carries :Q, so a
// far-node label predicate has something to discriminate on: the (a, b) pair
// satisfies `->(:Q)` and the (a, c) pair does not.
//
// The keys are the Go API's own, which is what lets a case mix a Cypher CREATE
// (handle-carrying slot) and a Go-API AddEdge (handle-less slot) on ONE pair.
func perSlotFixture(t *testing.T) (*lpg.Graph[string, float64], *Engine) {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	for i, k := range []string{"a", "b", "c"} {
		if err := g.AddNode(k); err != nil {
			t.Fatalf("AddNode(%q): %v", k, err)
		}
		if err := g.SetNodeLabel(k, "P"); err != nil {
			t.Fatalf("SetNodeLabel(%q, P): %v", k, err)
		}
		if err := g.SetNodeProperty(k, "id", lpg.Int64Value(int64(i))); err != nil {
			t.Fatalf("SetNodeProperty(%q, id): %v", k, err)
		}
	}
	if err := g.SetNodeLabel("b", "Q"); err != nil {
		t.Fatalf("SetNodeLabel(b, Q): %v", err)
	}
	return g, NewEngine(g)
}

// createTyped issues a Cypher CREATE of one typed edge between the fixture nodes
// identified by their id properties, so the new slot carries a stable per-edge
// handle and its type is recorded against that handle.
func createTyped(t *testing.T, eng *Engine, srcID, dstID int, relType string) {
	t.Helper()
	mustRun(t, eng, fmt.Sprintf(
		"MATCH (x:P {id: %d}), (y:P {id: %d}) CREATE (x)-[:%s]->(y)", srcID, dstID, relType))
}

// perSlotCase is one shape of the (a → far) pair together with the hand-computed
// number of :K and :M relationships leaving "a".
type perSlotCase struct {
	name  string
	build func(t *testing.T, g *lpg.Graph[string, float64], eng *Engine)
	// far is the destination key of the pair under test; farQ records whether it
	// carries :Q, which fixes what the labelled spellings must return.
	far  string
	farQ bool
	// wantDeg / wantK / wantM are ABSOLUTE, hand-computed counts for node "a".
	wantDeg int
	wantK   int
	wantM   int
}

func perSlotCases() []perSlotCase {
	return []perSlotCase{
		{
			name: "two Go-API parallel K edges",
			build: func(t *testing.T, g *lpg.Graph[string, float64], _ *Engine) {
				addLabeledEdges(t, g, "a", "b", "K", 2)
			},
			far: "b", farQ: true, wantDeg: 2, wantK: 2, wantM: 0,
		},
		{
			name: "three Go-API parallel K edges",
			build: func(t *testing.T, g *lpg.Graph[string, float64], _ *Engine) {
				addLabeledEdges(t, g, "a", "b", "K", 3)
			},
			far: "b", farQ: true, wantDeg: 3, wantK: 3, wantM: 0,
		},
		{
			// AddEdgeLabeled types only its OWN slot, so the untyped sibling is not
			// a :K relationship. This is the row the pre-fix ENUMERATION got wrong
			// (it reported 2), while the typed rewrite was already right.
			name: "AddEdgeLabeled then an untyped parallel AddEdge",
			build: func(t *testing.T, g *lpg.Graph[string, float64], _ *Engine) {
				if err := g.AddEdgeLabeled("a", "b", 1, "K"); err != nil {
					t.Fatalf("AddEdgeLabeled: %v", err)
				}
				addEdges(t, g, "a", "b", 1)
			},
			far: "b", farQ: true, wantDeg: 2, wantK: 1, wantM: 0,
		},
		{
			// Different types on one pair, built per-slot: one K relationship and
			// one M relationship.
			name: "different types via AddEdgeLabeled twice",
			build: func(t *testing.T, g *lpg.Graph[string, float64], _ *Engine) {
				if err := g.AddEdgeLabeled("a", "b", 1, "K"); err != nil {
					t.Fatalf("AddEdgeLabeled(K): %v", err)
				}
				if err := g.AddEdgeLabeled("a", "b", 1, "M"); err != nil {
					t.Fatalf("AddEdgeLabeled(M): %v", err)
				}
			},
			far: "b", farQ: true, wantDeg: 2, wantK: 1, wantM: 1,
		},
		{
			// MIXED: one Cypher-created and one Go-API edge, both typed :K.
			name: "mixed Cypher and Go-API edges both typed K",
			build: func(t *testing.T, g *lpg.Graph[string, float64], eng *Engine) {
				createTyped(t, eng, 0, 1, "K")
				addLabeledEdges(t, g, "a", "b", "K", 1)
			},
			far: "b", farQ: true, wantDeg: 2, wantK: 2, wantM: 0,
		},
		{
			// MIXED, and the handle-less slot is left UNTYPED: only the
			// Cypher-created relationship is a :K.
			name: "mixed handle-carrying K and an untyped handle-less slot",
			build: func(t *testing.T, g *lpg.Graph[string, float64], eng *Engine) {
				createTyped(t, eng, 0, 1, "K")
				addEdges(t, g, "a", "b", 1)
			},
			far: "b", farQ: true, wantDeg: 2, wantK: 1, wantM: 0,
		},
		{
			// MIXED with different types: the Cypher edge is :M, the Go-API edge
			// :K.
			name: "mixed Cypher M and a Go-API K edge",
			build: func(t *testing.T, g *lpg.Graph[string, float64], eng *Engine) {
				createTyped(t, eng, 0, 1, "M")
				addLabeledEdges(t, g, "a", "b", "K", 1)
			},
			far: "b", farQ: true, wantDeg: 2, wantK: 1, wantM: 1,
		},
		{
			// Three Cypher-created parallel :K edges. The unbounded typed degree
			// used to take a column-only fast path that never consulted the handle
			// store and reported 1.
			name: "three Cypher-created parallel K edges",
			build: func(t *testing.T, _ *lpg.Graph[string, float64], eng *Engine) {
				for i := 0; i < 3; i++ {
					createTyped(t, eng, 0, 1, "K")
				}
			},
			far: "b", farQ: true, wantDeg: 3, wantK: 3, wantM: 0,
		},
		{
			// The far node does NOT carry :Q, so every labelled spelling is 0 while
			// the unlabelled ones are 2.
			name: "two parallel K edges to a far node without the label",
			build: func(t *testing.T, g *lpg.Graph[string, float64], _ *Engine) {
				addLabeledEdges(t, g, "a", "c", "K", 2)
			},
			far: "c", farQ: false, wantDeg: 2, wantK: 2, wantM: 0,
		},
		{
			// SELF-LOOP: eleven untyped slots plus one typed slot. The pre-fix
			// enumeration reported twelve :T0 relationships because it read the
			// pair's derived union once per slot.
			name: "self-loop with eleven untyped slots and one typed slot",
			build: func(t *testing.T, g *lpg.Graph[string, float64], _ *Engine) {
				addEdges(t, g, "a", "a", 11)
				if err := g.AddEdgeLabeled("a", "a", 1, "K"); err != nil {
					t.Fatalf("AddEdgeLabeled: %v", err)
				}
			},
			far: "a", farQ: false, wantDeg: 12, wantK: 1, wantM: 0,
		},
		{
			// SELF-LOOP of twelve :K relationships.
			name: "self-loop with twelve K edges",
			build: func(t *testing.T, g *lpg.Graph[string, float64], _ *Engine) {
				addLabeledEdges(t, g, "a", "a", "K", 12)
			},
			far: "a", farQ: false, wantDeg: 12, wantK: 12, wantM: 0,
		},
	}
}

// addLabeledEdges appends n parallel edges of type relType from src to dst
// through the Go API.
func addLabeledEdges(t *testing.T, g *lpg.Graph[string, float64], src, dst, relType string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if err := g.AddEdgeLabeled(src, dst, 1, relType); err != nil {
			t.Fatalf("AddEdgeLabeled(%s, %s, %s): %v", src, dst, relType, err)
		}
	}
}

// addEdges appends n untyped parallel edges from src to dst through the Go API,
// so each lands on its own handle-less adjacency slot.
func addEdges(t *testing.T, g *lpg.Graph[string, float64], src, dst string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if err := g.AddEdge(src, dst, 1); err != nil {
			t.Fatalf("AddEdge(%q, %q): %v", src, dst, err)
		}
	}
}

// TestPerSlotRelType_EngineSpellingsAgreeWithAbsoluteOracle is acceptance criteria
// 1 and 2 of rmp #2258: every Cypher spelling of the typed count — the degree
// rewrite, the labelled-far-node rewrite, the relationship-variable enumeration,
// the pattern comprehension, the bare MATCH, and EXISTS — returns the
// hand-computed absolute number.
func TestPerSlotRelType_EngineSpellingsAgreeWithAbsoluteOracle(t *testing.T) {
	t.Parallel()
	for _, tc := range perSlotCases() {
		t.Run(tc.name, func(t *testing.T) {
			g, eng := perSlotFixture(t)
			tc.build(t, g, eng)

			// The untyped degree counts slots and was never in question; asserting
			// it pins the fixture, so a wrong typed count cannot be blamed on a
			// fixture that did not build what the case claims.
			if got := degreeRun(t, eng, "MATCH (a:P {id: 0}) RETURN COUNT { (a)-->() }"); got[0] != enc(tc.wantDeg) {
				t.Fatalf("fixture not as claimed: COUNT { (a)-->() } = %v, want %s", got, enc(tc.wantDeg))
			}

			for _, ty := range []struct {
				relType string
				want    int
			}{{"K", tc.wantK}, {"M", tc.wantM}} {
				// Unlabelled far node: every spelling must return want.
				for _, q := range []string{
					// The typed degree rewrite.
					"MATCH (a:P {id: 0}) RETURN COUNT { (a)-[:%s]->() }",
					// The enumerating oracle: binding a relationship variable
					// forbids any degree shortcut.
					"MATCH (a:P {id: 0}) RETURN COUNT { (a)-[r:%s]->(x) }",
					// The pattern comprehension, which enumerates through a
					// different operator chain.
					"MATCH (a:P {id: 0}) RETURN size([ (a)-[:%s]->(x) | 1 ])",
					// The plain MATCH, which goes through the edge-type filter.
					"MATCH (a:P {id: 0})-[r:%s]->() RETURN count(r)",
				} {
					query := fmt.Sprintf(q, ty.relType)
					if got := degreeRun(t, eng, query); got[0] != enc(ty.want) {
						t.Errorf("%s = %v, want %s", query, got, enc(ty.want))
					}
				}

				// Labelled far node: want when the far node carries :Q, else 0.
				wantQ := 0
				if tc.farQ {
					wantQ = ty.want
				}
				for _, q := range []string{
					"MATCH (a:P {id: 0}) RETURN COUNT { (a)-[:%s]->(:Q) }",
					"MATCH (a:P {id: 0}) RETURN COUNT { (a)-[r:%s]->(x:Q) }",
					"MATCH (a:P {id: 0}) RETURN size([ (a)-[:%s]->(x:Q) | 1 ])",
				} {
					query := fmt.Sprintf(q, ty.relType)
					if got := degreeRun(t, eng, query); got[0] != enc(wantQ) {
						t.Errorf("%s = %v, want %s", query, got, enc(wantQ))
					}
				}

				// EXISTS must agree with the count being non-zero, in both the
				// unlabelled and the labelled spelling.
				for _, e := range []struct {
					query string
					want  bool
				}{
					{fmt.Sprintf("MATCH (a:P {id: 0}) RETURN EXISTS { (a)-[:%s]->() }", ty.relType), ty.want > 0},
					{fmt.Sprintf("MATCH (a:P {id: 0}) RETURN EXISTS { (a)-[:%s]->(:Q) }", ty.relType), wantQ > 0},
				} {
					if got := degreeRun(t, eng, e.query); got[0] != fmt.Sprintf("%t\x1f", e.want) {
						t.Errorf("%s = %v, want %t", e.query, got, e.want)
					}
				}
			}
		})
	}
}

// TestPerSlotRelType_PairLabelUnionAgrees pins the per-pair label answer behind
// the per-slot counts: a pair's DERIVED type set is the union over its slots, so
// HasEdgeLabel reports a type exactly when some slot carries it. Making the
// storage per-slot must not change that. The per-type degree counts themselves
// are pinned through the engine by
// TestPerSlotRelType_EngineSpellingsAgreeWithAbsoluteOracle; the old engine's
// OutDegree/OutDegreeByType(Bounded) walkers this test also covered were
// deleted with that engine (D645).
func TestPerSlotRelType_PairLabelUnionAgrees(t *testing.T) {
	t.Parallel()
	for _, tc := range perSlotCases() {
		t.Run(tc.name, func(t *testing.T) {
			g, eng := perSlotFixture(t)
			tc.build(t, g, eng)

			deg := 0
			for range lpgtest.Project(t, g).Neighbours("a") {
				deg++
			}
			if deg != tc.wantDeg {
				t.Fatalf("fixture not as claimed: out-degree(a) = %d, want %d", deg, tc.wantDeg)
			}
			for _, ty := range []struct {
				relType string
				want    int
			}{{"K", tc.wantK}, {"M", tc.wantM}} {
				if got := g.HasEdgeLabel("a", tc.far, ty.relType); got != (ty.want > 0) {
					t.Errorf("HasEdgeLabel(a, %s, %s) = %v, want %v",
						tc.far, ty.relType, got, ty.want > 0)
				}
			}
		})
	}
}

func enc(n int) string { return fmt.Sprintf("%d\x1f", n) }
