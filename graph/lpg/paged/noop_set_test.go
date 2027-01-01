package paged_test

// noop_set_test.go — setting a property to the value it already holds writes
// nothing: no record version, no undo, no claim. Before the fix spliceBlock
// reported every set as a change, so the no-op stamped the node with the
// writer's txid and a peer writing the node was refused with a serialization
// conflict (example 37 ladder row L06, noop_set_over_peer_committed, task
// 3488).

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

func TestSetSameValueIsNoWrite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	g := openKeyed(t)
	var id uint64
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		var err error
		id, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{
			{Key: "b", Value: lpg.StringValue("b00")},
			{Key: "n", Value: lpg.Int64Value(7)},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	stamp := func() uint64 {
		var nb record.NodeBuffer
		rec, err := g.Components().Nodes.Read(ctx, id, &nb)
		if err != nil {
			t.Fatal(err)
		}
		return rec.Slot.Header.Stamp
	}
	before := stamp()

	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []paged.Property{{Key: "b", Value: lpg.StringValue("b00")}, {Key: "n", Value: lpg.Int64Value(7)}} {
		if err := tx.SetNodeProperty(ctx, id, p.Key, p.Value); err != nil {
			t.Fatal(err)
		}
	}
	if got := stamp(); got != before {
		t.Errorf("an identical set restamped the node: %#x, was %#x", got, before)
	}
	// A peer writes the node while the no-op transaction is open: nothing of
	// the node is claimed, so the peer commits.
	if err := g.Update(ctx, func(p *paged.Tx[string, int64]) error {
		return p.SetNodeProperty(ctx, id, "b", lpg.StringValue("b01"))
	}); err != nil {
		t.Errorf("peer write after a no-op set: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Errorf("commit of the no-op transaction: %v", err)
	}

	// A different value is still a write.
	before = stamp()
	if err := g.Update(ctx, func(p *paged.Tx[string, int64]) error {
		return p.SetNodeProperty(ctx, id, "n", lpg.Int64Value(8))
	}); err != nil {
		t.Fatal(err)
	}
	if stamp() == before {
		t.Error("a changed value did not write a new version")
	}
}
