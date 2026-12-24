package stress

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// MaxShortLevel is the largest concurrency level [Run] accepts in the short
// test layer: the host cap of eight concurrent workers. Higher levels need the
// soak or nightly layer.
const MaxShortLevel = 8

// DefaultStall is the stall bound of one level when [Config.Stall] is zero
// and the test has no nearer deadline.
const DefaultStall = 2 * time.Minute

// maxStackDump bounds the goroutine dump attached to a deadlock report.
const maxStackDump = 4 << 20

// Goroutine is the per-goroutine handle a [Worker] receives: its generator,
// its position and its share of the operations.
//
// A Goroutine belongs to the goroutine it is handed to; only
// [Goroutine.Stopped] is safe for concurrent use.
type Goroutine struct {
	// Rand is this goroutine's generator, forked from the test's Env on the
	// test goroutine before the goroutine started.
	Rand *rand.Rand
	// Index is the goroutine's position in the level, in [0, Level).
	Index int
	// Level is the number of goroutines running in this level.
	Level int
	// Ops is this goroutine's share of [Config.Ops]: Ops/Level, plus one for
	// the first Ops%Level goroutines. It may be zero when Config.Ops < Level.
	Ops int

	stop *atomic.Bool
}

// Stopped reports whether the level is stopping: another worker failed or the
// stall bound expired. A worker checks it between operations and returns nil
// when it is set. Safe for concurrent use.
func (g *Goroutine) Stopped() bool { return g.stop.Load() }

// Worker is one goroutine's workload. It returns nil on success, including
// when it stops early because [Goroutine.Stopped] is set or ctx is cancelled,
// and an error describing the violated invariant otherwise. A Worker must not
// call t.Fatal, t.FailNow or runtime.Goexit: [Run] reports that as a failure.
// Worker functions run concurrently with each other and must synchronise any
// state they share.
type Worker func(ctx context.Context, g *Goroutine) error

// Config describes one stress run. It is a plain value, safe for concurrent
// reads.
type Config struct {
	// Workers are the workloads, assigned round-robin: goroutine i runs
	// Workers[i % len(Workers)]. At least one is required.
	Workers []Worker
	// Ops is the number of operations of one level, divided among its
	// goroutines (see [Goroutine.Ops]). It must not be negative.
	Ops int
	// Levels are the concurrency levels, run in order; each is at least 1,
	// and at most [MaxShortLevel] in the short layer. Use [Levels] for the
	// published levels.
	Levels []int
	// Stall bounds the wall time of one level; zero selects [DefaultStall],
	// shortened to half the time left before the test binary's deadline when
	// that is nearer. A level that exceeds it fails the test.
	Stall time.Duration
}

// LevelResult reports one completed level. Elapsed is reported for
// observation only; no test gates on it.
type LevelResult struct {
	// Goroutines is the level's concurrency.
	Goroutines int
	// Ops is the number of operations divided among the goroutines.
	Ops int
	// Elapsed is the level's wall time, from the start barrier to the last
	// worker's return.
	Elapsed time.Duration
}

// Result reports a completed [Run], one entry per level in order. It is a
// plain value, safe for concurrent reads.
type Result struct {
	Levels []LevelResult
}

// Levels returns the published concurrency levels of the active test layer
// ([testfw.Layer]): {1, 8} short, {1, 8, 64} soak, {1, 8, 64, 256, 1024}
// nightly, and records them on env's NOTE line.
func Levels(env *testfw.Env) []int {
	var levels []int
	switch testfw.Layer() {
	case testfw.Nightly:
		levels = []int{1, 8, 64, 256, 1024}
	case testfw.Soak:
		levels = []int{1, 8, 64}
	default:
		levels = []int{1, MaxShortLevel}
	}
	parts := make([]string, len(levels))
	for i, l := range levels {
		parts[i] = strconv.Itoa(l)
	}
	env.AddNote("stress.levels=" + strings.Join(parts, "/"))
	return levels
}

// Run runs cfg's workers at each of cfg.Levels and returns one [LevelResult]
// per level. It fails t, on the test goroutine, at the first worker error,
// panic or runtime.Goexit, at a stall, or on an invalid cfg; the remaining
// levels then do not run. Run must be called on the test goroutine.
//
// Each goroutine's generator is drawn from env with [testfw.Env.Fork] before
// any goroutine of the level starts; all goroutines of a level start together
// behind a barrier, to maximise overlap.
func Run(t testing.TB, env *testfw.Env, cfg Config) Result {
	t.Helper()
	if err := validate(cfg); err != nil {
		t.Fatalf("stress: %v", err)
	}
	stall := stallBound(t, cfg.Stall)
	res := Result{Levels: make([]LevelResult, 0, len(cfg.Levels))}
	for _, level := range cfg.Levels {
		lr, err := runLevel(t.Context(), env, cfg, level, stall)
		if err != nil {
			t.Fatalf("stress: %v", err)
		}
		res.Levels = append(res.Levels, lr)
	}
	return res
}

// validate checks cfg against the documented constraints and the short-layer
// level cap.
func validate(cfg Config) error {
	if len(cfg.Workers) == 0 {
		return errors.New("Config.Workers is empty")
	}
	for i, w := range cfg.Workers {
		if w == nil {
			return fmt.Errorf("Config.Workers[%d] is nil", i)
		}
	}
	if cfg.Ops < 0 {
		return fmt.Errorf("Config.Ops %d is negative", cfg.Ops)
	}
	if cfg.Stall < 0 {
		return fmt.Errorf("Config.Stall %v is negative", cfg.Stall)
	}
	if len(cfg.Levels) == 0 {
		return errors.New("Config.Levels is empty")
	}
	short := testfw.Layer() == testfw.Short
	for _, l := range cfg.Levels {
		if l < 1 {
			return fmt.Errorf("level %d is below 1", l)
		}
		if short && l > MaxShortLevel {
			return fmt.Errorf("level %d exceeds %d, the short-layer cap of this host; run it under the soak or nightly layer", l, MaxShortLevel)
		}
	}
	return nil
}

// stallBound resolves the stall bound of one level: d, or [DefaultStall]
// when d is zero, shortened to half the time left before t's deadline.
func stallBound(t testing.TB, d time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	d = DefaultStall
	if dt, ok := t.(interface{ Deadline() (time.Time, bool) }); ok {
		if deadline, set := dt.Deadline(); set {
			if half := time.Until(deadline) / 2; half > 0 && half < d {
				d = half
			}
		}
	}
	return d
}

// graceFor is how long a stalled level's workers get to honour cancellation
// before the level is reported as deadlocked: a tenth of the stall bound,
// within [1 s, 10 s].
func graceFor(stall time.Duration) time.Duration {
	return min(max(stall/10, time.Second), 10*time.Second)
}

// firstError keeps the first error reported by any worker of a level.
type firstError struct {
	mu  sync.Mutex
	err error
}

func (f *firstError) set(err error) {
	f.mu.Lock()
	if f.err == nil {
		f.err = err
	}
	f.mu.Unlock()
}

func (f *firstError) get() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

// runLevel runs one level. The returned error describes the first worker
// failure, a stall, or a deadlock.
func runLevel(parent context.Context, env *testfw.Env, cfg Config, level int, stall time.Duration) (LevelResult, error) {
	gs := make([]*Goroutine, level)
	var stop atomic.Bool
	per, extra := cfg.Ops/level, cfg.Ops%level
	for i := range level {
		ops := per
		if i < extra {
			ops++
		}
		gs[i] = &Goroutine{Rand: env.Fork(), Index: i, Level: level, Ops: ops, stop: &stop}
	}

	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	var first firstError
	var running atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, g := range gs {
		w := cfg.Workers[g.Index%len(cfg.Workers)]
		running.Add(1)
		fail := func(err error) {
			first.set(fmt.Errorf("level %d, goroutine %d: %w", level, g.Index, err))
			stop.Store(true)
			cancel()
		}
		wg.Go(func() {
			defer running.Add(-1)
			<-start
			call(ctx, w, g, fail)
		})
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	began := time.Now()
	close(start)
	timer := time.NewTimer(stall)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		stop.Store(true)
		cancel()
		grace := time.NewTimer(graceFor(stall))
		defer grace.Stop()
		select {
		case <-done:
			return LevelResult{}, fmt.Errorf("stall: level %d did not complete within %v; its workers returned only after cancellation%s", level, stall, workerCause(first.get()))
		case <-grace.C:
			return LevelResult{}, fmt.Errorf("deadlock: level %d did not complete within %v and %d of %d workers still running %v after cancellation%s\n%s",
				level, stall, running.Load(), level, graceFor(stall), workerCause(first.get()), stacks())
		}
	}
	lr := LevelResult{Goroutines: level, Ops: cfg.Ops, Elapsed: time.Since(began)}
	return lr, first.get()
}

// workerCause renders the first worker error, if any, for a stall or
// deadlock report.
func workerCause(err error) string {
	if err == nil {
		return ""
	}
	return "; first worker error: " + err.Error()
}

// call runs w and reports its error, panic or runtime.Goexit through fail.
// A panic or Goexit is converted into a failure, so it reaches the test
// goroutine with its stack and the reproduce line is printed; the panic is
// not hidden. fail is called from a deferred function because runtime.Goexit
// unwinds the whole goroutine: no caller frame would see a return value.
func call(ctx context.Context, w Worker, g *Goroutine, fail func(error)) {
	returned := false
	defer func() {
		if r := recover(); r != nil {
			fail(fmt.Errorf("worker panic: %v\n%s", r, debug.Stack()))
			return
		}
		if !returned {
			fail(errors.New("worker called runtime.Goexit (t.Fatal or t.FailNow from a worker goroutine); return an error instead"))
		}
	}()
	err := w(ctx, g)
	returned = true
	if err != nil {
		fail(err)
	}
}

// stacks returns the stacks of every goroutine, at most maxStackDump bytes.
func stacks() []byte {
	buf := make([]byte, 64<<10)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) || len(buf) >= maxStackDump {
			return buf[:n]
		}
		buf = make([]byte, min(2*len(buf), maxStackDump))
	}
}

// SameAsSerial requires work to be thread-safe and deterministic: it runs
// parts parts serially on the test goroutine, then on parts goroutines at
// once, giving part i an identically seeded generator in both runs, and fails
// t when any part's concurrent result is not equal to its serial result.
// A difference can only come from interference between the goroutines (shared
// mutable state, a data race, an unsafe cache), the failure
// BaseTokenStreamTestCase.checkRandomData looks for.
//
// parts is a concurrency level and obeys the same short-layer cap as [Run];
// the concurrent run goes through Run, so panics and stalls are reported the
// same way. work runs concurrently with itself; equal runs on the test
// goroutine. SameAsSerial must be called on the test goroutine.
func SameAsSerial[R any](t testing.TB, env *testfw.Env, parts int, work func(r *rand.Rand, part int) R, equal func(a, b R) bool) {
	t.Helper()
	if parts < 1 {
		t.Fatalf("stress: SameAsSerial: parts %d is below 1", parts)
	}
	seeds := make([][2]uint64, parts)
	r := env.Rand()
	for i := range seeds {
		seeds[i] = [2]uint64{r.Uint64(), r.Uint64()}
	}
	gen := func(i int) *rand.Rand {
		return rand.New(rand.NewPCG(seeds[i][0], seeds[i][1])) //nolint:gosec // G404: reproducible seeded test randomness; never used for secrets
	}

	serial := make([]R, parts)
	for i := range parts {
		serial[i] = work(gen(i), i)
	}
	concurrent := make([]R, parts)
	Run(t, env, Config{
		Workers: []Worker{func(_ context.Context, g *Goroutine) error {
			concurrent[g.Index] = work(gen(g.Index), g.Index)
			return nil
		}},
		Ops:    parts,
		Levels: []int{parts},
	})
	for i := range parts {
		if !equal(serial[i], concurrent[i]) {
			t.Fatalf("stress: SameAsSerial: part %d of %d: the concurrent result differs from the serial result\nserial:     %s\nconcurrent: %s",
				i, parts, clip(serial[i]), clip(concurrent[i]))
		}
	}
}

// clip renders v for a failure message, truncated to 512 bytes.
func clip(v any) string {
	s := fmt.Sprintf("%v", v)
	if len(s) > 512 {
		return s[:512] + "..."
	}
	return s
}
