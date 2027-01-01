package perf

import (
	"cmp"
	"slices"
	"testing"
	"time"
)

// Regression tests of the final verification audit of the enclosing records
// (rmp #3283): every enclosing record reports exactly the union of the Do
// intervals it contains, and exactly their allocation. The oracle cases come
// from the audit's harness (scratchpad final-audit, s1–s9); each fails on the
// behaviour the audit measured and passes on the corrected one.

// recSpan is the measured interval of a contiguous record (a task, whose
// window is its Do) on the run timeline.
func recSpan(r *Record) [2]int64 {
	s := r.OriginNs + r.StartNs
	return [2]int64{s, s + r.ElapsedNs}
}

// unionOf returns the length of the union of the measured intervals of recs,
// which must be contiguous records.
func unionOf(t *testing.T, recs []Record) int64 {
	t.Helper()
	spans := make([][2]int64, 0, len(recs))
	for i := range recs {
		if recs[i].ElapsedNs != recs[i].WindowNs {
			t.Fatalf("%s: elapsed %d != window %d: not contiguous", recs[i].Path, recs[i].ElapsedNs, recs[i].WindowNs)
		}
		spans = append(spans, recSpan(&recs[i]))
	}
	slices.SortFunc(spans, func(a, b [2]int64) int { return cmp.Compare(a[0], b[0]) })
	var total int64
	cur := spans[0]
	for _, x := range spans[1:] {
		if x[0] <= cur[1] {
			cur[1] = max(cur[1], x[1])
			continue
		}
		total += cur[1] - cur[0]
		cur = x
	}
	return total + cur[1] - cur[0]
}

func childrenOf(recs []Record, parent int64) []Record {
	var out []Record
	for i := range recs {
		if recs[i].Parent == parent {
			out = append(out, recs[i])
		}
	}
	return out
}

func sumElapsed(recs []Record) int64 {
	var s int64
	for i := range recs {
		s += recs[i].ElapsedNs
	}
	return s
}

// TestEnclosingTimeExcludesSetupAndTeardown covers D1 (audit s1 SeqSetup:
// 42.0 ms reported for 2.0 ms of Do): a sequence whose children sleep 2 ms in
// Setup and in Teardown reports exactly the sum of its children's Do time,
// and so does a ">" sequence, whose latency samples sum to the same.
func TestEnclosingTimeExcludesSetupAndTeardown(t *testing.T) {
	t.Parallel()
	recs := oracleRun(t, "{ \"S\" SetupSleep(v: 2000) TdSleep(v: 2000) } : 5\n{ \"L\" SetupSleep(v: 2000) > : 5\n")
	s := single(t, recs, "S")
	if kids := childrenOf(recs, s.RunNum); len(kids) != 10 || s.ElapsedNs != sumElapsed(kids) {
		t.Fatalf("S elapsed %d ns, its %d children %d ns: Setup or Teardown was charged", s.ElapsedNs, len(kids), sumElapsed(kids))
	}
	if limit := time.Millisecond.Nanoseconds(); s.ElapsedNs > limit {
		t.Fatalf("S elapsed %v for ten empty Dos", time.Duration(s.ElapsedNs))
	}
	if l := single(t, recs, "L"); l.ElapsedNs != l.Latency.Sum() || l.Latency.Count() != 5 {
		t.Fatalf("L elapsed %d ns, latency sum %d ns over %d samples: they must be equal", l.ElapsedNs, l.Latency.Sum(), l.Latency.Count())
	}
}

// TestEnclosingRecordsExcludeControlsAndReports covers D2 (audit s7 RS: +6.27
// ms for ResetSystem; RepAll +47.9 µs; NewRound +935 ns and 2784 B per
// child): controls and report tasks inside a sequence add neither time nor
// allocation to it.
func TestEnclosingRecordsExcludeControlsAndReports(t *testing.T) { //nolint:paralleltest // exact process-wide allocation reads
	noGC(t)
	const body = "{ \"S\" Sleep(v: 100) ResetSystem Sleep(v: 100) SlowReport(v: 2000) NewRound ResetInputs Sleep(v: 100) } : 3\n"
	recs := oracleRun(t, body)
	s := single(t, recs, "S")
	if kids := childrenOf(recs, s.RunNum); len(kids) != 9 || s.ElapsedNs != sumElapsed(kids) {
		t.Fatalf("S elapsed %d ns, its %d children %d ns: a control or report was charged", s.ElapsedNs, len(kids), sumElapsed(kids))
	}
	exact := oracleRun(t, "alloc.exact = true\n---\n{ \"S\" DoAlloc(v: 512) ResetSystem SlowReport(v: 10) NewRound DoAlloc(v: 512) } : 4\n")
	if s := single(t, exact, "S"); !s.AllocMeasured || s.AllocBytes != 8*512 || s.AllocObjects != 8 {
		t.Fatalf("S: measured %v, %d bytes / %d objects, want exactly 4096 / 8", s.AllocMeasured, s.AllocBytes, s.AllocObjects)
	}
}

// TestParallelElapsedIsTheUnionOfWorkerDos covers D6 (audit s3: a 2.000 ms
// child reported 2.011–2.036 ms; P4setup 24.05 ms for three blocks of 2 ms):
// a parallel block reports exactly the union of its workers' Do intervals,
// read on each worker after the release, so worker start-up, the barrier and
// every Setup and Teardown are excluded — also between successive Dos of one
// worker (width 1).
func TestParallelElapsedIsTheUnionOfWorkerDos(t *testing.T) {
	t.Parallel()
	recs := oracleRun(t, "[ { \"W\" SetupSleep(v: 3000) TdSleep(v: 1000) Sleep(v: 500) } ] : 4\n"+
		"[ { \"One\" SetupSleep(v: 2000) SetupSleep(v: 2000) } ] : 1\n")
	p := single(t, recs, "Par_4")
	leaves := make([]Record, 0, 12)
	for _, w := range childrenOf(recs, p.RunNum) {
		leaves = append(leaves, childrenOf(recs, w.RunNum)...)
	}
	if len(leaves) != 12 {
		t.Fatalf("%d leaf records under Par_4, want 12", len(leaves))
	}
	if u := unionOf(t, leaves); p.ElapsedNs != u {
		t.Fatalf("Par_4 elapsed %d ns, union of its workers' Dos %d ns", p.ElapsedNs, u)
	}
	one := single(t, recs, "Par_1")
	kids := childrenOf(recs, single(t, recs, "One").RunNum)
	if one.ElapsedNs != sumElapsed(kids) || one.ElapsedNs > time.Millisecond.Nanoseconds() {
		t.Fatalf("Par_1 elapsed %v, its two Dos %v: the Setup between them was charged", time.Duration(one.ElapsedNs), time.Duration(sumElapsed(kids)))
	}
}

// TestEveryEnclosingRecordIsItsChildrensWork covers D9 (audit s6: 48–133 ns
// of framework residue per child from the unbracketed latency recording):
// over thousands of empty children an enclosing record equals its children's
// time exactly, and a ">" sequence equals its latency samples exactly.
func TestEveryEnclosingRecordIsItsChildrensWork(t *testing.T) {
	t.Parallel()
	recs := oracleRun(t, "{ \"N\" Nop } : 2000\n{ \"L\" Nop > : 2000\n{ \"NR\" Nop NewRound } : 500\n{ \"PB\" [ Nop ] : 2 } : 200\n")
	for _, name := range []string{"N", "NR", "PB"} {
		r := single(t, recs, name)
		if kids := childrenOf(recs, r.RunNum); r.ElapsedNs != sumElapsed(kids) {
			t.Fatalf("%s elapsed %d ns, children %d ns", name, r.ElapsedNs, sumElapsed(kids))
		}
	}
	if l := single(t, recs, "L"); l.ElapsedNs != l.Latency.Sum() {
		t.Fatalf("L elapsed %d ns, latency sum %d ns", l.ElapsedNs, l.Latency.Sum())
	}
}

// TestPacedParallelElapsedIsMeasured covers R1 (audit s4: a paced parallel
// block reported n/R = 20.0 ms in a 12.0 ms window) and D1's paced cases
// (PacedSetupSlow 130 ms and 28 ms latency for 100 ms / 1 ms): a paced
// parallel block of two workers at 100/s reports its second slot (10 ms) plus
// that operation's measured time, never 20 ms; a paced sequence whose Setup
// takes longer than the step still keeps up, since Setup is not part of an
// operation's span.
func TestPacedParallelElapsedIsMeasured(t *testing.T) {
	t.Parallel()
	recs := oracleRun(t, "[ Sleep(v: 1000) > : 2 : 100/s\n{ \"PS\" SetupSleep(v: 12000) > : 5 : 100/s\n")
	p := single(t, recs, "Par_2")
	slot := (10 * time.Millisecond).Nanoseconds()
	if !slices.Contains(p.Latency.Values(), p.ElapsedNs-slot) {
		t.Fatalf("Par_2 elapsed %d ns: not 10 ms plus one operation's measured time %v", p.ElapsedNs, p.Latency.Values())
	}
	if p.ElapsedNs != p.WindowNs || p.PaceStarts != 2 {
		t.Fatalf("Par_2 elapsed %d window %d starts %d", p.ElapsedNs, p.WindowNs, p.PaceStarts)
	}
	ps := single(t, recs, "PS")
	if ps.ElapsedNs != 5*slot || ps.Latency.Max() > time.Millisecond.Nanoseconds() {
		t.Fatalf("PS elapsed %v latency max %v: want exactly 50ms and Do-only latency", time.Duration(ps.ElapsedNs), time.Duration(ps.Latency.Max()))
	}
}

// TestPaceLatenessBeyondSlackMarksTheRecord covers R2 (audit s4: a start 1.04
// ms late with a 1 ms slack left no mark): a paced record states its slack
// and counts the starts later than it, and its maximum lateness exceeds the
// slack exactly when it counts one. At 100 000/s the slack is 1 µs, below
// the timer's resolution, so late starts are expected but never required.
func TestPaceLatenessBeyondSlackMarksTheRecord(t *testing.T) {
	t.Parallel()
	for _, src := range []string{"{ \"P\" Nop } : 200 : 100000/s\n", "{ \"Q\" Nop } : 5 : 100/s\n"} {
		for _, r := range oracleRun(t, src) {
			if r.PaceStarts == 0 {
				continue
			}
			want := (time.Second / 100000).Nanoseconds() / 10
			if r.Task == "Q" {
				want = time.Millisecond.Nanoseconds()
			}
			if r.PaceSlackNs != want || (r.PaceLateStarts > 0) != (r.PaceLateMaxNs > r.PaceSlackNs) || r.PaceLateStarts > r.PaceStarts {
				t.Fatalf("%s: slack %d (want %d), late starts %d of %d, late max %d", r.Path, r.PaceSlackNs, want, r.PaceLateStarts, r.PaceStarts, r.PaceLateMaxNs)
			}
		}
	}
}

// TestBackgroundSequenceIsTheUnionOfItsWork covers the background case of the
// enclosing rule: a sequence with a background item reports exactly the union
// of its foreground and background Do intervals.
func TestBackgroundSequenceIsTheUnionOfItsWork(t *testing.T) {
	t.Parallel()
	recs := oracleRun(t, "{ \"B\" { \"G\" SetupSleep(v: 300) Sleep(v: 200) } : * & SetupSleep(v: 2000) Sleep(v: 3000) SetupSleep(v: 2000) }\n")
	b := single(t, recs, "B")
	var leaves []Record
	for _, r := range recs {
		if r.Task != "B" && r.Task != "G" {
			leaves = append(leaves, r)
		}
	}
	if u := unionOf(t, leaves); b.ElapsedNs != u {
		t.Fatalf("B elapsed %d ns, union of every contained Do %d ns", b.ElapsedNs, u)
	}
}

// TestAutomaticNamesAreUniqueAndDisabledNamesKeepTheirMark covers the engine
// half of D4 (audit s5: "-" dropped from names and two "Seq_10" merged):
// unlabelled sequences of one shape get distinct paths and a disabled item
// keeps its "-".
func TestAutomaticNamesAreUniqueAndDisabledNamesKeepTheirMark(t *testing.T) {
	t.Parallel()
	recs := oracleRun(t, "{ -Nop } : 2\n{ Nop } : 2\n{ \"Seq_2#2\" Nop }\n{ Nop } : 2\n-{ Nop } : 2\n")
	var paths []string
	for _, r := range recs {
		if !slices.Contains(paths, r.Path) {
			paths = append(paths, r.Path)
		}
	}
	want := []string{"Seq_2/-Nop", "Seq_2", "Seq_2#3/Nop", "Seq_2#3", "Seq_2#2/Nop", "Seq_2#2", "Seq_2#4/Nop", "Seq_2#4", "-Seq_2/Nop", "-Seq_2"}
	if !slices.Equal(paths, want) {
		t.Fatalf("paths %q, want %q", paths, want)
	}
	for _, r := range named(recs, "-Nop") {
		if !r.Disabled || r.Count != 0 {
			t.Fatalf("%s: disabled %v count %d", r.Path, r.Disabled, r.Count)
		}
	}
}

// TestStoppedPacedBackgroundItemEndsAtItsStop: a paced background item
// stopped before the end of its last slot closes its virtual timeline at the
// stop, so neither it nor its enclosing sequence reports time after it ran
// (found by the shipped mixed/loadtest.bench: Level reported 23.63 s in a
// 23.38 s window, one 250 ms Checkpoint slot too many). The foreground ends
// as soon as the item's first operation has run, and the item is paced at one
// slot a minute, so the stop lands inside its first slot however the
// scheduler or a process stall delays either side (rmp #3593: with a 20 ms
// Sleep at 4/s, a stall past 250 ms started a second slot, and a stall before
// the item's first operation left no record of it).
func TestStoppedPacedBackgroundItemEndsAtItsStop(t *testing.T) {
	t.Parallel()
	recs := oracleRun(t, "{ \"B\" { \"P\" Signal > : 10m : 1/min & AwaitSignal }\n")
	for _, name := range []string{"P", "B"} {
		r := single(t, recs, name)
		if r.ElapsedNs > r.WindowNs || r.ElapsedNs >= time.Minute.Nanoseconds() {
			t.Fatalf("%s elapsed %v window %v: the paced timeline ran past the stop", name, time.Duration(r.ElapsedNs), time.Duration(r.WindowNs))
		}
	}
}

// TestPaceStartsCountOnlyOperationsThatRan is the regression test of rmp
// #3286 (final output audit: pace_starts = count+1 in every round): a paced
// background item whose wait for its second slot (60 s at 1/min) is cut off
// by the stop after it ran one operation (the foreground awaits that
// operation, so no scheduling delay changes the count; rmp #3593), and
// records one paced start, never two.
func TestPaceStartsCountOnlyOperationsThatRan(t *testing.T) {
	t.Parallel()
	recs := oracleRun(t, "{ \"B\" { \"P\" Signal > : 10m : 1/min & AwaitSignal }\n")
	if p := single(t, recs, "P"); p.Count != 1 || p.PaceStarts != p.Count {
		t.Fatalf("P count %d, pace starts %d: a slot cut off by the stop counted as a start", p.Count, p.PaceStarts)
	}
}
