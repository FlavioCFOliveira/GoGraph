package perf

import (
	"context"
	"errors"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
)

// Oracle tasks with known costs: the regression tests of the measurement
// region (audit of rmp #3272–#3275). Each test fails on the behaviour the
// audit measured and passes on the corrected one.

// keepAlive keeps allocations reachable so that they reach the heap; an
// atomic pointer to the first byte adds no allocation and no data race.
var keepAlive atomic.Pointer[byte]

type oracle struct {
	setup    func()
	do       func(w Worker) Result
	verify   func() uint64
	teardown func()
}

func (o *oracle) Setup(context.Context, *RunContext) error {
	if o.setup != nil {
		o.setup()
	}
	return nil
}

func (o *oracle) Do(_ context.Context, _ *RunContext, w Worker) (Result, error) { return o.do(w), nil }

func (o *oracle) Teardown(context.Context, *RunContext, Result) error {
	if o.teardown != nil {
		o.teardown()
	}
	return nil
}

// verifying is an oracle that implements Verifier.
type verifying struct{ oracle }

func (v *verifying) Verify(context.Context, *RunContext, Worker, Result) (uint64, error) {
	return v.verify(), nil
}

// counting is an oracle that implements CountingVerifier: Do returns count 0
// and VerifyCount supplies the count the oracle's v parameter names; td
// records the Result Teardown received.
type counting struct {
	oracle
	n  int64
	td *Result
}

func (c *counting) Verify(context.Context, *RunContext, Worker, Result) (uint64, error) {
	return 0, errors.New("counting: Verify called instead of VerifyCount")
}

func (c *counting) VerifyCount(_ context.Context, _ *RunContext, _ Worker, res Result) (int64, uint64, error) {
	return c.n, res.Digest + uint64(c.n), nil
}

func (c *counting) Teardown(_ context.Context, _ *RunContext, res Result) error {
	*c.td = res
	return nil
}

func oracleRun(t *testing.T, src string) []Record {
	t.Helper()
	reg := NewRegistry()
	p := []ParamSpec{{Name: "v", Kind: KindInt, Default: "0"}}
	mk := func(name string, f func(v int64) Task) {
		t.Helper()
		if err := reg.Register(&TaskType{Name: name, Unit: "op", Params: p, New: func(ps Params) (Task, error) {
			v, _ := ps.Int("v")
			return f(v), nil
		}}); err != nil {
			t.Fatal(err)
		}
	}
	one := func(Worker) Result { return Result{Count: 1} }
	alloc := func(n int64) { keepAlive.Store(&make([]byte, n)[0]) }
	mk("Nop", func(int64) Task { return &oracle{do: one} })
	mk("SetupSleep", func(v int64) Task {
		return &oracle{setup: func() { time.Sleep(time.Duration(v) * time.Microsecond) }, do: one}
	})
	mk("TdAlloc", func(v int64) Task { return &oracle{do: one, teardown: func() { alloc(v) }} })
	mk("TdSleep", func(v int64) Task {
		return &oracle{do: one, teardown: func() { time.Sleep(time.Duration(v) * time.Microsecond) }}
	})
	if err := reg.Register(&TaskType{Name: "SlowReport", Unit: "report", Report: true, Params: p, New: func(ps Params) (Task, error) {
		v, _ := ps.Int("v")
		return &oracle{do: func(Worker) Result {
			time.Sleep(time.Duration(v) * time.Microsecond)
			alloc(4096)
			return Result{}
		}}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	mk("SetupAlloc", func(v int64) Task { return &oracle{setup: func() { alloc(v) }, do: one} })
	mk("DoAlloc", func(v int64) Task { return &oracle{do: func(Worker) Result { alloc(v); return Result{Count: 1} }} })
	mk("Hiccup", func(v int64) Task {
		return &oracle{do: func(w Worker) Result {
			if w.Iter%10 == 9 {
				time.Sleep(time.Duration(v) * time.Microsecond)
			}
			return Result{Count: 1}
		}}
	})
	mk("Sleep", func(v int64) Task {
		return &oracle{do: func(Worker) Result { time.Sleep(time.Duration(v) * time.Microsecond); return Result{Count: 1} }}
	})
	// Signal and AwaitSignal order two items without a clock: AwaitSignal
	// returns only once some Signal has run, however the scheduler delays
	// either (rmp #3593).
	signal := make(chan struct{})
	var signalOnce sync.Once
	mk("Signal", func(int64) Task {
		return &oracle{do: func(Worker) Result { signalOnce.Do(func() { close(signal) }); return Result{Count: 1} }}
	})
	mk("AwaitSignal", func(int64) Task {
		return &oracle{do: func(Worker) Result { <-signal; return Result{Count: 1} }}
	})
	mk("Verified", func(v int64) Task {
		return &verifying{oracle{do: func(Worker) Result { return Result{Count: 1, Digest: 7} }, verify: func() uint64 {
			time.Sleep(time.Duration(v) * time.Microsecond)
			alloc(64 << 10)
			return 42
		}}}
	})
	mk("Counted", func(v int64) Task {
		return &counting{oracle: oracle{do: func(Worker) Result { return Result{Digest: 1} }}, n: v, td: &countedTeardown}
	})
	s, err := script.Parse("oracle.bench", strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	plan, err := Bind(s, reg)
	if err != nil {
		t.Fatal(err)
	}
	sink := &memSink{}
	var e Engine
	if err := e.Run(context.Background(), plan, sink); err != nil {
		t.Fatal(err)
	}
	return sink.recs
}

// noGC disables the garbage collector for the test: a GC cycle makes the
// runtime allocate on its own behalf (sudogs of its mark workers after
// clearpools), which the exact process-wide counters rightly include but an
// oracle of the task's own allocation must exclude.
func noGC(t *testing.T) {
	t.Helper()
	runtime.GC()
	p := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(p) })
}

func named(recs []Record, task string) []Record {
	var out []Record
	for i := range recs {
		if recs[i].Task == task {
			out = append(out, recs[i])
		}
	}
	return out
}

func single(t *testing.T, recs []Record, task string) Record {
	t.Helper()
	rs := named(recs, task)
	if len(rs) != 1 {
		t.Fatalf("%d records of %s, want 1", len(rs), task)
	}
	return rs[0]
}

// TestAllocationIsExactAndDoOnly covers audit C1, C2 and C10 with
// alloc.exact: Do allocating exactly 1 KiB reads exactly 1024 bytes and one
// object per record; allocations of Setup and Teardown read zero; and the
// framework's own work (the ">" histogram, emitting 300 child records and
// copying their histograms) is excluded from the enclosing records, which
// therefore read exactly the sum of their children's work.
func TestAllocationIsExactAndDoOnly(t *testing.T) { //nolint:paralleltest // exact process-wide allocation reads
	noGC(t)
	recs := oracleRun(t, "alloc.exact = true\n---\n"+
		"{ \"D\" DoAlloc(v: 1024) } : 50\n"+
		"{ \"T\" TdAlloc(v: 262144) } : 20\n"+
		"{ \"U\" SetupAlloc(v: 262144) } : 20\n"+
		"{ \"O\" { \"H\" Nop > : 1 } : 300\n"+
		"{ \"N\" Nop } : 300\n")
	for _, c := range []struct {
		task         string
		bytes, objs  uint64
		measuredOnly bool
	}{
		{"DoAlloc(v: 1024)", 1024, 1, true},
		{"TdAlloc(v: 262144)", 0, 0, true},
		{"SetupAlloc(v: 262144)", 0, 0, true},
		{"H", 0, 0, true},
		{"O", 0, 0, true},
		{"N", 0, 0, true},
		{"Nop", 0, 0, true},
	} {
		rs := named(recs, c.task)
		if len(rs) == 0 {
			t.Fatalf("no record of %s", c.task)
		}
		for _, r := range rs {
			if !r.AllocMeasured || r.AllocBytes != c.bytes || r.AllocObjects != c.objs {
				t.Fatalf("%s (%s): measured %v, %d bytes / %d objects (gc %d), want exactly %d / %d",
					c.task, r.Path, r.AllocMeasured, r.AllocBytes, r.AllocObjects, r.GCCycles, c.bytes, c.objs)
			}
		}
	}
	d := single(t, recs, "D")
	if d.AllocBytes != 50*1024 || d.AllocObjects != 50 {
		t.Fatalf("D = %d bytes / %d objects, want exactly the sum of its children, 51200 / 50", d.AllocBytes, d.AllocObjects)
	}
}

// TestAllocationOfParallelBlocks covers audit C9 as revised by D1 of rmp
// #3283: process-wide counters cannot separate a parallel block's Do
// allocations from its workers' concurrent Setup and Teardown allocations, so
// neither the block nor its leaf records carry allocation figures, while a
// serial sequence beside them stays exact.
func TestAllocationOfParallelBlocks(t *testing.T) { //nolint:paralleltest // exact process-wide allocation reads
	noGC(t)
	recs := oracleRun(t, "alloc.exact = true\n---\n[ DoAlloc(v: 1024) ] : 4\n[ { \"W\" SetupAlloc(v: 4096) DoAlloc(v: 1024) } : 3 ] : 4\n{ \"S\" DoAlloc(v: 1024) } : 3\n")
	for _, task := range []string{"Par_4", "Par_4#2", "DoAlloc(v: 1024)", "W"} {
		rs := named(recs, task)
		if len(rs) == 0 {
			t.Fatalf("no record of %s", task)
		}
		for _, r := range rs {
			if r.Path == "S/DoAlloc(v: 1024)" {
				continue
			}
			if r.AllocMeasured || r.AllocBytes != 0 {
				t.Fatalf("%s on worker %d carries allocation figures (%d bytes) although it ran beside other workers", r.Path, r.Worker, r.AllocBytes)
			}
		}
	}
	if s := single(t, recs, "S"); !s.AllocMeasured || s.AllocBytes != 3*1024 || s.AllocObjects != 3 {
		t.Fatalf("S: measured %v, %d bytes / %d objects, want exactly 3072 / 3", s.AllocMeasured, s.AllocBytes, s.AllocObjects)
	}
	// Without alloc.exact nothing is measured.
	for _, r := range oracleRun(t, "{ \"D\" DoAlloc(v: 1024) } : 3\n") {
		if r.AllocMeasured {
			t.Fatalf("%s measured without alloc.exact", r.Path)
		}
	}
}

// TestLatencyTimesDoOnly covers audit C3: a task that sleeps 2 ms in Setup
// and does nothing in Do has Do-sized latency samples, as its own records.
func TestLatencyTimesDoOnly(t *testing.T) {
	t.Parallel()
	recs := oracleRun(t, "{ \"L\" SetupSleep(v: 2000) > : 20\n")
	l := single(t, recs, "L")
	if l.Latency == nil || l.Latency.Count() != 20 {
		t.Fatalf("latency %v, want 20 samples", l.Latency)
	}
	if p99 := l.Latency.P99(); p99 > (100 * time.Microsecond).Nanoseconds() {
		t.Fatalf("latency p99 %v: it includes Setup's 2 ms sleep", time.Duration(p99))
	}
}

// TestStartNsOfARecordSpanningAReset covers audit C4: a record that encloses
// a ResetSystem keeps the origin of its own start, so its StartNs is never
// negative and OriginNs+StartNs orders it before its children.
func TestStartNsOfARecordSpanningAReset(t *testing.T) {
	t.Parallel()
	recs := oracleRun(t, "{ \"S\" Sleep(v: 200) ResetSystem Sleep(v: 200) }\n")
	s := single(t, recs, "S")
	kids := named(recs, "Sleep(v: 200)")
	if s.StartNs < 0 || len(kids) != 2 {
		t.Fatalf("S StartNs %d, %d children", s.StartNs, len(kids))
	}
	if kids[1].OriginNs <= 0 || kids[1].OriginNs+kids[1].StartNs < s.OriginNs+s.StartNs+kids[0].ElapsedNs {
		t.Fatalf("after the reset: origin %d start %d; S origin %d start %d", kids[1].OriginNs, kids[1].StartNs, s.OriginNs, s.StartNs)
	}
}

// TestEnclosingRecordsExcludeFrameworkWork covers audit C11 and D9 of rmp
// #3283: an enclosing sequence's elapsed time is exactly the sum of its
// children's, whatever the framework does between them (emission,
// bookkeeping, latency recording); with alloc.exact every record is untimed,
// since the stop-the-world reads around each Do perturb timings (D7).
func TestEnclosingRecordsExcludeFrameworkWork(t *testing.T) { //nolint:paralleltest // exact process-wide allocation reads
	noGC(t)
	recs := oracleRun(t, "{ \"N\" Nop } : 300\n")
	parent := single(t, recs, "N")
	var kids int64
	for _, r := range named(recs, "Nop") {
		kids += r.ElapsedNs
	}
	if parent.ElapsedNs != kids {
		t.Fatalf("N elapsed %d ns, children %d ns: the enclosing record is not exactly its children's work", parent.ElapsedNs, kids)
	}
	for _, r := range oracleRun(t, "alloc.exact = true\n---\n{ \"N\" Nop } : 30\n") {
		if !r.Untimed || r.ElapsedNs != 0 || r.WindowNs != 0 || r.StartNs != 0 {
			t.Fatalf("%s under alloc.exact: untimed %v elapsed %d window %d start %d", r.Path, r.Untimed, r.ElapsedNs, r.WindowNs, r.StartNs)
		}
	}
}

// TestPacedLatencyIsResponseTime covers audit C12: when every tenth
// operation stalls 20 ms at 1000/s offered, the operations queued behind it
// report their delay behind schedule, so the median is in milliseconds, not
// the sub-microsecond service time.
func TestPacedLatencyIsResponseTime(t *testing.T) {
	t.Parallel()
	c := single(t, oracleRun(t, "{ \"C\" Hiccup(v: 20000) > : 40 : 1000/s\n"), "C")
	if p50 := c.Latency.P50(); p50 < (5 * time.Millisecond).Nanoseconds() {
		t.Fatalf("paced p50 %v: queueing delay behind schedule is omitted", time.Duration(p50))
	}
}

// TestPacedRateIsExact covers audit C13 and R1: ten operations at 100/s that
// keep up span exactly ten slots, 100 ms, so the rate is exactly 100/s; the
// lateness of every start is reported and, being the scheduler's and not the
// work's, kept out of the elapsed time (its size depends on the host's load,
// so it is reported, not bounded here).
func TestPacedRateIsExact(t *testing.T) {
	t.Parallel()
	p := single(t, oracleRun(t, "{ \"P\" Nop } : 10 : 100/s\n"), "P")
	if p.ElapsedNs != (100 * time.Millisecond).Nanoseconds() {
		t.Fatalf("paced elapsed %v, want exactly 100ms (10 slots of 10ms)", time.Duration(p.ElapsedNs))
	}
	if p.PaceStarts != 10 || p.PaceLateMaxNs < 0 || p.PaceLateNs < p.PaceLateMaxNs {
		t.Fatalf("pace starts %d late sum %d max %d", p.PaceStarts, p.PaceLateNs, p.PaceLateMaxNs)
	}
}

// TestBackgroundCountIsLabelled covers audit R3: a sequence's count includes
// its background items' counts, and Background states how much.
func TestBackgroundCountIsLabelled(t *testing.T) {
	t.Parallel()
	recs := oracleRun(t, "{ \"S\" { \"B\" Sleep(v: 100) } : * & { \"F\" Sleep(v: 1000) } : 5 }\n")
	s, b := single(t, recs, "S"), single(t, recs, "B")
	if b.Count < 1 || s.Background != b.Count || s.Count != 5+b.Count {
		t.Fatalf("S count %d background %d, B count %d", s.Count, s.Background, b.Count)
	}
	if f := single(t, recs, "F"); f.Background != 0 {
		t.Fatalf("F background %d, want 0", f.Background)
	}
}

// TestOverlapCountsRecordsStartedDuringTheWindow pins the definition of
// Overlap (audit R4): a parallel block's record counts every record its
// workers start, its own descendants included.
func TestOverlapCountsRecordsStartedDuringTheWindow(t *testing.T) {
	t.Parallel()
	recs := oracleRun(t, "[ { \"A\" Sleep(v: 20000) } { \"B\" Sleep(v: 5000) Nop Nop } ]\n")
	if p := single(t, recs, "Par"); p.Overlap != 6 {
		t.Fatalf("Par overlap %d, want 6 (A, its Sleep, B, its Sleep and two Nops)", p.Overlap)
	}
	if a := single(t, recs, "A"); a.Overlap < 2 || a.Overlap > 4 {
		t.Fatalf("A overlap %d: the two Nops start on worker 1 during A; B and its Sleep only if they start after A", a.Overlap)
	}
}

// TestVerifyIsNotMeasured covers the untimed verification step (#3277): a
// Verify that sleeps 2 ms and allocates 64 KiB sets the digest but adds
// nothing to the record's elapsed time, latency or allocation, nor to the
// enclosing sequences. Allocation is read in an alloc.exact run, timing in a
// timed one.
func TestVerifyIsNotMeasured(t *testing.T) { //nolint:paralleltest // exact process-wide allocation reads
	noGC(t)
	const src = "{ \"S\" Verified(v: 2000) } : 5\n{ \"L\" Verified(v: 2000) > : 5\n"
	exact := oracleRun(t, "alloc.exact = true\n---\n"+src)
	for _, r := range named(exact, "Verified(v: 2000)") {
		if r.Digest != 42 || !r.AllocMeasured || r.AllocBytes != 0 {
			t.Fatalf("Verified: digest %d measured %v alloc %d", r.Digest, r.AllocMeasured, r.AllocBytes)
		}
	}
	for _, task := range []string{"S", "L"} {
		if r := single(t, exact, task); r.Digest != 5*42 || !r.AllocMeasured || r.AllocBytes != 0 {
			t.Fatalf("%s: digest %d measured %v alloc %d; want 210, 0 bytes", task, r.Digest, r.AllocMeasured, r.AllocBytes)
		}
	}
	timed := oracleRun(t, src)
	limit := time.Millisecond.Nanoseconds()
	for _, r := range named(timed, "Verified(v: 2000)") {
		if r.ElapsedNs > limit {
			t.Fatalf("Verified: elapsed %v includes Verify", time.Duration(r.ElapsedNs))
		}
	}
	s, l := single(t, timed, "S"), single(t, timed, "L")
	if s.ElapsedNs > limit || l.Latency.Max() > limit || l.ElapsedNs > limit {
		t.Fatalf("S elapsed %v, L latency max %v elapsed %v: Verify was timed", time.Duration(s.ElapsedNs), time.Duration(l.Latency.Max()), time.Duration(l.ElapsedNs))
	}
	if s.WindowNs < 4*2*limit { // four 2 ms Verify calls lie between the first and the last Do
		t.Fatalf("S window %v: Verify did not run between the Dos", time.Duration(s.WindowNs))
	}
}

// countedTeardown is the last Result a Counted oracle's Teardown received.
var countedTeardown Result

// TestCountingVerifierSetsTheCount covers the CountingVerifier hook (rmp
// #3285): a Do that returns count 0 records the count VerifyCount supplies,
// on its own record, in the enclosing sequence's sum and in the Result passed
// to Teardown, with VerifyCount's digest; a disabled item ("-") still records
// count 0. Before the hook the record kept Do's count 0.
func TestCountingVerifierSetsTheCount(t *testing.T) { //nolint:paralleltest // countedTeardown is shared by the oracle
	recs := oracleRun(t, "---\n{ \"S\" Counted(v: 3) } : 4\n{ \"D\" -Counted(v: 5) } : 2\n")
	for _, r := range named(recs, "Counted(v: 3)") {
		if r.Count != 3 || r.Digest != 4 {
			t.Fatalf("Counted: count %d digest %d, want 3 and 4", r.Count, r.Digest)
		}
	}
	if s := single(t, recs, "S"); s.Count != 12 || s.Digest != 16 {
		t.Fatalf("S: count %d digest %d, want 12 and 16", s.Count, s.Digest)
	}
	if d := single(t, recs, "D"); d.Count != 0 || d.Digest != 12 {
		t.Fatalf("D: count %d digest %d, want 0 and 12", d.Count, d.Digest)
	}
	if countedTeardown.Count != 5 || countedTeardown.Digest != 6 {
		t.Fatalf("Teardown received %+v, want count 5 and digest 6", countedTeardown)
	}
}
