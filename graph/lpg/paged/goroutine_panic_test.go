package paged_test

// goroutine_panic_test.go — the paged store's own goroutines contain a panic
// raised by the metrics backend (CLAUDE.md "Failure handling", sprint 382
// D653): the process does not crash, the store fail-stops with the panic in
// its error, and Close completes. Each test arms a backend that panics once,
// on one series, only on the goroutine under test. Not parallel: each
// installs the process-wide metrics backend.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// goroutineBackend panics once, while armed, on a counter or latency series
// in names reported from a goroutine whose stack holds frame.
type goroutineBackend struct {
	armed, fired atomic.Bool
	names        []string
	frame        string
}

func (b *goroutineBackend) hit(name string) {
	if !b.armed.Load() || !slices.Contains(b.names, name) {
		return
	}
	buf := make([]byte, 64<<10)
	if strings.Contains(string(buf[:runtime.Stack(buf, false)]), b.frame) && b.fired.CompareAndSwap(false, true) {
		panic("injected goroutine panic (D653): " + name)
	}
}

func (b *goroutineBackend) IncCounter(name string, _ uint64)            { b.hit(name) }
func (b *goroutineBackend) ObserveLatency(name string, _ time.Duration) { b.hit(name) }
func (*goroutineBackend) SetGauge(string, float64)                      {}

// installGoroutineBackend installs b for the rest of the test.
func installGoroutineBackend(t *testing.T, b *goroutineBackend) {
	t.Helper()
	metrics.SetBackend(b)
	t.Cleanup(func() { metrics.SetBackend(nil) })
}

// awaitCond polls cond until it holds or commitPanicBound passes.
func awaitCond(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(commitPanicBound)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within %v", what, commitPanicBound)
		}
		time.Sleep(time.Millisecond)
	}
}

// assertClosesAfterPanic closes pg within the bound; a Close error is allowed
// (the store fail-stopped), a wedge is not.
func assertClosesAfterPanic(t *testing.T, pg *paged.Graph[int, int64], markClosed func()) {
	t.Helper()
	markClosed()
	if err := closeBounded(pg); errors.Is(err, errCloseWedged) {
		t.Fatal(err)
	}
}

// TestPurgePanicIsContained: a panic on the purge goroutine (its per-pass
// latency series) fail-stops the undo store and purge with the panic in their
// errors; the process survives and Close completes.
func TestPurgePanicIsContained(t *testing.T) {
	b := &goroutineBackend{names: []string{"undo.purge.pass"}, frame: "(*Purger).run("}
	installGoroutineBackend(t, b)
	pg, markClosed := openPanicFamily(t, &paged.Options{})
	commitKeyed(t, pg, 1)
	b.armed.Store(true)
	pg.Components().Purger.Notify() // a pass, whose latency the backend panics on
	awaitCond(t, "the purge fail-stop", func() bool { return pg.Components().Purger.Err() != nil })
	if !b.fired.Load() {
		t.Fatal("the injected panic never fired on the purge goroutine")
	}
	if err := pg.Components().Purger.Err(); !errors.Is(err, undo.ErrPurgeFailed) || !strings.Contains(fmt.Sprint(err), "injected goroutine panic") {
		t.Fatalf("Purger.Err() = %v, want ErrPurgeFailed carrying the panic", err)
	}
	if err := pg.Components().Undo.Err(); !errors.Is(err, undo.ErrFailed) {
		t.Fatalf("undo store error %v, want undo.ErrFailed", err)
	}
	assertClosesAfterPanic(t, pg, markClosed)
}

// TestCheckpointerPanicIsContained: a panic on the checkpointer's goroutine
// (its checkpoint latency series) answers the trigger, fail-stops the store
// through its Pager, and leaves Close able to finish.
func TestCheckpointerPanicIsContained(t *testing.T) {
	b := &goroutineBackend{names: []string{"store.checkpoint.paged"}, frame: "(*Paged).loop("}
	installGoroutineBackend(t, b)
	pg, markClosed := openPanicFamily(t, &paged.Options{})
	commitKeyed(t, pg, 1)
	b.armed.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), commitPanicBound)
	defer cancel()
	terr := pg.Components().Checkpoint.TriggerCtx(ctx)
	if !b.fired.Load() {
		t.Fatalf("the injected panic never fired on the checkpointer (trigger: %v)", terr)
	}
	if terr == nil || errors.Is(terr, context.DeadlineExceeded) {
		t.Fatalf("TriggerCtx = %v, want the stopped checkpointer's error", terr)
	}
	if err := pg.Components().Pager.Err(); !errors.Is(err, pagecache.ErrFailed) || !strings.Contains(fmt.Sprint(err), "injected goroutine panic") {
		t.Fatalf("Pager.Err() = %v, want the fail-stop carrying the panic", err)
	}
	assertClosesAfterPanic(t, pg, markClosed)
}

// TestWriteBackPanicIsContained: a panic on a write-back goroutine (the WAL
// force of evicting a page whose record is not yet durable) fail-stops the
// store through its Pager; the transaction's writes are then refused and
// Close completes.
func TestWriteBackPanicIsContained(t *testing.T) {
	b := &goroutineBackend{names: []string{"store.wal.SyncGroup.leader", "store.wal.SyncGroup.coalesced"}, frame: "(*Evictor).writeBack("}
	installGoroutineBackend(t, b)
	pg, markClosed := openPanicFamily(t, &paged.Options{PageCacheBytes: 8 << 20})
	ctx := context.Background()
	b.armed.Store(true)
	tx, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pad := value.StringValue(strings.Repeat("x", 2048))
	// One uncommitted transaction dirtying more pages than the cache holds:
	// eviction writes back pages whose records are not yet durable.
	var werr error
	for i := 0; i < 20000 && !b.fired.Load() && werr == nil; i++ {
		_, _, werr = tx.CreateKeyedNode(ctx, i, []string{"L"}, []paged.Property{{Key: "p", Value: pad}})
	}
	if !b.fired.Load() {
		t.Fatalf("the injected panic never fired on a write-back goroutine (last write: %v)", werr)
	}
	awaitCond(t, "the Pager fail-stop", func() bool { return pg.Components().Pager.Err() != nil })
	if err := pg.Components().Pager.Err(); !errors.Is(err, pagecache.ErrFailed) || !strings.Contains(fmt.Sprint(err), "injected goroutine panic") {
		t.Fatalf("Pager.Err() = %v, want the fail-stop carrying the panic", err)
	}
	_ = tx.Rollback(ctx) // the store has fail-stopped: the rollback may fail; the next Open rolls it back
	assertClosesAfterPanic(t, pg, markClosed)
}

// TestSchemaResumePanicIsContained: a panic on the schema resumer (the series
// counting a resumed definition) after an open that found a POPULATING index
// fail-stops the store with the panic in its error; Close completes.
func TestSchemaResumePanicIsContained(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "store")
	open := func() *store.Opened[int, int64] {
		t.Helper()
		o, err := store.OpenPagedCtx(ctx, dir, intStoreOptions(), &paged.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	o := open()
	g := o.Paged()
	lbl, err := g.Tokens().Create(ctx, record.TokenLabel, "Res")
	if err != nil {
		t.Fatal(err)
	}
	key, err := g.Tokens().Create(ctx, record.TokenPropKey, "p")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		_, err := tx.CreateSchema(ctx, record.SchemaDef{
			Name: "res", Kind: record.SchemaIndex, Entity: record.SchemaNodes, SubKind: 2,
			TokenID: lbl, PropKeyID: key, State: record.SchemaPopulating,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}

	b := &goroutineBackend{names: []string{"paged.schema.resume.online"}, frame: "resumeSchema"}
	installGoroutineBackend(t, b)
	b.armed.Store(true)
	o = open() // the open resumes the POPULATING index on its resumer
	pg := o.Paged()
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = closeBounded(pg) // best effort after a failed gate; the failure is already reported
		}
		_ = o.Close() // the graph is closed above; this releases the rest of the store
	})
	awaitCond(t, "the resumer's panic", b.fired.Load)
	awaitCond(t, "the store fail-stop", func() bool {
		return errors.Is(updateBounded(pg, func(*paged.Tx[int, int64]) error { return nil }), pagefile.ErrStoreUnavailable)
	})
	werr := updateBounded(pg, func(tx *paged.Tx[int, int64]) error {
		_, _, err := tx.CreateKeyedNode(ctx, 1, nil, nil)
		return err
	})
	if !errors.Is(werr, pagefile.ErrStoreUnavailable) || !strings.Contains(fmt.Sprint(werr), "injected goroutine panic") {
		t.Fatalf("write after the resumer's panic: %v, want ErrStoreUnavailable carrying the panic", werr)
	}
	assertClosesAfterPanic(t, pg, func() { closed = true })
}
