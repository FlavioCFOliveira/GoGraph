package paged_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// openAdmission opens an in-memory store whose admission limit is streams
// (no memory budget) and creates node 1.
func openAdmission(t *testing.T, streams int) (*paged.Graph[int, int64], uint64) {
	t.Helper()
	ctx := t.Context()
	pg, err := paged.OpenInMemory(ctx, intConfig(), &paged.Options{PageCacheBytes: 4 << 20, Streams: streams})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := pg.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	var id uint64
	if err := pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		var err error
		id, _, err = tx.MergeNode(ctx, 1)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return pg, id
}

func held(pg *paged.Graph[int, int64]) int {
	_, h := paged.AdmissionForTest(pg)
	return h
}

func TestAdmissionLimitFromBudget(t *testing.T) {
	t.Parallel()
	est := paged.WriterMemoryEstimate
	for _, c := range []struct {
		name    string
		streams int
		shared  int64
		want    int
	}{
		{"NoBudget", 256, 0, 256},
		{"LargerThanRAMSuite", 256, 48 << 20, 12},
		{"Floor", 256, 1 << 20, 1},
		{"CappedByStreams", 4, 1 << 40, 4},
		{"Exact", 256, 16 * 5 * est, 5},
	} {
		if got := paged.AdmissionLimitForTest(c.streams, c.shared); got != c.want {
			t.Errorf("%s: limit %d, want %d", c.name, got, c.want)
		}
	}

	// A store's limit follows its shared budget: 4 MiB cache, 52 MiB total.
	pg, err := paged.OpenInMemory(t.Context(), intConfig(), &paged.Options{PageCacheBytes: 4 << 20, MemoryBudgetBytes: 52 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := pg.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	if limit, _ := paged.AdmissionForTest(pg); limit != 12 {
		t.Fatalf("store limit %d, want 12 (48 MiB shared / 16 / 256 KiB)", limit)
	}
}

// TestAdmissionBoundsUpdate: with the limit held by bounded transactions, a
// further Update waits — it is admitted once one ends, and returns its
// context's error, having taken nothing, when that ends first.
func TestAdmissionBoundsUpdate(t *testing.T) {
	t.Parallel()
	pg, id := openAdmission(t, 2)
	ctx := t.Context()
	inside := make(chan struct{}, 2)
	leave := make(chan struct{})
	errc := make(chan error, 2)
	for range 2 {
		go func() {
			errc <- pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
				inside <- struct{}{}
				<-leave
				return nil
			})
		}()
	}
	<-inside
	<-inside
	if h := held(pg); h != 2 {
		t.Fatalf("held %d, want 2", h)
	}
	short, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	ran := false
	err := pg.Update(short, func(*paged.Tx[int, int64]) error { ran = true; return nil })
	if !errors.Is(err, context.DeadlineExceeded) || ran {
		t.Fatalf("Update past the limit: err %v ran %v, want DeadlineExceeded without running", err, ran)
	}
	done := make(chan error, 1)
	go func() {
		done <- pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			return tx.SetNodeProperty(ctx, id, "k", lpg.Int64Value(1))
		})
	}()
	close(leave)
	for range 2 {
		if err := <-errc; err != nil {
			t.Fatal(err)
		}
	}
	if err := <-done; err != nil {
		t.Fatalf("waiting Update: %v", err)
	}
	if h := held(pg); h != 0 {
		t.Fatalf("held %d after every transaction ended, want 0", h)
	}
}

// TestAdmissionExplicitFirstWrite: an explicit transaction takes a slot at
// its first write, not at Begin, and keeps it until it ends; one that only
// reads never takes one.
func TestAdmissionExplicitFirstWrite(t *testing.T) {
	t.Parallel()
	pg, id := openAdmission(t, 1)
	ctx := t.Context()

	readers := make([]*paged.Tx[int, int64], 3)
	for i := range readers {
		tx, err := pg.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok, err := tx.NodeID(ctx, 1); err != nil || !ok {
			t.Fatalf("read: ok %v err %v", ok, err)
		}
		readers[i] = tx
	}
	if h := held(pg); h != 0 {
		t.Fatalf("read-only explicit transactions hold %d slots, want 0", h)
	}
	// The read-only transactions do not hold back a writer.
	short, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pg.Update(short, func(tx *paged.Tx[int, int64]) error {
		return tx.SetNodeProperty(short, id, "k", lpg.Int64Value(1))
	}); err != nil {
		t.Fatalf("Update beside read-only explicit transactions: %v", err)
	}

	w, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h := held(pg); h != 0 {
		t.Fatalf("Begin took a slot: held %d", h)
	}
	if err := w.SetNodeProperty(ctx, id, "k", lpg.Int64Value(2)); err != nil {
		t.Fatal(err)
	}
	if h := held(pg); h != 1 {
		t.Fatalf("held %d after the first write, want 1", h)
	}
	blocked, cancel2 := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel2()
	if err := pg.Update(blocked, func(*paged.Tx[int, int64]) error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Update while the written explicit transaction holds the only slot: %v, want DeadlineExceeded", err)
	}
	if err := w.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tx := range readers {
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if h := held(pg); h != 0 {
		t.Fatalf("held %d after commit, want 0", h)
	}
}

// TestAdmissionTwoExplicitOneGoroutine runs examples/31's pattern — two
// explicit transactions begun by one goroutine before either writes, the
// first writing and committing before the second writes — at the smallest
// limit, then the variant where both have written: the second waits only
// until its context ends (no wait outlives ctx), and takes the slot once the
// first ends.
func TestAdmissionTwoExplicitOneGoroutine(t *testing.T) {
	t.Parallel()
	pg, id := openAdmission(t, 1)
	ctx := t.Context()

	a, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.SetNodeProperty(ctx, id, "owner", lpg.StringValue("a")); err != nil {
		t.Fatal(err)
	}
	if err := a.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := b.SetNodeProperty(ctx, id, "owner", lpg.StringValue("b")); !errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Fatalf("b write after a's commit: %v, want a serialization conflict", err)
	}
	if err := b.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// Both write: the second waits for the slot the first holds.
	a, err = pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, err = pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.SetNodeProperty(ctx, id, "x", lpg.Int64Value(1)); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if _, _, err := b.MergeNode(short, 2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second writer of the goroutine at limit 1: %v, want DeadlineExceeded", err)
	}
	if err := a.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.MergeNode(ctx, 2); err != nil {
		t.Fatalf("second writer once the first ended: %v", err)
	}
	if err := b.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if h := held(pg); h != 0 {
		t.Fatalf("held %d, want 0", h)
	}
}

// admissionBackend records counters, the last and the largest value of each
// gauge, and the number of latency samples per name.
type admissionBackend struct {
	mu        sync.Mutex
	counters  map[string]uint64
	gauges    map[string]float64
	peaks     map[string]float64
	latencies map[string]int
}

func newAdmissionBackend() *admissionBackend {
	return &admissionBackend{counters: map[string]uint64{}, gauges: map[string]float64{}, peaks: map[string]float64{}, latencies: map[string]int{}}
}

func (b *admissionBackend) IncCounter(name string, d uint64) {
	b.mu.Lock()
	b.counters[name] += d
	b.mu.Unlock()
}

func (b *admissionBackend) SetGauge(name string, v float64) {
	b.mu.Lock()
	b.gauges[name] = v
	b.peaks[name] = max(b.peaks[name], v)
	b.mu.Unlock()
}

func (b *admissionBackend) ObserveLatency(name string, _ time.Duration) {
	b.mu.Lock()
	b.latencies[name]++
	b.mu.Unlock()
}

func (b *admissionBackend) gauge(name string) (last, peak float64, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	last, ok = b.gauges[name]
	return last, b.peaks[name], ok
}

// TestAdmissionMetrics: with the only slot held and a writer queued, the
// publisher reports capacity 1, in use 1 and waiting 1; the queued writer
// counts one blocked acquisition and one wait sample; after Close the in-use
// and waiting gauges read zero. Not parallel: the metrics backend is global.
func TestAdmissionMetrics(t *testing.T) {
	be := newAdmissionBackend()
	metrics.SetBackend(be)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	ctx := t.Context()
	pg, err := paged.OpenInMemory(ctx, intConfig(), &paged.Options{PageCacheBytes: 4 << 20, Streams: 1})
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = pg.Close(context.Background()) // the test already failed
		}
	}()

	inside, leave := make(chan struct{}), make(chan struct{})
	holder := make(chan error, 1)
	go func() {
		holder <- pg.Update(ctx, func(*paged.Tx[int, int64]) error {
			close(inside)
			<-leave
			return nil
		})
	}()
	<-inside
	waiter := make(chan error, 1)
	go func() { waiter <- pg.Update(ctx, func(*paged.Tx[int, int64]) error { return nil }) }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Microsecond) {
		pg.Components().Publisher.PublishNow()
		if v, _, _ := be.gauge("paged.admission.waiting"); v == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("paged.admission.waiting never reached 1 with a writer queued")
		}
	}
	for name, want := range map[string]float64{"paged.admission.capacity": 1, "paged.admission.in_use": 1} {
		if v, _, ok := be.gauge(name); !ok || v != want {
			t.Errorf("gauge %s = %v (published %v), want %v", name, v, ok, want)
		}
	}
	close(leave)
	if err := <-holder; err != nil {
		t.Fatal(err)
	}
	if err := <-waiter; err != nil {
		t.Fatal(err)
	}
	be.mu.Lock()
	blocked, waits := be.counters["paged.admission.blocked"], be.latencies["paged.admission.wait"]
	be.mu.Unlock()
	if blocked != 1 || waits != 1 {
		t.Errorf("blocked counter %d, wait samples %d; want 1 and 1", blocked, waits)
	}

	closed = true
	if err := pg.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"paged.admission.in_use", "paged.admission.waiting"} {
		if v, peak, ok := be.gauge(name); !ok || v != 0 || peak != 1 {
			t.Errorf("gauge %s after Close = %v (peak %v, published %v), want 0 after a peak of 1", name, v, peak, ok)
		}
	}
}
