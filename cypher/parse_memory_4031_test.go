package cypher

import (
	"context"
	"errors"
	"os"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// PlanCacheBytes returns the memory the cache of e counts for its entries.
func PlanCacheBytes(e *Engine) int64 {
	var n int64
	for i := range e.cache.shards {
		s := &e.cache.shards[i]
		s.mu.Lock()
		n += s.bytes
		s.mu.Unlock()
	}
	return n
}

// The statements of the report, with n items or levels.
func longItems(n int) string  { return "RETURN 0" + strings.Repeat(",1", n) }
func longList(n int) string   { return "RETURN size([0" + strings.Repeat(",1", n) + "]) AS x" }
func longChain(n int) string  { return "WITH [0] AS a RETURN a" + strings.Repeat("[0]", n) }
func longSchema(n int) string { return "CREATE INDEX i FOR (n:A) ON (" + strings.Repeat("a b ", n) }
func longShow(n int) string {
	return "SHOW INDEXES YIELD name WHERE name IN ['a'" + strings.Repeat(",'b'", n) + "] RETURN name"
}

// liveHeapDuring returns the highest live heap a collection found while run ran, above
// the one before it. A collection counts as live all that is allocated while it marks,
// which in a process with a large heap is all the garbage of run: it is taken off, so the
// result is never too high. On a loaded host it can be far too low: what is allocated
// before the mark begins is taken off too. In a process with [ExactLiveHeap] nothing runs
// while the collector marks, and the result is exact.
func liveHeapDuring(run func()) int64 {
	allocated := []metrics.Sample{{Name: "/gc/heap/allocs:bytes"}}
	sample := []metrics.Sample{{Name: "/gc/heap/live:bytes"}, {Name: "/gc/heap/allocs:bytes"}}
	exact := "GODEBUG="+os.Getenv("GODEBUG") == ExactLiveHeap
	live := func() int64 {
		metrics.Read(allocated)
		runtime.GC()
		metrics.Read(sample)
		if exact {
			return int64(sample[0].Value.Uint64())
		}
		return int64(sample[0].Value.Uint64()) - int64(sample[1].Value.Uint64()-allocated[0].Value.Uint64())
	}
	before := live()
	done := make(chan struct{})
	highest := make(chan int64)
	go func() {
		most := int64(0)
		for {
			start := time.Now()
			most = max(most, live())
			select {
			case <-done:
				highest <- most
				return
			case <-time.After(max(5*time.Millisecond, 2*time.Since(start))): // leave most of the time to run
			}
		}
	}()
	run()
	close(done)
	return <-highest - before
}

// TestParseMemoryOfClients pins that the parses of clients that arrive together hold no
// more than the budget. One of these texts holds some 210 MiB while it is parsed, so two
// never fit, and every statement still ends with its result.
func TestParseMemoryOfClients(t *testing.T) {
	testfw.Begin(t).Parallel()
	if !InOwnProcess(t, ExactLiveHeap) {
		return
	}
	const budget = 256 << 20
	const items = 88_000
	eng := mem3378Engine(t, &EngineOptions{MemoryBudget: budget, MemoryAdmissionWait: time.Hour})
	texts := []string{longList(items), longList(items - 1), longList(items - 2), longList(items - 3)}
	errs := make([]error, len(texts))
	live := liveHeapDuring(func() {
		var wg sync.WaitGroup
		for i, q := range texts {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = mem3378Drain(eng.Run(context.Background(), q, nil))
			}()
		}
		wg.Wait()
	})
	if err := errors.Join(errs...); err != nil {
		t.Error(err)
	}
	t.Logf("live heap of %d clients: %d MiB", len(texts), live>>20)
	// The plans the cache keeps and the results are not of the parse.
	if most := int64(budget + 64<<20); live > most {
		t.Errorf("the live heap grew by %d MiB, want at most %d MiB", live>>20, most>>20)
	}
	if u, w := eng.memPool.Used(), eng.memPool.Waiting(); u != 0 || w != 0 {
		t.Errorf("after the run: pool used %d, waiting %d; want 0, 0", u, w)
	}
}

// LiveHeapDuring is liveHeapDuring for the tests outside the package.
var LiveHeapDuring = liveHeapDuring

// parseEntries is every way to hand a text to the engine.
var parseEntries = []struct {
	name, text string
	run        func(ctx context.Context, e *Engine, q string) error
}{
	{"read", longList(3000), func(ctx context.Context, e *Engine, q string) error {
		_, err := mem3378Drain(e.Run(ctx, q, nil))
		return err
	}},
	{"stripped", "MATCH (n) WHERE n.a IN [1" + strings.Repeat(",1", 3000) + "] RETURN n", func(ctx context.Context, e *Engine, q string) error {
		_, err := mem3378Drain(e.Run(ctx, q, nil))
		return err
	}},
	{"write", "CREATE (:A {a: [0" + strings.Repeat(",1", 3000) + "]})", func(ctx context.Context, e *Engine, q string) error {
		_, err := mem3378Drain(e.RunInTx(ctx, q, nil))
		return err
	}},
	{"streamed", longList(3000), func(ctx context.Context, e *Engine, q string) error {
		_, err := mem3378Drain(e.RunStreamed(ctx, q, nil))
		return err
	}},
	{"transaction", longList(3000), func(ctx context.Context, e *Engine, q string) error {
		tx, err := e.BeginTx(ctx)
		if err != nil {
			return err
		}
		_, err = mem3378Drain(tx.Exec(q, nil))
		return errors.Join(err, tx.Rollback())
	}},
	{"read transaction", longList(3000), func(ctx context.Context, e *Engine, q string) error {
		tx, err := e.BeginReadTx(ctx)
		if err != nil {
			return err
		}
		_, err = mem3378Drain(tx.Exec(q, nil))
		return errors.Join(err, tx.Rollback())
	}},
	{"EXPLAIN", "EXPLAIN " + longList(3000), func(ctx context.Context, e *Engine, q string) error {
		_, err := mem3378Drain(e.Run(ctx, q, nil))
		return err
	}},
	{"explain", longList(3000), func(ctx context.Context, e *Engine, q string) error {
		_, err := e.ExplainCtx(ctx, q, map[string]expr.Value{})
		return err
	}},
	{"explain table", longList(3000), func(ctx context.Context, e *Engine, q string) error {
		_, err := e.ExplainTableCtx(ctx, q, nil)
		return err
	}},
	{"schema", longSchema(3000), func(ctx context.Context, e *Engine, q string) error {
		_, err := mem3378Drain(e.RunInTx(ctx, q, nil))
		if err != nil && !errors.Is(err, ErrMemoryPoolExhausted) && !errors.Is(err, context.DeadlineExceeded) {
			err = nil // the text is not a statement of the schema; it is refused after its parse
		}
		return err
	}},
	{"show", longShow(3000), func(ctx context.Context, e *Engine, q string) error {
		_, err := mem3378Drain(e.Run(ctx, q, nil))
		return err
	}},
}

// TestParseMemoryIsReserved gives a long text to every entry point of an engine whose
// pool is full: the parse is refused, or waits until its context ends, and it runs once
// there is room.
func TestParseMemoryIsReserved(t *testing.T) {
	testfw.Begin(t).Parallel()
	const budget = 64 << 20
	for _, entry := range parseEntries {
		t.Run(entry.name, func(t *testing.T) {
			t.Parallel()
			eng := mem3378Engine(t, &EngineOptions{MemoryBudget: budget, MemoryAdmissionWait: -1})
			_, hold, err := eng.memPool.Begin(t.Context(), budget, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer hold.Close()
			if err := entry.run(t.Context(), eng, entry.text); !errors.Is(err, ErrMemoryPoolExhausted) {
				t.Errorf("with a full pool: %v, want ErrMemoryPoolExhausted", err)
			}
			if err := entry.run(t.Context(), eng, "RETURN 1 AS x"); err != nil {
				t.Errorf("a short text with a full pool: %v", err)
			}
			eng.memAdmissionWait = time.Hour
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			if err := entry.run(ctx, eng, entry.text); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("waiting under a context: %v, want DeadlineExceeded", err)
			}
			hold.Close()
			if err := entry.run(t.Context(), eng, entry.text); err != nil {
				t.Errorf("with room: %v", err)
			}
			if u, w := eng.memPool.Used(), eng.memPool.Waiting(); u != 0 || w != 0 {
				t.Errorf("at the end: pool used %d, waiting %d; want 0, 0", u, w)
			}
		})
	}
}

// TestParseMemoryWithResultOpen pins that a parse that needs the memory of a result its
// own goroutine keeps open ends with the typed error, and runs once the result is closed.
func TestParseMemoryWithResultOpen(t *testing.T) {
	testfw.Begin(t).Parallel()
	const budget = 24 << 20
	eng := mem3378Engine(t, &EngineOptions{MemoryBudget: budget, MemoryAdmissionWait: 50 * time.Millisecond}, mem3378SortSetup...)
	open, err := eng.RunStreamed(t.Context(), mem3378Sort, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !open.Next() {
		t.Fatalf("no row: %v", open.Err())
	}
	// A parse that fits the pool, but not what the result leaves of it.
	held := eng.memPool.Used()
	if held < 1<<20 {
		t.Fatalf("the open result holds only %d bytes", held)
	}
	text := longList(int((budget - held/2) / 2800))
	if _, err := mem3378Drain(eng.Run(t.Context(), text, nil)); !errors.Is(err, ErrMemoryPoolExhausted) {
		t.Errorf("with the result open: %v, want ErrMemoryPoolExhausted", err)
	}
	if err := open.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := mem3378Drain(eng.Run(t.Context(), text, nil)); err != nil {
		t.Errorf("with the result closed: %v", err)
	}
}

// TestParseMemoryThatCannotFit pins that a text whose parse is over the limit of a
// statement, or over the whole pool, is refused before the parse takes the memory, and
// that a chain that is too deep keeps its own error.
func TestParseMemoryThatCannotFit(t *testing.T) {
	testfw.Begin(t).Parallel()
	if !InOwnProcess(t, ExactLiveHeap) {
		return
	}
	for name, opts := range map[string]EngineOptions{
		"statement limit": {MaxStatementMemory: 64 << 20},
		"pool":            {MemoryBudget: 64 << 20, MemoryAdmissionWait: time.Hour},
	} {
		for text, want := range map[string]error{
			longItems(100_000): ErrStatementMemoryExceeded,
			longList(100_000):  ErrStatementMemoryExceeded,
			longChain(60_000):  ErrStatementTooComplex,
		} {
			t.Run(name+"/"+text[:6]+want.Error(), func(t *testing.T) {
				testfw.Begin(t)
				eng := mem3378Engine(t, &opts)
				var err error
				live := liveHeapDuring(func() { _, err = mem3378Drain(eng.Run(t.Context(), text, nil)) })
				if !errors.Is(err, want) {
					t.Errorf("Run = %v, want %v", err, want)
				}
				if live > 32<<20 {
					t.Errorf("the live heap grew by %d MiB before the refusal", live>>20)
				}
				if n := PlanCacheBytes(eng); n > 2<<20 {
					t.Errorf("the plan cache counts %d bytes for it", n)
				}
			})
		}
	}
}

// TestParseMemoryIsReleased pins that a parse gives back what it reserved whatever it
// ends with, and that an engine without a budget refuses none.
func TestParseMemoryIsReleased(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := mem3378Engine(t, &EngineOptions{})
	for name, q := range map[string]string{
		"result":         longList(20_000),
		"syntax error":   longList(3000) + " RETURN",
		"semantic error": longItems(3000) + ", nothing",
		"too deep":       "RETURN [" + strings.Repeat("0,", 2000) + "0" + strings.Repeat("[0]", 3000) + "]",
	} {
		_, err := mem3378Drain(eng.Run(t.Context(), q, nil))
		if (err == nil) != (name == "result") || errors.Is(err, ErrMemoryPoolExhausted) || errors.Is(err, ErrStatementMemoryExceeded) {
			t.Errorf("%s: %v", name, err)
		}
		if u := eng.memPool.Used(); u != 0 {
			t.Errorf("%s: pool used %d after it", name, u)
		}
	}
}

// TestPlanBuildWaiterStopsWithItsContext pins that a statement that waits for the build
// of the same text by another caller, which may be waiting for memory, ends with its own
// context.
func TestPlanBuildWaiterStopsWithItsContext(t *testing.T) {
	testfw.Begin(t).Parallel()
	g := newPlanBuildGroup()
	started, finish, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		_, _ = g.do("k", 0, func(string) (*planCacheEntry, error) {
			close(started)
			<-finish
			return &planCacheEntry{}, nil
		})
	}()
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := g.doContext(ctx, "k", 0, func(string) (*planCacheEntry, error) {
		t.Error("the waiter built the entry")
		return nil, nil
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("doContext = %v, want DeadlineExceeded", err)
	}
	close(finish)
	<-ended
}

// TestPlanCacheBoundsItsBytes drives a cache with entries of random sizes: every shard
// stays within its part of the bytes and of the entries, its count of the bytes is exact,
// and only an entry over the part of a whole shard is not kept.
func TestPlanCacheBoundsItsBytes(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	r := env.Rand()
	const capacity = 40
	c := newPlanCacheWithShards(capacity, 4)
	most := c.shards[0].maxBytes
	if most*4 != planCacheMaxBytes {
		t.Fatalf("a shard of four may keep %d bytes, the cache %d", most, planCacheMaxBytes)
	}
	key := func() string { return strings.Repeat("k", 1+r.IntN(200)) }
	for range testfw.AtLeast(r, 5000) {
		k := key()
		size := int64(r.IntN(1000))
		if r.IntN(3) == 0 {
			size = r.Int64N(most + most/8)
		}
		e, hit := c.loadOrStore(k, &planCacheEntry{cacheBytes: size})
		if v, ok := c.lookup(k); !hit && ok != (size+int64(len(k)) <= most) {
			t.Fatalf("an entry of %d bytes: cached %t", size, ok)
		} else if ok && v != e {
			t.Fatal("the cache returned another entry than it holds")
		}
		if r.IntN(500) == 0 {
			c.clear()
		}
		entries := 0
		for i := range c.shards {
			s := &c.shards[i]
			var sum int64
			for k, at := range s.by {
				sum += s.slots[at].value.cacheBytes + int64(len(k))
			}
			if sum != s.bytes || sum > s.maxBytes || int32(len(s.by)) > s.cap {
				t.Fatalf("shard %d: %d entries of %d bytes, counted as %d; at most %d of %d", i, len(s.by), sum, s.bytes, s.cap, s.maxBytes)
			}
			if int(s.small.n+s.main.n) != len(s.by) {
				t.Fatalf("shard %d: %d entries, %d in its queues", i, len(s.by), s.small.n+s.main.n)
			}
			entries += len(s.by)
		}
		if int(c.size.Load()) != entries {
			t.Fatalf("the cache counts %d entries, and has %d", c.size.Load(), entries)
		}
	}
}

// TestLiveHeapDuringSeesWhatIsHeld pins the measurement of the tests of memory: it finds
// what is held, and not the garbage made beside it.
func TestLiveHeapDuringSeesWhatIsHeld(t *testing.T) {
	testfw.Begin(t).Parallel()
	if !InOwnProcess(t, ExactLiveHeap) {
		return
	}
	collections := func() uint64 {
		sample := []metrics.Sample{{Name: "/gc/cycles/forced:gc-cycles"}}
		metrics.Read(sample)
		return sample[0].Value.Uint64()
	}
	const held, garbage = 64 << 20, 400 << 20
	got := liveHeapDuring(func() {
		kept := make([][]byte, 0, held>>20)
		for range held >> 20 {
			kept = append(kept, make([]byte, 1<<20))
		}
		for range garbage >> 16 {
			_ = append([]byte(nil), kept[0][:1<<16]...)
		}
		for from := collections(); collections() < from+2; { // one of the two begins after all was allocated
			time.Sleep(time.Millisecond)
		}
		runtime.KeepAlive(kept)
	})
	if got < held*3/4 || got > held*5/4 {
		t.Errorf("%d MiB found for %d held and %d of garbage", got>>20, held>>20, garbage>>20)
	}
}
