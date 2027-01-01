package catalogue

// catalogue_rigg.go — the referential-integrity and graph-shape rows (§1.8) and
// the frontier proposals FP01-FP03 (§5) of the deterministic MVCC scenario
// catalogue (rmp #2933, stage C2).
//
// # The referential-integrity invariant
//
// Catalogue §9 point 3: an edge to a dead node is never committed in any
// permutation. Every RI and GG row ends with the [world.dangling] probe, which
// walks every interned node at a fresh snapshot and counts the arcs whose source
// or destination is not alive there, and every RI and GG scenario carries the
// [noDanglingEdge] property, which fails the run on any such arc. The probe reads
// the adjacency through the lpg API rather than through Cypher on purpose: a
// Cypher pattern binds only live nodes, so a dangling arc would vanish from a
// MATCH instead of showing in it.
//
// # Drivers
//
// The rows whose shape exists in the lpg API — edge create, node removal with
// its incident arcs, edge property writes and edge removal by handle, label add
// and removal — also run through lpg.Graph. GG01 (variable-length traversal),
// GG03 (degree and count-store reads) and GG05 (delete everything) are Cypher
// only: the lpg API has no traversal operator, no relationship count store and no
// bulk delete, so an lpg arm would test a re-implementation in this file instead
// of the engine.
//
// # The commit hold (FP01-FP03, SE02, SE03 fsync arm, SE04)
//
// Those rows test durable-not-visible on the paged engine (D591); they live in
// catalogue_dnv.go.

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/isolationtest"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// ---------------------------------------------------------------------------
// The dangling-edge probe and property.

// danglingStep is the name of the final probe every RI and GG row runs.
const danglingStep = "dangling"

// dangling reports, at a fresh snapshot, the live arcs and the arcs that touch a
// node not alive at that snapshot: an out-arc of a dead source, an out-arc into a
// dead destination, or an in-neighbour entry of a dead node.
func (w *world) dangling(name string) isolationtest.Step {
	return isolationtest.Step{Name: name, Label: "<lpg: arcs touching a dead node, at a fresh snapshot>",
		Probe: func(context.Context) ([]string, [][]string, error) {
			arcs, dead, err := countDangling(w.g)
			if err != nil {
				return nil, nil, err
			}
			return []string{"live_arcs", "dangling"}, [][]string{{strconv.Itoa(arcs), strconv.Itoa(dead)}}, nil
		}}
}

// noDanglingEdge is the RI invariant as a property: the dangling probe must count
// zero in every permutation.
func noDanglingEdge() isolationtest.Observer {
	return func(o isolationtest.Observation) error {
		if o.Step != danglingStep {
			return nil
		}
		if o.Err != nil {
			return fmt.Errorf("dangling-edge probe failed: %w", o.Err)
		}
		if len(o.Rows) != 1 || len(o.Rows[0]) != 2 || o.Rows[0][1] != "0" {
			return fmt.Errorf("an edge to or from a dead node was committed: %v", o.Rows)
		}
		return nil
	}
}

// allOf runs every property on every observation and reports the first failure.
func allOf(checks ...func() isolationtest.Observer) func() isolationtest.Observer {
	return func() isolationtest.Observer {
		obs := make([]isolationtest.Observer, len(checks))
		for i, c := range checks {
			obs[i] = c()
		}
		return func(o isolationtest.Observation) error {
			for _, ob := range obs {
				if err := ob(o); err != nil {
					return err
				}
			}
			return nil
		}
	}
}

// sameRows asserts, per permutation, that each pair of steps returned identical
// rows: a pinned reader repeating a read must see the same answer.
func sameRows(pairs ...[2]string) func() isolationtest.Observer {
	return func() isolationtest.Observer {
		first := map[string]string{}
		return func(o isolationtest.Observation) error {
			got := fmt.Sprint(o.Rows)
			for _, p := range pairs {
				if o.Step != p[0] && o.Step != p[1] {
					continue
				}
				if o.Err != nil {
					return fmt.Errorf("repeated read %s failed: %w", o.Step, o.Err)
				}
				switch o.Step {
				case p[0]:
					first[o.Permutation+"/"+p[0]] = got
				case p[1]:
					if want := first[o.Permutation+"/"+p[0]]; got != want {
						return fmt.Errorf("%s returned %s, %s returned %s at the same snapshot", p[0], want, p[1], got)
					}
				}
			}
			return nil
		}
	}
}

// riFinal is the final block every RI and GG row ends with: the surviving nodes,
// the surviving edges and the dangling-edge probe.
func riFinal(w *world) []isolationtest.Step {
	return steps(
		q("final", "MATCH (n) RETURN n.name AS name ORDER BY name"),
		q("edges", "MATCH (x)-[r]->(y) RETURN x.name AS src, r.id AS id, y.name AS dst ORDER BY src, id, dst"),
		w.dangling(danglingStep))
}

// ---------------------------------------------------------------------------
// lpg driver additions for edges.

// refused is the error of a write the lpg API reported as not admitted: the
// conflict the transaction recorded on itself.
func refused(wv lpg.WriteView[string, float64], what string) error {
	if err := wv.Tx().Err(); err != nil {
		return err
	}
	return errors.New(what + " was not admitted")
}

// addEdge appends src→dst.
func (s *lpgSession) addEdge(name, src, dst string) isolationtest.Step {
	return isolationtest.Step{Name: name, Label: fmt.Sprintf("lpg: AddEdge(%s, %s)", src, dst),
		Hook: func(ctx context.Context) error {
			return s.write(ctx, func(wv lpg.WriteView[string, float64]) error { return wv.AddEdge(src, dst, 1) })
		}}
}

// detachDelete removes key with every arc incident to it, the lpg spelling of
// Cypher's DETACH DELETE: each in-arc, every out-arc, then the node.
func (s *lpgSession) detachDelete(name, key string) isolationtest.Step {
	return isolationtest.Step{Name: name, Label: "lpg: detach-delete " + key + " (RemoveEdge of each in-arc, RemoveAllEdgesFrom, RemoveNode)",
		Hook: func(ctx context.Context) error {
			return s.write(ctx, func(wv lpg.WriteView[string, float64]) error { return detachDelete(wv, key) })
		}}
}

// RemoveEdge reports false only for a refusal; RemoveAllEdgesFrom also reports
// false when there was nothing to remove, so its false is a refusal only when the
// transaction recorded a conflict.
func detachDelete(wv lpg.WriteView[string, float64], key string) error {
	for _, x := range wv.Read().InNeighbours(key) {
		if !wv.RemoveEdge(x, key) {
			return refused(wv, "RemoveEdge("+x+", "+key+")")
		}
	}
	if !wv.RemoveAllEdgesFrom(key) {
		if err := wv.Tx().Err(); err != nil {
			return err
		}
	}
	if _, err := wv.RemoveNode(key); err != nil {
		return err
	}
	return nil
}

// deleteIfNoIncoming is RI04's application check through the lpg API: delete key
// only when its transaction's view shows no arc into it.
func (s *lpgSession) deleteIfNoIncoming(name, key string) isolationtest.Step {
	return isolationtest.Step{Name: name, Label: "lpg: if InNeighbours(" + key + ") is empty, detach-delete " + key,
		Probe: func(ctx context.Context) ([]string, [][]string, error) {
			deleted := 0
			err := s.write(ctx, func(wv lpg.WriteView[string, float64]) error {
				if len(wv.Read().InNeighbours(key)) != 0 {
					return nil
				}
				deleted = 1
				return detachDelete(wv, key)
			})
			if err != nil {
				return nil, nil, err
			}
			return []string{"deleted"}, [][]string{{strconv.Itoa(deleted)}}, nil
		}}
}

// setEdgePropByHandle writes prop on one edge instance, named in h.
func (s *lpgSession) setEdgePropByHandle(name string, e lpgEdge, h map[string]uint64, prop string, v int64) isolationtest.Step {
	return isolationtest.Step{Name: name, Label: fmt.Sprintf("lpg: SetEdgePropertyByHandle(%s, %s, <id %d>, %s, %d)", e.src, e.dst, e.id, prop, v),
		Hook: func(ctx context.Context) error {
			return s.write(ctx, func(wv lpg.WriteView[string, float64]) error {
				return wv.SetEdgePropertyByHandle(e.src, e.dst, h[e.name], prop, lpg.Int64Value(v))
			})
		}}
}

// removeEdgeByHandle removes one edge instance, named in h — its adjacency slot
// and its per-handle records — and reports whether a slot was removed.
// RemoveEdgeByHandle reports false both for a refusal and for no matching slot;
// only the first records a conflict on the transaction.
func (s *lpgSession) removeEdgeByHandle(name string, e lpgEdge, h map[string]uint64) isolationtest.Step {
	return isolationtest.Step{Name: name, Label: fmt.Sprintf("lpg: RemoveEdgeByHandle(%s, %s, <id %d>)", e.src, e.dst, e.id),
		Probe: func(ctx context.Context) ([]string, [][]string, error) {
			removed := false
			err := s.write(ctx, func(wv lpg.WriteView[string, float64]) error {
				removed = wv.RemoveEdgeByHandle(e.src, e.dst, h[e.name])
				if !removed {
					return wv.Tx().Err()
				}
				return nil
			})
			if err != nil {
				return nil, nil, err
			}
			return []string{"removed"}, [][]string{{strconv.FormatBool(removed)}}, nil
		}}
}

// setLabel adds a node label.
func (s *lpgSession) setLabel(name, key, lbl string) isolationtest.Step {
	return isolationtest.Step{Name: name, Label: fmt.Sprintf("lpg: SetNodeLabel(%s, %s)", key, lbl),
		Hook: func(ctx context.Context) error {
			return s.write(ctx, func(wv lpg.WriteView[string, float64]) error { return wv.SetNodeLabel(key, lbl) })
		}}
}

// labelled counts the nodes carrying lbl at the session's read snapshot,
// through a node scan of the paged store's kernel.
func (s *lpgSession) labelled(name, lbl string) isolationtest.Step {
	return isolationtest.Step{Name: name, Label: "lpg: live nodes labelled " + lbl + " at the pinned snapshot",
		Probe: func(ctx context.Context) ([]string, [][]string, error) {
			if s.snap == nil {
				return nil, nil, errors.New("lpg session holds no read snapshot")
			}
			pg, err := s.w.paged()
			if err != nil {
				return nil, nil, err
			}
			n := 0
			tok, ok, err := pg.Tokens().Lookup(ctx, record.TokenLabel, lbl)
			if err != nil {
				return nil, nil, err
			}
			if ok {
				nc := pg.Kernel().NodeCursor()
				defer nc.Close()
				nc.Scan(ctx, mvcc.Snapshot{StartTS: s.snap.StartTS()}, 0, 0)
				for nc.Next() {
					has, herr := nc.HasLabel(tok)
					if herr != nil {
						return nil, nil, herr
					}
					if has {
						n++
					}
				}
				if err := nc.Err(); err != nil {
					return nil, nil, err
				}
			}
			return []string{"labelled"}, [][]string{{strconv.Itoa(n)}}, nil
		}}
}

// lpgEdge is one edge an lpg-driver graph fixture creates: src→dst, typed R and
// carrying property id, its handle recorded under name.
type lpgEdge struct {
	name     string
	src, dst string
	id       int64
}

// lpgGraphFixture builds :N nodes named by key and the edges given, as one
// storage transaction of the paged store, and records every edge's handle (its
// relationship id) in h. Each edge is created with its type R in one write:
// the store fixes a relationship's type when it is created
// (lpg.ErrRelTypeImmutable). It runs once per permutation, so h always names
// the handles of the graph in force.
func (w *world) lpgGraphFixture(h map[string]uint64, nodes []string, edges ...lpgEdge) isolationtest.Step {
	return isolationtest.Step{Name: "mk", Label: "<lpg fixture: nodes and typed edges>", Hook: func(ctx context.Context) error {
		pg, err := w.paged()
		if err != nil {
			return err
		}
		return pg.WriteImplicit(ctx, func(bw lpg.BackendWriter[string, float64]) error {
			ids := make(map[string]graph.NodeID, len(nodes))
			for _, n := range nodes {
				id, err := bw.MergeNode(ctx, n)
				if err != nil {
					return err
				}
				ids[n] = id
				if err := bw.AddLabel(ctx, id, "N"); err != nil {
					return err
				}
				if err := bw.SetNodeProperty(ctx, id, "name", lpg.StringValue(n)); err != nil {
					return err
				}
			}
			for _, e := range edges {
				hd, err := bw.CreateRel(ctx, ids[e.src], ids[e.dst], 1, "R",
					[]lpg.BackendProp{{Key: "id", Value: lpg.Int64Value(e.id)}})
				if err != nil {
					return err
				}
				h[e.name] = hd
			}
			return nil
		})
	}}
}

// ---------------------------------------------------------------------------
// §1.8 Referential integrity.

// riDoc closes every RI and GG Doc: the invariant the dangling probe asserts.
const riDoc = "\nThe final dangling probe must count 0 in every permutation: an edge to a dead node\n" +
	"is never committed (catalogue §9 point 3)."

// twoTx is the session shape of the two-transaction RI rows: each session BEGINs
// in its setup, so both snapshots predate every step, runs its steps and commits.
func twoTx(s1, s2 []isolationtest.Step) []*isolationtest.Session {
	return []*isolationtest.Session{
		{Name: "s1", Setup: steps(begin("s1b")), Steps: append(s1, commit("s1c"))},
		{Name: "s2", Setup: steps(begin("s2b")), Steps: append(s2, commit("s2c"))},
	}
}

// twoLPGTx is twoTx through two lpg sessions.
func twoLPGTx(a, b *lpgSession, s1, s2 []isolationtest.Step) []*isolationtest.Session {
	return []*isolationtest.Session{
		{Name: "s1", Setup: steps(a.begin("s1b")), Steps: append(s1, a.commit("s1c"))},
		{Name: "s2", Setup: steps(b.begin("s2b")), Steps: append(s2, b.commit("s2c"))},
	}
}

const (
	abSetup      = "CREATE (:N {name:'a'}), (:N {name:'b'})"
	createAB     = "MATCH (a:N {name:'a'}), (b:N {name:'b'}) CREATE (a)-[:R {id:1}]->(b) RETURN count(*) AS created"
	createBA     = "MATCH (a:N {name:'a'}), (b:N {name:'b'}) CREATE (b)-[:R {id:1}]->(a) RETURN count(*) AS created"
	detachDelB   = "MATCH (b:N {name:'b'}) DETACH DELETE b RETURN count(*) AS deleted"
	ri01Doc      = "RI01. s1 DETACH DELETEs b; s2, whose snapshot predates s1's commit, creates a->b.\n"
	ri01DocTrail = "In every order one of the two is refused: an edge create checks its destination's\n" +
		"existence and adjacency (rmp #2444), and a node removal claims the node's adjacency, so\n" +
		"an append committed after the remover's snapshot refuses the removal."
)

func ri01Cypher(w *world) *isolationtest.Spec {
	return &isolationtest.Spec{
		Name:     "ri01-edge-create-vs-endpoint-delete",
		Doc:      ri01Doc + ri01DocTrail + riDoc,
		Setup:    steps(q("mk", abSetup)),
		Sessions: twoTx(steps(q("s1d", detachDelB)), steps(q("s2e", createAB))),
		Final:    riFinal(w),
	}
}

func ri01LPG(w *world) *isolationtest.Spec {
	a, b := w.lpgSession(), w.lpgSession()
	return &isolationtest.Spec{
		Name:     "ri01-edge-create-vs-endpoint-delete-lpg",
		Doc:      ri01Doc + "Through the lpg API: detach-delete b; AddEdge(a, b).\n" + ri01DocTrail + riDoc,
		Setup:    steps(w.lpgGraphFixture(map[string]uint64{}, []string{"a", "b"})),
		Sessions: twoLPGTx(a, b, steps(a.detachDelete("s1d", "b")), steps(b.addEdge("s2e", "a", "b"))),
		Final:    riFinal(w),
	}
}

const ri02Doc = "RI02. Both transactions open before either writes: s1 DETACH DELETEs b, s2 creates\n" +
	"an edge %s b. Whichever writes second is refused while the first is open and after\n" +
	"it commits; no permutation leaves an edge to a dead node."

func ri02Cypher(name, dir, create string) func(*world) *isolationtest.Spec {
	return func(w *world) *isolationtest.Spec {
		return &isolationtest.Spec{
			Name:     name,
			Doc:      fmt.Sprintf(ri02Doc, dir) + riDoc,
			Setup:    steps(q("mk", abSetup)),
			Sessions: twoTx(steps(q("s1d", detachDelB)), steps(q("s2e", create))),
			Final:    riFinal(w),
		}
	}
}

func ri02LPG(name, dir, src, dst string) func(*world) *isolationtest.Spec {
	return func(w *world) *isolationtest.Spec {
		a, b := w.lpgSession(), w.lpgSession()
		return &isolationtest.Spec{
			Name:     name,
			Doc:      fmt.Sprintf(ri02Doc, dir) + "\nThrough the lpg API." + riDoc,
			Setup:    steps(w.lpgGraphFixture(map[string]uint64{}, []string{"a", "b"})),
			Sessions: twoLPGTx(a, b, steps(a.detachDelete("s1d", "b")), steps(b.addEdge("s2e", src, dst))),
			Final:    riFinal(w),
		}
	}
}

var (
	ri02IntoCypher  = ri02Cypher("ri02-edge-into-deleted-node", "into", createAB)
	ri02OutOfCypher = ri02Cypher("ri02-edge-out-of-deleted-node", "out of", createBA)
	ri02IntoLPG     = ri02LPG("ri02-edge-into-deleted-node-lpg", "into", "a", "b")
	ri02OutOfLPG    = ri02LPG("ri02-edge-out-of-deleted-node-lpg", "out of", "b", "a")
)

// ri03Doc is the G8 row's Doc.
const ri03Doc = "RI03 (G8). Two transactions each create one edge sharing an endpoint with the\n" +
	"other's: %s. The adjacency conflict rule (graph/lpg/mvcc_adjversion.go, rmp #2445)\n" +
	"claims BOTH endpoints of an append, so the second appender is refused while the first\n" +
	"is open and after it commits. If appends commuted, as an older comment stated, both\n" +
	"would commit in every order."

func ri03Cypher(name, arm, setup, e1, e2 string) func(*world) *isolationtest.Spec {
	return func(w *world) *isolationtest.Spec {
		return &isolationtest.Spec{
			Name:     name,
			Doc:      fmt.Sprintf(ri03Doc, arm) + riDoc,
			Setup:    steps(q("mk", setup)),
			Sessions: twoTx(steps(q("s1e", e1)), steps(q("s2e", e2))),
			Final:    riFinal(w),
		}
	}
}

func ri03LPG(name, arm string, nodes []string, e1, e2 [2]string) func(*world) *isolationtest.Spec {
	return func(w *world) *isolationtest.Spec {
		a, b := w.lpgSession(), w.lpgSession()
		return &isolationtest.Spec{
			Name:  name,
			Doc:   fmt.Sprintf(ri03Doc, arm) + "\nThrough the lpg API: AddEdge in each transaction." + riDoc,
			Setup: steps(w.lpgGraphFixture(map[string]uint64{}, nodes)),
			Sessions: twoLPGTx(a, b, steps(a.addEdge("s1e", e1[0], e1[1])),
				steps(b.addEdge("s2e", e2[0], e2[1]))),
			Final: riFinal(w),
		}
	}
}

const (
	hubSetup = "CREATE (:N {name:'x1'}), (:N {name:'x2'}), (:N {name:'hub'})"
	srcSetup = "CREATE (:N {name:'x'}), (:N {name:'t1'}), (:N {name:'t2'})"
)

var (
	ri03SameTarget = ri03Cypher("ri03-hub-same-target", "x1->hub and x2->hub (same target)", hubSetup,
		"MATCH (x:N {name:'x1'}), (h:N {name:'hub'}) CREATE (x)-[:R {id:1}]->(h) RETURN count(*) AS created",
		"MATCH (x:N {name:'x2'}), (h:N {name:'hub'}) CREATE (x)-[:R {id:2}]->(h) RETURN count(*) AS created")
	ri03SameSource = ri03Cypher("ri03-hub-same-source", "x->t1 and x->t2 (same source)", srcSetup,
		"MATCH (x:N {name:'x'}), (t:N {name:'t1'}) CREATE (x)-[:R {id:1}]->(t) RETURN count(*) AS created",
		"MATCH (x:N {name:'x'}), (t:N {name:'t2'}) CREATE (x)-[:R {id:2}]->(t) RETURN count(*) AS created")
	ri03SameTargetLPG = ri03LPG("ri03-hub-same-target-lpg", "x1->hub and x2->hub (same target)",
		[]string{"x1", "x2", "hub"}, [2]string{"x1", "hub"}, [2]string{"x2", "hub"})
	ri03SameSourceLPG = ri03LPG("ri03-hub-same-source-lpg", "x->t1 and x->t2 (same source)",
		[]string{"x", "t1", "t2"}, [2]string{"x", "t1"}, [2]string{"x", "t2"})
)

const ri04Doc = "RI04. An application-level RI check: s1 deletes b only if no edge points into it\n" +
	"(MATCH (b) WHERE NOT ()-->(b) DELETE b); s2 creates a->b. At s1's snapshot b has no\n" +
	"incoming edge, so the check passes; the native edge RI must still refuse one of the\n" +
	"two. PostgreSQL without a foreign key permits the orphan."

func ri04Cypher(w *world) *isolationtest.Spec {
	return &isolationtest.Spec{
		Name:  "ri04-application-check-vs-edge-insert",
		Doc:   ri04Doc + riDoc,
		Setup: steps(q("mk", abSetup)),
		Sessions: twoTx(
			steps(q("s1d", "MATCH (b:N {name:'b'}) WHERE NOT ()-->(b) DELETE b RETURN count(*) AS deleted")),
			steps(q("s2e", createAB))),
		Final: riFinal(w),
	}
}

func ri04LPG(w *world) *isolationtest.Spec {
	a, b := w.lpgSession(), w.lpgSession()
	return &isolationtest.Spec{
		Name:     "ri04-application-check-vs-edge-insert-lpg",
		Doc:      ri04Doc + "\nThrough the lpg API: the check reads InNeighbours in the transaction's view." + riDoc,
		Setup:    steps(w.lpgGraphFixture(map[string]uint64{}, []string{"a", "b"})),
		Sessions: twoLPGTx(a, b, steps(a.deleteIfNoIncoming("s1d", "b")), steps(b.addEdge("s2e", "a", "b"))),
		Final:    riFinal(w),
	}
}

const ri05Doc = "RI05. The foreign-key deadlock shape: s1 and s2 each create an edge to parent p,\n" +
	"then SET p.n. No step waits (F7): the second writer to p is refused at once, at the\n" +
	"edge create or at the SET, and p.n holds the committed writer's value."

const ri05Setup = "CREATE (:N {name:'p', n:0}), (:N {name:'c1'}), (:N {name:'c2'})"

func ri05Cypher(w *world) *isolationtest.Spec {
	child := func(name, c string, id int) isolationtest.Step {
		return q(name, fmt.Sprintf("MATCH (c:N {name:'%s'}), (p:N {name:'p'}) CREATE (c)-[:R {id:%d}]->(p) RETURN count(*) AS created", c, id))
	}
	set := func(name string, v int) isolationtest.Step {
		return q(name, fmt.Sprintf("MATCH (p:N {name:'p'}) SET p.n = %d RETURN p.n AS n", v))
	}
	return &isolationtest.Spec{
		Name:     "ri05-edge-to-parent-then-update-parent",
		Doc:      ri05Doc + riDoc,
		Setup:    steps(q("mk", ri05Setup)),
		Sessions: twoTx(steps(child("s1e", "c1", 1), set("s1u", 1)), steps(child("s2e", "c2", 2), set("s2u", 2))),
		Final:    append(steps(q("parent", "MATCH (p:N {name:'p'}) RETURN p.n AS n")), riFinal(w)...),
	}
}

func ri05LPG(w *world) *isolationtest.Spec {
	a, b := w.lpgSession(), w.lpgSession()
	return &isolationtest.Spec{
		Name:  "ri05-edge-to-parent-then-update-parent-lpg",
		Doc:   ri05Doc + "\nThrough the lpg API: AddEdge, then SetNodeProperty." + riDoc,
		Setup: steps(w.lpgFixture(lpgNode{key: "p", labels: []string{"N"}, props: map[string]int64{"n": 0}}, lpgNode{key: "c1", labels: []string{"N"}}, lpgNode{key: "c2", labels: []string{"N"}})),
		Sessions: twoLPGTx(a, b,
			steps(a.addEdge("s1e", "c1", "p"), a.set("s1u", "p", "n", 1)),
			steps(b.addEdge("s2e", "c2", "p"), b.set("s2u", "p", "n", 2))),
		Final: append(steps(q("parent", "MATCH (p:N {name:'p'}) RETURN p.n AS n")), riFinal(w)...),
	}
}

const ri06SameDoc = "RI06, same edge. s1 and s2 each SET r.w on the one edge a->b. The edge side store\n" +
	"refuses the second writer (WW13 found it refused at the statement, not at COMMIT)."

const ri06ParallelDoc = "RI06, parallel edges. s1 SETs r.w on edge id 1, s2 on edge id 2; both run from a\n" +
	"to b. The catalogue expects no conflict: the two are different relationships."

const ri06Setup = "CREATE (a:N {name:'a'})-[:R {id:1, w:0}]->(b:N {name:'b'})"

const ri06ParallelSetup = "CREATE (a:N {name:'a'})-[:R {id:1, w:0}]->(b:N {name:'b'}), (a)-[:R {id:2, w:0}]->(b)"

const ri06EdgeFinal = "MATCH (:N {name:'a'})-[r]->(:N {name:'b'}) RETURN r.id AS id, r.w AS w ORDER BY id"

func setW(name string, id, v int) isolationtest.Step {
	return q(name, fmt.Sprintf("MATCH (:N {name:'a'})-[r:R {id:%d}]->(:N {name:'b'}) SET r.w = %d RETURN r.w AS w", id, v))
}

func ri06Same(w *world) *isolationtest.Spec {
	return &isolationtest.Spec{
		Name:     "ri06-same-edge-property",
		Doc:      ri06SameDoc + riDoc,
		Setup:    steps(q("mk", ri06Setup)),
		Sessions: twoTx(steps(setW("s1w", 1, 1)), steps(setW("s2w", 1, 2))),
		Final:    append(steps(q("weights", ri06EdgeFinal)), riFinal(w)...),
	}
}

func ri06SameLPG(w *world) *isolationtest.Spec {
	a, b := w.lpgSession(), w.lpgSession()
	h := map[string]uint64{}
	e1 := lpgEdge{name: "e1", src: "a", dst: "b", id: 1}
	return &isolationtest.Spec{
		Name: "ri06-same-edge-property-lpg",
		Doc: ri06SameDoc + "\nThrough the lpg API: SetEdgePropertyByHandle on the one instance — the per-instance\n" +
			"store a Cypher read of r.w resolves." + riDoc,
		Setup: steps(w.lpgGraphFixture(h, []string{"a", "b"}, e1)),
		Sessions: twoLPGTx(a, b, steps(a.setEdgePropByHandle("s1w", e1, h, "w", 1)),
			steps(b.setEdgePropByHandle("s2w", e1, h, "w", 2))),
		Final: append(steps(q("weights", ri06EdgeFinal)), riFinal(w)...),
	}
}

func ri06Parallel(w *world) *isolationtest.Spec {
	return &isolationtest.Spec{
		Name:     "ri06-parallel-edges-disjoint",
		Doc:      ri06ParallelDoc + riDoc,
		Setup:    steps(q("mk", ri06ParallelSetup)),
		Sessions: twoTx(steps(setW("s1w", 1, 1)), steps(setW("s2w", 2, 2))),
		Final:    append(steps(q("weights", ri06EdgeFinal)), riFinal(w)...),
	}
}

func ri06ParallelLPG(w *world) *isolationtest.Spec {
	a, b := w.lpgSession(), w.lpgSession()
	h := map[string]uint64{}
	e1 := lpgEdge{name: "e1", src: "a", dst: "b", id: 1}
	e2 := lpgEdge{name: "e2", src: "a", dst: "b", id: 2}
	return &isolationtest.Spec{
		Name: "ri06-parallel-edges-disjoint-lpg",
		Doc: ri06ParallelDoc + "\nThrough the lpg API: SetEdgePropertyByHandle on each instance. The properties live in\n" +
			"the source node's adjacency entry, so the write claims node a, exactly as Cypher's\n" +
			"SET does: the second writer is refused at the statement in every order (rmp #3137)." + riDoc,
		Setup: steps(w.lpgGraphFixture(h, []string{"a", "b"}, e1, e2)),
		Sessions: twoLPGTx(a, b, steps(a.setEdgePropByHandle("s1w", e1, h, "w", 1)),
			steps(b.setEdgePropByHandle("s2w", e2, h, "w", 2))),
		Final: append(steps(q("weights", ri06EdgeFinal)), riFinal(w)...),
	}
}

// ---------------------------------------------------------------------------
// §1.8 Graph shapes.

const gg01Setup = "CREATE (a:N {name:'a'})-[:R {id:1}]->(b:N {name:'b'})-[:R {id:2}]->(c:N {name:'c'})" +
	"-[:R {id:3}]->(d:N {name:'d'})-[:R {id:4}]->(e:N {name:'e'}), (a)-[:R {id:5}]->(c)"

const gg01Read = "MATCH p = (:N {name:'a'})-[*1..4]->(z) RETURN count(p) AS paths"

func gg01(w *world) *isolationtest.Spec {
	return &isolationtest.Spec{
		Name: "gg01-traversal-at-pinned-snapshot",
		Doc: "GG01. s0 pins a read snapshot and counts the paths of length 1..4 from a, twice; s1\n" +
			"adds b->e and deletes c->d in two autocommit statements. Both of s0's counts equal\n" +
			"the snapshot's: a traversal never mixes instants." + riDoc,
		Setup: steps(q("mk", gg01Setup)),
		Sessions: []*isolationtest.Session{
			{Name: "s0", Setup: steps(beginRead("s0b")), Steps: steps(q("s0r1", gg01Read), q("s0r2", gg01Read), commit("s0c"))},
			{Name: "s1", Steps: steps(
				q("s1a", "MATCH (x:N {name:'b'}), (y:N {name:'e'}) CREATE (x)-[:R {id:6}]->(y) RETURN count(*) AS created"),
				q("s1d", "MATCH (:N {name:'c'})-[r:R]->(:N {name:'d'}) DELETE r RETURN count(*) AS deleted"))},
		},
		Final: append(steps(q("paths", gg01Read)), riFinal(w)...),
	}
}

const gg02Setup = "CREATE (h:N {name:'hub'}), (:N {name:'x1'})-[:R {id:1}]->(h), (:N {name:'x2'})-[:R {id:2}]->(h), " +
	"(:N {name:'x3'})-[:R {id:3}]->(h), (:N {name:'x'})"

const gg02Doc = "GG02. s1 DETACH DELETEs a hub with three incoming edges; s2 creates x->hub. One\n" +
	"is refused in every order: no edge into the dead hub survives, and the relationship\n" +
	"count agrees with the arcs the probe walks."

const gg02Count = "MATCH ()-[r:R]->() RETURN count(r) AS rels"

func gg02Cypher(w *world) *isolationtest.Spec {
	return &isolationtest.Spec{
		Name:  "gg02-detach-delete-hub-vs-edge-create",
		Doc:   gg02Doc + riDoc,
		Setup: steps(q("mk", gg02Setup)),
		Sessions: twoTx(
			steps(q("s1d", "MATCH (h:N {name:'hub'}) DETACH DELETE h RETURN count(*) AS deleted")),
			steps(q("s2e", "MATCH (x:N {name:'x'}), (h:N {name:'hub'}) CREATE (x)-[:R {id:4}]->(h) RETURN count(*) AS created"))),
		Final: append(steps(q("rels", gg02Count)), riFinal(w)...),
	}
}

func gg02LPG(w *world) *isolationtest.Spec {
	a, b := w.lpgSession(), w.lpgSession()
	return &isolationtest.Spec{
		Name: "gg02-detach-delete-hub-vs-edge-create-lpg",
		Doc:  gg02Doc + "\nThrough the lpg API: detach-delete hub; AddEdge(x, hub)." + riDoc,
		Setup: steps(w.lpgGraphFixture(map[string]uint64{}, []string{"hub", "x1", "x2", "x3", "x"},
			lpgEdge{name: "e1", src: "x1", dst: "hub", id: 1}, lpgEdge{name: "e2", src: "x2", dst: "hub", id: 2},
			lpgEdge{name: "e3", src: "x3", dst: "hub", id: 3})),
		Sessions: twoLPGTx(a, b, steps(a.detachDelete("s1d", "hub")), steps(b.addEdge("s2e", "x", "hub"))),
		Final:    append(steps(q("rels", gg02Count)), riFinal(w)...),
	}
}

const gg03Setup = "CREATE (h:N {name:'hub'}), (:N {name:'x1'})-[:R {id:1}]->(h), (:N {name:'x2'})-[:R {id:2}]->(h), " +
	"(h)-[:R {id:3}]->(:N {name:'y'}), (:N {name:'x'})"

const (
	gg03Degree = "MATCH (h:N {name:'hub'}) OPTIONAL MATCH (h)--(m) RETURN count(m) AS degree"
	gg03Rels   = "MATCH ()-[r:R]->() WITH count(r) AS seek OPTIONAL MATCH ()-[s]->() WHERE type(s) = 'R' RETURN seek, count(s) AS scan"
)

func gg03(w *world) *isolationtest.Spec {
	return &isolationtest.Spec{
		Name: "gg03-degree-and-count-at-snapshot",
		Doc: "GG03. s0 pins a read snapshot and reads the hub's degree and the :R relationship\n" +
			"count — the count-store answer (seek) beside a typed scan (scan) — twice; s1 adds an\n" +
			"edge into the hub and deletes one in two autocommit statements. s0's repeated reads\n" +
			"are equal, and seek = scan in every read." + riDoc,
		Setup: steps(q("mk", gg03Setup)),
		Sessions: []*isolationtest.Session{
			{Name: "s0", Setup: steps(beginRead("s0b")), Steps: steps(
				q("s0d1", gg03Degree), q("s0r1", gg03Rels), q("s0d2", gg03Degree), q("s0r2", gg03Rels), commit("s0c"))},
			{Name: "s1", Steps: steps(
				q("s1a", "MATCH (x:N {name:'x'}), (h:N {name:'hub'}) CREATE (x)-[:R {id:4}]->(h) RETURN count(*) AS created"),
				q("s1d", "MATCH (:N {name:'x1'})-[r:R]->(:N {name:'hub'}) DELETE r RETURN count(*) AS deleted"))},
		},
		Final: append(steps(q("degree", gg03Degree), q("rels", gg03Rels)), riFinal(w)...),
	}
}

const gg04Setup = "UNWIND range(0, 9) AS i CREATE (:N:L {name:'l' + toString(i)}) WITH count(*) AS c CREATE (:N {name:'u'})"

const gg04Doc = "GG04. s0 pins a read snapshot and counts :L twice — the label store (seek) beside a\n" +
	"label test over every node (scan); s1 adds :L to u and removes it from l0 in two\n" +
	"autocommit statements. The pinned reader's count is unchanged (10) and seek = scan."

func gg04Cypher(w *world) *isolationtest.Spec {
	return &isolationtest.Spec{
		Name:  "gg04-label-churn-at-pinned-snapshot",
		Doc:   gg04Doc + riDoc,
		Setup: steps(q("mk", gg04Setup)),
		Sessions: []*isolationtest.Session{
			{Name: "s0", Setup: steps(beginRead("s0b")), Steps: steps(q("s0c1", countL), q("s0c2", countL), commit("s0c"))},
			{Name: "s1", Steps: steps(
				q("s1a", "MATCH (n:N {name:'u'}) SET n:L RETURN count(*) AS labelled"),
				q("s1r", "MATCH (n:N {name:'l0'}) REMOVE n:L RETURN count(*) AS unlabelled"))},
		},
		Final: append(steps(q("count", countL)), riFinal(w)...),
	}
}

func gg04LPG(w *world) *isolationtest.Spec {
	r, s := w.lpgSession(), w.lpgSession()
	nodes := make([]lpgNode, 0, 11)
	for i := 0; i < 10; i++ {
		nodes = append(nodes, lpgNode{key: "l" + strconv.Itoa(i), labels: []string{"N", "L"}})
	}
	nodes = append(nodes, lpgNode{key: "u", labels: []string{"N"}})
	return &isolationtest.Spec{
		Name:  "gg04-label-churn-at-pinned-snapshot-lpg",
		Doc:   gg04Doc + "\nThrough the lpg API: Graph.BeginRead, SetNodeLabel, RemoveNodeLabel." + riDoc,
		Setup: steps(w.lpgFixture(nodes...)),
		Sessions: []*isolationtest.Session{
			{Name: "s0", Setup: steps(r.beginRead("s0b")), Steps: steps(
				r.labelled("s0c1", "L"), r.labelled("s0c2", "L"), r.endRead("s0c"))},
			{Name: "s1", Steps: steps(s.setLabel("s1a", "u", "L"), s.removeLabel("s1r", "l0", "L"))},
		},
		Final: append(steps(q("count", countL)), riFinal(w)...),
	}
}

func gg05(w *world) *isolationtest.Spec {
	return &isolationtest.Spec{
		Name: "gg05-delete-everything-vs-insert",
		Doc: "GG05. s1 runs MATCH (n) DETACH DELETE n; s2 creates a new node. s1's snapshot\n" +
			"predates s2's commit in every order, so s1 cannot see the new node and it survives:\n" +
			"a phantom insert is permitted, and a delete never reaches across snapshots." + riDoc,
		Setup: steps(q("mk", "CREATE (:N {name:'a'})-[:R {id:1}]->(:N {name:'b'}), (:N {name:'c'})")),
		Sessions: twoTx(
			steps(q("s1d", "MATCH (n) DETACH DELETE n RETURN count(*) AS deleted")),
			steps(q("s2n", "CREATE (n:N {name:'new'}) RETURN n.name AS name"))),
		Final: riFinal(w),
	}
}

const gg06Setup = "CREATE (a:N {name:'a'})-[:R {id:1}]->(b:N {name:'b'}), (a)-[:R {id:2}]->(b), (a)-[:R {id:3}]->(a)"

func delEdge(name string, id int) isolationtest.Step {
	return q(name, fmt.Sprintf("MATCH (:N {name:'a'})-[r:R {id:%d}]->() DELETE r RETURN count(*) AS deleted", id))
}

const gg06Doc = "GG06 (%s). Two parallel edges a->b (id 1, id 2) and a self-loop a->a (id 3).\n" +
	"s1 deletes edge id %d, s2 deletes edge id %d, each by instance. The same instance:\n" +
	"the second deleter is refused. Different instances: the catalogue expects both to\n" +
	"commit; every instance here has source a, the node the adjacency conflict rule\n" +
	"claims, so the golden pins which verdict holds."

var gg06Edges = []lpgEdge{
	{name: "e1", src: "a", dst: "b", id: 1},
	{name: "e2", src: "a", dst: "b", id: 2},
	{name: "e3", src: "a", dst: "a", id: 3},
}

func gg06Cypher(name, arm string, id1, id2 int) func(*world) *isolationtest.Spec {
	return func(w *world) *isolationtest.Spec {
		return &isolationtest.Spec{
			Name:     name,
			Doc:      fmt.Sprintf(gg06Doc, arm, id1, id2) + riDoc,
			Setup:    steps(q("mk", gg06Setup)),
			Sessions: twoTx(steps(delEdge("s1d", id1)), steps(delEdge("s2d", id2))),
			Final:    riFinal(w),
		}
	}
}

func gg06LPG(name, arm string, id1, id2 int) func(*world) *isolationtest.Spec {
	return func(w *world) *isolationtest.Spec {
		a, b := w.lpgSession(), w.lpgSession()
		h := map[string]uint64{}
		return &isolationtest.Spec{
			Name:  name,
			Doc:   fmt.Sprintf(gg06Doc, arm, id1, id2) + "\nThrough the lpg API: RemoveEdgeByHandle (slot and per-handle records)." + riDoc,
			Setup: steps(w.lpgGraphFixture(h, []string{"a", "b"}, gg06Edges...)),
			Sessions: twoLPGTx(a, b, steps(a.removeEdgeByHandle("s1d", gg06Edges[id1-1], h)),
				steps(b.removeEdgeByHandle("s2d", gg06Edges[id2-1], h))),
			Final: riFinal(w),
		}
	}
}

var (
	gg06Disjoint    = gg06Cypher("gg06-delete-disjoint-parallel-edges", "disjoint parallel edges", 1, 2)
	gg06Same        = gg06Cypher("gg06-delete-same-edge-instance", "same instance", 1, 1)
	gg06SelfLoop    = gg06Cypher("gg06-delete-self-loop-and-parallel-edge", "self-loop and parallel edge", 3, 1)
	gg06DisjointLPG = gg06LPG("gg06-delete-disjoint-parallel-edges-lpg", "disjoint parallel edges", 1, 2)
	gg06SameLPG     = gg06LPG("gg06-delete-same-edge-instance-lpg", "same instance", 1, 1)
	gg06SelfLoopLPG = gg06LPG("gg06-delete-self-loop-and-parallel-edge-lpg", "self-loop and parallel edge", 3, 1)
)
