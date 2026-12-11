package lpg

// life_withdrawal_window_test.go — an existence verdict taken while a peer's
// aborted node-life records are being withdrawn is never undone by that
// withdrawal, and the withdrawal never deletes another transaction's records
// (rmp #3362).
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// lwPath is how B's abort reaches the node-life withdrawal.
type lwPath int

const (
	lwWriteSet lwPath = iota // B's write set: [Graph.reclaimAbortedLifeOf]
	lwSweep                  // the full sweep: [Graph.reclaimAbortedLife]
)

func (p lwPath) String() string { return [...]string{"writeset", "sweep"}[p] }

var lwPaths = []lwPath{lwWriteSet, lwSweep}

// lwSeq runs ops in order, as one transaction's statement.
func lwSeq(ops ...wvOp) func(WriteView[string, float64]) error {
	return func(w WriteView[string, float64]) error {
		for _, o := range ops {
			if err := o.run(w); err != nil {
				return err
			}
		}
		return nil
	}
}

// lwOp returns the wvOps entry named name.
func lwOp(t *testing.T, name string) wvOp {
	t.Helper()
	for _, o := range wvOps {
		if o.name == name {
			return o
		}
	}
	t.Fatalf("unknown op %q", name)
	return wvOp{}
}

// lwSetup returns the wvSetups entry named name.
func lwSetup(t *testing.T, name string) func(WriteView[string, float64]) error {
	t.Helper()
	for _, s := range wvSetups {
		if s.name == name {
			return s.run
		}
	}
	t.Fatalf("unknown setup %q", name)
	return nil
}

var lwAddEdge = wvOp{"AddEdge", func(w WriteView[string, float64]) error { return w.AddEdge("x", "y", 1) }}

// lwAbortB runs b as a durable apply whose durable step fails, so its abort
// withdraws what it wrote. On lwSweep, B is marked as a transaction an
// untransacted writer adopted ([mvcc.TouchedAmbient]), so its abort takes the
// full sweep rather than its write set.
func lwAbortB(t *testing.T, g *Graph[string, float64], b func(WriteView[string, float64]) error, path lwPath) {
	t.Helper()
	err := g.ApplyDurable(context.Background(), func(wtx WriteTx) error {
		if path == lwSweep {
			wtx.w.tx.Touch(mvcc.TouchedAmbient)
		}
		return b(g.Writer(wtx))
	}, func() error { return errWVInjected })
	if !errors.Is(err, errWVInjected) {
		t.Fatalf("B returned %v, want its injected durable-step failure", err)
	}
}

// lwExplicit is A as an explicit transaction whose statement runs inside a hook,
// on its own goroutine — the hook runs on B's, inside a write bracket — and
// which ends after B has returned: its end may need what B's abort still holds.
type lwExplicit struct {
	tx  WriteTx
	err error
}

func (e *lwExplicit) statement(g *Graph[string, float64], a wvOp) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.tx = g.BeginVersionedTx()
		e.err = g.ApplyInVersionedTx(context.Background(), e.tx, func(w WriteTx) error { return a.run(g.Writer(w)) })
	}()
	<-done
}

func (e *lwExplicit) end(g *Graph[string, float64]) error {
	err := e.err
	if err == nil {
		err = e.tx.Err()
	}
	g.EndVersionedTx(e.tx)
	return err
}

// lwDirect runs a as a direct write's implicit transaction, whole, on its own
// goroutine, and waits for it.
func lwDirect(g *Graph[string, float64], a wvOp) error {
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		err = a.run(g.Writer(WriteTx{}))
	}()
	<-done
	return err
}

// lwSerial is the state and error the serial history "B aborted, A committed"
// leaves: A alone over the setup.
func lwSerial(t *testing.T, setup func(WriteView[string, float64]) error, a wvOp) (string, error) {
	t.Helper()
	ref := wvNew(t, setup)
	err := wvCommit(ref, a)
	return wvDump(ref), err
}

// lwVerdict checks A's outcome: refused and the state untouched, or admitted
// with the serial result.
func lwVerdict(t *testing.T, g *Graph[string, float64], errA error, setupDump, want string, wantErr error) {
	t.Helper()
	got := wvDump(g)
	refused := errors.Is(errA, mvcc.ErrSerializationConflict) || errors.Is(errA, ErrDirectWriteConflict)
	switch {
	case refused:
		if got != setupDump {
			t.Fatalf("refused A changed the state\n--- setup ---\n%s--- got ---\n%s", setupDump, got)
		}
	case (errA != nil) != (wantErr != nil):
		t.Fatalf("A returned %v, serial returned %v", errA, wantErr)
	case errA != nil:
		if got != setupDump {
			t.Fatalf("failed A changed the state\n--- setup ---\n%s--- got ---\n%s", setupDump, got)
		}
	case got != want:
		t.Fatalf("A was admitted but the state != serial\n--- serial ---\n%s--- got ---\n%s", want, got)
	}
	lwStoredAgrees(t, g)
	// Every writer here carries its transaction, so none may have resolved one
	// through the graph's ambient slot: that resolution is what sends an abort
	// to the full sweep in production (rmp #3362, F1 reachability).
	if n := g.stamp.TakeAmbient(); n != 0 {
		t.Fatalf("%d version(s) resolved their transaction through the ambient slot", n)
	}
}

// lwBetweenPasses runs a, as an explicit transaction, between the two halves
// of the withdrawal of B's aborted node-life records ([Graph.lifeWithdrawalHookForTest])
// and checks the outcome against the serial history.
func lwBetweenPasses(t *testing.T, path lwPath, setupName string, b func(WriteView[string, float64]) error, a wvOp) {
	t.Helper()
	setup := lwSetup(t, setupName)
	want, wantErr := lwSerial(t, setup, a)
	g := wvNew(t, setup)
	// Drop the setup's committed life records (no reader is open), so B's
	// records are x's only ones and nothing else refuses or answers for A.
	g.ReclaimNow()
	setupDump := wvDump(g)
	var fired atomic.Bool
	var ea lwExplicit
	g.lifeWithdrawalHookForTest = func() {
		if fired.CompareAndSwap(false, true) {
			ea.statement(g, a)
		}
	}
	lwAbortB(t, g, b, path)
	g.lifeWithdrawalHookForTest = nil
	if !fired.Load() {
		t.Fatal("B's abort withdrew no node-life record: the window was not driven")
	}
	lwVerdict(t, g, ea.end(g), setupDump, want, wantErr)
}

// TestLifeWithdrawal_ExistenceVerdictInsideTheWithdrawalIsNotLost runs a write
// of a node's existence inside the withdrawal of a peer's aborted write of the
// same node, at the one point [Graph.lifeWithdrawalHookForTest] marks: between
// the two halves of the withdrawal, the tombstone flip and the record deletion.
//
// The withdrawal used to delete the aborted records first and flip the bitmap
// second. In between, the bitmap still carried the aborted write's answer and no
// record refused anyone, so a removal found the node "already dead" and was
// admitted with nothing to do, and the flip then brought the node back: the
// removal was acknowledged and lost. TestWriteViewNoOpOverInFlight_SameOp met it
// once under -race (RemoveNode, explicit mode). The creation side lost an
// AddNode or a Revive the same way.
//
// The verdict must match the serial history "peer aborted, this write
// committed", or the write must be refused and leave the state untouched. It
// is checked for B's write-set withdrawal and for the full sweep.
func TestLifeWithdrawal_ExistenceVerdictInsideTheWithdrawalIsNotLost(t *testing.T) {
	cases := []struct{ setup, op string }{
		{"x labelled, edge with metadata", "RemoveNode"},
		{"x,y alive", "RemoveNode"},
		{"x dead", "AddNode"},
		{"x dead", "Revive"},
	}
	for _, path := range lwPaths {
		for _, c := range cases {
			t.Run(path.String()+"/"+c.setup+"/"+c.op, func(t *testing.T) {
				op := lwOp(t, c.op)
				lwBetweenPasses(t, path, c.setup, op.run, op)
			})
		}
	}
}

// TestLifeWithdrawal_PairVerdictIsNotLost is the window for a B that wrote a
// birth AND a death on the node (rmp #2949): the rollback shape (died, then
// born) on a live node, and a revival or first creation followed by a removal
// (born, then died). The plan reads the pair as one observation, and the flip it
// plans is the state before B.
func TestLifeWithdrawal_PairVerdictIsNotLost(t *testing.T) {
	cases := []struct {
		name, setup string
		b           []string
		a           string
	}{
		{"remove+revive", "x,y alive", []string{"RemoveNode", "Revive"}, "RemoveNode"},
		{"revive+remove", "x dead", []string{"Revive", "RemoveNode"}, "AddNode"},
		{"create+remove", "empty", []string{"AddNode", "RemoveNode"}, "AddNode"},
	}
	for _, path := range lwPaths {
		for _, c := range cases {
			t.Run(path.String()+"/"+c.name+"/"+c.a, func(t *testing.T) {
				var bs []wvOp
				for _, n := range c.b {
					bs = append(bs, lwOp(t, n))
				}
				lwBetweenPasses(t, path, c.setup, lwSeq(bs...), lwOp(t, c.a))
			})
		}
	}
}

// TestLifeWithdrawal_UnbornCreationVerdictIsNotLost is the window for a B whose
// aborted write was the node's FIRST creation, so the withdrawal leaves it
// unborn, under an A that creates it through [Graph.internEndpoint]: AddNode,
// AddEdge and SetNodeLabel.
func TestLifeWithdrawal_UnbornCreationVerdictIsNotLost(t *testing.T) {
	for _, path := range lwPaths {
		for _, a := range []wvOp{lwOp(t, "AddNode"), lwAddEdge, lwOp(t, "SetNodeLabel")} {
			t.Run(path.String()+"/"+a.name, func(t *testing.T) {
				lwBetweenPasses(t, path, "empty", lwOp(t, "AddNode").run, a)
			})
		}
	}
}

// TestLifeWithdrawal_WritesOverAbortedRemovalAreNotLost is the window for a B
// that removed a live node, under an A that writes the node's existence, a label,
// a property or an edge.
func TestLifeWithdrawal_WritesOverAbortedRemovalAreNotLost(t *testing.T) {
	as := []wvOp{lwOp(t, "AddNode"), lwOp(t, "SetNodeLabel"), lwOp(t, "SetNodeProperty"), lwAddEdge}
	for _, path := range lwPaths {
		for _, a := range as {
			t.Run(path.String()+"/"+a.name, func(t *testing.T) {
				lwBetweenPasses(t, path, "x labelled, edge with metadata", lwOp(t, "RemoveNode").run, a)
			})
		}
	}
}

// TestLifeWithdrawal_NodeAlreadyWithdrawn runs A on x after the withdrawal of a
// multi-node B has finished x and before it has finished the rest
// ([Graph.lifeWithdrawnHookForTest]), as an explicit transaction and as a
// direct write. x is then final — its records gone and its bitmap flipped — so
// A is admitted and must reach the serial result.
//
// Every A here is one the withdrawal's state admits. An A refused there — a
// removal of x after B removed it, which B's adjacency claims, withdrawn after
// the node-life records, still refuse — would abort, and a direct write's abort
// waits for the sweeper slot B holds while it waits for A: a deadlock of the
// test's making, which no production caller can build.
func TestLifeWithdrawal_NodeAlreadyWithdrawn(t *testing.T) {
	cases := []struct {
		name, setup string
		b           []string
		a           string
	}{
		{"remove x,y", "x,y alive", []string{"RemoveNode", "RemoveNodeY"}, "SetNodeLabel"},
		{"remove x,y", "x,y alive", []string{"RemoveNode", "RemoveNodeY"}, "SetNodeProperty"},
		{"revive x, remove y", "x dead", []string{"Revive", "RemoveNodeY"}, "AddNode"},
		{"revive x, remove y", "x dead", []string{"Revive", "RemoveNodeY"}, "RemoveNode"},
	}
	removeY := wvOp{"RemoveNodeY", func(w WriteView[string, float64]) error { _, _ = w.RemoveNode("y"); return nil }}
	for _, mode := range []wvMode{wvExplicit, wvDirect} {
		for _, c := range cases {
			t.Run(mode.String()+"/"+c.name+"/"+c.a, func(t *testing.T) {
				var bs []wvOp
				for _, n := range c.b {
					if n == removeY.name {
						bs = append(bs, removeY)
						continue
					}
					bs = append(bs, lwOp(t, n))
				}
				a := lwOp(t, c.a)
				setup := lwSetup(t, c.setup)
				want, wantErr := lwSerial(t, setup, a)
				g := wvNew(t, setup)
				setupDump := wvDump(g)
				xID, ok := g.adj.Mapper().Lookup("x")
				if !ok {
					t.Fatal("x is not interned")
				}
				var fired atomic.Bool
				var ea lwExplicit
				var errA error
				g.lifeWithdrawnHookForTest = func(id graph.NodeID) {
					if id != xID || !fired.CompareAndSwap(false, true) {
						return
					}
					if mode == wvExplicit {
						ea.statement(g, a)
						return
					}
					errA = lwDirect(g, a)
				}
				lwAbortB(t, g, lwSeq(bs...), lwWriteSet)
				g.lifeWithdrawnHookForTest = nil
				if !fired.Load() {
					t.Fatal("B's withdrawal never finished x: the window was not driven")
				}
				if mode == wvExplicit {
					errA = ea.end(g)
				}
				if errors.Is(errA, mvcc.ErrSerializationConflict) || errors.Is(errA, ErrDirectWriteConflict) {
					t.Fatalf("A was refused (%v) on a node the withdrawal had finished", errA)
				}
				lwVerdict(t, g, errA, setupDump, want, wantErr)
			})
		}
	}
}

// TestLifeWithdrawal_ReaderInsideTheWithdrawal reads x's existence as of a
// snapshot taken before B and of one taken inside the withdrawal, between its
// two halves. Both must report x as it was before B: B aborted. The old order
// let a reader with no record left fall back to a bitmap that still carried B's
// answer — the read a checkpoint capture makes ([Graph.NodeExistsAsOf]) — when
// B's records were x's only ones.
func TestLifeWithdrawal_ReaderInsideTheWithdrawal(t *testing.T) {
	cases := []struct{ setup, b string }{
		{"x,y alive", "RemoveNode"},
		{"x dead", "Revive"},
	}
	for _, path := range lwPaths {
		for _, c := range cases {
			t.Run(path.String()+"/"+c.setup+"/"+c.b, func(t *testing.T) {
				g := wvNew(t, lwSetup(t, c.setup))
				// No reader is open, so this drops the setup's committed life
				// records: inside the withdrawal, B's records are then x's only
				// ones, and a reader that finds none falls back to the bitmap.
				g.ReclaimNow()
				xID, _ := g.adj.Mapper().Lookup("x")
				want := !g.IsTombstoned(xID)
				before := g.BeginRead()
				defer g.EndRead(before)
				var fired atomic.Bool
				var gotBefore, gotInside bool
				g.lifeWithdrawalHookForTest = func() {
					if !fired.CompareAndSwap(false, true) {
						return
					}
					inside := g.BeginRead()
					gotBefore = g.NodeExistsAsOf(xID, before)
					gotInside = g.NodeExistsAsOf(xID, inside)
					g.EndRead(inside)
				}
				lwAbortB(t, g, lwOp(t, c.b).run, path)
				g.lifeWithdrawalHookForTest = nil
				if !fired.Load() {
					t.Fatal("B's abort withdrew no node-life record: the window was not driven")
				}
				if gotBefore != want || gotInside != want {
					t.Fatalf("x exists as of the earlier snapshot=%v, as of one inside the withdrawal=%v; want %v (B aborted)",
						gotBefore, gotInside, want)
				}
			})
		}
	}
}

// TestLifeWithdrawal_LaterAbortIsLeftToItsOwner is the audit's F1 interleaving.
//
// B writes x's existence and aborts; before B's withdrawal takes the sweeper
// slot, a full sweep ([Graph.withdrawAbortedAllLocked], which an abort adopted
// by an untransacted writer runs) withdraws B's records. T then writes x's
// existence, so B's withdrawal finds T's record in flight and plans nothing for
// it. T aborts between B's two passes and waits for the slot. B's second pass
// must leave T's record alone: deleting it without the flip its plan never made
// left T's aborted write in the bitmap with no record, and T's own withdrawal,
// finding nothing, could not undo it. B and T both aborted, so x must end as it
// began.
func TestLifeWithdrawal_LaterAbortIsLeftToItsOwner(t *testing.T) {
	cases := []struct{ setup, op string }{
		{"x,y alive", "RemoveNode"},
		{"x dead", "AddNode"},
	}
	for _, c := range cases {
		t.Run(c.setup+"/"+c.op, func(t *testing.T) {
			op := lwOp(t, c.op)
			g := wvNew(t, lwSetup(t, c.setup))
			setupDump := wvDump(g)
			ctx := context.Background()

			// Hold the sweeper slot, so B's abort marks its record and then
			// waits for the slot before withdrawing anything.
			g.vac.acquireSweeper()
			held := true
			defer func() {
				if held {
					g.vac.releaseSweeper()
				}
			}()
			var infoB atomic.Pointer[commitInfo]
			doneB := make(chan error, 1)
			go func() {
				doneB <- g.ApplyDurable(ctx, func(wtx WriteTx) error {
					err := op.run(g.Writer(wtx))
					infoB.Store(wtx.w.tx.OpenRecord())
					return err
				}, func() error { return errWVInjected })
			}()
			if err := lwAwait("B's record to abort", func() bool {
				i := infoB.Load()
				return i != nil && i.TS() == mvcc.AbortedTS
			}); err != nil {
				t.Fatal(err)
			}
			// The full sweep withdraws B's records while B waits for the slot.
			g.withdrawAbortedAllLocked()

			// T writes x, with no record left to refuse it.
			txT := g.BeginVersionedTx()
			if err := g.ApplyInVersionedTx(ctx, txT, func(w WriteTx) error { return op.run(g.Writer(w)) }); err != nil {
				t.Fatalf("T: %v", err)
			}
			if err := txT.Err(); err != nil {
				t.Fatalf("T was refused: %v", err)
			}
			infoT := txT.w.tx.OpenRecord()
			if infoT == nil {
				t.Fatal("T recorded no version")
			}

			// T aborts between B's two passes, and waits for the slot B holds.
			var fired atomic.Bool
			doneT := make(chan struct{})
			g.lifeWithdrawalHookForTest = func() {
				if !fired.CompareAndSwap(false, true) {
					return
				}
				doomForTest(txT)
				go func() {
					defer close(doneT)
					g.EndVersionedTx(txT)
				}()
				// On B's goroutine: report, never t.Fatal.
				if err := lwAwait("T's record to abort", func() bool { return infoT.TS() == mvcc.AbortedTS }); err != nil {
					t.Error(err)
				}
			}
			held = false
			g.vac.releaseSweeper()
			if errB := <-doneB; !errors.Is(errB, errWVInjected) {
				t.Fatalf("B returned %v, want its injected durable-step failure", errB)
			}
			if !fired.Load() {
				t.Fatal("B's withdrawal did not run its passes over x: the interleaving was not driven")
			}
			// T's own withdrawal runs the hook too (a no-op after the first
			// call), so it is cleared only once T has ended.
			<-doneT
			g.lifeWithdrawalHookForTest = nil
			if got := wvDump(g); got != setupDump {
				t.Fatalf("B and T both aborted, but x did not end as it began\n--- setup ---\n%s--- got ---\n%s", setupDump, got)
			}
			lwStoredAgrees(t, g)
			if n := g.stamp.TakeAmbient(); n != 0 {
				t.Fatalf("%d version(s) resolved their transaction through the ambient slot", n)
			}
		})
	}
}

// lwStoredAgrees checks, once every transaction has ended, that the stored
// tombstone bitmap — what writers decide from — agrees with the newest committed
// existence of x and y, which readers resolve through the life records and
// which wvDump shows. A withdrawal that deletes an aborted record without its
// flip leaves the two apart while wvDump alone can still look right: a
// committed record of the node still answers for readers.
func lwStoredAgrees(t *testing.T, g *Graph[string, float64]) {
	t.Helper()
	for _, k := range []string{"x", "y"} {
		id, ok := g.adj.Mapper().Lookup(k)
		if !ok {
			continue
		}
		if stored, committed := g.IsTombstonedStored(id), g.IsTombstoned(id); stored != committed {
			t.Fatalf("%s: stored tombstone=%v but committed tombstone=%v with every transaction ended", k, stored, committed)
		}
	}
}

// lwAwait waits until cond holds: a state another goroutine reaches without
// blocking on the caller. The bound only turns a hang into an error.
func lwAwait(what string, cond func() bool) error {
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %s", what)
		}
		runtime.Gosched()
	}
	return nil
}
