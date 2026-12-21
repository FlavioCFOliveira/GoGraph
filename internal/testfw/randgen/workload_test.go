package randgen

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// refNode and refRel are the dry-run reference's entities. The reference is
// written independently of the generator's model: it keeps every entity ever
// created, indexed by handle, and snapshots the whole state per transaction.
type refNode struct {
	alive  bool
	key    string
	labels map[string]bool
	uk     int64
	hasUK  bool
}

type refRel struct {
	alive    bool
	src, dst Handle
}

// refState is the reference graph.
type refState struct {
	nodes  []refNode
	rels   []refRel
	unique map[string]bool
}

// clone deep-copies s.
func (s *refState) clone() refState {
	c := refState{nodes: make([]refNode, len(s.nodes)), rels: append([]refRel(nil), s.rels...), unique: maps.Clone(s.unique)}
	for i, n := range s.nodes {
		n.labels = maps.Clone(n.labels)
		c.nodes[i] = n
	}
	return c
}

// refStats counts what a replay saw, so tests can require coverage.
type refStats struct {
	kinds     map[OpKind]int
	deadRef   int
	hasRels   int
	uniqueOp  int
	ddlIndex  int
	ddlUnique int
	ddlFail   int
	rollbacks int
}

func newRefStats() *refStats { return &refStats{kinds: map[OpKind]int{}} }

// reference is one replay: the reference graph, the test and the statistics.
type reference struct {
	tb testing.TB
	s  refState
	st *refStats
}

// replayReference replays txs against an empty reference graph and fails tb
// at the first operation whose ExpectError label disagrees with the
// reference, that references a deleted entity without the label, or whose
// handles are not the ones the documented numbering gives.
func replayReference(tb testing.TB, txs []Tx, st *refStats) {
	tb.Helper()
	ref := &reference{tb: tb, s: refState{unique: map[string]bool{}}, st: st}
	for ti := range txs {
		tx := &txs[ti]
		if tx.DDL != nil {
			replayDDL(tb, &ref.s, tx, ti, st)
			continue
		}
		if len(tx.Ops) == 0 {
			tb.Fatalf("tx %d: no operation", ti)
		}
		snap := ref.s.clone()
		for oi := range tx.Ops {
			op := &tx.Ops[oi]
			where := fmt.Sprintf("tx %d op %d (%s)", ti, oi, op.Kind)
			st.kinds[op.Kind]++
			fails, reason := ref.apply(where, op)
			if fails != op.ExpectError {
				tb.Fatalf("%s: ExpectError=%v, reference expects failure=%v", where, op.ExpectError, fails)
			}
			if fails {
				*reason++
				if oi != len(tx.Ops)-1 || !tx.Rollback {
					tb.Fatalf("%s: an ExpectError operation must end a rolled-back transaction", where)
				}
			}
		}
		if tx.Rollback {
			// Handles taken by the rolled-back transaction stay taken: the
			// numbering counts every creating operation.
			st.rollbacks++
			nn, nr := len(ref.s.nodes), len(ref.s.rels)
			ref.s = snap
			for len(ref.s.nodes) < nn {
				ref.s.nodes = append(ref.s.nodes, refNode{})
			}
			for len(ref.s.rels) < nr {
				ref.s.rels = append(ref.s.rels, refRel{})
			}
		}
	}
}

// apply applies op to the reference unless it fails, and reports whether
// the reference expects it to fail, and the statistic counting that reason.
func (ref *reference) apply(where string, op *Op) (fails bool, reason *int) {
	switch op.Kind {
	case OpCreateNode, OpCreateKeyedNode:
		return ref.createNode(where, op), &ref.st.uniqueOp
	case OpMergeNode:
		ref.merge(where, op)
		return false, nil
	case OpCreateRel:
		if int(op.Rel) != len(ref.s.rels) {
			ref.tb.Fatalf("%s: relationship handle %d, want %d", where, op.Rel, len(ref.s.rels))
		}
		fails = ref.nodeDead(op.Src) || ref.nodeDead(op.Dst)
		ref.s.rels = append(ref.s.rels, refRel{alive: !fails, src: op.Src, dst: op.Dst})
		return fails, &ref.st.deadRef
	case OpSetNodeProperty, OpAddLabel, OpDeleteNode:
		return ref.nodeWrite(where, op)
	case OpDeleteRel:
		fails = ref.relDead(op.Rel)
		if !fails {
			ref.s.rels[op.Rel].alive = false
		}
		return fails, &ref.st.deadRef
	case OpRemoveNodeProperty, OpRemoveLabel, OpDetachDeleteNode:
		ref.nodeRemoval(where, op)
		return false, nil
	case OpSetRelProperty, OpRemoveRelProperty, OpSetRelWeight:
		if ref.relDead(op.Rel) || op.ExpectError {
			ref.tb.Fatalf("%s: references deleted relationship %d or is labelled ExpectError", where, op.Rel)
		}
		if op.Kind == OpSetRelProperty && op.PropKey == UniqueKey {
			ref.tb.Fatalf("%s: %s set on a relationship", where, UniqueKey)
		}
		return false, nil
	}
	ref.tb.Fatalf("%s: unknown kind", where)
	return false, nil
}

// nodeDead and relDead report whether a handle names no live entity.
func (ref *reference) nodeDead(h Handle) bool {
	return int(h) < 0 || int(h) >= len(ref.s.nodes) || !ref.s.nodes[h].alive
}

func (ref *reference) relDead(h Handle) bool {
	return int(h) < 0 || int(h) >= len(ref.s.rels) || !ref.s.rels[h].alive
}

// violates reports whether node self holding v under labels collides with
// another live node under a constrained label.
func (ref *reference) violates(self Handle, labels map[string]bool, v int64) bool {
	for l := range labels {
		if !ref.s.unique[l] {
			continue
		}
		for i := range ref.s.nodes {
			n := &ref.s.nodes[i]
			if Handle(i) != self && n.alive && n.hasUK && n.uk == v && n.labels[l] {
				return true
			}
		}
	}
	return false
}

// ukOf returns a UniqueKey value, failing unless it is an int64 in [0, 8).
func (ref *reference) ukOf(v value.PropertyValue, where string) int64 {
	i, ok := v.Int64()
	if !ok || i < 0 || i >= uniqueValues {
		ref.tb.Fatalf("%s: %s value is not an int64 in [0, %d)", where, UniqueKey, uniqueValues)
	}
	return i
}

// createNode replays CreateNode and CreateKeyedNode.
func (ref *reference) createNode(where string, op *Op) bool {
	if int(op.Node) != len(ref.s.nodes) {
		ref.tb.Fatalf("%s: node handle %d, want %d", where, op.Node, len(ref.s.nodes))
	}
	n := refNode{key: op.Key, labels: map[string]bool{}}
	for _, l := range op.Labels {
		n.labels[l] = true
	}
	for _, p := range op.Props {
		if p.Key == UniqueKey {
			n.uk, n.hasUK = ref.ukOf(p.Value, where), true
		}
	}
	if op.Kind == OpCreateKeyedNode {
		for i := range ref.s.nodes {
			if x := &ref.s.nodes[i]; x.alive && x.key == op.Key {
				ref.tb.Fatalf("%s: key %q is held by a live node", where, op.Key)
			}
		}
	}
	fails := n.hasUK && ref.violates(-1, n.labels, n.uk)
	n.alive = !fails
	ref.s.nodes = append(ref.s.nodes, n)
	return fails
}

// merge replays MergeNode: the live node keyed so, or a new one.
func (ref *reference) merge(where string, op *Op) {
	want := Handle(len(ref.s.nodes))
	for i := range ref.s.nodes {
		if x := &ref.s.nodes[i]; x.alive && x.key == op.Key {
			want = Handle(i)
		}
	}
	if op.Node != want || op.ExpectError {
		ref.tb.Fatalf("%s: handle %d, want %d (ExpectError %v)", where, op.Node, want, op.ExpectError)
	}
	if int(want) == len(ref.s.nodes) {
		ref.s.nodes = append(ref.s.nodes, refNode{alive: true, key: op.Key, labels: map[string]bool{}})
	}
}

// nodeWrite replays SetNodeProperty, AddLabel and DeleteNode, the node writes
// the engine refuses on a deleted node.
func (ref *reference) nodeWrite(where string, op *Op) (bool, *int) {
	if ref.nodeDead(op.Node) {
		return true, &ref.st.deadRef
	}
	n := &ref.s.nodes[op.Node]
	switch op.Kind {
	case OpSetNodeProperty:
		if op.PropKey != UniqueKey {
			return false, nil
		}
		v := ref.ukOf(op.Value, where)
		if ref.violates(op.Node, n.labels, v) {
			return true, &ref.st.uniqueOp
		}
		n.uk, n.hasUK = v, true
	case OpAddLabel:
		if n.hasUK && !n.labels[op.Label] && ref.violates(op.Node, map[string]bool{op.Label: true}, n.uk) {
			return true, &ref.st.uniqueOp
		}
		n.labels[op.Label] = true
	default: // OpDeleteNode
		for i := range ref.s.rels {
			if rel := &ref.s.rels[i]; rel.alive && (rel.src == op.Node || rel.dst == op.Node) {
				return true, &ref.st.hasRels
			}
		}
		n.alive = false
	}
	return false, nil
}

// nodeRemoval replays RemoveNodeProperty, RemoveLabel and DetachDeleteNode.
// The engine does not refuse every one of these on a deleted node (a remove
// of an unknown token reports false), so the generator must never aim one at
// a deleted node or label one ExpectError.
func (ref *reference) nodeRemoval(where string, op *Op) {
	if ref.nodeDead(op.Node) || op.ExpectError {
		ref.tb.Fatalf("%s: references deleted node %d or is labelled ExpectError", where, op.Node)
	}
	n := &ref.s.nodes[op.Node]
	switch op.Kind {
	case OpRemoveNodeProperty:
		if op.PropKey == UniqueKey {
			n.hasUK, n.uk = false, 0
		}
	case OpRemoveLabel:
		delete(n.labels, op.Label)
	default:
		for i := range ref.s.rels {
			if rel := &ref.s.rels[i]; rel.alive && (rel.src == op.Node || rel.dst == op.Node) {
				rel.alive = false
			}
		}
		n.alive = false
	}
}

// replayDDL replays one schema change against the reference.
func replayDDL(tb testing.TB, s *refState, tx *Tx, ti int, st *refStats) {
	tb.Helper()
	d := tx.DDL
	if len(tx.Ops) != 0 || tx.Rollback || (d.Index == nil) == (d.Constraint == nil) {
		tb.Fatalf("tx %d: malformed DDL step", ti)
	}
	if ix := d.Index; ix != nil {
		st.ddlIndex++
		okKind := ix.Entity == record.SchemaNodes && (ix.Kind == 1 || ix.Kind == 2) ||
			ix.Entity == record.SchemaRelationships && (ix.Kind == 3 || ix.Kind == 4)
		if d.ExpectError || !okKind || ix.PropKey == UniqueKey || ix.Name == "" || ix.Token == "" {
			tb.Fatalf("tx %d: bad index %+v (ExpectError %v)", ti, *ix, d.ExpectError)
		}
		return
	}
	c := d.Constraint
	if c.Kind != index.ConstraintUnique || c.PropKey != UniqueKey || c.Entity != record.SchemaNodes || s.unique[c.Token] {
		tb.Fatalf("tx %d: bad constraint %+v", ti, *c)
	}
	st.ddlUnique++
	seen := map[int64]bool{}
	dup := false
	for i := range s.nodes {
		if n := &s.nodes[i]; n.alive && n.hasUK && n.labels[c.Token] {
			dup = dup || seen[n.uk]
			seen[n.uk] = true
		}
	}
	if dup != d.ExpectError {
		tb.Fatalf("tx %d: constraint on %q ExpectError=%v, committed data has a duplicate=%v", ti, c.Token, d.ExpectError, dup)
	}
	if dup {
		st.ddlFail++
		return
	}
	s.unique[c.Token] = true
}

// TestWorkloadReference replays generated workloads against the dry-run
// reference and requires every operation kind and every expected-failure
// reason to occur.
func TestWorkloadReference(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	specs := []WorkloadSpec{
		{Txs: 60, RollbackProb: 0.2, DDLProb: 0.15, Labels: 2, Keys: 6},
		{Txs: 80, MaxOps: 20, RollbackProb: 0.05, DDLProb: 0.05},
		{Txs: 40, MaxOps: 1},
		{Txs: 50, MaxOps: 12, DDLProb: 0.3, Labels: 1, PropKeys: 2, Keys: 3, MinWeight: -9, MaxWeight: 9},
	}
	st := newRefStats()
	for i := range 160 {
		spec := specs[i%len(specs)]
		txs := Workload(r, spec)
		if len(txs) != spec.Txs {
			t.Fatalf("%d steps, spec %d", len(txs), spec.Txs)
		}
		replayReference(t, txs, st)
	}
	for k := OpCreateNode; k <= OpDetachDeleteNode; k++ {
		if st.kinds[k] == 0 {
			t.Errorf("operation %s never generated", k)
		}
	}
	for name, n := range map[string]int{
		"deleted-entity reference": st.deadRef, "delete of a node with relationships": st.hasRels,
		"UNIQUE violation": st.uniqueOp, "index DDL": st.ddlIndex, "UNIQUE DDL": st.ddlUnique,
		"failing UNIQUE DDL": st.ddlFail, "rollback": st.rollbacks,
	} {
		if n == 0 {
			t.Errorf("%s never generated", name)
		}
	}
}

// TestWorkloadReferenceDetectsDefects proves the reference catches the
// defects it guards: a lost ExpectError label, a reference to a deleted
// entity, and a wrong handle. Each mutated workload must make the replay
// fail.
func TestWorkloadReferenceDetectsDefects(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	var txs []Tx
	for {
		txs = Workload(r, WorkloadSpec{Txs: 60, RollbackProb: 0.1, DDLProb: 0.1, Labels: 2, Keys: 4})
		if hasExpectError(txs) && hasCommittedDelete(txs) {
			break
		}
	}
	mutations := []struct {
		name, want string
		mutate     func([]Tx) []Tx
	}{
		{"drop an ExpectError label", "reference expects failure=true", func(txs []Tx) []Tx {
			for i := range txs {
				for j := range txs[i].Ops {
					if txs[i].Ops[j].ExpectError {
						txs[i].Ops[j].ExpectError = false
						return txs
					}
				}
			}
			return txs
		}},
		{"shift a node handle", "node handle", func(txs []Tx) []Tx {
			for i := range txs {
				for j := range txs[i].Ops {
					if txs[i].Ops[j].Kind == OpCreateNode {
						txs[i].Ops[j].Node++
						return txs
					}
				}
			}
			return txs
		}},
		// A transaction inserted after the first committed DeleteNode sets a
		// property on the deleted node without the ExpectError label.
		{"reference a deleted node", "reference expects failure=true", func(txs []Tx) []Tx {
			for i := range txs {
				if txs[i].Rollback || txs[i].DDL != nil {
					continue
				}
				for _, op := range txs[i].Ops {
					if op.Kind == OpDeleteNode && !op.ExpectError {
						bad := Tx{Ops: []Op{{Kind: OpSetNodeProperty, Node: op.Node, PropKey: "p0", Value: value.Int64Value(1)}}}
						return append(txs[:i+1], append([]Tx{bad}, txs[i+1:]...)...)
					}
				}
			}
			return txs
		}},
	}
	for _, m := range mutations {
		t.Run(m.name, func(t *testing.T) {
			c := m.mutate(cloneTxs(txs))
			ft := &fatalRecorder{TB: t}
			func() {
				defer func() {
					if p := recover(); p != nil && p != ft {
						panic(p)
					}
				}()
				replayReference(ft, c, newRefStats())
			}()
			if !strings.Contains(ft.msg, m.want) {
				t.Fatalf("replay of the mutated workload reported %q, want a failure containing %q", ft.msg, m.want)
			}
		})
	}
}

// hasExpectError reports whether txs label an operation ExpectError.
func hasExpectError(txs []Tx) bool {
	for i := range txs {
		for j := range txs[i].Ops {
			if txs[i].Ops[j].ExpectError {
				return true
			}
		}
	}
	return false
}

// hasCommittedDelete reports whether a committed transaction of txs deletes a
// node with DeleteNode.
func hasCommittedDelete(txs []Tx) bool {
	for i := range txs {
		for j := range txs[i].Ops {
			if op := &txs[i].Ops[j]; !txs[i].Rollback && op.Kind == OpDeleteNode && !op.ExpectError {
				return true
			}
		}
	}
	return false
}

// cloneTxs copies the Tx and Op slices of txs.
func cloneTxs(txs []Tx) []Tx {
	c := make([]Tx, len(txs))
	for i, tx := range txs {
		tx.Ops = append([]Op(nil), tx.Ops...)
		c[i] = tx
	}
	return c
}

// fatalRecorder records a Fatalf instead of failing the test, and stops the
// replay by panicking.
type fatalRecorder struct {
	testing.TB
	msg string
}

func (f *fatalRecorder) Fatalf(format string, args ...any) {
	f.msg = fmt.Sprintf(format, args...)
	panic(f)
}

func (f *fatalRecorder) Helper() {}
