package cypher

// query_metrics_test.go — the query-level series (rmp #2201) and the operator
// engagement counters (rmp #2123), read through a labelled recording sink.
//
// The metrics backend is process-global, so no test here calls t.Parallel.

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// labelledSink records counters and latency counts keyed by the series name
// "<name><labels>" (labels rendered by metrics.Labels.String; "{}" when none).
type labelledSink struct {
	mu   sync.Mutex
	c    map[string]uint64
	lats map[string]int
}

func newLabelledSink() *labelledSink {
	return &labelledSink{c: map[string]uint64{}, lats: map[string]int{}}
}

func (s *labelledSink) IncCounter(name string, d uint64) {
	s.IncCounterLabelled(name, metrics.Labels{}, d)
}
func (s *labelledSink) ObserveLatency(name string, d time.Duration) {
	s.ObserveLatencyLabelled(name, metrics.Labels{}, d)
}
func (s *labelledSink) SetGauge(string, float64) {}
func (s *labelledSink) IncCounterLabelled(name string, ls metrics.Labels, d uint64) {
	s.mu.Lock()
	s.c[name+ls.String()] += d
	s.mu.Unlock()
}
func (s *labelledSink) ObserveLatencyLabelled(name string, ls metrics.Labels, _ time.Duration) {
	s.mu.Lock()
	s.lats[name+ls.String()]++
	s.mu.Unlock()
}
func (s *labelledSink) SetGaugeLabelled(string, metrics.Labels, float64) {}

func (s *labelledSink) counter(series string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.c[series]
}

func (s *labelledSink) latency(series string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lats[series]
}

func installLabelledSink(t *testing.T) *labelledSink {
	t.Helper()
	s := newLabelledSink()
	metrics.SetBackend(s)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	return s
}

func drainQueryResult(t *testing.T, res *Result) int {
	t.Helper()
	n := 0
	for res.Next() {
		n++
	}
	_ = res.Close()
	return n
}

// TestQueryMetrics_PerEntryPoint drives every statement entry point to a
// success and a failure and pins the exact series each one moves: one start,
// one outcome, one latency sample, and the materialised row count, attributed to
// the entry point the caller used and to no other.
func TestQueryMetrics_PerEntryPoint(t *testing.T) {
	g := buildPSTestGraph(t, 7)
	e := NewEngine(g)
	ctx := context.Background()
	s := installLabelledSink(t)

	const (
		run = `{api="run"}`
		wtx = `{api="run_in_tx"}`
		etx = `{api="explicit_tx"}`
	)

	// Engine.Run: one success returning 7 rows, one parse failure.
	res, err := e.Run(ctx, `MATCH (n:Item) RETURN n.v AS v`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := drainQueryResult(t, res); got != 7 {
		t.Fatalf("rows = %d, want 7", got)
	}
	if _, err := e.Run(ctx, `MATCH (n RETURN n`, nil); err == nil {
		t.Fatal("malformed query succeeded")
	}

	// Session.Run routes through Engine.Run: counted once, as run.
	res, err = e.NewSession().Run(ctx, `MATCH (n:Item) WHERE n.v < 2 RETURN n.v AS v`, nil)
	if err != nil {
		t.Fatal(err)
	}
	drainQueryResult(t, res)

	// Engine.RunInTx and Session.RunInTx: two successes, one failure.
	res, err = e.RunInTx(ctx, `CREATE (:Tmp {v: 1})`, nil)
	if err != nil {
		t.Fatal(err)
	}
	drainQueryResult(t, res)
	res, err = e.NewSession().RunInTx(ctx, `MATCH (n:Tmp) RETURN n.v AS v`, nil)
	if err != nil {
		t.Fatal(err)
	}
	drainQueryResult(t, res)
	if _, err := e.RunInTx(ctx, `CREATE (n:Tmp {v: 1}) RETURN nosuchvar`, nil); err == nil {
		t.Fatal("undefined-variable write succeeded")
	}

	// ExplicitTx.Exec: a write, a SHOW (which must count once, as explicit_tx),
	// and a failure.
	tx, err := e.BeginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	res, err = tx.Exec(`CREATE (:Tmp {v: 2}) RETURN 1 AS one`, nil)
	if err != nil {
		t.Fatal(err)
	}
	drainQueryResult(t, res)
	res, err = tx.Exec(`SHOW INDEXES`, nil)
	if err != nil {
		t.Fatal(err)
	}
	drainQueryResult(t, res)
	if _, err := tx.Exec(`RETURN nosuchvar`, nil); err == nil {
		t.Fatal("undefined-variable statement succeeded")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		series string
		want   uint64
	}{
		{"cypher.query.started" + run, 3},
		{"cypher.query.completed" + run, 2},
		{"cypher.query.failed" + run, 1},
		{"cypher.query.rows" + run, 7 + 2},
		{"cypher.query.started" + wtx, 3},
		{"cypher.query.completed" + wtx, 2},
		{"cypher.query.failed" + wtx, 1},
		{"cypher.query.rows" + wtx, 1},
		{"cypher.query.started" + etx, 3},
		{"cypher.query.completed" + etx, 2},
		{"cypher.query.failed" + etx, 1},
	}
	for _, c := range cases {
		if got := s.counter(c.series); got != c.want {
			t.Errorf("%s = %d, want %d", c.series, got, c.want)
		}
	}
	for _, api := range []string{run, wtx, etx} {
		if got, want := s.latency("cypher.query.latency"+api), int(s.counter("cypher.query.started"+api)); got != want {
			t.Errorf("cypher.query.latency%s samples = %d, want one per started statement (%d)", api, got, want)
		}
	}
	// The explicit-transaction SHOW must not ALSO be counted as an Engine.Run.
	if got := s.counter("cypher.query.started" + run); got != 3 {
		t.Errorf("SHOW inside ExplicitTx leaked into api=run: started{run} = %d, want 3", got)
	}
}

// TestQueryMetrics_PlainBackendAggregates proves a backend without label
// support still receives every query-level emission, under the bare family name.
func TestQueryMetrics_PlainBackendAggregates(t *testing.T) {
	g := buildPSTestGraph(t, 3)
	e := NewEngine(g)
	plain := &plainCounter{c: map[string]uint64{}}
	metrics.SetBackend(plain)
	t.Cleanup(func() { metrics.SetBackend(nil) })

	res, err := e.Run(context.Background(), `MATCH (n:Item) RETURN n.v AS v`, nil)
	if err != nil {
		t.Fatal(err)
	}
	drainQueryResult(t, res)
	res, err = e.RunInTx(context.Background(), `CREATE (:Tmp)`, nil)
	if err != nil {
		t.Fatal(err)
	}
	drainQueryResult(t, res)

	plain.mu.Lock()
	defer plain.mu.Unlock()
	if got := plain.c["cypher.query.started"]; got != 2 {
		t.Errorf("plain cypher.query.started = %d, want 2 (both entry points, aggregated)", got)
	}
	if got := plain.c["cypher.query.rows"]; got != 3 {
		t.Errorf("plain cypher.query.rows = %d, want 3", got)
	}
}

type plainCounter struct {
	mu sync.Mutex
	c  map[string]uint64
}

func (p *plainCounter) IncCounter(name string, d uint64) {
	p.mu.Lock()
	p.c[name] += d
	p.mu.Unlock()
}
func (p *plainCounter) ObserveLatency(string, time.Duration) {}
func (p *plainCounter) SetGauge(string, float64)             {}

// TestEngagementCounters drives one query per columnar and parallel operator and
// requires its engagement counter to move, and a row-path twin of each columnar
// query to leave it still, so a counter that moves for every query cannot pass.
func TestEngagementCounters(t *testing.T) {
	ctx := context.Background()

	// A graph above the test parallel threshold, with edges, for the parallel
	// leaves and the columnar operators.
	g := buildPSTestGraph(t, 120)
	for i := 0; i+1 < 120; i++ {
		if err := g.AddEdge(fmt.Sprintf("n%d", i), fmt.Sprintf("n%d", i+1), 1); err != nil {
			t.Fatal(err)
		}
	}
	big := NewEngineWithOptions(g, EngineOptions{ParallelScanThreshold: psTestThreshold})
	small := NewEngineWithOptions(buildPSTestGraph(t, 10), EngineOptions{ParallelScanThreshold: psTestThreshold})
	// A separate big engine for the parallel_count case, whose uncommitted CREATE
	// must not reach the other cases.
	bigPending := NewEngineWithOptions(buildPSTestGraph(t, 120), EngineOptions{ParallelScanThreshold: psTestThreshold})

	// pending holds an uncommitted CREATE open in another transaction while the
	// query runs. A whole-graph count(*) is planned as AllNodesCountScan, which
	// answers from the O(1) live count (rmp #3192); ParallelCountScan engages only
	// as that operator's fallback walk when the live count declines, which an
	// uncommitted create forces (rmp #3195).
	cases := []struct {
		name    string
		eng     *Engine
		query   string
		series  string
		pending bool
	}{
		{"columnar_agg", big, `MATCH (n:Item) RETURN n.g AS g, count(*) AS c`, "cypher.exec.columnar_agg.engage", false},
		{"columnar_expand", big, `MATCH (a:Item)-->(b:Item) WHERE b.v >= 0 RETURN b.v AS v`, "cypher.exec.columnar_expand.engage", false},
		{"columnar_hashjoin", big, `MATCH (a:Item),(b:Item) WHERE a.v = b.v RETURN a.v AS v`, "cypher.exec.columnar_hashjoin.engage", false},
		{"parallel_count", bigPending, `MATCH (n) RETURN count(*) AS c`, "cypher.exec.parallel_count.engage", true},
		{"parallel_aggregate", big, `MATCH (n) RETURN n.g AS g, count(*) AS c`, "cypher.exec.parallel_aggregate.engage", false},
		{"parallel_scan_project", big, `MATCH (n) RETURN n.v AS v`, "cypher.exec.parallel_scan_project.engage", false},
		{"allnodes_count", small, `MATCH (n) RETURN count(*) AS c`, "cypher.exec.allnodes_count.engage", false},
		{"columnar_project", small, `MATCH (n:Item) RETURN n.v AS v`, "cypher.exec.columnar_project.engage", false},
		{"columnar_limit", small, `MATCH (n:Item) RETURN n.v AS v LIMIT 3`, "cypher.exec.columnar_limit.engage", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.pending {
				tx, err := c.eng.BeginTx(ctx)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = tx.Rollback() })
				res, err := tx.Exec(`CREATE (:Pending)`, nil)
				if err != nil {
					t.Fatal(err)
				}
				drainQueryResult(t, res)
			}
			s := installLabelledSink(t)
			res, err := c.eng.Run(ctx, c.query, nil)
			if err != nil {
				t.Fatal(err)
			}
			drainQueryResult(t, res)
			if got := s.counter(c.series + "{}"); got != 1 {
				t.Errorf("%s = %d after one execution of %q, want exactly 1", c.series, got, c.query)
			}
		})
	}

	// Row-path twins: coalesce() keeps each result identical but disqualifies the
	// columnar operator, so its counter must stay at zero. The last twin is the
	// parallel_count case on the big engine with no uncommitted write: the live
	// count answers, so ParallelCountScan must not engage.
	twins := []struct {
		query  string
		series string
	}{
		{`MATCH (n:Item) RETURN coalesce(n.g) AS g, count(*) AS c`, "cypher.exec.columnar_agg.engage"},
		{`MATCH (a:Item)-->(b:Item) WHERE coalesce(b.v) >= 0 RETURN coalesce(b.v) AS v`, "cypher.exec.columnar_expand.engage"},
		{`MATCH (n:Item) RETURN coalesce(n.v) AS v LIMIT 3`, "cypher.exec.columnar_limit.engage"},
		{`MATCH (n) RETURN count(*) AS c`, "cypher.exec.parallel_count.engage"},
	}
	for _, tw := range twins {
		s := installLabelledSink(t)
		res, err := big.Run(ctx, tw.query, nil)
		if err != nil {
			t.Fatal(err)
		}
		drainQueryResult(t, res)
		if got := s.counter(tw.series + "{}"); got != 0 {
			t.Errorf("%s = %d for the row-path twin %q, want 0", tw.series, got, tw.query)
		}
	}
}

// TestEngagementCounters_AllNodesCountFallback holds an uncommitted CREATE open
// so the O(1) live count declines, and requires the fallback walk to be counted.
func TestEngagementCounters_AllNodesCountFallback(t *testing.T) {
	ctx := context.Background()
	e := NewEngineWithOptions(buildPSTestGraph(t, 10), EngineOptions{ParallelScanThreshold: psTestThreshold})
	tx, err := e.BeginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	res, err := tx.Exec(`CREATE (:Pending)`, nil)
	if err != nil {
		t.Fatal(err)
	}
	drainQueryResult(t, res)

	s := installLabelledSink(t)
	res, err = e.Run(ctx, `MATCH (n) RETURN count(*) AS c`, nil)
	if err != nil {
		t.Fatal(err)
	}
	drainQueryResult(t, res)
	if got := s.counter("cypher.exec.allnodes_count.engage{}"); got != 1 {
		t.Errorf("allnodes_count.engage = %d, want 1", got)
	}
	if got := s.counter("cypher.exec.allnodes_count.fallback{}"); got != 1 {
		t.Errorf("allnodes_count.fallback = %d with an uncommitted CREATE open, want 1", got)
	}
}
