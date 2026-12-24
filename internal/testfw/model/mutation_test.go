package model

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
)

// recorder is a testing.TB that records Errorf instead of failing, so a test
// can assert that AssertEqual reports a defect.
type recorder struct {
	testing.TB
	msgs []string
}

func (r *recorder) Errorf(format string, args ...any) {
	r.msgs = append(r.msgs, fmt.Sprintf(format, args...))
}

// mutant wraps a paged transaction and corrupts the first call of one
// operation: the engine defect a mutation row injects.
type mutant struct {
	txOps[string, int64]
	kind randgen.OpKind
	done *bool
}

func (x mutant) fire(k randgen.OpKind) bool {
	if x.kind != k || *x.done {
		return false
	}
	*x.done = true
	return true
}

// SetNodeProperty drops the write (OpSetNodeProperty mutant).
func (x mutant) SetNodeProperty(ctx context.Context, id uint64, key string, v value.PropertyValue) error {
	if x.fire(randgen.OpSetNodeProperty) {
		return nil
	}
	return x.txOps.SetNodeProperty(ctx, id, key, v)
}

// CreateNode adds a stray label to the created node (OpCreateNode mutant).
func (x mutant) CreateNode(ctx context.Context, labels []string, props []paged.Property) (uint64, error) {
	id, err := x.txOps.CreateNode(ctx, labels, props)
	if err == nil && x.fire(randgen.OpCreateNode) {
		_, err = x.AddLabel(ctx, id, strayLabel)
	}
	return id, err
}

// DeleteRel skips the delete (OpDeleteRel mutant).
func (x mutant) DeleteRel(ctx context.Context, id uint64) error {
	if x.fire(randgen.OpDeleteRel) {
		return nil
	}
	return x.txOps.DeleteRel(ctx, id)
}

// strayLabel is the label the CreateNode mutant adds; no workload uses it.
const strayLabel = "Stray"

// Handles of the mutation scenario, far above any randgen handle.
const (
	hA randgen.Handle = 1 << 30
	hB randgen.Handle = hA + 1
	hC randgen.Handle = hA + 2
	hR randgen.Handle = hA
)

// TestDuel_DetectsEngineDefects applies a random workload, a fixed setup of
// nodes hA, hB and relationship hR, then one operation through an engine
// wrapper that corrupts it, and requires AssertEqual to fail with a message
// naming the corrupted entity.
func TestDuel_DetectsEngineDefects(t *testing.T) {
	testfw.Begin(t)
	cases := []struct {
		kind   randgen.OpKind
		op     randgen.Op
		entity func(d *Driver[string, int64]) string // the key the report must name
	}{
		{
			kind:   randgen.OpSetNodeProperty,
			op:     randgen.Op{Kind: randgen.OpSetNodeProperty, Node: hA, PropKey: "mut", Value: value.Int64Value(42)},
			entity: func(d *Driver[string, int64]) string { return nodeKey(d.nodes[hA]) + ":" },
		},
		{
			kind:   randgen.OpCreateNode,
			op:     randgen.Op{Kind: randgen.OpCreateNode, Node: hC, Labels: []string{"M"}},
			entity: func(d *Driver[string, int64]) string { return labelKey(strayLabel, d.nodes[hC]) + ":" },
		},
		{
			kind:   randgen.OpDeleteRel,
			op:     randgen.Op{Kind: randgen.OpDeleteRel, Rel: hR},
			entity: func(d *Driver[string, int64]) string { return relKey(d.rels[hR]) + ":" },
		},
	}
	for _, tc := range cases {
		t.Run(tc.kind.String(), func(t *testing.T) {
			env := testfw.Begin(t)
			ctx := t.Context()
			g := openEngine(t, env)
			m := New[string, int64]()
			d := NewDriver(m, g)
			if err := d.Run(ctx, workload(env.Rand(), 100)); err != nil {
				t.Fatal(err)
			}
			setup := randgen.Tx{Ops: []randgen.Op{
				{Kind: randgen.OpCreateNode, Node: hA, Labels: []string{"M"}},
				{Kind: randgen.OpCreateNode, Node: hB},
				{Kind: randgen.OpCreateRel, Rel: hR, Src: hA, Dst: hB, RelType: "MT", Weight: 1},
			}}
			if err := d.Apply(ctx, &setup); err != nil {
				t.Fatal(err)
			}
			if !assertNow(t, m, g, d.Acked()) {
				t.FailNow()
			}
			fired := false
			d.wrap = func(tx txOps[string, int64]) txOps[string, int64] {
				return mutant{txOps: tx, kind: tc.kind, done: &fired}
			}
			step := randgen.Tx{Ops: []randgen.Op{tc.op}}
			if err := d.Apply(ctx, &step); err != nil {
				t.Fatal(err)
			}
			d.wrap = nil
			if !fired {
				t.Fatal("the mutant did not fire")
			}
			rec := &recorder{TB: t}
			if assertNow(rec, m, g, d.Acked()) || len(rec.msgs) == 0 {
				t.Fatalf("AssertEqual missed the %v mutant", tc.kind)
			}
			msg := strings.Join(rec.msgs, "\n")
			if want := tc.entity(d); !strings.Contains(msg, want) {
				t.Fatalf("AssertEqual report does not name %q:\n%s", want, msg)
			}
			t.Logf("report:\n%s", msg)
		})
	}
}
