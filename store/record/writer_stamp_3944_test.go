package record_test

import (
	"context"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// TestInFlightWriterDoesNotDelayOlderVersion: an operation that reads the
// committed version under an in-flight one checks that the writer has not been
// rolled back. New writes of that writer are no reason to start again: a
// writer that writes the node at every read of the committed version, and
// before every purge record, made purge give up after 64 attempts, which stops
// it until the store is opened again, and made index purge and readers repeat
// for as long as it kept writing.
func TestInFlightWriterDoesNotDelayOlderVersion(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	c := g.Components()
	node3940(ctx, t, g)
	label := labelToken3940(ctx, t, g, "L")
	edge := edge3940(ctx, t, g)
	big := paged.Property{Key: "big", Value: value.StringValue(strings.Repeat("e", 3*record.BigValueBytes))}

	ip, err := index.NewPurger(c.Indexes, noPurge3940{})
	must3940(t, err)
	rp, err := record.NewSlotPurger(record.SlotPurgerConfig{
		Nodes: c.Nodes, Chains: c.Chains, Free: c.FreeIDs, Undo: c.Undo, Status: c.Status,
	})
	must3940(t, err)
	purge := func(p undo.RecordPurger, tx undo.PurgeTx, rec *undo.Record) func(context.Context, uint64) error {
		return func(ctx context.Context, _ uint64) error { _, err := p.PurgeRecord(ctx, tx, rec); return err }
	}
	hub := node3940(ctx, t, g)
	commit3940(ctx, t, g, func(tx *tx3940) error {
		for range threshold(g) + 1 {
			spoke, err := tx.CreateNode(ctx, nil, nil)
			if err != nil {
				return err
			}
			if _, err := tx.CreateRel(ctx, hub, spoke, "T", 1, nil); err != nil {
				return err
			}
		}
		return nil
	})
	removeP := func(id uint64) func(*tx3940) error {
		return func(tx *tx3940) error { _, err := tx.RemoveNodeProperty(ctx, id, "p"); return err }
	}
	commit3940(ctx, t, g, removeP(hub)) // out of the long run and back, as in TestDensePlacement…
	commit3940(ctx, t, g, set3940(ctx, hub, "p", committed3940))

	const (
		most  = 8   // writes one operation may meet
		limit = 100 // writes after which the writer stops, so that a failing test ends
	)
	for _, tc := range []struct {
		name string
		// op returns the operation to run; ptx and rec are the superseded
		// update of the node, for a purger.
		op func(ptx undo.PurgeTx, rec *undo.Record) func(ctx context.Context, id uint64) error
	}{
		{"record purge", func(ptx undo.PurgeTx, rec *undo.Record) func(context.Context, uint64) error {
			return purge(rp, ptx, rec)
		}},
		{"index purge", func(ptx undo.PurgeTx, rec *undo.Record) func(context.Context, uint64) error {
			return purge(ip, ptx, rec)
		}},
		{"index re-check", func(undo.PurgeTx, *undo.Record) func(context.Context, uint64) error {
			return func(ctx context.Context, id uint64) error {
				_, err := ip.PurgeRecord(ctx, undo.PurgeTx{State: undo.TxRolledBack}, &undo.Record{
					Kind: undo.KindIndexBit, TreeID: btree.TreeLabelIndex,
					KeyWords: [2]uint64{uint64(label)<<32 | 1, id >> 6}, Bit: uint8(id & 63),
				})
				return err
			}
		}},
		{"node", func(undo.PurgeTx, *undo.Record) func(context.Context, uint64) error {
			return func(ctx context.Context, id uint64) error {
				s := g.BeginRead()
				defer g.EndRead(s)
				_, _, err := c.Vis.Node(ctx, id, g.PagedView(s).(*paged.ReadView[int, float64]).Snapshot(), new(record.VisBuffer))
				return err
			}
		}},
		{"node labels", func(undo.PurgeTx, *undo.Record) func(context.Context, uint64) error {
			return func(ctx context.Context, id uint64) error {
				s := g.BeginRead()
				defer g.EndRead(s)
				_, _, err := c.Vis.NodeLabels(ctx, id, g.PagedView(s).(*paged.ReadView[int, float64]).Snapshot(), new(record.VisBuffer))
				return err
			}
		}},
		{"dense placement", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, run := hub, func(ctx context.Context, id uint64) error {
				creator := begin3940(ctx, t, g, func(*tx3940) error { return nil })
				spoke, err := creator.CreateNode(ctx, nil, nil)
				must3940(t, err)
				_, err = creator.CreateRel(ctx, id, spoke, "T", 1, nil)
				must3940(t, creator.Rollback(ctx))
				return err
			}
			// The writer moves the body into the slot in one write, so that only
			// the committed version is read from a run, and writes it there again.
			moves := removeP(id)
			again := func(tx *tx3940, n int) error { return tx.SetNodeProperty(ctx, id, "n", value.Int64Value(int64(n%2))) }
			if tc.op != nil {
				id = node3940(ctx, t, g, big)
				ptx, rec := superseded3940(ctx, t, g, id, func(tx *tx3940) error {
					if _, err := tx.RemoveNodeProperty(ctx, id, "big"); err != nil {
						return err
					}
					return set3940(ctx, id, "p", edge)(tx)
				})
				run = tc.op(ptx, &rec)
				moves = func(tx *tx3940) error { _, err := tx.RemoveLabel(ctx, id, "L"); return err }
				again = func(tx *tx3940, n int) error {
					return set3940(ctx, id, "p", strings.Repeat(string(rune('x'+n%2)), len(edge)))(tx)
				}
			}
			writer := moved3940(ctx, t, g, id, moves)
			writes, busy := 0, false
			write := func(got uint64) {
				if got != id || busy || writes == limit {
					return
				}
				busy = true
				defer func() { busy = false }()
				writes++
				writer.NextStatement() // else the write replaces the last one in place
				must3940(t, again(writer, writes))
			}
			record.SetOnRunCopy(c.Nodes, func(got uint64, copied bool) {
				if copied {
					write(got)
				}
			})
			record.SetOnStep(c.Dyn, func(at record.Step, got uint64) {
				if at == record.StepPurge {
					write(got)
				}
			})
			t.Cleanup(func() { record.SetOnRunCopy(c.Nodes, nil); record.SetOnStep(c.Dyn, nil) })
			err := run(ctx, id)
			record.SetOnRunCopy(c.Nodes, nil)
			record.SetOnStep(c.Dyn, nil)
			if err != nil {
				t.Errorf("after %d writes of the in-flight writer: %v", writes, err)
			}
			if writes == 0 || writes > most {
				t.Errorf("the operation met %d writes of the in-flight writer, want 1 to %d", writes, most)
			}
			must3940(t, writer.Rollback(ctx))
		})
	}
}
