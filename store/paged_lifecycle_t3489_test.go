package store_test

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// Sprint 382 task 3489 ("Test goroutine leaks and metrics"), proving task
// 3448 (store open and close) with tasks 3402, 3404, 3428, 3446 and 3472: a
// paged store opened through store.OpenPaged runs every background goroutine
// labelled, moves the undo, purge, retention, full-page-image, budget and page-
// cache metrics under a workload that must move them, and leaves no goroutine
// after Close — after a plain workload, after a workload cancelled by its
// context, and after an open cancelled before it completed. The store
// directories live under t.TempDir(), which the test command points at the RAM
// drive.

// t3489Backend records counter totals, the last and the largest value of
// every gauge, labelled series keyed name{key}.
type t3489Backend struct {
	mu       sync.Mutex
	counters map[string]uint64
	gauges   map[string]float64
	maxGauge map[string]float64
}

func newT3489Backend() *t3489Backend {
	return &t3489Backend{counters: map[string]uint64{}, gauges: map[string]float64{}, maxGauge: map[string]float64{}}
}

func (b *t3489Backend) IncCounter(name string, d uint64) {
	b.mu.Lock()
	b.counters[name] += d
	b.mu.Unlock()
}

func (b *t3489Backend) SetGauge(name string, v float64) {
	b.mu.Lock()
	b.gauges[name] = v
	b.maxGauge[name] = max(b.maxGauge[name], v)
	b.mu.Unlock()
}

func (*t3489Backend) ObserveLatency(string, time.Duration) {}

func (b *t3489Backend) IncCounterLabelled(name string, l metrics.Labels, d uint64) {
	b.IncCounter(name+l.String(), d)
}

func (b *t3489Backend) SetGaugeLabelled(name string, l metrics.Labels, v float64) {
	b.SetGauge(name+l.String(), v)
}

func (*t3489Backend) ObserveLatencyLabelled(string, metrics.Labels, time.Duration) {}

func (b *t3489Backend) counter(name string) uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.counters[name]
}

func (b *t3489Backend) gauge(name string) (last, peak float64, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	last, ok = b.gauges[name]
	return last, b.maxGauge[name], ok
}

// t3489Opts are the paged options of every test store: a small page cache,
// the seeded fsync latency of the RAM drive, the checkpointer's own triggers
// out of reach, and a goroutine label.
func t3489Opts(t *testing.T) *paged.Options {
	return &paged.Options{
		PageCacheBytes:     4 << 20,
		Streams:            4,
		WriteBackWorkers:   2,
		PrefetchWorkers:    2,
		CheckpointInterval: 1000 * time.Hour,
		CheckpointWALBytes: 1 << 40,
		SyncLatency:        synclatency.ForTest(t),
		Label:              "t3489",
	}
}

// t3489Open opens (creating when absent) the paged store in dir.
func t3489Open(ctx context.Context, t *testing.T, dir string) (*store.Opened[string, int64], error) {
	return store.OpenPagedCtx[string, int64](ctx, dir,
		store.Options[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec()},
		t3489Opts(t))
}

// t3489Labels counts, per wanted label pair, the goroutines of a debug=1
// goroutine profile whose label set holds every pair of the entry.
func t3489Labels(t *testing.T, want map[string][]string) map[string]int {
	t.Helper()
	var buf bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&buf, 1); err != nil {
		t.Fatal(err)
	}
	got := make(map[string]int, len(want))
	count := 0
	for line := range strings.Lines(buf.String()) {
		if head, _, ok := strings.Cut(line, " @ "); ok {
			n, err := strconv.Atoi(head)
			if err != nil {
				t.Fatalf("goroutine profile record %q", line)
			}
			count = n
			continue
		}
		if !strings.HasPrefix(line, "# labels: ") {
			continue
		}
	next:
		for name, pairs := range want {
			for _, p := range pairs {
				if !strings.Contains(line, p) {
					continue next
				}
			}
			got[name] += count
		}
	}
	return got
}

// t3489StoreGoroutines are the background goroutines of an open paged store
// opened with t3489Opts, by pprof label, and their expected counts.
var t3489StoreGoroutines = []struct {
	name   string
	labels []string
	n      int
}{
	{"evictor", []string{`"gograph":"pagecache-evictor"`, `"store":"t3489"`}, 1},
	{"write-back", []string{`"gograph":"pagecache-writeback"`, `"store":"t3489"`}, 2},
	{"prefetch", []string{`"gograph":"pagecache-prefetch"`, `"store":"t3489"`}, 2},
	{"purge", []string{`"gograph":"undo-purge"`, `"store":"t3489"`}, 1},
	{"rollback", []string{`"gograph":"undo-rollback"`, `"store":"t3489"`}, undo.DefaultRollbackWorkers},
	{"page reclaimer", []string{`"gograph":"page-reclaim"`, `"store":"t3489"`}, 1},
	{"checkpointer", []string{`"gograph":"checkpoint-paged"`, `"store":"t3489"`}, 1},
	{"metrics publisher", []string{`"gograph":"metrics-publisher"`, `"store":"t3489"`}, 1},
}

// t3489AssertGoroutines waits until every background goroutine runs with its
// label (pprof.Do labels a goroutine once it first runs).
func t3489AssertGoroutines(t *testing.T) {
	t.Helper()
	want := make(map[string][]string, len(t3489StoreGoroutines))
	for _, g := range t3489StoreGoroutines {
		want[g.name] = g.labels
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := t3489Labels(t, want)
		missing := ""
		for _, g := range t3489StoreGoroutines {
			if got[g.name] != g.n {
				missing += " " + g.name + "=" + strconv.Itoa(got[g.name]) + "/" + strconv.Itoa(g.n)
			}
		}
		if missing == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("labelled goroutines (got/want):%s", missing)
		}
		time.Sleep(time.Millisecond)
	}
}

// t3489Value is a 4 KiB property value whose content depends on i.
func t3489Value(i int) lpg.PropertyValue {
	return lpg.StringValue(strings.Repeat(string(rune('a'+i%26)), 4096))
}

// TestT3489PagedStoreGoroutinesAndMetrics is open → workload → Close on a
// store.OpenPaged store: every background goroutine runs labelled; a reader
// that pins history while one node is rewritten moves the undo, purge-lag and
// retention metrics, its end lets purge free what it held; the store's own
// Publisher emits the full-page-image, budget and page-cache metrics; and
// after Close no goroutine of the store remains.
func TestT3489PagedStoreGoroutinesAndMetrics(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	rb := newT3489Backend()
	metrics.SetBackend(rb)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	ctx := context.Background()
	o, err := t3489Open(ctx, t, filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = o.Close() // the test already failed; leave nothing running
		}
	}()
	t3489AssertGoroutines(t)
	g := o.Paged()
	comp := g.Components()

	var id uint64
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		id, err = tx.CreateNode(ctx, []string{"N"}, []paged.Property{{Key: "s", Value: t3489Value(0)}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// A revocable reader pins history; a 64 KiB retention budget revokes it
	// once the live undo passes it.
	comp.Retention.SetBytes(64 << 10)
	s := g.BeginRead()
	g.MarkRevocable(s)
	revoked := false
	for i := 1; i <= 600 && !revoked; i++ {
		if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
			return tx.SetNodeProperty(ctx, id, "s", t3489Value(i))
		}); err != nil {
			g.EndRead(s)
			t.Fatalf("write %d: %v", i, err)
		}
		comp.Purger.Notify()
		revoked = errors.Is(g.CheckSnapshot(s), mvcc.ErrSnapshotTooOld)
	}
	for deadline := time.Now().Add(5 * time.Second); !revoked && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		comp.Purger.Notify()
		revoked = errors.Is(g.CheckSnapshot(s), mvcc.ErrSnapshotTooOld)
	}
	g.EndRead(s)
	if !revoked {
		t.Fatalf("reader never revoked: retention %+v", comp.Retention.Stats())
	}
	// Purge frees the history the reader held.
	for deadline := time.Now().Add(10 * time.Second); comp.Purger.Stats().PagesFreed == 0 || comp.Undo.LiveUndoBytes() > 64<<10; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("purge did not free the revoked reader's history: %+v, live %d", comp.Purger.Stats(), comp.Undo.LiveUndoBytes())
		}
		comp.Purger.Notify()
	}
	// undo.purge.records counts the undo records purge visits; it skips
	// without decoding the pages of a committed transaction that has no purge
	// work (in-place property rewrites), so a deletion — which leaves purge
	// work — must move it.
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error { return tx.DeleteNode(ctx, id) }); err != nil {
		t.Fatal(err)
	}
	// Purge and retention emit their counters at the end of the step that
	// moved their statistics (a pass, a revocation), so each is awaited.
	for _, name := range []string{
		"undo.pages.allocated", "undo.purge.records", "undo.purge.pages_freed", "undo.retention.revocations",
	} {
		for deadline := time.Now().Add(10 * time.Second); rb.counter(name) == 0; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("counter %s did not move: purge %+v, retention %+v", name, comp.Purger.Stats(), comp.Retention.Stats())
			}
			comp.Purger.Notify()
		}
	}
	comp.Publisher.PublishNow()
	for _, name := range []string{"store.pagecache.fpi.images", "store.pagecache.fpi.bytes", "store.pagecache.hits"} {
		if rb.counter(name) == 0 {
			t.Errorf("counter %s did not move", name)
		}
	}
	for _, name := range []string{"undo.space.live_bytes", "undo.purge.lag_ts"} {
		if _, peak, ok := rb.gauge(name); !ok || peak <= 0 {
			t.Errorf("gauge %s never rose above 0 while the reader held history (published %v)", name, ok)
		}
	}
	consumer := func(c string) string {
		return "memtrack.budget.reserved_bytes" + metrics.NewLabels(metrics.Label{Name: "consumer", Value: c}).String()
	}
	if v, _, ok := rb.gauge(consumer("page_cache")); !ok || v <= 0 {
		t.Errorf("page-cache budget gauge %v (%v)", v, ok)
	}
	if v, _, ok := rb.gauge("store.pagecache.capacity"); !ok || v != float64((4<<20)/comp.Arena.PageSize()) {
		t.Errorf("page-cache capacity gauge %v (%v)", v, ok)
	}

	closed = true
	if err := o.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Close stopped every goroutine the store counts, and the published
	// goroutine gauges read zero once the evictor and the prefetcher stopped
	// (coordinator decision on the 3489 gaps, item 1: the final publication
	// runs before they stop, format §15.8, so Close publishes them again).
	if n, m := comp.Evictor.Stats().Goroutines, comp.Prefetch.Stats().Goroutines; n != 0 || m != 0 {
		t.Errorf("after Close: %d evictor and %d prefetch goroutines", n, m)
	}
	for _, c := range []string{"evictor", "prefetch"} {
		name := "store.pagecache.goroutines" + metrics.NewLabels(metrics.Label{Name: "component", Value: c}).String()
		if v, peak, ok := rb.gauge(name); !ok || v != 0 || peak == 0 {
			t.Errorf("gauge %s after Close = %v (peak %v, published %v), want 0 after a non-zero peak", name, v, peak, ok)
		}
	}
}

// TestT3489PagedWorkloadCancelled: a transaction whose context is cancelled
// mid-way, and reads with a cancelled context, fail with the cancellation and
// leave nothing behind: the store still serves, and Close leaves no goroutine.
func TestT3489PagedWorkloadCancelled(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	o, err := t3489Open(context.Background(), t, filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	g := o.Paged()
	ctx, cancel := context.WithCancel(context.Background())
	err = g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		for i := range 64 {
			if i == 8 {
				cancel()
			}
			if _, err := tx.CreateNode(ctx, []string{"N"}, []paged.Property{{Key: "s", Value: t3489Value(i)}}); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled transaction = %v, want context.Canceled", err)
	}
	if _, err := g.Order(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("read with a cancelled context = %v, want context.Canceled", err)
	}
	if n, err := g.Order(context.Background()); err != nil || n != 0 {
		t.Errorf("after the cancelled transaction: %d nodes, %v; want 0 (rolled back)", n, err)
	}
	if err := o.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestT3489PagedOpenCancelled: an open whose context is already cancelled —
// of a new directory (creation) and of an existing store (recovery) — either
// fails with the cancellation or, if it completed, closes cleanly; in both
// cases no goroutine remains.
func TestT3489PagedOpenCancelled(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	existing := filepath.Join(t.TempDir(), "db")
	o, err := t3489Open(context.Background(), t, existing)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ name, dir string }{
		{"create", filepath.Join(t.TempDir(), "new")},
		{"reopen", existing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
			o, err := t3489Open(cancelled, t, tc.dir)
			if err == nil {
				t.Logf("open completed despite the cancelled context; closing")
				if err := o.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				return
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("open with a cancelled context = %v, want context.Canceled", err)
			}
		})
	}
	// The cancelled opens damaged nothing: the store reopens.
	o, err = t3489Open(context.Background(), t, existing)
	if err != nil {
		t.Fatalf("reopen after the cancelled opens: %v", err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestT3489PagedServicesStopOnContext: the purge worker and the prefetch
// workers of an assembled store, started with a context, exit when that
// context is cancelled, before any Close; the store then closes cleanly.
// (Components.Start detaches the services from its ctx by design; this drives
// the services' own Start contract on the store's real components.)
func TestT3489PagedServicesStopOnContext(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	o, err := t3489Open(context.Background(), t, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	w, err := record.DetectWeightEncoding[int64](txn.NewInt64WeightCodec(), record.WeightCopyDefault)
	if err != nil {
		t.Fatal(err)
	}
	opts := t3489Opts(t)
	opts.Weight = &w
	c, err := paged.Assemble(context.Background(), dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := c.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	evictorOnly := goleak.IgnoreCurrent() // Assemble started the evictor
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := c.Purger.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Prefetch.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if !c.Purger.Stats().Running || c.Purger.Stats().Starts != 1 {
		t.Fatalf("purge not running: %+v", c.Purger.Stats())
	}
	cancel()
	if err := goleak.Find(evictorOnly); err != nil {
		t.Fatalf("service goroutines left after their context was cancelled: %v", err)
	}
	if st := c.Purger.Stats(); st.Running || st.Exits != 1 {
		t.Fatalf("purge after cancellation: %+v", st)
	}
	if n := c.Prefetch.Stats().Goroutines; n != 0 {
		t.Fatalf("%d prefetch goroutines after cancellation", n)
	}
}
