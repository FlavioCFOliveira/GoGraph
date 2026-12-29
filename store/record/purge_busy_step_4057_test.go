package record_test

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestLargeVersionPurgeMeetsABusyPage: in the last step of the purge of a large version the
// space-map page is busy. The pass ends after it has cut the version from its chain, and the next
// one visits the same undo record again: in the middle of a chain and at its head, with indexed
// long values, while other writers take the freed pages and ids.
func TestLargeVersionPurgeMeetsABusyPage(t *testing.T) {
	env := testfw.Begin(t)
	ctx, r := t.Context(), env.Rand()
	hr := env.Fork()
	dir := create4057(t)
	o := opts4057()
	var c *paged.Components
	var armed atomic.Bool
	var blocked, frees atomic.Int64
	ready := make(chan struct{})
	g, comp := openWith4057(t, dir, o, func(at record.Step) {
		<-ready
		if at != record.StepFree {
			return
		}
		frees.Add(1)
		if !armed.Load() || hr.IntN(3) > 0 {
			return
		}
		held := make(chan struct{})
		go func() {
			f, err := c.Pager.LatchExclusive(ctx, pagefile.FileKindProps, 2)
			close(held)
			if err != nil {
				return
			}
			time.Sleep(2 * time.Millisecond)
			c.Frames.ExclusiveRelease(f)
			blocked.Add(1)
		}()
		<-held
	})
	c = comp
	close(ready)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for i, k := range []string{"p0", "p1", "p3"} {
		_, err := g.CreateIndex(ctx, paged.IndexSpec{Name: fmt.Sprint("i", i), Token: "L", PropKey: k, Entity: record.SchemaNodes, Kind: 2})
		must(err)
	}
	_, err := g.CreateConstraint(ctx, paged.ConstraintSpec{Name: "u", Token: "L", PropKey: "u", Entity: record.SchemaNodes, Kind: index.ConstraintUnique})
	must(err)
	armed.Store(true)
	uniq := int64(0)
	props := func() []paged.Property {
		uniq++
		ps := long4057(10+r.IntN(20), string(rune('a'+r.IntN(4))))
		return append(ps, paged.Property{Key: "u", Value: value.Int64Value(uniq)}, paged.Property{Key: "p3", Value: value.StringValue(strings.Repeat("z", 1+r.IntN(5000)))})
	}
	nodes := make([]uint64, 5)
	make1 := func(i int) {
		must(g.Update(ctx, func(tx *tx4057) (err error) { nodes[i], err = tx.CreateNode(ctx, []string{"L"}, props()); return err }))
	}
	for i := range nodes {
		make1(i)
	}
	rounds := 12
	if testfw.Layer() >= testfw.Soak {
		rounds = 60
	}
	for round := range rounds {
		var end func()
		if r.IntN(2) == 0 { // the versions pile up, and purge meets them in the middle of the chain
			s := g.BeginRead()
			end = func() { g.EndRead(s) }
		}
		for range 6 {
			i := r.IntN(len(nodes))
			switch r.IntN(6) {
			case 0:
				must(g.Update(ctx, func(tx *tx4057) error { return tx.DetachDeleteNode(ctx, nodes[i]) }))
				make1(i)
			case 1:
				must(g.Update(ctx, func(tx *tx4057) error {
					return tx.SetNodeProperty(ctx, nodes[i], "p1", value.Int64Value(int64(r.IntN(3))))
				}))
			case 2:
				tx, err := g.Begin(ctx)
				must(err)
				must(tx.SetNodeProperties(ctx, nodes[i], props()))
				must(tx.Rollback(ctx))
			default:
				must(g.Update(ctx, func(tx *tx4057) error { return tx.SetNodeProperties(ctx, nodes[i], props()) }))
			}
		}
		if end != nil {
			end()
		}
		if round%10 == 9 {
			purged4057(t, c)
		}
	}
	armed.Store(false)
	purged4057(t, c)
	st := c.Purger.Stats()
	must(c.Close(ctx))
	if n := sound4057(t, dir, "in the end"); n != 0 {
		t.Errorf("%d pages stay RETIRED", n)
	}
	t.Logf("%d last steps, the page was busy in %d; passes ended by a busy page %d", frees.Load(), blocked.Load(), st.Busy)
	if blocked.Load() < 10 || st.Busy == 0 {
		t.Error("the case proves nothing")
	}
}
