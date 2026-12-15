package sim

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/txn/pagedcommit"
)

// simPagedEngine is the full store stack of store.OpenPagedCtx — paged graph,
// transactional store (store/txn/pagedcommit) and Cypher engine — on a SimDisk.
type simPagedEngine struct {
	g   *paged.Graph[string, float64]
	eng *cypher.Engine
}

func simPagedEngineCfg() paged.Config[string, float64] {
	return paged.Config[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()}
}

func openSimPagedEngine(t *testing.T, d *SimDisk) *simPagedEngine {
	t.Helper()
	ctx := t.Context()
	g, err := OpenSimPaged(ctx, d, simPagedDir, simPagedEngineCfg(), simPagedBase())
	if err != nil {
		t.Fatalf("open paged store on the sim disk: %v", err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = g.Close(cctx) // cleanup after a failure: the failure is the report
	})
	lg, err := lpg.NewWithBackend[string, float64](g)
	if err != nil {
		t.Fatalf("lpg.NewWithBackend: %v", err)
	}
	st, err := pagedcommit.NewStore(lg, txn.Options[string, float64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
	}, 0)
	if err != nil {
		t.Fatalf("transactional store: %v", err)
	}
	return &simPagedEngine{g: g, eng: cypher.NewEngineWithStore(st)}
}

// run executes q in its own transaction and returns its rows, one line each.
func (e *simPagedEngine) run(t *testing.T, q string) ([]string, error) {
	t.Helper()
	res, err := e.eng.RunInTx(t.Context(), q, nil)
	if err != nil {
		return nil, err
	}
	var rows []string
	for res.Next() {
		var b strings.Builder
		for i := range res.Columns() {
			fmt.Fprintf(&b, "%v|", res.ValueAt(i))
		}
		rows = append(rows, b.String())
	}
	if err := res.Err(); err != nil {
		return nil, err
	}
	return rows, res.Close()
}

func (e *simPagedEngine) mustRun(t *testing.T, q string) []string {
	t.Helper()
	rows, err := e.run(t, q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return rows
}

// simPagedProbes read back everything the workload wrote: nodes with their
// properties and labels, relationships with theirs, an index seek and the
// schema.
var simPagedProbes = []string{
	"MATCH (n) RETURN labels(n) AS l, n.k AS k, n.name AS name ORDER BY k, name",
	"MATCH (a)-[r]->(b) RETURN a.k AS a, type(r) AS t, r.w AS w, b.k AS b ORDER BY a, b, t",
	"MATCH (n:P) WHERE n.k = 7 RETURN n.name",
	"SHOW INDEXES YIELD name, labelsOrTypes, properties",
	"SHOW CONSTRAINTS YIELD name",
}

func (e *simPagedEngine) probe(t *testing.T) [][]string {
	t.Helper()
	out := make([][]string, len(simPagedProbes))
	for i, q := range simPagedProbes {
		out[i] = e.mustRun(t, q)
	}
	return out
}

// TestSimPagedCypherCrashRecovery drives the store-backed Cypher engine on the
// paged engine over a SimDisk — schema DDL, node and relationship writes, a
// checkpoint, writes after it — crashes the host and reopens: the recovered
// store answers every probe as before the crash, and the recovered uniqueness
// constraint still refuses a duplicate.
//
// Not parallel: goleak checks that the crashed and the reopened stores leave no
// goroutine.
func TestSimPagedCypherCrashRecovery(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) }) // registered first: runs after every store's cleanup
	ctx := t.Context()
	d := NewSimDisk(NewSeed(4), 0)
	weight, err := record.DetectWeightEncoding[float64](txn.NewFloat64WeightCodec(), record.WeightCopyDefault)
	if err != nil {
		t.Fatal(err)
	}
	if err := CreatePagedStore(ctx, d, simPagedDir, weight); err != nil {
		t.Fatal(err)
	}
	e := openSimPagedEngine(t, d)
	e.mustRun(t, "CREATE INDEX p_name FOR (n:P) ON (n.name)")
	e.mustRun(t, "CREATE CONSTRAINT p_k FOR (n:P) REQUIRE n.k IS UNIQUE")
	e.mustRun(t, "UNWIND range(1, 40) AS i CREATE (:P {k: i, name: 'n' + toString(i)})")
	e.mustRun(t, "MATCH (a:P), (b:P) WHERE b.k = a.k + 1 CREATE (a)-[:NEXT {w: a.k}]->(b)")
	if err := e.g.Components().Checkpoint.RunOnce(ctx); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	e.mustRun(t, "MATCH (n:P) WHERE n.k % 5 = 0 SET n:Q, n.name = 'five' + toString(n.k)")
	e.mustRun(t, "MATCH (n:P {k: 13}) DETACH DELETE n")
	e.mustRun(t, "MATCH (a:P {k: 1}), (b:P {k: 40}) CREATE (b)-[:BACK {w: 0.5}]->(a)")
	want := e.probe(t)
	// Non-vacuity: the probes read the whole workload (39 nodes; 37 NEXT
	// relationships survive the delete, plus BACK), the index seek finds its
	// node, and the schema holds what was declared.
	if len(want[0]) != 39 || len(want[1]) != 38 || len(want[2]) != 1 || len(want[3]) == 0 || len(want[4]) != 1 {
		t.Fatalf("workload not read back before the crash: %d nodes, %d rels, %d seek rows, %d indexes, %d constraints",
			len(want[0]), len(want[1]), len(want[2]), len(want[3]), len(want[4]))
	}

	d.CrashHost()
	closeCrashedEngine(t, e)

	e = openSimPagedEngine(t, d)
	got := e.probe(t)
	for i := range want {
		if strings.Join(got[i], "\n") != strings.Join(want[i], "\n") {
			t.Errorf("probe %q after crash:\n got %q\nwant %q", simPagedProbes[i], got[i], want[i])
		}
	}
	if _, err := e.run(t, "CREATE (:P {k: 7})"); err == nil || !strings.Contains(err.Error(), "UNIQUE constraint on (P).k") {
		t.Errorf("duplicate k=7 after recovery: err = %v, want the (P).k uniqueness violation", err)
	}
	cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := e.g.Close(cctx); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func closeCrashedEngine(t *testing.T, e *simPagedEngine) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = e.g.Close(ctx) // the store's I/O is dead: an error is the expected outcome
	if ctx.Err() != nil {
		t.Fatal("Close of a crashed store did not return before its deadline")
	}
}
