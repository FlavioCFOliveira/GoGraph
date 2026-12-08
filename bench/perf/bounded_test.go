package perf

import (
	"cmp"
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"

	"pgregory.net/rapid"
)

// refUnion is the reference the streaming union must equal: every interval
// sorted by start and merged when overlapping or touching, as the engine did
// before it bounded its memory.
func refUnion(all []ival) (out []ival, total int64) {
	all = slices.Clone(all)
	slices.SortFunc(all, func(a, b ival) int { return cmp.Compare(a.s, b.s) })
	for _, x := range all {
		if n := len(out); n > 0 && x.s <= out[n-1].e {
			out[n-1].e = max(out[n-1].e, x.e)
			continue
		}
		out = append(out, x)
	}
	for _, x := range out {
		total += x.e - x.s
	}
	return out, total
}

func testRun(spanMax int64) *run {
	r := &run{}
	r.spanMax.Store(spanMax)
	return r
}

// genStream draws a member's stream: starts never decrease and no interval
// starts before the previous one ends (one goroutine's Dos), with zero gaps
// (touching) and zero lengths (a Do below the clock's tick) included.
func genStream(t *rapid.T, label string, origin int64) []ival {
	n := rapid.IntRange(0, 3000).Draw(t, label+"n")
	out := make([]ival, 0, n)
	at := origin
	for range n {
		at += rapid.SampledFrom([]int64{0, 0, 1, 7, 41, 1000, 300000}).Draw(t, label+"gap")
		d := rapid.SampledFrom([]int64{0, 1, 42, 125, 2000, 2000000}).Draw(t, label+"len")
		out = append(out, ival{at, at + d})
		at += d
	}
	return out
}

// TestUnionEqualsSortedMerge pins the exactness of the bounded union: for any
// streams, any interleaving of their pushes, any lock contention (a busy lock
// makes a member keep buffering) and any nesting (the union streaming into a
// member of an enclosing union), the length, the bounds and the closed
// intervals equal the sort-and-merge of every interval.
func TestUnionEqualsSortedMerge(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		r := testRun(math.MaxInt64)
		outer := r.newUnion(nil, func(error) { t.Fatal("outer union failed") })
		// The owner of the inner scope and a sibling are the outer members.
		owner := outer.member(0)
		inner := r.newUnion(owner, func(error) { t.Fatal("inner union failed") })
		w := rapid.IntRange(1, 6).Draw(t, "members")
		streams := make([][]ival, w)
		members := make([]*spanStream, w)
		var all []ival
		for i := range w {
			streams[i] = genStream(t, "m", rapid.Int64Range(0, 5000).Draw(t, "origin"))
			members[i] = inner.member(0)
			all = append(all, streams[i]...)
		}
		sibling := genStream(t, "sib", 0)
		sib := outer.member(0)
		pos := make([]int, w)
		sp := 0
		for {
			live := make([]int, 0, w+1)
			for i := range w {
				if pos[i] <= len(streams[i]) {
					live = append(live, i)
				}
			}
			if sp <= len(sibling) {
				live = append(live, w)
			}
			if len(live) == 0 {
				break
			}
			i := rapid.SampledFrom(live).Draw(t, "next")
			if i == w {
				if sp == len(sibling) {
					sib.finish()
				} else {
					sib.push(sibling[sp].s, sibling[sp].e)
				}
				sp++
				continue
			}
			st := members[i]
			if pos[i] == len(streams[i]) {
				st.finish()
				pos[i]++
				continue
			}
			x := streams[i][pos[i]]
			busy := len(st.buf) < spanHardBatch-1 && rapid.Bool().Draw(t, "busy")
			if busy {
				inner.mu.Lock() // a contended lock: the push must not publish
			}
			st.push(x.s, x.e)
			if busy {
				inner.mu.Unlock()
			}
			pos[i]++
		}
		sc, total, err := inner.result()
		if err != nil {
			t.Fatal(err)
		}
		want, wantTotal := refUnion(all)
		if total != wantTotal {
			t.Fatalf("union length %d, want %d", total, wantTotal)
		}
		if sc.any != (len(want) > 0) || (sc.any && (sc.first != want[0].s || sc.last != want[len(want)-1].e)) {
			t.Fatalf("bounds %+v, want %v…%v", sc, want[:min(1, len(want))], want[max(0, len(want)-1):])
		}
		owner.finish()
		osc, ototal, err := outer.result()
		if err != nil {
			t.Fatal(err)
		}
		owant, owantTotal := refUnion(append(all, sibling...))
		if ototal != owantTotal || osc.any != (len(owant) > 0) || (osc.any && (osc.first != owant[0].s || osc.last != owant[len(owant)-1].e)) {
			t.Fatalf("enclosing union %+v length %d, want length %d", osc, ototal, owantTotal)
		}
		if held := r.spansHeld.Load(); held != 0 {
			t.Fatalf("%d intervals still held after every member finished", held)
		}
	})
}

// TestUnionHoldsAboutOneBatchPerMember pins the memory bound when every
// member progresses: 8 members of 200 000 intervals each, pushed in
// lockstep, never hold more than two batches per member at once, where
// keeping every interval held 1 600 000.
func TestUnionHoldsAboutOneBatchPerMember(t *testing.T) {
	t.Parallel()
	const members, n = 8, 200000
	r := testRun(math.MaxInt64)
	u := r.newUnion(nil, func(error) { t.Fatal("union failed") })
	ss := make([]*spanStream, members)
	for i := range ss {
		ss[i] = u.member(0)
	}
	var peak int64
	for k := range int64(n) {
		for i, st := range ss {
			s := k*100 + int64(i)*10
			st.push(s, s+5)
			peak = max(peak, r.spansHeld.Load())
		}
	}
	for _, st := range ss {
		st.finish()
	}
	_, total, err := u.result()
	if err != nil || total != members*n*5 {
		t.Fatalf("total %d, err %v; want %d", total, err, members*n*5)
	}
	if limit := int64(2 * members * spanBatch); peak > limit {
		t.Fatalf("peak held %d intervals, want at most %d", peak, limit)
	}
	t.Logf("peak held %d of %d intervals", peak, members*n)
}

// TestUnionSlowMemberHitsSpanLimit: a member that never publishes (a long Do)
// holds every later interval of the others; beyond spans.max the union fails
// with ErrSpanLimit naming the property, stops its scope, and frees what it
// held, instead of approximating or growing without bound.
func TestUnionSlowMemberHitsSpanLimit(t *testing.T) {
	t.Parallel()
	r := testRun(2000)
	var stopped error
	u := r.newUnion(nil, func(err error) { stopped = err })
	slow, fast := u.member(0), u.member(0)
	for k := range int64(5000) {
		fast.push(k*10, k*10+5)
	}
	if !errors.Is(stopped, ErrSpanLimit) || !strings.Contains(stopped.Error(), PropSpansMax) {
		t.Fatalf("onErr got %v, want ErrSpanLimit naming %s", stopped, PropSpansMax)
	}
	fast.finish()
	slow.finish()
	if _, _, err := u.result(); !errors.Is(err, ErrSpanLimit) {
		t.Fatalf("result error %v, want ErrSpanLimit", err)
	}
	if held := r.spansHeld.Load(); held != 0 {
		t.Fatalf("%d intervals still held after the failure", held)
	}
}

// gateRegistry registers Fast (count 1) and Gate, whose Do waits until Fast
// ran gateN times or the run stops it: a member stuck in one long Do while
// another produces many intervals.
func gateRegistry(t *testing.T, gateN int64) *Registry {
	t.Helper()
	reg := NewRegistry()
	var fast atomic.Int64
	ready := make(chan struct{})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(reg.Register(&TaskType{Name: "Fast", Unit: "op", New: func(Params) (Task, error) {
		return &funcTask{do: func(context.Context, *RunContext, Worker) (Result, error) {
			if fast.Add(1) == gateN {
				close(ready)
			}
			return Result{Count: 1}, nil
		}}, nil
	}}))
	must(reg.Register(&TaskType{Name: "Gate", Unit: "op", New: func(Params) (Task, error) {
		return &funcTask{do: func(ctx context.Context, _ *RunContext, _ Worker) (Result, error) {
			select {
			case <-ready:
				return Result{Count: 1}, nil
			case <-ctx.Done():
				return Result{}, ctx.Err()
			}
		}}, nil
	}}))
	return reg
}

func runScript(t *testing.T, reg *Registry, src string) (*memSink, error) {
	t.Helper()
	sc, err := script.Parse("t.bench", strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	p, err := Bind(sc, reg)
	if err != nil {
		t.Fatal(err)
	}
	sink := &memSink{}
	var e Engine
	return sink, e.Run(context.Background(), p, sink)
}

// TestSpanLimitAbortsRunTyped: in a parallel block where one worker sits in a
// Do until the other has run 20 000 Dos, the other's intervals cannot be
// released; with spans.max = 3000 the run fails with ErrSpanLimit, and with
// the default the block's elapsed time is the exact union, at most its
// window.
func TestSpanLimitAbortsRunTyped(t *testing.T) {
	t.Parallel()
	const src = "---\n[ \"B\" Gate { Fast > : 20000 ]\n"
	if _, err := runScript(t, gateRegistry(t, 20000), "spans.max = 3000\n"+src); !errors.Is(err, ErrSpanLimit) {
		t.Fatalf("Run with spans.max = 3000: %v, want ErrSpanLimit", err)
	}
	sink, err := runScript(t, gateRegistry(t, 20000), src)
	if err != nil {
		t.Fatal(err)
	}
	var blk *Record
	for i := range sink.recs {
		if sink.recs[i].Task == "B" {
			blk = &sink.recs[i]
		}
	}
	if blk == nil || blk.Count != 20001 || blk.ElapsedNs <= 0 || blk.ElapsedNs > blk.WindowNs {
		t.Fatalf("block record %+v", blk)
	}
}

// TestLatencyLimitIsExactAndTyped: a ">" execution keeps at most latency.max
// samples, all exact: exactly latency.max passes with every sample, one more
// fails with ErrLatencyLimit naming the property, serially and in a parallel
// block whose workers share the bound.
func TestLatencyLimitIsExactAndTyped(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, c := range []struct {
		src  string
		fail bool
		want uint64
	}{
		{"latency.max = 10\n---\n{ \"L\" Tick > : 10\n", false, 10},
		{"latency.max = 10\n---\n{ \"L\" Tick > : 11\n", true, 0},
		{"latency.max = 7\n---\n[ \"L\" Tick > : 7\n", false, 7},
		{"latency.max = 7\n---\n[ \"L\" Tick > : 8\n", true, 0},
		// Caught by the merged count: no worker reaches latChunk samples.
		{"latency.max = 4096\n---\n[ \"L\" Tick > : 4096\n", false, 4096},
		{"latency.max = 4095\n---\n[ \"L\" Tick > : 4096\n", true, 0},
		// Caught by the shared count while the timed workers run.
		{"latency.max = 5000\n---\n[ \"L\" Tick Tick > : 10s\n", true, 0},
	} {
		sink, err := f.run(t, c.src)
		if c.fail {
			if !errors.Is(err, ErrLatencyLimit) || !strings.Contains(err.Error(), PropLatencyMax) {
				t.Errorf("%q: %v, want ErrLatencyLimit naming %s", c.src, err, PropLatencyMax)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c.src, err)
			continue
		}
		var got uint64
		for _, r := range sink.recs {
			if r.Task == "L" && r.Latency != nil {
				got = r.Latency.Count()
			}
		}
		if got != c.want {
			t.Errorf("%q: %d samples, want %d", c.src, got, c.want)
		}
	}
}
