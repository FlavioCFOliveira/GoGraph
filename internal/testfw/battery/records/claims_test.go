package records_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// claimRun is one run of the dense-delete claim test: a dense hub, its
// committed relationships, and the store whose commit status rules them.
type claimRun struct {
	g     *graphT
	x     *txs
	r     *rand.Rand
	rels  []uint64
	hubID uint64
	seq   int
}

// rule builds a claimant reading at startTS — bound to txid bind when bind is
// not 0 — and rules on deleting node with respect to its dense entries.
func (s *claimRun) rule(ctx context.Context, startTS, bind, node uint64) (*record.Claims, *mvcc.Claimant, error) {
	c := s.g.Components()
	cl := new(mvcc.Claimant)
	cl.Reset(c.Status, startTS)
	if bind != 0 {
		cl.Bind(bind)
	}
	k := record.NewClaims(cl, c.Dense)
	err := k.CheckDenseDelete(ctx, node)
	return k, cl, err
}

// pass fails the test unless the ruling err allowed the delete and left cl
// undoomed.
func pass(t *testing.T, what string, cl *mvcc.Claimant, err error) {
	t.Helper()
	if err != nil || cl.Doomed() != nil {
		t.Fatalf("%s: CheckDenseDelete = %v (doomed %v), want nil", what, err, cl.Doomed())
	}
}

// refuse fails the test unless the ruling err is the *mvcc.Conflict that
// doomed cl, and a repeated ruling of k returns that same conflict.
func refuse(ctx context.Context, t *testing.T, what string, k *record.Claims, cl *mvcc.Claimant, node uint64, err error) {
	t.Helper()
	var cf *mvcc.Conflict
	if !errors.Is(err, mvcc.ErrSerializationConflict) || !errors.As(err, &cf) {
		t.Fatalf("%s: CheckDenseDelete = %v, want a *mvcc.Conflict", what, err)
	}
	if cl.Doomed() != cf || !errors.Is(cl.Err(), mvcc.ErrSerializationConflict) {
		t.Fatalf("%s: claimant doomed by %v (Err %v), ruling returned %v", what, cl.Doomed(), cl.Err(), cf)
	}
	var again *mvcc.Conflict
	if err := k.CheckDenseDelete(ctx, node); !errors.As(err, &again) || again != cf {
		t.Fatalf("%s: repeated CheckDenseDelete = %v, want the dooming conflict %v", what, err, cf)
	}
}

// ruling checks the ruling err of claimant cl (Claims k) on deleting node:
// a refusal when the change it follows wrote a dense entry (touched), a pass
// otherwise.
func ruling(ctx context.Context, t *testing.T, what string, touched bool, k *record.Claims, cl *mvcc.Claimant, node uint64, err error) {
	t.Helper()
	if touched {
		refuse(ctx, t, what, k, cl, node, err)
		return
	}
	pass(t, what+" (no dense entry written)", cl, err)
}

// begin starts a transaction; the caller ends it.
func (s *claimRun) begin(ctx context.Context, t *testing.T) *txT {
	t.Helper()
	return s.x.begin(ctx, t, s.g)
}

// write applies one change to the hub's dense entries in tx — kind 0 inserts
// a relationship to or from a new leaf, 1 deletes one, 2 reweights one — and
// returns what it did, the model update to apply once tx commits, and whether
// it wrote a dense entry: a reweight writes one only in a store that keeps
// weight copies (DenseStore.UpdateAdjWeight, D18); otherwise it changes the
// relationship record alone.
func (s *claimRun) write(ctx context.Context, t *testing.T, tx *txT, kind int) (string, func(), bool) {
	t.Helper()
	if len(s.rels) == 0 {
		kind = 0
	}
	switch kind {
	case 0:
		leaf, _, err := tx.MergeNode(ctx, fmt.Sprintf("x%d", s.seq))
		if err != nil {
			t.Fatal(err)
		}
		s.seq++
		src, dst := s.hubID, leaf
		if s.r.IntN(2) == 0 {
			src, dst = dst, src
		}
		id, err := tx.CreateRel(ctx, src, dst, "R", 1, nil)
		if err != nil {
			t.Fatalf("insert: %v", err)
		}
		return fmt.Sprintf("insert rel %d", id), func() { s.rels = append(s.rels, id) }, true
	case 1:
		i := s.r.IntN(len(s.rels))
		id := s.rels[i]
		if err := tx.DeleteRel(ctx, id); err != nil {
			t.Fatalf("delete rel %d: %v", id, err)
		}
		return fmt.Sprintf("delete rel %d", id), func() {
			s.rels[i] = s.rels[len(s.rels)-1]
			s.rels = s.rels[:len(s.rels)-1]
		}, true
	default:
		id := testfw.Pick(s.r, s.rels)
		if err := tx.SetRelWeight(ctx, id, float64(s.r.IntN(1000))+0.5); err != nil {
			t.Fatalf("reweight rel %d: %v", id, err)
		}
		return fmt.Sprintf("reweight rel %d", id), func() {}, s.g.Components().Dense.WeightCopy()
	}
}

// TestCheckDenseDelete rules on deleting a dense hub with claimants built
// over the store's commit status, through record.Claims.CheckDenseDelete:
//
//   - a node that never went dense, and a dense hub whose entries were all
//     committed before the snapshot, pass; a Claims without a dense store is a
//     no-op;
//   - after a random committed change of the hub's dense entries (insert,
//     delete, or reweight with weight copies; a reweight without them writes
//     no dense entry and every ruling below passes), a claimant reading at an earlier snapshot is doomed
//     by the conflict it returns — and again by the same one — while a fresh
//     claimant passes; the engine's own DetachDeleteNode at that earlier
//     snapshot is refused with a serialization conflict;
//   - while such a change is in flight, a claimant is doomed, the writing
//     transaction's own claimant passes, and once the writer ends a claimant
//     at the in-flight snapshot is doomed when it committed and passes when it
//     rolled back.
func TestCheckDenseDelete(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := t.Context()
	g := openMem(t, env)
	x := newTxs(t)
	T := threshold(g)
	hubID, rels := buildHub(ctx, t, g, x, r, "h", "R", T+1+r.IntN(T))
	sparseID, _ := buildHub(ctx, t, g, x, r, "s", "R", testfw.IntBetween(r, 1, 3))
	s := &claimRun{g: g, x: x, r: r, rels: rels, hubID: hubID}

	buf := new(record.NodeBuffer)
	tok := relTypeToken(ctx, t, g, "R")
	if body := readBody(ctx, t, g, hubID, buf); !body.IsDenseType(tok) {
		t.Fatalf("hub with %d relationships (T(t)=%d) is not dense", len(rels), T)
	}
	if body := readBody(ctx, t, g, sparseID, buf); body.DenseAll() || body.DenseTypeCount() != 0 {
		t.Fatal("node with at most 3 relationships is dense")
	}

	rd := s.begin(ctx, t)
	_, cl, err := s.rule(ctx, rd.StartTS(), 0, sparseID)
	pass(t, "never-dense node", cl, err)
	_, cl, err = s.rule(ctx, rd.StartTS(), 0, hubID)
	pass(t, "hub committed before the snapshot", cl, err)
	cl = new(mvcc.Claimant)
	cl.Reset(g.Components().Status, rd.StartTS())
	pass(t, "Claims without a dense store", cl, record.NewClaims(cl, nil).CheckDenseDelete(ctx, hubID))
	x.rollback(ctx, t, rd)

	off := r.IntN(3)
	for round := range testfw.AtLeast(r, 4) {
		kind := (off + round) % 3 // every kind in every run
		if r.IntN(2) == 0 {
			old := s.begin(ctx, t)
			w := s.begin(ctx, t)
			what, apply, touched := s.write(ctx, t, w, kind)
			x.commit(ctx, t, w)
			apply()
			label := fmt.Sprintf("round %d: %s committed after the snapshot", round, what)
			k, cl, err := s.rule(ctx, old.StartTS(), 0, hubID)
			ruling(ctx, t, label, touched, k, cl, hubID, err)
			fresh := s.begin(ctx, t)
			_, cl, err = s.rule(ctx, fresh.StartTS(), 0, hubID)
			pass(t, label+", fresh snapshot", cl, err)
			x.rollback(ctx, t, fresh)
			if err := old.DetachDeleteNode(ctx, hubID); !errors.Is(err, mvcc.ErrSerializationConflict) {
				t.Fatalf("%s: DetachDeleteNode at the earlier snapshot = %v, want a serialization conflict", label, err)
			}
			x.rollback(ctx, t, old)
			continue
		}
		w := s.begin(ctx, t)
		what, apply, touched := s.write(ctx, t, w, kind)
		rd := s.begin(ctx, t)
		label := fmt.Sprintf("round %d: %s in flight", round, what)
		k, cl, err := s.rule(ctx, rd.StartTS(), 0, hubID)
		ruling(ctx, t, label, touched, k, cl, hubID, err)
		_, cl, err = s.rule(ctx, rd.StartTS(), w.TxID(), hubID)
		pass(t, label+", the writer's own claimant", cl, err)
		if r.IntN(2) == 0 {
			x.commit(ctx, t, w)
			apply()
			k, cl, err = s.rule(ctx, rd.StartTS(), 0, hubID)
			ruling(ctx, t, label+", then committed", touched, k, cl, hubID, err)
		} else {
			x.rollback(ctx, t, w)
			_, cl, err = s.rule(ctx, rd.StartTS(), 0, hubID)
			pass(t, label+", then rolled back", cl, err)
		}
		x.rollback(ctx, t, rd)
		fresh := s.begin(ctx, t)
		_, cl, err = s.rule(ctx, fresh.StartTS(), 0, hubID)
		pass(t, label+", fresh snapshot after the writer ended", cl, err)
		x.rollback(ctx, t, fresh)
	}
}
