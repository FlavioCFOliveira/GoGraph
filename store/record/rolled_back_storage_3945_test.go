package record_test

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// purged3945 is a purge that meets a version of an in-flight transaction.
type purged3945 struct {
	name   string
	target undo.TargetKind
	at     record.Step // the read before which the transaction rolls back
	purger undo.RecordPurger
	// update is the committed update purge handles.
	update func(set func(key, v string) func(*tx3940) error, remove func(key string) func(*tx3940) error) func(*tx3940) error
	// recheck makes purge re-check a rolled-back index insert of value live
	// instead.
	recheck bool
	// partly stops the rollback after it undid the newest version and freed its
	// storage: the head is then another version of the same transaction.
	partly bool
}

// TestPurgeOfRolledBackStorage: a purger reads the storage of a version that
// an in-flight transaction wrote — a relationship's run, a chained property
// block — after the transaction's rollback freed it and another record took it.
// The page is valid and belongs to another record; purge must not report
// corruption, which stops it until the store is opened again. Every such read
// of the operation is preceded by the rollback in turn.
func TestPurgeOfRolledBackStorage(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openDense(t, denseModes[0])
	c := g.Components()
	for _, ix := range []paged.IndexSpec{
		{Name: "n", Token: "L", PropKey: "a", Entity: record.SchemaNodes, Kind: 2},         // btree
		{Name: "r", Token: "T", PropKey: "a", Entity: record.SchemaRelationships, Kind: 4}, // relationship btree
	} {
		if _, err := g.CreateIndex(ctx, ix); err != nil {
			t.Fatal(err)
		}
	}
	held := g.BeginRead() // holds the background purge off
	t.Cleanup(func() { g.EndRead(held) })

	rels, err := c.Rels.PurgeTarget(c.Chains, c.Dense)
	must3940(t, err)
	rp, err := record.NewSlotPurger(record.SlotPurgerConfig{
		Nodes: c.Nodes, Chains: c.Chains, Free: c.FreeIDs, Undo: c.Undo, Rels: rels, Status: c.Status,
	})
	must3940(t, err)
	ip, err := index.NewPurger(c.Indexes, noPurge3940{})
	must3940(t, err)

	type ops = func(set func(key, v string) func(*tx3940) error, remove func(key string) func(*tx3940) error) func(*tx3940) error
	grow := ops(func(set func(key, v string) func(*tx3940) error, _ func(string) func(*tx3940) error) func(*tx3940) error {
		return set("q", strings.Repeat("d", 400))
	})
	drop := ops(func(_ func(key, v string) func(*tx3940) error, remove func(string) func(*tx3940) error) func(*tx3940) error {
		return remove("a") // no version from here on has the value of the entry
	})
	for _, tc := range []purged3945{
		{"index purge/relationship run", undo.TargetRel, record.StepRelRun, ip, drop, false, false},
		{"index purge/relationship block", undo.TargetRel, record.StepChain, ip, drop, false, false},
		{"index purge/node block", undo.TargetNode, record.StepChain, ip, drop, false, false},
		{"index re-check/relationship run", undo.TargetRel, record.StepRelRun, ip, drop, true, false},
		{"index re-check/relationship block", undo.TargetRel, record.StepChain, ip, drop, true, false},
		{"index re-check/node block", undo.TargetNode, record.StepChain, ip, drop, true, false},
		{"index purge/relationship run, partly", undo.TargetRel, record.StepRelRun, ip, drop, false, true},
		{"index purge/relationship block, partly", undo.TargetRel, record.StepChain, ip, drop, false, true},
		{"index purge/node block, partly", undo.TargetNode, record.StepChain, ip, drop, false, true},
		{"index re-check/node block, partly", undo.TargetNode, record.StepChain, ip, drop, true, true},
		{"record purge/relationship block", undo.TargetRel, record.StepChain, rp, grow, false, false},
		{"record purge/node block", undo.TargetNode, record.StepChain, rp, grow, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) { purgeRolledBack3945(ctx, t, g, &tc) })
	}
}

func purgeRolledBack3945(ctx context.Context, t *testing.T, g *graph3940, tc *purged3945) {
	c := g.Components()
	const live = "live"
	for k := 0; ; k++ {
		var id uint64
		props := []paged.Property{{Key: "a", Value: value.StringValue(live)}, {Key: "p", Value: value.StringValue(committed3940)}}
		commit3940(ctx, t, g, func(tx *tx3940) error {
			n, err := tx.CreateNode(ctx, []string{"L"}, props)
			if err != nil || tc.target == undo.TargetNode {
				id = n
				return err
			}
			id, err = tx.CreateRel(ctx, n, n, "T", 1, props)
			return err
		})
		set := func(key, v string) func(*tx3940) error {
			return func(tx *tx3940) error {
				if tc.target == undo.TargetNode {
					return tx.SetNodeProperty(ctx, id, key, value.StringValue(v))
				}
				return tx.SetRelProperty(ctx, id, key, value.StringValue(v))
			}
		}
		remove := func(key string) func(*tx3940) error {
			return func(tx *tx3940) (err error) {
				if tc.target == undo.TargetNode {
					_, err = tx.RemoveNodeProperty(ctx, id, key)
				} else {
					_, err = tx.RemoveRelProperty(ctx, id, key)
				}
				return err
			}
		}
		ts := commit3940(ctx, t, g, tc.update(set, remove))
		ptr := func() undo.Ptr {
			if tc.target == undo.TargetNode {
				r, err := c.Nodes.Read(ctx, id, new(record.NodeBuffer))
				must3940(t, err)
				return r.Slot.Header.UndoPtr
			}
			r, err := c.Rels.Read(ctx, id, new(record.RelBuffer))
			must3940(t, err)
			return r.Slot.Header.UndoPtr
		}()
		var rb undo.ReadBuffer
		rec, err := c.Undo.Read(ctx, ptr, undo.Expect{Kind: undo.KindUpdate, TargetKind: tc.target, TargetID: id}, &rb)
		must3940(t, err)
		ptx := undo.PurgeTx{TxID: rec.TxID, CommitTS: ts, State: undo.TxCommitted}
		if tc.recheck {
			ptx, rec = undo.PurgeTx{State: undo.TxRolledBack}, noFlipInsert3945(ctx, t, g, tc.target, live, id)
		}

		// The writer writes the entity in several versions: in runs, then with
		// a property block too long for the record.
		writer := begin3940(ctx, t, g, func(tx *tx3940) error {
			writes := 3
			if tc.at == record.StepChain {
				writes = 24
			}
			for i := range writes {
				tx.NextStatement()
				if err := set("w"+strconv.Itoa(i), strings.Repeat("w", 900))(tx); err != nil {
					return err
				}
			}
			return nil
		})
		reads, fired := 0, false
		// A partial rollback runs on its own goroutine and stops before it
		// restores the second version.
		undone, stopped, resume := 0, make(chan struct{}), make(chan struct{})
		ended := make(chan error, 1)
		record.SetOnStep(c.Dyn, func(at record.Step, got uint64) {
			if tc.partly && at == record.StepRestore && got == id {
				undone++
				if undone == 2 { // the rollback's goroutine only
					close(stopped)
					<-resume
				}
				return
			}
			if at != tc.at || got != id || fired { // in this order: purge calls the seam for other ids
				return
			}
			reads++
			if reads <= k {
				return
			}
			fired = true
			if tc.partly {
				go func() { ended <- writer.Rollback(ctx) }()
				<-stopped
				return
			}
			must3940(t, writer.Rollback(ctx))
			// Other nodes take the freed runs and pages.
			commit3940(ctx, t, g, func(tx *tx3940) error {
				for range 3 {
					other, err := tx.CreateNode(ctx, nil, nil)
					if err != nil {
						return err
					}
					for i := range 24 {
						if err := set3940(ctx, other, "w"+strconv.Itoa(i), strings.Repeat("o", 900))(tx); err != nil {
							return err
						}
					}
				}
				return nil
			})
		})
		_, err = tc.purger.PurgeRecord(ctx, ptx, &rec)
		if fired && tc.partly {
			close(resume)
			must3940(t, <-ended)
		}
		record.SetOnStep(c.Dyn, nil)
		if err != nil {
			t.Errorf("rollback before read %d: %v", k, err)
		}
		if !fired {
			must3940(t, writer.Rollback(ctx))
			if k == 0 && !strings.HasPrefix(tc.name, "record purge") {
				t.Error("the purge made no such read") // record purge needs none of a version it does not free
			}
			return
		}
		if t.Failed() {
			return
		}
	}
}

// noFlipInsert3945 returns the no-flip IDXINS record of value v of entity id
// (store/index logNoFlipInsert), as a rolled-back write of the value leaves it.
func noFlipInsert3945(ctx context.Context, t *testing.T, g *graph3940, target undo.TargetKind, v string, id uint64) undo.Record {
	t.Helper()
	e := index.EntityNode
	var token uint32
	if target == undo.TargetNode {
		token = labelToken3940(ctx, t, g, "L")
	} else {
		rt, ok, err := g.TokenIDs().RelType(ctx, "T")
		if err != nil || !ok {
			t.Fatalf("type T: %v, %v", ok, err)
		}
		e, token = index.EntityRel, uint32(rt)+1 // lpg ids are token ids − 1
	}
	ixs := g.Components().Indexes.Indexed(e, token)
	if len(ixs) != 1 {
		t.Fatalf("%d indexes, want 1", len(ixs))
	}
	key, _, err := index.AppendEntryKey([]byte{0}, value.StringValue(v), id)
	must3940(t, err)
	return undo.Record{Kind: undo.KindIndexInsert, TreeID: ixs[0].Def().TreeID, Key: key}
}
