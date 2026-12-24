package model

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
)

// txOps is the write surface of paged.Tx the driver applies operations
// through. *paged.Tx implements it; the package's tests wrap it to inject
// engine defects.
type txOps[N comparable, W any] interface {
	CreateNode(ctx context.Context, labels []string, props []paged.Property) (uint64, error)
	CreateKeyedNode(ctx context.Context, key N, labels []string, props []paged.Property) (uint64, bool, error)
	MergeNode(ctx context.Context, key N) (uint64, bool, error)
	CreateRel(ctx context.Context, src, dst uint64, relType string, w W, props []paged.Property) (uint64, error)
	SetNodeProperty(ctx context.Context, id uint64, key string, v value.PropertyValue) error
	RemoveNodeProperty(ctx context.Context, id uint64, key string) (bool, error)
	SetRelProperty(ctx context.Context, id uint64, key string, v value.PropertyValue) error
	RemoveRelProperty(ctx context.Context, id uint64, key string) (bool, error)
	SetRelWeight(ctx context.Context, id uint64, w W) error
	AddLabel(ctx context.Context, id uint64, label string) (bool, error)
	RemoveLabel(ctx context.Context, id uint64, label string) (bool, error)
	DeleteRel(ctx context.Context, id uint64) error
	DeleteNode(ctx context.Context, id uint64) error
	DetachDeleteNode(ctx context.Context, id uint64) error
}

// errExpectedFailure ends a transaction function after an operation that
// failed on both sides, as its workload label expects.
var errExpectedFailure = errors.New("model: operation failed as expected")

// Driver applies randgen workloads to a paged.Graph and to a model Graph in
// lockstep. Every operation runs on the engine first, then on the model with
// the ids the engine assigned; the two outcomes must have the same error
// class (errors.Is on paged.ErrNodeNotFound, paged.ErrRelNotFound,
// paged.ErrNodeHasRelationships, index.ErrConstraintViolation), the same
// result (ids, created and changed flags), and must agree with the
// operation's randgen.Op.ExpectError label. Workload keys and weights convert
// to N and W, so N's underlying type is string and W's int64.
//
// Committed transactions alternate between paged.Graph.UpdateTS and
// paged.Graph.Begin with paged.Tx.CommitTS; rolled-back ones use Begin and
// paged.Tx.Rollback; schema changes run through paged.Graph.CreateIndex and
// CreateConstraint.
//
// A Driver belongs to one goroutine and assumes it is the only writer of
// both graphs.
type Driver[N ~string, W ~int64] struct {
	m     *Graph[N, W]
	g     *paged.Graph[N, W]
	nodes map[randgen.Handle]uint64
	rels  map[randgen.Handle]uint64
	acked uint64
	steps int
	wrap  func(txOps[N, W]) txOps[N, W]
	// failed counts the operations and schema changes that failed on both
	// sides as labelled, by error class, for the tests' coverage checks.
	failed map[string]int
}

// NewDriver returns a driver of the model m and the engine g. Both must hold
// the same state — normally both empty — and the driver must be their only
// writer.
func NewDriver[N ~string, W ~int64](m *Graph[N, W], g *paged.Graph[N, W]) *Driver[N, W] {
	return &Driver[N, W]{m: m, g: g, nodes: map[randgen.Handle]uint64{}, rels: map[randgen.Handle]uint64{}, acked: m.Version(), failed: map[string]int{}}
}

// Acked returns the model version of the last commit or schema change the
// engine acknowledged; the engine's state then equals that version.
func (d *Driver[N, W]) Acked() uint64 { return d.acked }

// Run applies every step of w in order; it stops at the first failure.
func (d *Driver[N, W]) Run(ctx context.Context, w []randgen.Tx) error {
	for i := range w {
		if err := d.Apply(ctx, &w[i]); err != nil {
			return err
		}
	}
	return nil
}

// Apply applies one workload step. It returns nil when the engine and the
// model agreed with each other and with the step's labels, an error
// describing the first disagreement otherwise. After a disagreement the
// driver's graphs no longer correspond and must not be used further.
func (d *Driver[N, W]) Apply(ctx context.Context, tx *randgen.Tx) error {
	d.steps++
	switch {
	case tx.DDL != nil:
		return d.applyDDL(ctx, tx.DDL)
	case tx.Rollback:
		return d.applyRollback(ctx, tx.Ops)
	case d.steps%2 == 0:
		return d.applyUpdate(ctx, tx.Ops)
	default:
		return d.applyBegin(ctx, tx.Ops)
	}
}

// engineTx returns the write surface the driver uses for tx.
func (d *Driver[N, W]) engineTx(tx *paged.Tx[N, W]) txOps[N, W] {
	if d.wrap != nil {
		return d.wrap(tx)
	}
	return tx
}

// applyUpdate runs ops in paged.Graph.UpdateTS and commits them on both
// sides. The transaction function restarts the model transaction on every
// attempt, as UpdateTS may run it more than once.
func (d *Driver[N, W]) applyUpdate(ctx context.Context, ops []randgen.Op) error {
	var mt *Tx[N, W]
	var mismatch error
	_, err := d.g.UpdateTS(ctx, func(tx *paged.Tx[N, W]) error {
		if mt != nil {
			mt.Rollback()
		}
		mt = d.m.Begin()
		failed, err := d.applyOps(ctx, d.engineTx(tx), mt, ops)
		if err != nil {
			mismatch = err
			return err
		}
		if failed {
			return errExpectedFailure
		}
		return nil
	})
	switch {
	case mismatch != nil:
		mt.Rollback()
		return mismatch
	case err != nil:
		if mt != nil {
			mt.Rollback()
		}
		return fmt.Errorf("model: step %d: UpdateTS: %w", d.steps, err)
	}
	d.acked = mt.Commit()
	return nil
}

// applyBegin runs ops in an explicit engine transaction and commits it.
func (d *Driver[N, W]) applyBegin(ctx context.Context, ops []randgen.Op) error {
	tx, err := d.g.Begin(ctx)
	if err != nil {
		return fmt.Errorf("model: step %d: Begin: %w", d.steps, err)
	}
	mt := d.m.Begin()
	failed, err := d.applyOps(ctx, d.engineTx(tx), mt, ops)
	if err != nil || failed {
		mt.Rollback()
		if rerr := tx.Rollback(ctx); rerr != nil {
			err = errors.Join(err, fmt.Errorf("model: step %d: Rollback: %w", d.steps, rerr))
		}
		if err == nil {
			err = fmt.Errorf("model: step %d: committed transaction failed as its labels expect, which a committed step never does", d.steps)
		}
		return err
	}
	ts, err := tx.CommitTS(ctx)
	if err != nil {
		mt.Rollback()
		return fmt.Errorf("model: step %d: CommitTS: %w", d.steps, err)
	}
	if err := d.g.AwaitVisible(ctx, ts); err != nil {
		mt.Rollback()
		return fmt.Errorf("model: step %d: AwaitVisible(%d): %w", d.steps, ts, err)
	}
	d.acked = mt.Commit()
	return nil
}

// applyRollback runs ops in an explicit engine transaction, then rolls both
// sides back.
func (d *Driver[N, W]) applyRollback(ctx context.Context, ops []randgen.Op) error {
	tx, err := d.g.Begin(ctx)
	if err != nil {
		return fmt.Errorf("model: step %d: Begin: %w", d.steps, err)
	}
	mt := d.m.Begin()
	_, err = d.applyOps(ctx, d.engineTx(tx), mt, ops)
	mt.Rollback()
	if rerr := tx.Rollback(ctx); rerr != nil {
		err = errors.Join(err, fmt.Errorf("model: step %d: Rollback: %w", d.steps, rerr))
	}
	return err
}

// applyDDL runs a schema change on both sides.
func (d *Driver[N, W]) applyDDL(ctx context.Context, ddl *randgen.DDL) error {
	if ddl.Index != nil {
		if _, err := d.g.CreateIndex(ctx, *ddl.Index); err != nil {
			return fmt.Errorf("model: step %d: engine CreateIndex(%q): %w", d.steps, ddl.Index.Name, err)
		}
		v, err := d.m.CreateIndex(*ddl.Index)
		if err != nil {
			return fmt.Errorf("model: step %d: model CreateIndex(%q): %w", d.steps, ddl.Index.Name, err)
		}
		d.acked = v
		return nil
	}
	spec := ddl.Constraint
	_, eerr := d.g.CreateConstraint(ctx, *spec)
	v, merr := d.m.CreateConstraint(*spec)
	what := fmt.Sprintf("step %d: CreateConstraint(%q on :%s(%s))", d.steps, spec.Name, spec.Token, spec.PropKey)
	if err := d.compare(what, ddl.ExpectError, eerr, merr); err != nil {
		return err
	}
	if merr == nil {
		d.acked = v
	} else {
		d.failed["CreateConstraint "+errClass(eerr)]++
	}
	return nil
}

// errClass names the class of an operation's outcome.
func errClass(err error) string {
	switch {
	case err == nil:
		return "success"
	case errors.Is(err, paged.ErrNodeNotFound):
		return "node not found"
	case errors.Is(err, paged.ErrRelNotFound):
		return "relationship not found"
	case errors.Is(err, paged.ErrNodeHasRelationships):
		return "node has relationships"
	case errors.Is(err, index.ErrConstraintViolation):
		return "constraint violation"
	case errors.Is(err, ErrIDInUse):
		return "engine id still live in the model"
	}
	return "unclassified error"
}

// compare checks one outcome: the engine's and the model's error classes
// must be equal, a recognised class, and agree with the workload label.
func (d *Driver[N, W]) compare(what string, expectErr bool, eerr, merr error) error {
	ec, mc := errClass(eerr), errClass(merr)
	switch {
	case ec != mc:
		return fmt.Errorf("model: %s: engine %s (%w), model %s (%w)", what, ec, eerr, mc, merr)
	case ec == "unclassified error" || ec == "engine id still live in the model":
		return fmt.Errorf("model: %s: %s: engine %w, model %w", what, ec, eerr, merr)
	case (eerr != nil) != expectErr:
		return fmt.Errorf("model: %s: randgen labels ExpectError=%v, but the engine and the model agree on %s (engine %w)",
			what, expectErr, ec, eerr)
	}
	return nil
}

// node returns the id bound to node handle h.
func (d *Driver[N, W]) node(h randgen.Handle) (uint64, error) {
	id, ok := d.nodes[h]
	if !ok {
		return 0, fmt.Errorf("model: step %d: node handle %d is not bound", d.steps, h)
	}
	return id, nil
}

// rel returns the id bound to relationship handle h.
func (d *Driver[N, W]) rel(h randgen.Handle) (uint64, error) {
	id, ok := d.rels[h]
	if !ok {
		return 0, fmt.Errorf("model: step %d: relationship handle %d is not bound", d.steps, h)
	}
	return id, nil
}

// applyOps applies ops in order on et and mt. failed reports that an
// operation failed on both sides as labelled, which ends the transaction;
// err reports a disagreement.
func (d *Driver[N, W]) applyOps(ctx context.Context, et txOps[N, W], mt *Tx[N, W], ops []randgen.Op) (failed bool, err error) {
	for i := range ops {
		op := &ops[i]
		eerr, merr, err := d.applyOp(ctx, et, mt, op)
		if err != nil {
			return false, fmt.Errorf("model: step %d op %d %s: %w", d.steps, i, describe(op), err)
		}
		if err := d.compare(fmt.Sprintf("step %d op %d %s", d.steps, i, describe(op)), op.ExpectError, eerr, merr); err != nil {
			return false, err
		}
		if eerr != nil {
			d.failed[errClass(eerr)]++
			return true, nil
		}
	}
	return false, nil
}

// applyOp applies op on et, then on mt. eerr and merr are the two outcomes;
// err reports a result mismatch on success (ids, flags) or an unbound handle.
func (d *Driver[N, W]) applyOp(ctx context.Context, et txOps[N, W], mt *Tx[N, W], op *randgen.Op) (eerr, merr, err error) {
	switch op.Kind {
	case randgen.OpCreateNode:
		id, e := et.CreateNode(ctx, op.Labels, op.Props)
		if e != nil {
			return e, mt.checkCreate(op.Labels, op.Props), nil
		}
		d.nodes[op.Node] = id
		return nil, mt.CreateNode(id, op.Labels, op.Props), nil
	case randgen.OpCreateKeyedNode:
		id, created, e := et.CreateKeyedNode(ctx, N(op.Key), op.Labels, op.Props)
		if e != nil {
			return e, mt.checkCreateKeyed(N(op.Key), op.Labels, op.Props), nil
		}
		mid, mcreated, m := mt.CreateKeyedNode(id, N(op.Key), op.Labels, op.Props)
		d.nodes[op.Node] = id
		return nil, m, sameResult(m == nil, id, mid, created, mcreated)
	case randgen.OpMergeNode:
		id, created, e := et.MergeNode(ctx, N(op.Key))
		if e != nil {
			return e, nil, nil
		}
		mid, mcreated, m := mt.MergeNode(id, N(op.Key))
		d.nodes[op.Node] = id
		return nil, m, sameResult(m == nil, id, mid, created, mcreated)
	case randgen.OpCreateRel:
		src, err := d.node(op.Src)
		if err != nil {
			return nil, nil, err
		}
		dst, err := d.node(op.Dst)
		if err != nil {
			return nil, nil, err
		}
		id, e := et.CreateRel(ctx, src, dst, op.RelType, W(op.Weight), op.Props)
		if e != nil {
			return e, mt.checkCreateRel(src, dst), nil
		}
		d.rels[op.Rel] = id
		return nil, mt.CreateRel(id, src, dst, op.RelType, W(op.Weight), op.Props), nil
	case randgen.OpSetNodeProperty, randgen.OpRemoveNodeProperty, randgen.OpAddLabel, randgen.OpRemoveLabel,
		randgen.OpDeleteNode, randgen.OpDetachDeleteNode:
		id, err := d.node(op.Node)
		if err != nil {
			return nil, nil, err
		}
		return d.applyNodeOp(ctx, et, mt, op, id)
	default:
		id, err := d.rel(op.Rel)
		if err != nil {
			return nil, nil, err
		}
		return d.applyRelOp(ctx, et, mt, op, id)
	}
}

// applyNodeOp applies an operation on existing node id.
func (d *Driver[N, W]) applyNodeOp(ctx context.Context, et txOps[N, W], mt *Tx[N, W], op *randgen.Op, id uint64) (eerr, merr, err error) {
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
	default: // OpDetachDeleteNode
		return et.DetachDeleteNode(ctx, id), mt.DetachDeleteNode(id), nil
	}
}

// applyRelOp applies an operation on existing relationship id.
func (d *Driver[N, W]) applyRelOp(ctx context.Context, et txOps[N, W], mt *Tx[N, W], op *randgen.Op, id uint64) (eerr, merr, err error) {
	switch op.Kind {
	case randgen.OpSetRelProperty:
		return et.SetRelProperty(ctx, id, op.PropKey, op.Value), mt.SetRelProperty(id, op.PropKey, op.Value), nil
	case randgen.OpRemoveRelProperty:
		ok, e := et.RemoveRelProperty(ctx, id, op.PropKey)
		mok, m := mt.RemoveRelProperty(id, op.PropKey)
		return e, m, sameFlag(e == nil && m == nil, "removed", ok, mok)
	case randgen.OpSetRelWeight:
		return et.SetRelWeight(ctx, id, W(op.Weight)), mt.SetRelWeight(id, W(op.Weight)), nil
	case randgen.OpDeleteRel:
		return et.DeleteRel(ctx, id), mt.DeleteRel(id), nil
	}
	return nil, nil, fmt.Errorf("unknown operation kind %d", op.Kind)
}

// sameResult checks the id and created flag of a keyed creation when both
// sides succeeded (both).
func sameResult(both bool, id, mid uint64, created, mcreated bool) error {
	if both && (id != mid || created != mcreated) {
		return fmt.Errorf("engine returned node %d created=%v, model node %d created=%v", id, created, mid, mcreated)
	}
	return nil
}

// sameFlag checks the changed flag of an operation when both sides
// succeeded (both).
func sameFlag(both bool, what string, ok, mok bool) error {
	if !both || ok == mok {
		return nil
	}
	return fmt.Errorf("engine reports %s=%v, model %s=%v", what, ok, what, mok)
}

// describe renders op with the fields its kind uses.
func describe(op *randgen.Op) string {
	var b strings.Builder
	b.WriteString(op.Kind.String())
	switch op.Kind {
	case randgen.OpCreateNode, randgen.OpCreateKeyedNode:
		fmt.Fprintf(&b, "(node h%d key=%q labels=%q props=%s)", op.Node, op.Key, op.Labels, describeProps(op.Props))
	case randgen.OpMergeNode:
		fmt.Fprintf(&b, "(node h%d key=%q)", op.Node, op.Key)
	case randgen.OpCreateRel:
		fmt.Fprintf(&b, "(rel h%d h%d-[:%q w=%d]->h%d props=%s)", op.Rel, op.Src, op.RelType, op.Weight, op.Dst, describeProps(op.Props))
	case randgen.OpSetNodeProperty:
		fmt.Fprintf(&b, "(node h%d %q=%s)", op.Node, op.PropKey, formatValue(op.Value))
	case randgen.OpRemoveNodeProperty:
		fmt.Fprintf(&b, "(node h%d %q)", op.Node, op.PropKey)
	case randgen.OpSetRelProperty:
		fmt.Fprintf(&b, "(rel h%d %q=%s)", op.Rel, op.PropKey, formatValue(op.Value))
	case randgen.OpRemoveRelProperty:
		fmt.Fprintf(&b, "(rel h%d %q)", op.Rel, op.PropKey)
	case randgen.OpSetRelWeight:
		fmt.Fprintf(&b, "(rel h%d w=%d)", op.Rel, op.Weight)
	case randgen.OpAddLabel, randgen.OpRemoveLabel:
		fmt.Fprintf(&b, "(node h%d %q)", op.Node, op.Label)
	case randgen.OpDeleteRel:
		fmt.Fprintf(&b, "(rel h%d)", op.Rel)
	default:
		fmt.Fprintf(&b, "(node h%d)", op.Node)
	}
	if op.ExpectError {
		b.WriteString(" [ExpectError]")
	}
	return clip(b.String())
}

// describeProps renders a property list in order.
func describeProps(props []paged.Property) string {
	m := make(map[string]value.PropertyValue, len(props))
	for _, p := range props {
		m[p.Key] = p.Value
	}
	return formatProps(m)
}
