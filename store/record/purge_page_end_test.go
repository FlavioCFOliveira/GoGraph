package record_test

import (
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// fullPage4057 commits a transaction whose undo ends exactly at the end of a page of a stream
// that no other transaction has used, and one after it on another stream. Purge cannot move the
// head of the first stream before it gets another transaction.
func fullPage4057(t *testing.T, g *graph4057) {
	t.Helper()
	ctx := t.Context()
	last, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := last.CreateNode(ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	update4057(t, g, func(tx *tx4057) error {
		for range 226 { // with the header of the transaction they fill a page (undo purge_deferred_test.go)
			if _, err := tx.CreateNode(ctx, nil, nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err := last.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

// passes4057 waits until purge has passed everything committed, for some seconds only, and fails
// when the case was not the one to test.
func passes4057(t *testing.T, c *paged.Components, when string) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); c.Purger.PurgedThrough() < c.Clock.ReadTS() || c.Reclaimer.Stats().Held > 0; time.Sleep(time.Millisecond) {
		c.Purger.Notify()
		if time.Now().After(end) {
			t.Fatalf("%s: purge has passed %d of %d and %d pages are held: %+v", when, c.Purger.PurgedThrough(), c.Clock.ReadTS(), c.Reclaimer.Stats().Held, c.Purger.Stats())
		}
	}
	if s := c.Purger.Stats(); s.Deferred == 0 {
		t.Fatalf("%s: no head was deferred, so nothing is tested: %+v", when, s)
	}
}

// TestPurgePassesAFullUndoPage: a transaction whose undo ends at the end of a page is purged, and
// purge has to say so although the head of its stream cannot move yet. It stopped there for as
// long as that stream got no other transaction, and pages that wait for purge to pass an open,
// the ones of a large version whose purge was interrupted, were not free again.
func TestPurgePassesAFullUndoPage(t *testing.T) {
	testfw.Begin(t)
	ctx, dir := t.Context(), create4057(t)
	opts := opts4057()
	opts.Streams = 32
	g, c := openWith4057(t, dir, opts, nil)
	node, rel := build4057(t, g)
	fullPage4057(t, g)
	passes4057(t, c, "while the store is open")

	reader := g.BeginRead()
	update4057(t, g, func(tx *tx4057) error { return tx.SetNodeProperties(ctx, node, long4057(values4057, "b")) })
	fullPage4057(t, g)
	var once sync.Once
	stopped := make(chan struct{})
	record.SetOnStep(c.Dyn, func(at record.Step, _ uint64) {
		if at == record.StepPurge {
			once.Do(func() {
				go func() { c.Purger.Close(); close(stopped) }()
				time.Sleep(20 * time.Millisecond)
			})
		}
	})
	g.EndRead(reader)
	<-stopped
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	g, c = openWith4057(t, dir, opts, func(record.Step) { <-release })
	if c.Reclaimer.Stats().Held == 0 {
		t.Error("no page is held at the open: the case proves nothing")
	}
	close(release)
	passes4057(t, c, "after an open that found RETIRED pages")
	if n, r := longValues4057(t, g, node, rel); n != values4057 || r != values4057 {
		t.Errorf("%d and %d long values", n, r)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if n := sound4057(t, dir, "in the end"); n != 0 {
		t.Errorf("%d pages stay RETIRED", n)
	}
}
