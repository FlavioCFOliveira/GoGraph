package cypher

// audit2166_test.go — storage-engine audit of rmp #2166 (relationship-property
// and LOOKUP indexes), ported to the paged engine (rmp #3532). Each test proves
// one audit finding through the planned index seek against a scan:
//
//   - TestAudit2166_ExplicitTxStraddlesCreate: an explicit transaction that
//     straddles CREATE LOOKUP INDEX leaves the index equal to the graph.
//   - TestAudit2166_CatchUpUnderConcurrentWriters: indexes created while
//     writers run equal a scan once the writers stop.
//
// The audit's tests of the old engine's in-memory index fan-out (commit-apply
// shards, the WAL-backed DDL unwind and drop, raw edge-write refusal) were
// deleted with that engine (D645).

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// TestAudit2166_ExplicitTxStraddlesCreate: an explicit transaction writes a
// relationship before CREATE INDEX registers the index and commits after it.
// In the previous engine the change was recorded only when an index existed at
// WRITE time, and CREATE INDEX did not wait for undecided explicit
// transactions (only for decided ones), so the transaction's change was never
// enqueued, and the backfill read a snapshot without it. After the commit the
// index must equal the graph.
func TestAudit2166_ExplicitTxStraddlesCreate(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, setup, write string }{
		{"create-untyped-props", "", "MATCH (a:N {n: 1}), (b:N {n: 2}) CREATE (a)-[:U]->(b)"},
		{"delete", "MATCH (a:N {n: 1}), (b:N {n: 2}) CREATE (a)-[:U]->(b)", "MATCH ()-[r:U]->() DELETE r"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := lpgtest.StringFloat64(t)
			eng := NewEngine(g)
			plain := NewEngineWithOptions(g, EngineOptions{DisableRelationshipIndexSeek: true})
			portAMust(t, eng, "CREATE (:N {n: 1}), (:N {n: 2})")
			if c.setup != "" {
				portAMust(t, eng, c.setup)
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
			go func() { ddl <- portARun(eng, "CREATE LOOKUP INDEX lk FOR ()-[r]-() ON EACH type(r)") }()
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
			// The filter is what makes the planner choose the LOOKUP index's
			// type scan; it keeps every row (both endpoints carry n).
			tq := "MATCH (a)-[r:U]->(b) WHERE a.n IS NOT NULL RETURN id(r), id(a), id(b)"
			if !portAPlanUsesRelIndex(t, eng, tq) {
				t.Fatalf("%s: the LOOKUP index was not planned", tq)
			}
			if got, want := portARows(t, eng, tq), portARows(t, plain, tq); !slices.Equal(got, want) {
				t.Errorf("LOOKUP index seek %v, scan %v", got, want)
			}
			q := "MATCH (a)-[r:U]->(b) WHERE a.n IS NOT NULL RETURN id(r)"
			if portAPlanUsesRelIndex(t, eng, q) {
				if gotRows, wantRows := portARows(t, eng, q), portARows(t, plain, q); !slices.Equal(gotRows, wantRows) {
					t.Errorf("%s: index plan %v, scan %v", q, gotRows, wantRows)
				}
			}
		})
	}
}

// auditIndexMatchesScan fails t unless every query the two indexes serve
// returns, planned on the index, exactly the rows a scan returns: the property
// index for each value of r.w the workload writes, and the LOOKUP index for
// each relationship type.
func auditIndexMatchesScan(t *testing.T, eng, plain *Engine, round int) {
	t.Helper()
	var qs []string
	for v := 0; v < 9; v++ {
		qs = append(qs, fmt.Sprintf("MATCH (a)-[r:T]->(b) WHERE r.w = %d RETURN id(r), id(a), id(b)", v))
	}
	// The filter makes the planner choose the LOOKUP index's type scan; it keeps
	// every row, since every relationship's start node carries n.
	qs = append(qs,
		"MATCH (a)-[r:T]->(b) WHERE a.n IS NOT NULL RETURN id(r), id(a), id(b)",
		"MATCH (a)-[r:U]->(b) WHERE a.n IS NOT NULL RETURN id(r), id(a), id(b)")
	for _, q := range qs {
		if !portAPlanUsesRelIndex(t, eng, q) {
			t.Fatalf("round %d: %s: no relationship index was planned", round, q)
		}
		if got, want := portARows(t, eng, q), portARows(t, plain, q); !slices.Equal(got, want) {
			t.Fatalf("round %d: %s: index %d rows, scan %d\nindex-only %v\nscan-only %v",
				round, q, len(got), len(want), auditMinus(got, want), auditMinus(want, got))
		}
	}
}

// TestAudit2166_CatchUpUnderConcurrentWriters exercises the catch-up build
// (BeginEdgeBuild → ungated backfill → FinishBuild replay) against writers that
// run in every phase: autocommit and explicit transactions that create, retype
// by creation, re-value, delete and detach-delete relationships, including both
// orientations of one pair and parallel edges. Each round creates both index
// kinds while the writers run, stops the writers, and requires the index to
// equal a scan exactly; then drops them. A missed or a stale catch-up entry
// fails the comparison.
//
// Commit counts, not wall-clock windows, sequence a round (rmp #3598): the
// builds start once the writers have committed, a build pair during which no
// write committed is dropped and run again (at most auditBuildAttempts
// times), and the writers stop once they have committed after the builds.
// auditDeadline only bounds a round that cannot get there.
func TestAudit2166_CatchUpUnderConcurrentWriters(t *testing.T) {
	t.Parallel()
	var auditWrites atomic.Int64
	g := lpgtest.StringFloat64(t)
	eng := NewEngine(g)
	plain := NewEngineWithOptions(g, EngineOptions{DisableRelationshipIndexSeek: true})
	const nodes = 24
	portAMust(t, eng, fmt.Sprintf("UNWIND range(0, %d) AS i CREATE (:N {n: i})", nodes-1))
	portAMust(t, eng, "UNWIND range(1, 3000) AS i CREATE (:B {n: i})-[:T {w: i % 9}]->(:B)")

	for round := 0; round < 3; round++ {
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
					if portARun(eng, q) == nil { // conflicts are legal outcomes
						auditWrites.Add(1)
					}
				}
			}(w)
		}
		// A failing round stops its writers before the graph closes (the
		// graph's cleanup was registered first, so it runs after this one).
		stopWriters := sync.OnceFunc(func() { close(stop); wg.Wait() })
		t.Cleanup(stopWriters)
		auditAwaitWrites(t, &auditWrites, auditWrites.Load()+1, round, "before the builds")
		during := int64(0)
		for attempt := 0; during == 0; attempt++ {
			if attempt == auditBuildAttempts {
				t.Fatalf("round %d: no write committed while the two builds ran in %d attempts; the catch-up was not exercised", round, attempt)
			}
			if attempt > 0 {
				portAMust(t, eng, "DROP INDEX tw")
				portAMust(t, eng, "DROP INDEX lk")
			}
			before := auditWrites.Load()
			portAMust(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w) OPTIONS {indexType: 'btree'}")
			portAMust(t, eng, "CREATE LOOKUP INDEX lk FOR ()-[r]-() ON EACH type(r)")
			during = auditWrites.Load() - before
		}
		t.Logf("round %d: %d autocommit writes committed during the two CREATE INDEX statements", round, during)
		auditAwaitWrites(t, &auditWrites, auditWrites.Load()+1, round, "after the builds")
		stopWriters()

		auditIndexMatchesScan(t, eng, plain, round)
		portAMust(t, eng, "DROP INDEX tw")
		portAMust(t, eng, "DROP INDEX lk")
	}
}

// auditBuildAttempts bounds the build pairs a round runs before one has a
// write committed during it.
const auditBuildAttempts = 20

// auditDeadline bounds each wait for the writers' commits.
const auditDeadline = time.Minute

// auditAwaitWrites waits until writes reaches want, failing t after
// auditDeadline.
func auditAwaitWrites(t *testing.T, writes *atomic.Int64, want int64, round int, when string) {
	t.Helper()
	deadline := time.Now().Add(auditDeadline)
	for writes.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("round %d: %d of %d autocommit writes %s in %v", round, writes.Load(), want, when, auditDeadline)
		}
		time.Sleep(100 * time.Microsecond)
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
