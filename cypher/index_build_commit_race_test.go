package cypher

// index_build_commit_race_test.go — a CREATE INDEX build racing an explicit
// transaction's commit must not register the index without the commit's node
// (rmp #2936).
//
// Layer: short.
//
// The stress test drives CREATE/DROP INDEX against committing writers of both
// kinds. The deterministic reproductions of graph/index/commit_gate.go's two
// shapes paused the in-memory engine's commit through test seams deleted with
// that engine (D642).

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// buildRacePopulation is enough :L nodes for the planner to take the seek.
const buildRacePopulation = 512

// buildRaceEngine returns an engine over a paged graph seeded with filler :L
// nodes.
func buildRaceEngine(t *testing.T) *Engine {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	for i := 0; i < buildRacePopulation; i++ {
		n := fmt.Sprintf("filler%d", i)
		if err := g.AddNode(n); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeLabel(n, "L"); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeProperty(n, "s", lpg.StringValue(fmt.Sprintf("f%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	return NewEngine(g)
}

// buildRaceDDLs are the two DDL statements that build a node property index:
// CREATE INDEX, and CREATE CONSTRAINT … IS UNIQUE, whose backing index and
// value-set are built from the same scan (rmp #2936 covers both).
var buildRaceDDLs = []struct{ name, create, drop string }{
	{"index", "CREATE INDEX ls FOR (n:L) ON (n.s)", "DROP INDEX ls"},
	{"unique", "CREATE CONSTRAINT us FOR (n:L) REQUIRE n.s IS UNIQUE", "DROP CONSTRAINT us"},
}

// buildRaceScanCounts returns, by value of s, the number of :L nodes carrying
// it, read in one label scan. Concatenating the empty string to n.s keeps
// every index out of the plan, exactly as in the scan arm of
// commitStateSeekVsScan.
func buildRaceScanCounts(t *testing.T, eng *Engine) map[string]int64 {
	t.Helper()
	const q = `MATCH (n:L) RETURN n.s + '' AS s, count(n) AS c`
	res, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = res.Close() }()
	counts := make(map[string]int64)
	for res.Next() {
		rec := res.Record()
		s, ok := rec["s"].(expr.StringValue)
		if !ok {
			t.Fatalf("%s: s has type %T", q, rec["s"])
		}
		c, ok := rec["c"].(expr.IntegerValue)
		if !ok {
			t.Fatalf("%s: c has type %T", q, rec["c"])
		}
		counts[string(s)] = int64(c)
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return counts
}

// TestIndexBuild_CreateDropUnderCommittingWriters runs CREATE INDEX and DROP
// INDEX repeatedly against writers that commit through explicit transactions
// (some rolled back) and autocommit, creating nodes and MERGE-ing on keys only
// they write. After every build it stops the writers and asserts that every key
// written is found by the seek exactly as often as by the scan, and that no MERGE
// key has more than one node.
//
// Each writer runs through its own [Session] (rmp #2977). "No MERGE key has more
// than one node" holds only if a writer's next statement observes its previous
// commit, and that is the session contract, not the engine's: a sessionless
// commit above an in-flight one returns before it is visible, so the writer's
// next MERGE can start below it and create a second node, which snapshot
// isolation permits (docs/isolation-design.md, "Commit visibility and the
// session contract"; TestMergeVisibility_SessionContract pins both halves).
// An index build holds commits in flight long enough to open that window.
func TestIndexBuild_CreateDropUnderCommittingWriters(t *testing.T) {
	t.Parallel()
	// rounds: 30 at 8 writers (rmp #3158, was 40) — 15 builds of each DDL
	// kind, each racing the same 3 ms of committing writers; 30 is the most
	// rounds that halves the test's CPU together with the one-scan-per-round
	// oracle. The writers' MERGE scans every :L node and the nodes earlier
	// rounds left stay, so a round costs more the later it runs. At 64 writers
	// the 30 rounds grew the graph past 32 000 ids, spent 69 % of the CPU in
	// MERGE scans and took 68 s without -race, past the test timeout with it
	// (rmp #3562): that arm runs 6 rounds, 3 builds of each kind.
	for _, arm := range []struct {
		writers, rounds int
	}{{8, 30}, {64, 6}} {
		t.Run(fmt.Sprintf("writers=%d", arm.writers), func(t *testing.T) {
			rounds := arm.rounds
			const mergeKeys = 8
			ctx := context.Background()
			eng := buildRaceEngine(t)
			var mu sync.Mutex
			// created counts every committed write per key; touched is the keys
			// written this round, which are the ones a build racing this round's
			// commits can have lost. A MERGE key keeps its count across rounds.
			created := map[string]int{}
			var touched map[string]struct{}
			uniqueRounds := 0
			var explicit, autocommit, rolledBack atomic.Int64
			run := func(q string) bool {
				res, err := eng.RunAny(ctx, q, nil)
				if err != nil {
					return false
				}
				for res.Next() {
				}
				return res.Close() == nil
			}
			for r := 0; r < rounds; r++ {
				touched = map[string]struct{}{}
				var stop atomic.Bool
				var wg sync.WaitGroup
				for w := 0; w < arm.writers; w++ {
					wg.Add(1)
					go func(w int) {
						defer wg.Done()
						rng := rand.New(rand.NewPCG(uint64(r*arm.writers+w)+1, 3)) //nolint:gosec // a workload, not a secret
						// The writer's own session: its next statement observes its
						// previous commit, which the MERGE-key oracle relies on.
						sess := eng.NewSession()
						for i := 0; !stop.Load(); i++ {
							var q, key string
							if rng.IntN(2) == 0 {
								key = fmt.Sprintf("m%d-%d", w, rng.IntN(mergeKeys))
								q = fmt.Sprintf(`MERGE (:L {s: '%s'})`, key)
							} else {
								key = fmt.Sprintf("c%d-%d-%d", r, w, i)
								q = fmt.Sprintf(`CREATE (:L {s: '%s'})`, key)
							}
							if rng.IntN(2) == 0 {
								res, err := sess.RunAny(ctx, q, nil)
								if err != nil {
									continue
								}
								for res.Next() {
								}
								if res.Close() != nil {
									continue
								}
								autocommit.Add(1)
							} else {
								tx, err := sess.BeginTx(ctx)
								if err != nil {
									continue
								}
								res, err := tx.ExecAny(q, nil)
								if err != nil {
									_ = tx.Rollback()
									continue
								}
								for res.Next() {
								}
								_ = res.Close()
								if rng.IntN(8) == 0 {
									_ = tx.Rollback()
									rolledBack.Add(1)
									continue
								}
								if tx.Commit() != nil {
									continue
								}
								explicit.Add(1)
							}
							mu.Lock()
							created[key]++
							touched[key] = struct{}{}
							mu.Unlock()
						}
					}(w)
				}
				time.Sleep(3 * time.Millisecond)
				ddl := buildRaceDDLs[r%len(buildRaceDDLs)]
				if !run(ddl.create) {
					stop.Store(true)
					wg.Wait()
					t.Fatalf("round %d: %s failed", r, ddl.create)
				}
				stop.Store(true)
				wg.Wait()
				mu.Lock()
				// One scan per round counts every value; each touched key is then
				// sought individually. Same comparison as commitStateSeekVsScan,
				// without a full scan per key.
				scans := buildRaceScanCounts(t, eng)
				for key := range touched {
					want := int64(created[key])
					if key[0] == 'm' {
						want = 1
					}
					seek := commitStateCount(t, eng, fmt.Sprintf(`MATCH (n:L {s: '%s'}) RETURN count(n) AS c`, key))
					scan := scans[key]
					if scan != want || seek != scan {
						mu.Unlock()
						t.Fatalf("round %d, s = %q: seek %d, scan %d, want %d (explicit %d, autocommit %d, rolled back %d)",
							r, key, seek, scan, want, explicit.Load(), autocommit.Load(), rolledBack.Load())
					}
				}
				if ddl.name == "unique" {
					// Under the live constraint every value written this round must
					// be reserved: a second node with it must be refused. A commit
					// the build missed is missing from the value-set, and this
					// CREATE is what would then succeed.
					for key := range touched {
						res, err := eng.RunAny(ctx, fmt.Sprintf(`CREATE (:L {s: '%s'})`, key), nil)
						if err == nil {
							for res.Next() {
							}
							err = res.Err()
							_ = res.Close()
						}
						if !errors.Is(err, exec.ErrConstraintViolation) {
							mu.Unlock()
							t.Fatalf("round %d: a second node with s = %q committed under a live UNIQUE "+
								"constraint (err %v)", r, key, err)
						}
					}
					if dups := commitStateCount(t, eng, `MATCH (n:L) WITH n.s AS s, count(*) AS k WHERE k > 1 RETURN count(*) AS c`); dups != 0 {
						mu.Unlock()
						t.Fatalf("round %d: %d values carried by more than one node under a live UNIQUE constraint", r, dups)
					}
					uniqueRounds++
				}
				mu.Unlock()
				if !run(ddl.drop) {
					t.Fatalf("round %d: %s failed", r, ddl.drop)
				}
			}
			t.Logf("explicit=%d autocommit=%d rolledBack=%d keys=%d",
				explicit.Load(), autocommit.Load(), rolledBack.Load(), len(created))
			if uniqueRounds == 0 {
				t.Fatal("no round built a UNIQUE constraint")
			}
			if explicit.Load() == 0 || autocommit.Load() == 0 || rolledBack.Load() == 0 {
				t.Fatal("the workload did not exercise every kind of commit")
			}
		})
	}
}
