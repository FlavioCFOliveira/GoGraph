package ioerr_test

// The workload mirror: randgen workload steps applied to a paged store and to
// the reference model in lockstep, with an explicit in-flight state, so that
// a store recovered after a crash can be compared with the acknowledged model
// version or that version plus the one change in flight.
//
// model.Driver cannot serve here: it discards the model side of a commit that
// returned an error, so a commit that a crash made durable without
// acknowledging it would read as a phantom write (sprint 384 task 3658
// DECISION). This file is shared, byte for byte, with
// internal/testfw/battery/ioerr.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// outcome is the result of one mirrored workload step.
type outcome uint8

const (
	// committed: the engine acknowledged the step; the model holds it.
	committed outcome = iota + 1
	// rolledBack: the step rolled back, by its workload label or after an
	// operation that failed as labelled; neither side holds it.
	rolledBack
	// aborted: the engine failed before the step's commit was attempted;
	// the step is not committed and the model does not hold it.
	aborted
	// inFlight: the engine's commit (or schema change) returned an error, so
	// the change may or may not be durable; mirror.resolve decides after the
	// next open.
	inFlight
)

// String names the outcome.
func (o outcome) String() string {
	switch o {
	case committed:
		return "committed"
	case rolledBack:
		return "rolled-back"
	case aborted:
		return "aborted"
	case inFlight:
		return "in-flight"
	}
	return fmt.Sprintf("outcome(%d)", uint8(o))
}

// mismatchError is a disagreement between the engine and the model that no
// injected fault explains: an engine (or model) defect. It always fails the
// test.
type mismatchError struct{ msg string }

func (e *mismatchError) Error() string { return "engine and model disagree: " + e.msg }

// mismatchf returns a *mismatchError.
func mismatchf(format string, args ...any) error {
	return &mismatchError{msg: fmt.Sprintf(format, args...)}
}

// isMismatch reports whether err holds a *mismatchError.
func isMismatch(err error) bool {
	var m *mismatchError
	return errors.As(err, &m)
}

// pending is a change whose engine commit returned an error.
type pending struct {
	// commit applies the change to the model and returns its version;
	// false when the model refuses it (it then changes nothing).
	commit func() (uint64, bool)
	// drop discards the change.
	drop func()
}

// mirror applies workload steps to the engine g and the model m. It belongs
// to the test goroutine.
type mirror struct {
	g     *paged.Graph[string, int64]
	m     *model.Graph[string, int64]
	nodes map[randgen.Handle]uint64
	rels  map[randgen.Handle]uint64
	acked uint64
	pend  *pending
}

// newMirror returns a mirror of an empty store; set g before the first step.
func newMirror() *mirror {
	return &mirror{m: model.New[string, int64](), nodes: map[randgen.Handle]uint64{}, rels: map[randgen.Handle]uint64{}}
}

// modelDummyID is the id given to the model when the engine assigned none: an
// engine creation failed and the model call only reports its error class
// (the model transaction is rolled back).
const modelDummyID = 1 << 62

// expectedClass reports whether err is one of the error classes a randgen
// operation labelled ExpectError fails with.
func expectedClass(err error) bool {
	return errors.Is(err, paged.ErrNodeNotFound) || errors.Is(err, paged.ErrRelNotFound) ||
		errors.Is(err, paged.ErrNodeHasRelationships) || errors.Is(err, index.ErrConstraintViolation)
}

// className names the randgen error class of err ("" for none).
func className(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, paged.ErrNodeNotFound):
		return "node not found"
	case errors.Is(err, paged.ErrRelNotFound):
		return "relationship not found"
	case errors.Is(err, paged.ErrNodeHasRelationships):
		return "node has relationships"
	case errors.Is(err, index.ErrConstraintViolation):
		return "constraint violation"
	}
	return "other"
}

// step applies workload step i. A non-nil error is either a *mismatchError
// (fatal) or the engine fault that ended the step with outcome aborted or
// inFlight (or committed, when only the visibility wait failed).
func (mi *mirror) step(ctx context.Context, i int, tx *randgen.Tx) (outcome, error) {
	if mi.pend != nil {
		return 0, mismatchf("step %d: the previous in-flight change was not resolved", i)
	}
	if tx.DDL != nil {
		return mi.ddl(ctx, i, tx.DDL)
	}
	etx, err := mi.g.Begin(ctx)
	if err != nil {
		return aborted, fmt.Errorf("step %d: Begin: %w", i, err)
	}
	mt := mi.m.Begin()
	for j := range tx.Ops {
		op := &tx.Ops[j]
		eerr, merr, mism := mi.apply(ctx, etx, mt, op)
		switch {
		case mism != nil:
			mt.Rollback()
			_ = etx.Rollback(ctx) // the test fails on the mismatch; the engine transaction only has to end
			return 0, mismatchf("step %d op %d %s: %v", i, j, op.Kind, mism)
		case eerr != nil && op.ExpectError && expectedClass(eerr):
			mt.Rollback()
			if className(eerr) != className(merr) {
				_ = etx.Rollback(ctx) // the test fails on the mismatch
				return 0, mismatchf("step %d op %d %s: engine %v, model %v", i, j, op.Kind, eerr, merr)
			}
			if rerr := etx.Rollback(ctx); rerr != nil {
				return aborted, fmt.Errorf("step %d: Rollback after an expected failure: %w", i, rerr)
			}
			return rolledBack, nil
		case eerr != nil:
			mt.Rollback()
			return aborted, errors.Join(fmt.Errorf("step %d op %d %s: %w", i, j, op.Kind, eerr), etx.Rollback(ctx))
		case merr != nil:
			mt.Rollback()
			_ = etx.Rollback(ctx) // the test fails on the mismatch
			return 0, mismatchf("step %d op %d %s: engine succeeded, model refused: %v", i, j, op.Kind, merr)
		case op.ExpectError:
			mt.Rollback()
			_ = etx.Rollback(ctx) // the test fails on the mismatch
			return 0, mismatchf("step %d op %d %s: labelled ExpectError, but the engine and the model succeeded", i, j, op.Kind)
		}
	}
	if tx.Rollback {
		mt.Rollback()
		if err := etx.Rollback(ctx); err != nil {
			return aborted, fmt.Errorf("step %d: Rollback: %w", i, err)
		}
		return rolledBack, nil
	}
	ts, err := etx.CommitTS(ctx)
	if err != nil {
		mi.pend = &pending{commit: func() (uint64, bool) { return mt.Commit(), true }, drop: mt.Rollback}
		return inFlight, fmt.Errorf("step %d: CommitTS: %w", i, err)
	}
	mi.acked = mt.Commit()
	if err := mi.g.AwaitVisible(ctx, ts); err != nil {
		return committed, fmt.Errorf("step %d: AwaitVisible(%d): %w", i, ts, err)
	}
	return committed, nil
}

// ddl applies a schema-change step.
func (mi *mirror) ddl(ctx context.Context, i int, d *randgen.DDL) (outcome, error) {
	if d.Index != nil {
		spec := *d.Index
		if _, err := mi.g.CreateIndex(ctx, spec); err != nil {
			mi.pend = &pending{commit: func() (uint64, bool) {
				v, merr := mi.m.CreateIndex(spec)
				return v, merr == nil
			}, drop: func() {}}
			return inFlight, fmt.Errorf("step %d: CreateIndex(%q): %w", i, spec.Name, err)
		}
		v, err := mi.m.CreateIndex(spec)
		if err != nil {
			return 0, mismatchf("step %d: engine created index %q, model refused: %v", i, spec.Name, err)
		}
		mi.acked = v
		return committed, nil
	}
	spec := *d.Constraint
	_, eerr := mi.g.CreateConstraint(ctx, spec)
	switch {
	case eerr == nil:
		v, merr := mi.m.CreateConstraint(spec)
		if merr != nil {
			return 0, mismatchf("step %d: engine created constraint %q, model refused: %v", i, spec.Name, merr)
		}
		mi.acked = v
		return committed, nil
	case d.ExpectError && errors.Is(eerr, index.ErrConstraintViolation):
		if _, merr := mi.m.CreateConstraint(spec); !errors.Is(merr, index.ErrConstraintViolation) {
			return 0, mismatchf("step %d: engine refused constraint %q (%v), model %v", i, spec.Name, eerr, merr)
		}
		return rolledBack, nil
	}
	mi.pend = &pending{commit: func() (uint64, bool) {
		v, merr := mi.m.CreateConstraint(spec)
		return v, merr == nil
	}, drop: func() {}}
	return inFlight, fmt.Errorf("step %d: CreateConstraint(%q): %w", i, spec.Name, eerr)
}

// apply applies op on the engine, then on the model with the id the engine
// assigned. eerr and merr are the two outcomes; mism a result mismatch on
// success or an unbound handle.
func (mi *mirror) apply(ctx context.Context, et *paged.Tx[string, int64], mt *model.Tx[string, int64], op *randgen.Op) (eerr, merr, mism error) {
	switch op.Kind {
	case randgen.OpCreateNode:
		id, e := et.CreateNode(ctx, op.Labels, op.Props)
		if e != nil {
			return e, mt.CreateNode(modelDummyID, op.Labels, op.Props), nil
		}
		mi.nodes[op.Node] = id
		return nil, mt.CreateNode(id, op.Labels, op.Props), nil
	case randgen.OpCreateKeyedNode:
		id, created, e := et.CreateKeyedNode(ctx, op.Key, op.Labels, op.Props)
		if e != nil {
			_, _, m := mt.CreateKeyedNode(modelDummyID, op.Key, op.Labels, op.Props)
			return e, m, nil
		}
		mid, mcreated, m := mt.CreateKeyedNode(id, op.Key, op.Labels, op.Props)
		mi.nodes[op.Node] = id
		return nil, m, sameResult(m == nil, id, mid, created, mcreated)
	case randgen.OpMergeNode:
		id, created, e := et.MergeNode(ctx, op.Key)
		if e != nil {
			return e, nil, nil
		}
		mid, mcreated, m := mt.MergeNode(id, op.Key)
		mi.nodes[op.Node] = id
		return nil, m, sameResult(m == nil, id, mid, created, mcreated)
	case randgen.OpCreateRel:
		src, ok := mi.nodes[op.Src]
		dst, ok2 := mi.nodes[op.Dst]
		if !ok || !ok2 {
			return nil, nil, fmt.Errorf("node handle %d or %d is not bound", op.Src, op.Dst)
		}
		id, e := et.CreateRel(ctx, src, dst, op.RelType, op.Weight, op.Props)
		if e != nil {
			return e, mt.CreateRel(modelDummyID, src, dst, op.RelType, op.Weight, op.Props), nil
		}
		mi.rels[op.Rel] = id
		return nil, mt.CreateRel(id, src, dst, op.RelType, op.Weight, op.Props), nil
	case randgen.OpSetNodeProperty, randgen.OpRemoveNodeProperty, randgen.OpAddLabel, randgen.OpRemoveLabel,
		randgen.OpDeleteNode, randgen.OpDetachDeleteNode:
		id, ok := mi.nodes[op.Node]
		if !ok {
			return nil, nil, fmt.Errorf("node handle %d is not bound", op.Node)
		}
		return mi.applyNodeOp(ctx, et, mt, op, id)
	}
	id, ok := mi.rels[op.Rel]
	if !ok {
		return nil, nil, fmt.Errorf("relationship handle %d is not bound", op.Rel)
	}
	return mi.applyRelOp(ctx, et, mt, op, id)
}

// applyNodeOp applies an operation on existing node id.
func (mi *mirror) applyNodeOp(ctx context.Context, et *paged.Tx[string, int64], mt *model.Tx[string, int64], op *randgen.Op, id uint64) (eerr, merr, mism error) {
	switch op.Kind {
	case randgen.OpSetNodeProperty:
		return et.SetNodeProperty(ctx, id, op.PropKey, op.Value), mt.SetNodeProperty(id, op.PropKey, op.Value), nil
	case randgen.OpRemoveNodeProperty:
		ok, e := et.RemoveNodeProperty(ctx, id, op.PropKey)
		mok, m := mt.RemoveNodeProperty(id, op.PropKey)
		return e, m, sameFlag(e == nil && m == nil, "removed", ok, mok)
	case randgen.OpAddLabel:
		ok, e := et.AddLabel(ctx, id, op.Label)
		mok, m := mt.AddLabel(id, op.Label)
		return e, m, sameFlag(e == nil && m == nil, "added", ok, mok)
	case randgen.OpRemoveLabel:
		ok, e := et.RemoveLabel(ctx, id, op.Label)
		mok, m := mt.RemoveLabel(id, op.Label)
		return e, m, sameFlag(e == nil && m == nil, "removed", ok, mok)
	case randgen.OpDeleteNode:
		return et.DeleteNode(ctx, id), mt.DeleteNode(id), nil
	}
	return et.DetachDeleteNode(ctx, id), mt.DetachDeleteNode(id), nil
}

// applyRelOp applies an operation on existing relationship id.
func (mi *mirror) applyRelOp(ctx context.Context, et *paged.Tx[string, int64], mt *model.Tx[string, int64], op *randgen.Op, id uint64) (eerr, merr, mism error) {
	switch op.Kind {
	case randgen.OpSetRelProperty:
		return et.SetRelProperty(ctx, id, op.PropKey, op.Value), mt.SetRelProperty(id, op.PropKey, op.Value), nil
	case randgen.OpRemoveRelProperty:
		ok, e := et.RemoveRelProperty(ctx, id, op.PropKey)
		mok, m := mt.RemoveRelProperty(id, op.PropKey)
		return e, m, sameFlag(e == nil && m == nil, "removed", ok, mok)
	case randgen.OpSetRelWeight:
		return et.SetRelWeight(ctx, id, op.Weight), mt.SetRelWeight(id, op.Weight), nil
	case randgen.OpDeleteRel:
		return et.DeleteRel(ctx, id), mt.DeleteRel(id), nil
	}
	return nil, nil, fmt.Errorf("unknown operation kind %d", op.Kind)
}

// sameResult checks the id and created flag of a keyed creation when both
// sides succeeded.
func sameResult(both bool, id, mid uint64, created, mcreated bool) error {
	if both && (id != mid || created != mcreated) {
		return fmt.Errorf("engine returned node %d created=%v, model node %d created=%v", id, created, mid, mcreated)
	}
	return nil
}

// sameFlag checks the changed flag of an operation when both sides succeeded.
func sameFlag(both bool, what string, ok, mok bool) error {
	if both && ok != mok {
		return fmt.Errorf("engine reports %s=%v, model %s=%v", what, ok, what, mok)
	}
	return nil
}

// resolve compares the open store with the acknowledged model version and,
// when they differ and a change is in flight, with that change applied; it
// fails tb when the store equals neither. It reports whether the in-flight
// change was found applied. The in-flight change is resolved either way.
func (mi *mirror) resolve(ctx context.Context, tb testing.TB, when string) bool {
	tb.Helper()
	g := mi.g
	snap := g.BeginRead()
	defer g.EndRead(snap)
	c := &captureTB{TB: tb}
	if model.AssertEqual(ctx, c, mi.m, mi.acked, g, snap) && mi.sameSchema(ctx, c, mi.acked) {
		if p := mi.pend; p != nil {
			mi.pend = nil
			p.drop()
		}
		return false
	}
	if p := mi.pend; p != nil {
		mi.pend = nil
		if v, ok := p.commit(); ok {
			c2 := &captureTB{TB: tb}
			if model.AssertEqual(ctx, c2, mi.m, v, g, snap) && mi.sameSchema(ctx, c2, v) {
				mi.acked = v
				return true
			}
			c.msgs = append(c.msgs, "with the in-flight change applied:")
			c.msgs = append(c.msgs, c2.msgs...)
		}
	}
	tb.Errorf("%s: the store equals neither the acknowledged model version %d (Durability) nor that version plus the change in flight (Atomicity):\n%s",
		when, mi.acked, strings.Join(c.msgs, "\n"))
	return false
}

// sameSchema reports whether the store has the indexes and constraints of model version v, all of them
// ONLINE, and no other; model.AssertEqual looks at those of the model alone. A CREATE whose answer the
// crash took away may be in the store.
func (mi *mirror) sameSchema(ctx context.Context, tb testing.TB, v uint64) bool {
	tb.Helper()
	view, ok := mi.m.At(v)
	if !ok {
		tb.Errorf("the model has no version %d", v)
		return false
	}
	var want, got []string
	for _, x := range view.Indexes() {
		want = append(want, fmt.Sprintf("index %s state %d", x.Name, record.SchemaOnline))
	}
	for _, x := range view.Constraints() {
		want = append(want, fmt.Sprintf("constraint %s state %d", x.Name, record.SchemaOnline))
	}
	for def, err := range mi.g.Components().Schema.All(ctx) {
		if err != nil {
			tb.Errorf("read the schema: %v", err)
			return false
		}
		kind := "index"
		if def.Kind == record.SchemaConstraint {
			kind = "constraint"
		}
		got = append(got, fmt.Sprintf("%s %s state %d", kind, def.Name, def.State))
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(want, got) {
		tb.Errorf("the store has the definitions %q, the model version %d %q", got, v, want)
		return false
	}
	return true
}

// captureTB records the errors model.AssertEqual reports instead of failing
// the test, so a second candidate version can be tried.
type captureTB struct {
	testing.TB
	msgs []string
}

func (c *captureTB) Helper()           {}
func (c *captureTB) Error(args ...any) { c.msgs = append(c.msgs, fmt.Sprint(args...)) }
func (c *captureTB) Errorf(format string, args ...any) {
	c.msgs = append(c.msgs, fmt.Sprintf(format, args...))
}

// awaitRollbacks waits until the rollback pool of g has ended every rollback
// it was given since the open (recovery losers and runtime hand-offs), and
// fails tb when one fail-stopped the store or the wait exceeds a minute.
func awaitRollbacks(ctx context.Context, tb testing.TB, g *paged.Graph[string, int64]) {
	tb.Helper()
	pool := g.Components().Rollback
	deadline := time.Now().Add(time.Minute)
	for {
		st := pool.Stats()
		if st.Failed > 0 {
			tb.Fatalf("the rollback pool fail-stopped the store: %+v (%v)", st, pool.Err())
		}
		if st.Queued == 0 && st.Completed+st.Abandoned >= st.Losers+st.HandedOff {
			return
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			tb.Fatalf("the rollback pool did not drain: %+v", st)
		}
		time.Sleep(time.Millisecond)
	}
}

// settleRollback waits until no write transaction holds a stream of g, on which
// none is open: a rollback that met a fault has then ended on the background pool,
// or has stopped the store. RollbackStats do not tell: Completed also counts the
// rollbacks that ended in their caller.
func settleRollback(ctx context.Context, tb testing.TB, g *paged.Graph[string, int64]) {
	tb.Helper()
	c := g.Components()
	for deadline := time.Now().Add(time.Minute); c.Status.Stats().StreamsHeld > 0 && c.Rollback.Err() == nil; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) || ctx.Err() != nil {
			tb.Fatalf("a rollback did not end: %+v", c.Rollback.Stats())
		}
	}
}

// workload returns a random workload of at least txs transactions with
// deletes, label changes, rollbacks and schema changes (randgen.Workload).
func workload(r *rand.Rand, txs, maxValueBytes int) []randgen.Tx {
	return randgen.Workload(r, randgen.WorkloadSpec{Txs: txs, RollbackProb: 0.1, DDLProb: 0.05, MaxValueBytes: maxValueBytes})
}
