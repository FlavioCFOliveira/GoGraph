//go:build gograph_crashinject

package crashinject_test

// hub_byhandle_writers_test.go — crash test 8 of the storage section of
// docs/design-edge-property-dedup-2026-11.md (rmp #3138): concurrent by-handle
// property writers on the relationships of ONE hub source, with an fsync
// latency injected, crashed inside the WAL commit path.
//
// Since rmp #3137 a relationship's properties are the cells of its adjacency
// slot, so every one of these commits rebuilds the same adjacency entry and
// claims the same source node (condition C5). The oracle is
// checkConcurrent's, for this workload: every acknowledged transaction is
// present whole after recovery, every present transaction is whole, and
// recovery invents no property.

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/crashinject"
)

// The hub workload the parent commissions (see the helper's
// runHubByHandleWriters, mirrored by hubTxnFacts).
const (
	hubWriters   = 8
	hubWarmup    = 4
	hubPerWriter = 100
	hubDegree    = 40 // past the handle-index threshold (32)
	hubUniverse  = hubWarmup + hubWriters*hubPerWriter
	// hubSyncLatencySeed installs the helper's seeded 1-5 ms fsync latency, which
	// opens the group-commit window a RAM drive closes.
	hubSyncLatencySeed = 3138
	// One fsync per group-commit leader; 20 lands inside the concurrent phase.
	hubSkipFsyncHits = 20
	// Two property frames plus the marker per transaction: 200 frames is past
	// the warm-up (12) and far from the end (about 2,400).
	hubSkipAppendHits = 200
)

const hubSrc int64 = 1

// hubTxnFacts returns the two properties transaction id writes: key "t<id>" on
// relationship id mod hubDegree and key "u<id>" on relationship
// (id+1) mod hubDegree, both with value id. Relationship j goes to node 1000+j.
func hubTxnFacts(id int64) (dstT, dstU int64, keyT, keyU string) {
	s := strconv.FormatInt(id, 10)
	return 1000 + id%hubDegree, 1000 + (id+1)%hubDegree, "t" + s, "u" + s
}

// hubHas reports whether the hub relationship to dst carries key = want.
func hubHas(g *lpg.Graph[int64, int64], dst int64, key string, want int64) bool {
	h := uint64(dst-1000) + 1
	v, ok := g.EdgePropertyByHandle(hubSrc, dst, h, key)
	if !ok {
		return false
	}
	got, _ := v.Int64()
	return got == want
}

// checkHub is the oracle: durability, atomicity, and nothing invented.
func checkHub(g *lpg.Graph[int64, int64], acked map[int64]bool) []string {
	var v []string
	var accounted int
	for id := int64(1); id <= hubUniverse; id++ {
		dT, dU, kT, kU := hubTxnFacts(id)
		n := 0
		if hubHas(g, dT, kT, id) {
			n++
		}
		if hubHas(g, dU, kU, id) {
			n++
		}
		accounted += n
		switch {
		case n == 1:
			v = append(v, fmt.Sprintf("ATOMICITY: transaction %d is PARTIAL after recovery (1 of 2 properties)", id))
		case n == 0 && acked[id]:
			v = append(v, fmt.Sprintf("DURABILITY: transaction %d was acknowledged but is absent after recovery", id))
		}
	}
	total := 0
	for j := int64(0); j < hubDegree; j++ {
		total += len(g.EdgePropertiesByHandle(hubSrc, 1000+j, uint64(j)+1))
	}
	if total != accounted {
		v = append(v, fmt.Sprintf("the hub carries %d properties, but only %d belong to a transaction in the universe", total, accounted))
	}
	if got := len(g.AppendEdgeHandles(hubSrc, 1000, nil)); got != 1 {
		v = append(v, fmt.Sprintf("hub relationship 0 has %d slots, want 1", got))
	}
	return v
}

// hubOpts builds the child environment for one hub run.
func hubOpts(skipHits int) crashinject.Opts {
	return crashinject.Opts{
		Env: []string{
			"GOGRAPH_CRASH_WORKLOAD=hub-byhandle",
			"GOGRAPH_CRASH_WRITERS=" + strconv.Itoa(hubWriters),
			"GOGRAPH_CRASH_WARMUP=" + strconv.Itoa(hubWarmup),
			"GOGRAPH_CRASH_PERWRITER=" + strconv.Itoa(hubPerWriter),
			"GOGRAPH_CRASH_HUBDEG=" + strconv.Itoa(hubDegree),
			"GOGRAPH_CRASH_SYNCLAT=" + strconv.Itoa(hubSyncLatencySeed),
			"GOGRAPH_CRASH_AFTER=" + strconv.Itoa(skipHits),
		},
		Timeout: 120 * time.Second,
	}
}

// runHubCrash runs one crashed hub scenario and returns the recovered graph
// and the acknowledged set.
func runHubCrash(t *testing.T, scenario string, skipHits int) (*lpg.Graph[int64, int64], map[int64]bool) {
	t.Helper()
	out, err := crashinject.Run(t, scenario, hubOpts(skipHits))
	if err != nil {
		t.Fatalf("crashinject.Run(%s): %v", scenario, err)
	}
	if out.TimedOut || !out.Killed {
		t.Fatalf("child not SIGKILL'd at %s (timed out %v, exit %d)\nstderr: %s", scenario, out.TimedOut, out.ExitCode, out.Stderr)
	}
	acked := parseAcks(t, out.Stdout)
	if len(acked) < hubWarmup {
		t.Fatalf("%s: only %d acknowledged commits before the crash, want at least %d", scenario, len(acked), hubWarmup)
	}
	t.Logf("%s: child SIGKILL'd after %d acknowledged commits", scenario, len(acked))
	return recoverGraph(t, out.Dir), acked
}

// TestCrashRecovery_HubByHandleWriters crashes the child inside a group
// commit's fsync and inside a frame run, while eight writers commit by-handle
// property writes on one hub, and holds recovery to the oracle.
func TestCrashRecovery_HubByHandleWriters(t *testing.T) {
	for _, c := range []struct {
		scenario string
		skip     int
	}{
		{"wal.sync.pre-datasync", hubSkipFsyncHits},
		{"wal.appendrun.frame-emitted", hubSkipAppendHits},
	} {
		t.Run(c.scenario, func(t *testing.T) {
			g, acked := runHubCrash(t, c.scenario, c.skip)
			if v := checkHub(g, acked); len(v) > 0 {
				t.Errorf("%s: recovery violated the ACID contract:\n%s", c.scenario, strings.Join(v, "\n"))
			}
		})
	}
}

// TestCrashRecovery_HubByHandleWriters_NoCrashCompletesWholly is the negative
// control: with a countdown the workload cannot reach, every transaction is
// acknowledged and recovered whole.
func TestCrashRecovery_HubByHandleWriters_NoCrashCompletesWholly(t *testing.T) {
	out, err := crashinject.Run(t, "wal.appendrun.frame-emitted", hubOpts(hubUniverse*3+100))
	if err != nil {
		t.Fatal(err)
	}
	if out.Killed || out.TimedOut || out.ExitCode != 0 {
		t.Fatalf("uncrashed run: killed %v timed out %v exit %d\nstderr: %s", out.Killed, out.TimedOut, out.ExitCode, out.Stderr)
	}
	acked := parseAcks(t, out.Stdout)
	if len(acked) != hubUniverse {
		t.Fatalf("acknowledged %d transactions, want %d", len(acked), hubUniverse)
	}
	if v := checkHub(recoverGraph(t, out.Dir), acked); len(v) > 0 {
		t.Errorf("uncrashed run did not recover wholly:\n%s", strings.Join(v, "\n"))
	}
}

// TestHubOracle_ReportsViolations validates the instrument on hand-built
// graphs: a partial transaction, an acknowledged absent one, and an invented
// property are each reported, and a whole graph reports nothing.
func TestHubOracle_ReportsViolations(t *testing.T) {
	build := func(ids ...int64) *lpg.Graph[int64, int64] {
		g := lpg.New[int64, int64](adjlist.Config{})
		for j := int64(0); j < hubDegree; j++ {
			if err := g.AdjList().AddEdgeH(hubSrc, 1000+j, 1, uint64(j)+1); err != nil {
				t.Fatal(err)
			}
		}
		for _, id := range ids {
			dT, dU, kT, kU := hubTxnFacts(id)
			_ = g.SetEdgePropertyByHandle(hubSrc, dT, uint64(dT-1000)+1, kT, lpg.Int64Value(id))
			_ = g.SetEdgePropertyByHandle(hubSrc, dU, uint64(dU-1000)+1, kU, lpg.Int64Value(id))
		}
		return g
	}
	if v := checkHub(build(1, 2), map[int64]bool{1: true, 2: true}); len(v) != 0 {
		t.Fatalf("whole graph reported %v", v)
	}
	if v := checkHub(build(1), map[int64]bool{1: true, 2: true}); len(v) != 1 || !strings.Contains(v[0], "DURABILITY") {
		t.Fatalf("acknowledged absent transaction: %v", v)
	}
	g := build(1)
	dT, _, kT, _ := hubTxnFacts(2)
	_ = g.SetEdgePropertyByHandle(hubSrc, dT, uint64(dT-1000)+1, kT, lpg.Int64Value(2))
	if v := checkHub(g, map[int64]bool{1: true}); len(v) != 1 || !strings.Contains(v[0], "ATOMICITY") {
		t.Fatalf("partial transaction: %v", v)
	}
	g = build(1)
	_ = g.SetEdgePropertyByHandle(hubSrc, 1005, 6, "ghost", lpg.Int64Value(9))
	if v := checkHub(g, map[int64]bool{1: true}); len(v) != 1 || !strings.Contains(v[0], "carries") {
		t.Fatalf("invented property: %v", v)
	}
}
