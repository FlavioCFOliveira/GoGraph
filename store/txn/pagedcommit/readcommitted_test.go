package pagedcommit_test

// readcommitted_test.go — each op of a buffer is a statement at the latest
// published commit (sprint decision D574; tasks 3445, 3428). A commit that
// lands between two ops of an attempt no longer refuses the attempt (the
// starvation of TestBackend_ConcurrentCommits: a hub writer losing every
// attempt to the commits landing before its edge op), and none of the hazards
// of reading at a moving snapshot appears: no lost update, no duplicate user
// key, no UNIQUE violation, no relationship to a deleted node, counts exact.

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn/pagedcommit"
)

// minted returns the number of txids the graph's commit-status table has
// minted: one per writing attempt, committed or rolled back.
func minted(e *env) uint64 {
	var n uint64
	for _, s := range e.g.Components().Status.HighWater(nil) {
		n += s
	}
	return n
}

// betweenOps commits other on a second backend at the first context check
// of ours after its snapshot (Err call 2: before op 0's first write), so it
// lands between op 0's snapshot and op 1's.
func betweenOps(t *testing.T, e *env, other []pOp) *hookCtx {
	t.Helper()
	b, err := pagedcommit.New(e.g)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return newHookCtx(t.Context(), 2, func() {
		if err := b.CommitOps(context.Background(), other); err != nil {
			t.Errorf("the interleaved commit: %v", err)
		}
	})
}

// TestCommitOps_CommitBetweenOpsCostsNoRerun is the regression test of the
// starvation: a commit of the hub lands after the attempt's first op and
// before its edge to the hub. The edge op reads at a snapshot that includes
// it, so the buffer commits in its first attempt: two txids are minted (the
// interleaved commit and ours), where a snapshot kept for the whole attempt
// refused the edge and ran the buffer again (three).
func TestCommitOps_CommitBetweenOpsCostsNoRerun(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	e.commitOps(t, opAddNode("hub"))
	ctx := betweenOps(t, e, []pOp{opProp("hub", "v", 100)})
	before := minted(e)
	if err := e.b.CommitOps(ctx, []pOp{opProp("k", "i", 1), opEdge("k", "hub", 7)}); err != nil {
		t.Fatalf("CommitOps: %v", err)
	}
	if !ctx.fired.Load() {
		t.Fatal("the interleaved commit never ran")
	}
	if got := minted(e) - before; got != 2 {
		t.Fatalf("%d txids minted, want 2: the buffer was run again after a commit between its ops", got)
	}
	st := readState(t, e.g)
	for _, want := range []string{"N hub [] {v=i100}", "N k [] {i=i1}", "R k-[]->hub w=7 {}"} {
		if !slices.Contains(st.lines, want) {
			t.Fatalf("state lacks %q:\n%v", want, st.lines)
		}
	}
	checkCounts(t, e.g, st)
}

// TestCommitOps_ReadCommittedHazards: a commit lands between op 0 and op 1
// of the buffer; the buffer still commits in one attempt and the final state
// is the one of the two commits applied in order.
func TestCommitOps_ReadCommittedHazards(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		seed  []pOp
		other []pOp
		ours  []pOp
		want  []string // lines the final state holds
		not   []string // line prefixes it must not hold
	}{
		{
			name:  "no lost update of another property",
			seed:  []pOp{opAddNode("hub")},
			other: []pOp{opProp("hub", "v", 100)},
			ours:  []pOp{opProp("k", "i", 1), opProp("hub", "w", 2)},
			want:  []string{"N hub [] {v=i100,w=i2}"},
		},
		{
			name:  "same property: the later commit wins",
			seed:  []pOp{opAddNode("hub")},
			other: []pOp{opProp("hub", "v", 100)},
			ours:  []pOp{opProp("k", "i", 1), opProp("hub", "v", 200)},
			want:  []string{"N hub [] {v=i200}"},
		},
		{
			name:  "no duplicate user key",
			other: []pOp{opLabel("x", "X")},
			ours:  []pOp{opProp("k", "i", 1), opLabel("x", "Y")},
			want:  []string{"N x [X Y] {}"},
		},
		{
			name:  "edge to a node deleted between the ops recreates it",
			seed:  []pOp{opAddNode("d")},
			other: []pOp{opRemoveNode("d")},
			ours:  []pOp{opProp("k", "i", 1), opEdge("k", "d", 3)},
			want:  []string{"N d [] {}", "R k-[]->d w=3 {}"},
		},
		{
			name:  "remove of a node deleted between the ops is a no-op",
			seed:  []pOp{opAddNode("d")},
			other: []pOp{opRemoveNode("d")},
			ours:  []pOp{opProp("k", "i", 1), opRemoveNode("d")},
			want:  []string{"N k [] {i=i1}"},
			not:   []string{"N d "},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := openEnv(t)
			if len(tc.seed) > 0 {
				e.commitOps(t, tc.seed...)
			}
			ctx := betweenOps(t, e, tc.other)
			before := minted(e)
			if err := e.b.CommitOps(ctx, tc.ours); err != nil {
				t.Fatalf("CommitOps: %v", err)
			}
			if !ctx.fired.Load() {
				t.Fatal("the interleaved commit never ran")
			}
			if got := minted(e) - before; got != 2 {
				t.Fatalf("%d txids minted, want 2 (no re-run)", got)
			}
			st := readState(t, e.g)
			for _, w := range tc.want {
				if !slices.Contains(st.lines, w) {
					t.Fatalf("state lacks %q:\n%v", w, st.lines)
				}
			}
			for _, n := range tc.not {
				for _, l := range st.lines {
					if strings.HasPrefix(l, n) {
						t.Fatalf("state holds %q:\n%v", l, st.lines)
					}
				}
			}
			checkCounts(t, e.g, st)
		})
	}
}

// stackHookCtx runs hook once, synchronously, at the first Err call whose
// call stack holds frame: it places another commit inside one op.
type stackHookCtx struct {
	context.Context //nolint:containedctx // a context wrapper: it is the context the commit receives
	frame           string
	hook            func()
	fired           atomic.Bool
}

func (c *stackHookCtx) Err() error {
	if !c.fired.Load() {
		pc := make([]uintptr, 64)
		frames := runtime.CallersFrames(pc[:runtime.Callers(2, pc)])
		for {
			f, more := frames.Next()
			if strings.Contains(f.Function, c.frame) {
				if c.fired.CompareAndSwap(false, true) {
					c.hook()
				}
				break
			}
			if !more {
				break
			}
		}
	}
	return c.Context.Err()
}

// TestCommitOps_DeleteInsideTheEdgeOpIsAConflict: the delete of the edge's
// target commits inside the op that creates the edge, after the op's
// snapshot. The create is refused as a write-write conflict and the buffer
// runs again on a fresh attempt, which recreates the target: no committed
// relationship ever names a deleted node, and the counts stay exact.
func TestCommitOps_DeleteInsideTheEdgeOpIsAConflict(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	e.commitOps(t, opAddNode("d"), opAddNode("k"))
	b, err := pagedcommit.New(e.g)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := &stackHookCtx{Context: t.Context(), frame: "paged.(*Tx[...]).CreateRel", hook: func() {
		if err := b.CommitOps(context.Background(), []pOp{opRemoveNode("d")}); err != nil {
			t.Errorf("the interleaved delete: %v", err)
		}
	}}
	before := minted(e)
	if err := e.b.CommitOps(ctx, []pOp{opEdge("k", "d", 3)}); err != nil {
		t.Fatalf("CommitOps: %v", err)
	}
	if !ctx.fired.Load() {
		t.Fatal("the interleaved delete never ran")
	}
	if got := minted(e) - before; got != 3 {
		t.Fatalf("%d txids minted, want 3 (the delete, the refused attempt, the re-run)", got)
	}
	st := readState(t, e.g)
	for _, want := range []string{"N d [] {}", "R k-[]->d w=3 {}"} {
		if !slices.Contains(st.lines, want) {
			t.Fatalf("state lacks %q:\n%v", want, st.lines)
		}
	}
	checkCounts(t, e.g, st)
}

// TestCommitOps_UniqueHoldsAcrossOps: a UNIQUE value committed between the
// ops is a violation for the buffer's later op, never a second holder.
func TestCommitOps_UniqueHoldsAcrossOps(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	if _, err := e.g.CreateConstraint(t.Context(), paged.ConstraintSpec{
		Name: "u", Token: "A", PropKey: "v", Entity: record.SchemaNodes, Kind: index.ConstraintUnique,
	}); err != nil {
		t.Fatalf("CreateConstraint: %v", err)
	}
	e.commitOps(t, opLabel("a", "A"), opLabel("b", "A"))
	ctx := betweenOps(t, e, []pOp{opProp("a", "v", 7)})
	before := readState(t, e.g)
	err := e.b.CommitOps(ctx, []pOp{opProp("k", "i", 1), opProp("b", "v", 7)})
	var ce *index.ConstraintError
	if !errors.As(err, &ce) {
		t.Fatalf("CommitOps = %v, want a UNIQUE violation", err)
	}
	if !ctx.fired.Load() {
		t.Fatal("the interleaved commit never ran")
	}
	st := readState(t, e.g)
	holders := 0
	for _, l := range st.lines {
		if strings.Contains(l, "v=i7") {
			holders++
		}
	}
	if holders != 1 || st.nodes != before.nodes {
		t.Fatalf("%d holders of v=7 and %d nodes (want 1 and %d): the refused buffer left writes\n%v", holders, st.nodes, before.nodes, st.lines)
	}
	checkCounts(t, e.g, st)
}
