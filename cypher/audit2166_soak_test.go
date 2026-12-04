//go:build soak || nightly

package cypher

// audit2166_soak_test.go — the CREATE INDEX backfill-stall measurement of rmp
// #2166, in the soak layer (nightly implies soak).
//
// It builds 100,000 relationships and asserts nothing: it reports the DDL's
// duration and the latency of one read and one write issued during the
// backfill. A measurement of that size belongs where the soak layer runs it;
// in the short layer it cost 12.4 s of cypher's serial time under -race
// (rmp #3230, moved with the user's approval).

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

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
