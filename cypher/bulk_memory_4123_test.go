//go:build !race

package cypher

// bulk_memory_4123_test.go — what is built in bulk stays within the limit of memory: the nodes
// of a list, a batch of large strings, and the rows a parallel scan makes ahead (rmp #4123,
// #4136). See memtrack_3378_calibration_test.go for the build constraint.

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"runtime/metrics"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// peakHeap4123 runs work and returns the most it held on the heap above what was live at the
// start.
func peakHeap4123(work func()) int64 {
	var peak int64
	base := heldHeap4123()
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			peak = max(peak, heldHeap4123()-base)
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
	work()
	close(stop)
	<-stopped
	return peak
}

// heldHeap4123 collects, and returns the live heap less all that was allocated meanwhile. A
// collection counts as live whatever is allocated while it marks, rows long dropped included:
// up to 45 MiB of them were seen with four workers under a limit of 16 MiB, of which they held 6.
// So this is what the statement held at the least.
func heldHeap4123() int64 {
	runtime.GC() // ends a collection under way, whose marking began before the first reading
	s := []metrics.Sample{{Name: "/gc/heap/live:bytes"}, {Name: "/gc/heap/allocs:bytes"}}
	metrics.Read(s)
	before := s[1].Value.Uint64()
	runtime.GC()
	metrics.Read(s)
	return int64(s[0].Value.Uint64()) - int64(s[1].Value.Uint64()-before)
}

// TestBulkBuildsStayWithinTheLimit_4123 runs statements over a node of 128 KiB that stand for
// 2 GiB of values, under a limit of 32 MiB. A statement that has to hold them ends with the
// error of the limit, and one that does not passes, both with a live heap of at most 1.5 times
// the limit.
func TestBulkBuildsStayWithinTheLimit_4123(t *testing.T) {
	testfw.Begin(t)
	if !InOwnProcess(t) {
		return
	}
	const limit, rows = 32 << 20, 16_000
	eng := mem3378Engine(t, &EngineOptions{MaxStatementMemory: limit, MaxResultBytes: MaxResultBytesUnlimited}, "CREATE (:BIG {i: 1})")
	big := map[string]any{"s": strings.Repeat("abcdefgh", 1<<14)}
	params, err := BindParams(big)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem3378Drain(eng.RunInTx(context.Background(), "MATCH (b:BIG) SET b.s = $s", params)); err != nil {
		t.Fatal(err)
	}
	unwind := fmt.Sprintf("MATCH (b:BIG {i: 1}) UNWIND range(1, %d) AS x ", rows)
	for _, tc := range []struct {
		q              string
		passes, stream bool // kept whole, and streamed
	}{
		{unwind + "RETURN collect(b) AS a", false, false},
		{unwind + "RETURN {k: collect(b)} AS a", false, false},
		{unwind + "WITH collect(b) AS l RETURN [l, 1] AS a", false, false},
		{unwind + "WITH collect(b) AS l RETURN l[0..15000] AS a", false, false},
		{unwind + "WITH collect(b) AS l RETURN size([y IN l | y {.*}]) AS a", false, false},
		{unwind + "WITH collect(b) AS l RETURN size(l) AS a", true, true},
		{unwind + "WITH collect(b) AS l RETURN l[7] AS a", true, true},
		{unwind + "WITH collect(b) AS l, 1 AS o UNWIND l AS y RETURN count(y.s) AS a, size(l) AS n", true, true},
		{unwind + "WITH collect(b) AS l, 1 AS o UNWIND l + [1] AS y RETURN count(y) AS a", true, true},
		{unwind + "RETURN b AS a", false, true},
		{unwind + "RETURN b.s AS a", false, true},
		{unwind + "RETURN b.s AS a, x AS y", false, true},
		{unwind + "WITH b.s AS s, x AS y RETURN s, y", false, true},
		{unwind + "RETURN b.s AS a LIMIT 100", true, true},
		{unwind + "RETURN max(b.s) AS a, count(b.s) AS c", true, true},
		{unwind + "RETURN x % 3 AS k, min(b.s) AS a", true, true},
		{unwind + "WITH b.s AS s RETURN count(*) AS a", true, true},
	} {
		for _, stream := range []bool{false, true} {
			run, passes := eng.Run, tc.passes
			if stream {
				run, passes = eng.RunStreamed, tc.stream
			}
			var err error
			peak := peakHeap4123(func() { _, err = mem3378Drain(run(context.Background(), tc.q, nil)) })
			t.Logf("streamed %v, %3d MiB, error %v: %s", stream, peak>>20, err, tc.q)
			if passes && err != nil || !passes && !errors.Is(err, ErrStatementMemoryExceeded) {
				t.Errorf("streamed %v, %s: error %v, passes %v", stream, tc.q, err, passes)
			}
			if peak > limit*3/2 {
				t.Errorf("streamed %v, %s: a live heap of %d MiB", stream, tc.q, peak>>20)
			}
		}
	}
	// In a writing statement the entities of a list are read again for the result.
	q := "MATCH (b:BIG {i: 1}) SET b.z = 1 WITH b UNWIND range(1, 16000) AS x RETURN collect(b) AS a"
	var werr error
	if peak := peakHeap4123(func() { _, werr = mem3378Drain(eng.RunInTx(context.Background(), q, nil)) }); peak > limit*3/2 || !errors.Is(werr, ErrStatementMemoryExceeded) {
		t.Errorf("%s: a live heap of %d MiB, error %v", q, peak>>20, werr)
	}
	if used := eng.memPool.Used(); used != 0 {
		t.Errorf("%d bytes did not come back", used)
	}
}

// TestParallelScanTakesWhatTheSerialPlanTakes_4123: under a limit of memory a parallel scan ends
// no statement that the serial plan completes, for rows of any size, and its heap stays near the
// limit. The rows it made ahead counted for the statement, so rows of 16 KiB were refused under
// 64 MiB; before that nothing counted them.
func TestParallelScanTakesWhatTheSerialPlanTakes_4123(t *testing.T) {
	env := testfw.Begin(t)
	if !InOwnProcess(t) {
		return
	}
	env.SetGOMAXPROCS(4)
	const nodes = 9000
	g := mem3378Engine(t, &EngineOptions{}, fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:N {i: i, s: 'x' + toString(i)})", nodes)).g
	param := func(size int) map[string]expr.Value {
		return map[string]expr.Value{"p": expr.StringValue(strings.Repeat("p", size))}
	}
	for _, limit := range []int64{16 << 20, 64 << 20} {
		serial := NewEngineWithOptions(g, EngineOptions{MaxStatementMemory: limit, DisableParallelScan: true})
		parallel := NewEngineWithOptions(g, EngineOptions{MaxStatementMemory: limit, ParallelScanThreshold: 1})
		pool := NewEngineWithOptions(g, EngineOptions{MemoryBudget: limit, ParallelScanThreshold: 1})
		for _, size := range []int{100, 2000, 8000, 16_000, 64_000, 400_000} {
			for _, q := range []string{
				"MATCH (n:N) WITH n.s + $p AS k, n.i AS i RETURN count(k) AS a, sum(i) AS b",
				"MATCH (n:N) WITH n.s + $p AS k, n.i AS i WHERE i % 7 = 0 RETURN max(k) = '' AS a, sum(i) AS b",
			} {
				want := strings.Join(drain4123(t, serial, q, param(size), false), ";")
				for name, e := range map[string]*Engine{"statement": parallel, "pool": pool} {
					for _, stream := range []bool{false, true} {
						builds := parallelScanProjectBuildCount.Load()
						var got string
						peak := peakHeap4123(func() { got = strings.Join(drain4123(t, e, q, param(size), stream), ";") })
						if got != want {
							t.Errorf("limit of the %s %d MiB, rows of %d bytes, streamed %v, %s: %s, the serial plan gives %s", name, limit>>20, size, stream, q, got, want)
						}
						if parallelScanProjectBuildCount.Load() == builds {
							t.Fatalf("no parallel scan was built for %s", q)
						}
						if peak > limit*3/2 {
							t.Errorf("limit of the %s %d MiB, rows of %d bytes, streamed %v, %s: a live heap of %d MiB", name, limit>>20, size, stream, q, peak>>20)
						}
					}
				}
			}
		}
		for _, e := range []*Engine{parallel, pool} {
			if used := e.memPool.Used(); used != 0 {
				t.Errorf("%d bytes did not come back", used)
			}
		}
	}
	// An operator above the scan has the whole limit of the statement: a sort that just fits over
	// the serial plan fits over the workers too, and one that does not fails over both.
	passed, failed := 0, 0
	for mib := int64(6); mib <= 24; mib += 2 {
		serial := NewEngineWithOptions(g, EngineOptions{MaxStatementMemory: mib << 20, DisableParallelScan: true})
		parallel := NewEngineWithOptions(g, EngineOptions{MaxStatementMemory: mib << 20, ParallelScanThreshold: 1})
		q := "MATCH (n:N) WITH n.s + $p AS k, n.i AS i ORDER BY i DESC RETURN count(k) AS a"
		want := drain4123(t, serial, q, param(1400), false)
		for range 5 {
			if got := drain4123(t, parallel, q, param(1400), false); strings.Join(got, ";") != strings.Join(want, ";") {
				t.Errorf("a sort under %d MiB: %v, the serial plan gives %v", mib, got, want)
			}
		}
		if strings.HasPrefix(want[0], "error") {
			failed++
		} else {
			passed++
		}
	}
	if passed == 0 || failed == 0 {
		t.Errorf("%d limits passed and %d failed: the test needs both", passed, failed)
	}
}

// drain4123 returns the rows of query, or its error as the only row.
func drain4123(t *testing.T, e *Engine, query string, params map[string]expr.Value, stream bool) []string {
	t.Helper()
	run := e.Run
	if stream {
		run = e.RunStreamed
	}
	r, err := run(context.Background(), query, params)
	var rows []string
	if err == nil {
		for r.Next() {
			row := ""
			for i := range r.Columns() {
				row += fmt.Sprintf("%v|", r.ValueAt(i))
			}
			rows = append(rows, row)
		}
		err = errors.Join(r.Err(), r.Close())
	}
	if err != nil {
		return []string{"error " + err.Error()}
	}
	runtime.KeepAlive(r)
	return rows
}
