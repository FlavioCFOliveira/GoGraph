package cypher

// audit2166_test.go — storage-engine audit of rmp #2166 (relationship-property
// and LOOKUP indexes). Each test proves or refutes one audit finding:
//
//   - TestAudit2166_ReversePairCommitRace: two commits that touch the SAME
//     stored pair through different change nodes run their commit-time
//     reconciliation concurrently (the commit-apply shard set names c.Node
//     only), and the later reconciliation overwrites the earlier one with a
//     snapshot that does not contain it.
//   - TestAudit2166_WALSyncFailureUnwindsCreate: a CREATE INDEX whose WAL
//     commit fails leaves no index, no definition, no plan, no held gate, and
//     nothing durable.
//   - TestAudit2166_RawEdgeWriteBypassesRelIndex: the raw lpg edge mutators are
//     not refused while a relationship index is registered.
//   - TestAudit2166_BackfillStallsReaders: measures how long a snapshot reader
//     and an autocommit writer wait while CREATE INDEX backfills.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfs"
	"github.com/FlavioCFOliveira/GoGraph/store/recovery"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// auditAllStacks returns every goroutine's stack.
func auditAllStacks() string {
	buf := make([]byte, 1<<20)
	return string(buf[:runtime.Stack(buf, true)])
}

func auditIndexHandles(t *testing.T, g *lpg.Graph[string, float64], name string, v float64) []string {
	t.Helper()
	hits := relIndexOf(t, g, name).SeekNumber(v, nil)
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, strconv.FormatUint(h.Handle, 10))
	}
	sort.Strings(out)
	return out
}

func auditScanHandles(t *testing.T, plain *Engine, v int) []string {
	t.Helper()
	rows := riRows(t, plain, fmt.Sprintf("MATCH ()-[r:T]->() WHERE r.w = %d RETURN id(r)", v))
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, strings.TrimSuffix(r, "|"))
	}
	sort.Strings(out)
	return out
}

// TestAudit2166_ReversePairCommitRace: T1 sets r.w on a→b and pauses inside its
// commit-time delivery (after the index was reconciled, before the commit is
// stamped), holding only shard(a). T2, an autocommit, sets r.w on b→a; its
// change node is b, so it takes shard(b) and runs while T1 is paused. Both
// changes reconcile BOTH orientations of the pair, each from a snapshot that
// cannot see the other. T2 rewrites the a→b entries from a snapshot without
// T1's write. After both commit, the index must equal the graph.
func TestAudit2166_ReversePairCommitRace(t *testing.T) {
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngine(g)
	plain := NewEngineWithOptions(g, EngineOptions{DisableRelationshipIndexSeek: true})
	riMust(t, eng, "UNWIND range(0, 15) AS i CREATE (:N {n: i})")

	// Pick two nodes whose commit-apply shards differ, so T2 is not ordered
	// behind T1 by the shard lock.
	ids := map[int]graph.NodeID{}
	for _, row := range riRows(t, plain, "MATCH (n:N) RETURN n.n, id(n)") {
		f := strings.Split(row, "|")
		n, _ := strconv.Atoi(f[0])
		id, _ := strconv.ParseUint(f[1], 10, 64)
		ids[n] = graph.NodeID(id)
	}
	a, b := -1, -1
	for i := 0; i < 16 && b < 0; i++ {
		for j := i + 1; j < 16; j++ {
			if lpg.CommitApplyShard(ids[i]) != lpg.CommitApplyShard(ids[j]) {
				a, b = i, j
				break
			}
		}
	}
	if b < 0 {
		t.Fatal("no two nodes on distinct commit-apply shards")
	}
	riMust(t, eng, fmt.Sprintf("MATCH (a:N {n: %d}), (b:N {n: %d}) CREATE (a)-[:T {w: 1}]->(b), (b)-[:T {w: 1}]->(a)", a, b))
	riMust(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w)")

	ctx := context.Background()
	tx, err := eng.BeginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tx.ExecAny(fmt.Sprintf("MATCH (:N {n: %d})-[r:T]->(:N {n: %d}) SET r.w = 2", a, b), nil)
	if err != nil {
		t.Fatal(err)
	}
	for res.Next() {
	}
	if err := res.Close(); err != nil {
		t.Fatal(err)
	}

	paused, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	eng.indexDeliveredHookForTest = func() { once.Do(func() { close(paused); <-resume }) }
	committed := make(chan error, 1)
	go func() { committed <- tx.Commit() }()
	<-paused

	t2 := make(chan error, 1)
	go func() {
		t2 <- riRun(t, eng, fmt.Sprintf("MATCH (:N {n: %d})-[r:T]->(:N {n: %d}) SET r.w = 3", b, a))
	}()
	// The F1 fix locks both endpoint shards for every relationship change, so
	// every commit reconciling one unordered pair is ordered behind the other:
	// T2 must NOT complete while T1 is paused inside its delivery. Before the
	// fix T2 completed here and then overwrote T1's entries (audit F1).
	select {
	case err := <-t2:
		close(resume)
		if cerr := <-committed; cerr != nil {
			t.Logf("T1 commit: %v", cerr)
		}
		t.Fatalf("T2 committed while T1 was paused inside its delivery (err %v): "+
			"commits on one unordered pair are not serialised, so T2 reconciled a->b from a snapshot without T1", err)
	case <-time.After(500 * time.Millisecond):
	}
	close(resume)
	if err := <-committed; err != nil {
		t.Fatalf("T1 commit: %v", err)
	}
	if err := <-t2; err != nil {
		t.Fatalf("T2: %v", err)
	}
	eng.indexDeliveredHookForTest = nil

	for _, v := range []int{1, 2, 3} {
		got, want := auditIndexHandles(t, g, "tw", float64(v)), auditScanHandles(t, plain, v)
		if !slices.Equal(got, want) {
			t.Errorf("w=%d: index handles %v, graph handles %v (index diverged from the graph)", v, got, want)
		}
		// The user-visible effect: the planned seek against the scan.
		q := fmt.Sprintf("MATCH (a)-[r:T]->(b) WHERE r.w = %d RETURN id(r)", v)
		if !planUsesRelIndex(t, eng, q) {
			t.Fatalf("%s: the index was not planned", q)
		}
		if gotRows, wantRows := riRows(t, eng, q), riRows(t, plain, q); !slices.Equal(gotRows, wantRows) {
			t.Errorf("%s: index plan %v, scan %v", q, gotRows, wantRows)
		}
	}
}

// TestAudit2166_WALSyncFailureUnwindsCreate: the CREATE INDEX frame's fsync
// fails. The DDL must report the error and leave nothing behind: no registered
// index, no recorded definition (so no checkpoint can persist it), no plan that
// uses it, no held commit-decision gate or schema gate, and nothing durable.
func TestAudit2166_WALSyncFailureUnwindsCreate(t *testing.T) {
	for _, q := range []string{
		"CREATE INDEX tw FOR ()-[r:T]-() ON (r.w) OPTIONS {indexType: 'btree'}",
		"CREATE LOOKUP INDEX tw FOR ()-[r]-() ON EACH type(r)",
	} {
		t.Run(q[:12], func(t *testing.T) {
			dir := t.TempDir()
			g := lpg.New[string, float64](adjlist.Config{})
			// Pre-existing data written in memory, so the backfill has work to do.
			riMust(t, NewEngine(g), "UNWIND range(1, 300) AS i CREATE (:N {n: i})-[:T {w: i % 5}]->(:N)")

			ff, err := testfs.New(filepath.Join(dir, "wal"), testfs.Faults{ReturnEIOOnSync: true})
			if err != nil {
				t.Fatal(err)
			}
			w, err := wal.OpenWith(ff)
			if err != nil {
				t.Fatal(err)
			}
			store := txn.NewStoreWithOptions[string, float64](g, w, txn.Options[string, float64]{
				Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
			})
			eng := NewEngineWithStore(store)

			cerr := riRun(t, eng, q)
			if cerr == nil {
				t.Fatal("CREATE INDEX succeeded although its WAL fsync failed")
			}
			if _, gerr := g.IndexManager().GetIndex("tw"); !errors.Is(gerr, index.ErrIndexNotFound) {
				t.Fatalf("index still registered after the failed WAL commit (GetIndex: %v)", gerr)
			}
			for _, s := range eng.IndexSpecsForSnapshot() {
				if s.Name == "tw" {
					t.Fatalf("definition still recorded after the failed WAL commit: %+v", s)
				}
			}
			if rows := riRows(t, eng, "SHOW INDEXES YIELD name"); len(rows) != 0 {
				t.Fatalf("SHOW INDEXES after the failed CREATE: %v", rows)
			}
			if planUsesRelIndex(t, eng, "MATCH (a)-[r:T]->(b) WHERE r.w = 1 RETURN id(r)") {
				t.Fatal("a plan uses the unwound index")
			}
			if rows := riRows(t, eng, "MATCH (a)-[r:T]->(b) WHERE r.w = 1 RETURN id(r)"); len(rows) != 60 {
				t.Fatalf("read after the failed CREATE: %d rows, want 60", len(rows))
			}
			// The commit-decision gate and the schema gate were released.
			hctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := g.IndexManager().HoldCommitDecisions(hctx); err != nil {
				t.Fatalf("commit decisions still held after the failed CREATE: %v", err)
			}
			g.IndexManager().ReleaseCommitDecisions()
			done := make(chan error, 1)
			go func() { done <- riRun(t, eng, "DROP INDEX tw IF EXISTS") }()
			select {
			case derr := <-done:
				if derr != nil {
					t.Logf("DROP INDEX IF EXISTS on the poisoned store: %v", derr)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("the schema gate is still held after the failed CREATE")
			}
			if cerr := w.Close(); cerr != nil {
				t.Logf("wal.Close on the poisoned writer: %v", cerr)
			}
			res, rerr := recovery.Open[string, float64](dir, recovery.Options[string, float64]{
				Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
			})
			if rerr != nil {
				t.Fatalf("recovery.Open: %v", rerr)
			}
			if len(res.Indexes) != 0 {
				t.Fatalf("recovery surfaced %d index(es) after the failed CREATE: %+v", len(res.Indexes), res.Indexes)
			}
		})
	}
}

// TestAudit2166_RawEdgeWriteBypassesRelIndex: lpg.ErrIndexedRawWrite refuses
// the raw NODE mutators while any index is registered, because only the engine
// maintains indexes. Its documented reason for exempting the raw EDGE mutators
// ("no index the module builds consumes an edge change") is false once a
// relationship index exists. A raw per-handle property write must be refused,
// or the index silently diverges from the graph.
func TestAudit2166_RawEdgeWriteBypassesRelIndex(t *testing.T) {
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngine(g)
	plain := NewEngineWithOptions(g, EngineOptions{DisableRelationshipIndexSeek: true})
	riMust(t, eng, "CREATE (:N {n: 1})-[:T {w: 1}]->(:N {n: 2})")
	riMust(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w)")

	m := g.AdjList().Mapper()
	var src, dst string
	for _, row := range riRows(t, plain, "MATCH (a)-[r:T]->(b) RETURN id(a), id(b)") {
		f := strings.Split(row, "|")
		ai, _ := strconv.ParseUint(f[0], 10, 64)
		bi, _ := strconv.ParseUint(f[1], 10, 64)
		src, _ = m.Resolve(graph.NodeID(ai))
		dst, _ = m.Resolve(graph.NodeID(bi))
	}
	hs := g.AppendEdgeHandlesAsOf(src, dst, nil, nil)
	if len(hs) != 1 {
		t.Fatalf("handles %v", hs)
	}
	err := g.SetEdgePropertyByHandle(src, dst, hs[0], "w", lpg.Int64Value(9))
	if errors.Is(err, lpg.ErrIndexedRawWrite) {
		return // refused: the index cannot diverge
	}
	if err != nil {
		t.Fatalf("SetEdgePropertyByHandle: %v", err)
	}
	q := "MATCH (a)-[r:T]->(b) WHERE r.w = 9 RETURN id(r)"
	got, want := riRows(t, eng, q), riRows(t, plain, q)
	if !slices.Equal(got, want) {
		t.Fatalf("raw edge write admitted while a relationship index is registered; index plan %v, scan %v", got, want)
	}
}

// TestAudit2166_BackfillStallsReaders measures the stall CREATE INDEX imposes.
// It reports, for one graph, the DDL's duration and the latency of one
// snapshot read and one autocommit write issued while the backfill runs.
func TestAudit2166_BackfillStallsReaders(t *testing.T) {
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngine(g)
	const n = 100000
	riMust(t, eng, fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:N {n: i})-[:T {w: i %% 97}]->(:N)", n))
	riMust(t, eng, "CREATE (:Probe {n: 0})")

	measure := func(q string, write bool) time.Duration {
		start := time.Now()
		var err error
		if write {
			err = riRun(t, eng, q)
		} else {
			_ = riRows(t, eng, q)
		}
		if err != nil {
			t.Errorf("%s: %v", q, err)
		}
		return time.Since(start)
	}
	baseRead := measure("MATCH (p:Probe) RETURN p.n", false)
	baseWrite := measure("MATCH (p:Probe) SET p.n = 1", true)

	ddlDone := make(chan time.Duration, 1)
	go func() {
		s := time.Now()
		riMust(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w)")
		ddlDone <- time.Since(s)
	}()
	// Let the DDL enter its backfill before probing.
	for {
		if _, err := g.IndexManager().GetIndex("tw"); err == nil {
			break
		}
		if strings.Contains(auditAllStacks(), "backfillRelIndex") {
			break
		}
		time.Sleep(50 * time.Microsecond)
	}
	var rd, wr time.Duration
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); rd = measure("MATCH (p:Probe) RETURN p.n", false) }()
	go func() { defer wg.Done(); wr = measure("MATCH (p:Probe) SET p.n = 2", true) }()
	wg.Wait()
	ddl := <-ddlDone
	t.Logf("relationships=%d CREATE INDEX=%v | snapshot read: baseline %v, during backfill %v | autocommit write: baseline %v, during backfill %v",
		n, ddl, baseRead, rd, baseWrite, wr)
}

// TestAudit2166_ExplicitTxStraddlesCreate: an explicit transaction writes a
// relationship before CREATE INDEX registers the index and commits after it.
// enqueueEdgeTyped and enqueueEdgeRemoval are gated on indexFanoutActive at
// WRITE time, and CREATE INDEX does not wait for undecided explicit
// transactions (only for decided ones), so the transaction's change is never
// enqueued, and the backfill read a snapshot without it. After the commit the
// index must equal the graph.
func TestAudit2166_ExplicitTxStraddlesCreate(t *testing.T) {
	for _, c := range []struct{ name, setup, write string }{
		{"create-untyped-props", "", "MATCH (a:N {n: 1}), (b:N {n: 2}) CREATE (a)-[:U]->(b)"},
		{"delete", "MATCH (a:N {n: 1}), (b:N {n: 2}) CREATE (a)-[:U]->(b)", "MATCH ()-[r:U]->() DELETE r"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := lpg.New[string, float64](adjlist.Config{})
			eng := NewEngine(g)
			plain := NewEngineWithOptions(g, EngineOptions{DisableRelationshipIndexSeek: true})
			riMust(t, eng, "CREATE (:N {n: 1}), (:N {n: 2})")
			if c.setup != "" {
				riMust(t, eng, c.setup)
			}
			tx, err := eng.BeginTx(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			res, err := tx.ExecAny(c.write, nil)
			if err != nil {
				t.Fatal(err)
			}
			for res.Next() {
			}
			if err := res.Close(); err != nil {
				t.Fatal(err)
			}
			ddl := make(chan error, 1)
			go func() { ddl <- riRun(t, eng, "CREATE LOOKUP INDEX lk FOR ()-[r]-() ON EACH type(r)") }()
			select {
			case err := <-ddl:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				_ = tx.Rollback()
				t.Fatal("CREATE LOOKUP INDEX waited for the open explicit transaction; the straddle cannot occur")
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			got := len(relIndexOf(t, g, "lk").SeekType("U", nil))
			want := len(riRows(t, plain, "MATCH ()-[r:U]->() RETURN id(r)"))
			if got != want {
				t.Errorf("LOOKUP index holds %d U relationships, the graph %d", got, want)
			}
			q := "MATCH (a)-[r:U]->(b) WHERE a.n IS NOT NULL RETURN id(r)"
			if planUsesRelIndex(t, eng, q) {
				if gotRows, wantRows := riRows(t, eng, q), riRows(t, plain, q); !slices.Equal(gotRows, wantRows) {
					t.Errorf("%s: index plan %v, scan %v", q, gotRows, wantRows)
				}
			}
		})
	}
}

// auditLookupExact reports whether the LOOKUP index named name holds exactly
// the relationships of types T and U a scan finds, with their endpoints.
func auditLookupExact(t *testing.T, g *lpg.Graph[string, float64], plain *Engine, name string) (got, want []string) {
	t.Helper()
	idx := relIndexOf(t, g, name)
	for _, typ := range []string{"T", "U"} {
		for _, h := range idx.SeekType(typ, nil) {
			got = append(got, fmt.Sprintf("%d:%d>%d:%s", h.Handle, h.Start, h.End, typ))
		}
	}
	for _, row := range riRows(t, plain, "MATCH (a)-[r]->(b) RETURN id(r), id(a), id(b), type(r)") {
		f := strings.Split(row, "|")
		want = append(want, fmt.Sprintf("%s:%s>%s:%s", f[0], f[1], f[2], strings.Trim(f[3], `"`)))
	}
	sort.Strings(got)
	sort.Strings(want)
	return got, want
}

// TestAudit2166_CatchUpUnderConcurrentWriters exercises the catch-up build
// (BeginEdgeBuild → ungated backfill → FinishBuild replay) against writers that
// run in every phase: autocommit and explicit transactions that create, retype
// by creation, re-value, delete and detach-delete relationships, including both
// orientations of one pair and parallel edges. Each round creates both index
// kinds while the writers run, stops the writers, and requires the index to
// equal a scan exactly; then drops them. A missed or a stale catch-up entry
// fails the comparison.
func TestAudit2166_CatchUpUnderConcurrentWriters(t *testing.T) {
	var auditWrites atomic.Int64
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngine(g)
	plain := NewEngineWithOptions(g, EngineOptions{DisableRelationshipIndexSeek: true})
	const nodes = 24
	riMust(t, eng, fmt.Sprintf("UNWIND range(0, %d) AS i CREATE (:N {n: i})", nodes-1))
	riMust(t, eng, "UNWIND range(1, 3000) AS i CREATE (:B {n: i})-[:T {w: i % 9}]->(:B)")

	for round := 0; round < 6; round++ {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for w := 0; w < 6; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				rng := rand.New(rand.NewPCG(uint64(round), uint64(w))) //nolint:gosec // G404: seeded test workload
				for {
					select {
					case <-stop:
						return
					default:
					}
					a, b := rng.IntN(nodes), rng.IntN(nodes)
					var q string
					switch rng.IntN(7) {
					case 0, 1:
						q = fmt.Sprintf("MATCH (a:N {n: %d}), (b:N {n: %d}) CREATE (a)-[:T {w: %d}]->(b), (b)-[:U {w: %d}]->(a)", a, b, rng.IntN(5), rng.IntN(5))
					case 2:
						q = fmt.Sprintf("MATCH (:N {n: %d})-[r:T]->(:N {n: %d}) SET r.w = %d", a, b, rng.IntN(5))
					case 3:
						q = fmt.Sprintf("MATCH (:N {n: %d})<-[r]-(:N {n: %d}) SET r.w = %d", a, b, rng.IntN(5))
					case 4:
						q = fmt.Sprintf("MATCH (:N {n: %d})-[r]->() WITH r LIMIT 1 DELETE r", a)
					case 5:
						q = fmt.Sprintf("MATCH (:N {n: %d})-[r]-() WITH r LIMIT 1 REMOVE r.w", a)
					default:
						// An explicit transaction that writes, sleeps across a
						// build phase, then commits.
						tx, err := eng.BeginTx(context.Background())
						if err != nil {
							continue
						}
						res, err := tx.ExecAny(fmt.Sprintf("MATCH (a:N {n: %d})-[r]->() WITH r LIMIT 1 DELETE r", a), nil)
						if err == nil {
							for res.Next() {
							}
							_ = res.Close()
						}
						time.Sleep(time.Duration(rng.IntN(3)) * time.Millisecond)
						if err != nil {
							_ = tx.Rollback()
							continue
						}
						_ = tx.Commit() // a write-write conflict aborts; either outcome must leave the index exact
						continue
					}
					if riRun(t, eng, q) == nil { // conflicts are legal outcomes
						auditWrites.Add(1)
					}
				}
			}(w)
		}
		time.Sleep(2 * time.Millisecond)
		before := auditWrites.Load()
		riMust(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w) OPTIONS {indexType: 'btree'}")
		riMust(t, eng, "CREATE LOOKUP INDEX lk FOR ()-[r]-() ON EACH type(r)")
		during := auditWrites.Load() - before
		if during == 0 {
			t.Fatalf("round %d: no write committed while the two builds ran; the catch-up was not exercised", round)
		}
		t.Logf("round %d: %d autocommit writes committed during the two CREATE INDEX statements", round, during)
		time.Sleep(5 * time.Millisecond)
		close(stop)
		wg.Wait()

		if got, want := dumpRelIndex(relIndexOf(t, g, "tw")), truthDump(t, plain); !slices.Equal(got, want) {
			t.Fatalf("round %d: property index after catch-up: %d entries, scan %d\nindex-only %v\nscan-only %v",
				round, len(got), len(want), auditMinus(got, want), auditMinus(want, got))
		}
		if got, want := auditLookupExact(t, g, plain, "lk"); !slices.Equal(got, want) {
			t.Fatalf("round %d: LOOKUP index after catch-up: %d entries, scan %d\nindex-only %v\nscan-only %v",
				round, len(got), len(want), auditMinus(got, want), auditMinus(want, got))
		}
		riMust(t, eng, "DROP INDEX tw")
		riMust(t, eng, "DROP INDEX lk")
	}
}

func auditMinus(a, b []string) []string {
	var out []string
	for _, x := range a {
		if !slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}

// TestAudit2166_DropCancelledAfterDurableRecord (#3225 re-audit): DROP INDEX
// now commits its WAL record first and unregisters second. If the statement's
// context expires while the DROP record's fsync runs, the record is durable,
// so the statement must either succeed and unregister, or fail and leave the
// durable state unchanged. It must never report failure while the durable
// DROP stands and the session keeps the index.
func TestAudit2166_DropCancelledAfterDurableRecord(t *testing.T) {
	dir := t.TempDir()
	eng, g, w := dropFailOpen(t, dir, testfs.Faults{FsyncDelay: 400 * time.Millisecond})
	riMust(t, eng, "CREATE (:N {n: 1})-[:T {w: 1}]->(:N {n: 2})")
	riMust(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w)")

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	var derr error
	if r, err := eng.RunInTxAny(ctx, "DROP INDEX tw", nil); err != nil {
		derr = err
	} else {
		for r.Next() {
		}
		derr = errors.Join(r.Err(), r.Close())
	}
	_, gerr := g.IndexManager().GetIndex("tw")
	stillRegistered := gerr == nil
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	res, err := recovery.Open[string, float64](dir, recovery.Options[string, float64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
	})
	if err != nil {
		t.Fatal(err)
	}
	durablyDropped := len(res.Indexes) == 0
	t.Logf("DROP error=%v, registered in session=%v, durably dropped=%v", derr, stillRegistered, durablyDropped)
	if durablyDropped && (derr != nil || stillRegistered) {
		t.Fatalf("the DROP record is durable, yet the statement reported %v and the session still has the index=%v",
			derr, stillRegistered)
	}
	if !durablyDropped && (derr == nil || !stillRegistered) {
		t.Fatalf("the DROP is not durable, yet the statement reported %v and the session has the index=%v",
			derr, stillRegistered)
	}
}
