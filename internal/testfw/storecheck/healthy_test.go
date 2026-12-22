package storecheck

// Zero false positives: stores a correct engine produces pass every level —
// a fresh store, random workloads with deletes, label changes, rollbacks and
// schema changes, bulk builds, the corruption fixture, and stores recovered
// after a host or process crash — on the simulated disk and on the operating
// system.
//
// Layer: short (workload sizes and seed counts are the smallest that cover
// both backends; the soak layer multiplies them through testfw.AtLeast).

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// workloadSeeds is the number of workload seeds per backend (task 3644: 20).
const workloadSeeds = 20

// TestFreshStore: a store created and closed with no write passes level 3.
func TestFreshStore(t *testing.T) {
	env := testfw.Begin(t)
	for _, b := range backends(t, env) {
		t.Run(b.name, func(t *testing.T) {
			o := openStore(t, env, b)
			closeStore(t, o)
			requireOK(t, check(t, b.input(), LevelCrossRef))
		})
	}
}

// TestHealthyWorkloads: stores after random workloads and a clean close pass
// level 3, on both backends.
func TestHealthyWorkloads(t *testing.T) {
	for _, kind := range []string{"sim", "os"} {
		for seed := range workloadSeeds {
			t.Run(fmt.Sprintf("%s/%02d", kind, seed), func(t *testing.T) {
				env := testfw.Begin(t)
				b := simBackend(t, env)
				if kind == "os" {
					b = osBackend(t, env)
				}
				o := openStore(t, env, b)
				applyWorkload(t, o, workload(env.Rand(), testfw.AtLeast(env.Rand(), 40)))
				closeStore(t, o)
				rep := check(t, b.input(), LevelCrossRef)
				requireOK(t, rep)
				if rep.Stats.Pages == 0 || rep.Stats.Frames == 0 {
					t.Fatalf("vacuous check: %+v", rep.Stats)
				}
			})
		}
	}
}

// TestHealthyRichStore: the corruption fixture — dense node, property index,
// UNIQUE constraint, chained and packed values, statistics — passes level 3
// on the operating system (the corpus checks it on the simulated disk).
func TestHealthyRichStore(t *testing.T) {
	env := testfw.Begin(t)
	f := buildFixture(t, env, osBackend(t, env))
	rep := check(t, f.b.input(), LevelCrossRef)
	requireOK(t, rep)
	if rep.Stats.LiveNodes < fixtureKeyed || rep.Stats.LiveRels < fixtureHub {
		t.Fatalf("vacuous check: %+v", rep.Stats)
	}
}

// TestHealthyBulkBuild: stores built by the bulk builder pass level 3, on
// both backends, with and without the D18 weight copy.
func TestHealthyBulkBuild(t *testing.T) {
	env := testfw.Begin(t)
	for _, b := range backends(t, env) {
		t.Run(b.name, func(t *testing.T) {
			env := testfw.Begin(t)
			nodes, rels := bulkInput(env)
			opts := bulk.BuildOptions{
				Weight:         pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: 8, Copy: env.Rand().IntN(2) == 0},
				MemoryBytes:    2 * bulk.MinBuildPageCacheBytes,
				PageCacheBytes: bulk.MinBuildPageCacheBytes,
				FS:             b.fs, WALFS: b.wal,
			}
			in := &bulk.Input{
				Nodes: func(yield func(*bulk.Node, error) bool) {
					for i := range nodes {
						if !yield(&nodes[i], nil) {
							return
						}
					}
				},
				Rels: func(yield func(*bulk.Rel, error) bool) {
					for i := range rels {
						if !yield(&rels[i], nil) {
							return
						}
					}
				},
			}
			if _, err := bulk.Build(t.Context(), b.dir, in, opts); err != nil {
				t.Fatalf("bulk build: %v", err)
			}
			rep := check(t, b.input(), LevelCrossRef)
			requireOK(t, rep)
			if rep.Stats.LiveNodes != uint64(len(nodes)) || rep.Stats.LiveRels != uint64(len(rels)) {
				t.Fatalf("checked %d nodes and %d relationships, built %d and %d", rep.Stats.LiveNodes, rep.Stats.LiveRels, len(nodes), len(rels))
			}
		})
	}
}

// bulkInput draws a bulk-build input: labelled, keyed nodes with integer and
// sometimes long string properties; a hub above the dense threshold;
// relationships between random endpoints, self-loops and parallels.
func bulkInput(env *testfw.Env) ([]bulk.Node, []bulk.Rel) {
	r := env.Rand()
	n := testfw.IntBetween(r, 300, 600)
	nodes := make([]bulk.Node, n)
	for i := range nodes {
		nd := bulk.Node{Labels: []string{"A"}, Props: []bulk.Property{{Key: "i", Value: lpg.Int64Value(int64(i))}}}
		if r.IntN(3) == 0 {
			nd.Labels = append(nd.Labels, "B")
		}
		if r.IntN(2) == 0 {
			nd.Key = []byte(fmt.Sprintf("k%d", i))
		}
		if r.IntN(10) == 0 {
			nd.Props = append(nd.Props, bulk.Property{Key: "s", Value: lpg.StringValue(strings.Repeat("s", testfw.IntBetween(r, 100, 5000)))})
		}
		nodes[i] = nd
	}
	weight := func() []byte { return []byte{byte(r.IntN(256)), 0, 0, 0, 0, 0, 0, 0} }
	rels := make([]bulk.Rel, 0, 3*n)
	for i := range 300 { // node 1 is a dense hub
		rels = append(rels, bulk.Rel{Type: "R", Src: 1, Dst: 2 + uint64(i%(n-1)), Weight: weight()})
	}
	for range testfw.IntBetween(r, n, 2*n) {
		src := 1 + r.Uint64N(uint64(n))
		dst := 1 + r.Uint64N(uint64(n))
		if r.IntN(20) == 0 {
			dst = src
		}
		rel := bulk.Rel{Type: "S", Src: src, Dst: dst, Weight: weight()}
		if r.IntN(4) == 0 {
			rel.Props = []bulk.Property{{Key: "p", Value: lpg.Int64Value(r.Int64())}}
		}
		rels = append(rels, rel)
		if r.IntN(10) == 0 {
			rels = append(rels, rel) // a parallel relationship
		}
	}
	return nodes, rels
}

// frequentCheckpoints runs a store's background checkpoints every 10 ms, so
// that checkpoints fall between a workload's commits and the crash that
// follows them (rmp #3736).
func frequentCheckpoints(o *paged.Options) { o.CheckpointInterval = 10 * time.Millisecond }

// sameStreams returns a tune that records the undo stream count drawn for a
// store and one that reopens it with that count. A recovery open with fewer
// streams than a loser's stream is refused (rmp #3740), so the crash-recover
// tests keep the count across the reopen until that is fixed.
func sameStreams() (record, reuse func(*paged.Options)) {
	var n int
	return func(o *paged.Options) { n = o.Streams }, func(o *paged.Options) { o.Streams = n }
}

// staleTokenBit is the detail of a token-index bit that no version of its
// entity justifies.
const staleTokenBit = "but no version of the entity carries the token"

// dropStaleTokenBits removes from rep, and logs, the findings of a set
// token-index bit no version justifies: a known engine defect (rmp #3739:
// purge keeps a removed label's bit because an uncommitted version that
// re-added the label justifies it, and that version's rollback leaves the
// bit, which it never set). GOGRAPH_TEST_AWAITSFIX=1 keeps them.
func dropStaleTokenBits(t *testing.T, env *testfw.Env, rep *Report) *Report {
	t.Helper()
	if env.Config().AwaitsFix {
		return rep
	}
	kept := rep.Findings[:0]
	for _, f := range rep.Findings {
		if f.Kind == KindTokenIndex && strings.Contains(f.Detail, staleTokenBit) {
			t.Logf("ignored, awaits fix rmp #3739: %s", f)
			continue
		}
		kept = append(kept, f)
	}
	rep.Findings = kept
	return rep
}

// TestHealthyRecovered: a store that crashed mid-workload (host crash or
// process kill on the simulated disk) with background checkpoints taken
// during the workload, then was recovered by an open and closed, passes
// level 3.
func TestHealthyRecovered(t *testing.T) {
	for i, mode := range []string{"host", "process", "host", "process", "host", "process"} {
		t.Run(fmt.Sprintf("%s/%d", mode, i), func(t *testing.T) {
			env := testfw.Begin(t)
			b := simBackend(t, env)
			record, reuse := sameStreams()
			o := openStore(t, env, b, frequentCheckpoints, record)
			w := workload(env.Rand(), testfw.AtLeast(env.Rand(), 60))
			applyWorkload(t, o, w[:testfw.IntBetween(env.Rand(), 1, len(w))])
			crash(b, mode)
			closeCrashed(t, o)
			b.refresh()
			o = openStore(t, env, b, reuse)
			closeStore(t, o)
			requireOK(t, dropStaleTokenBits(t, env, check(t, b.input(), LevelCrossRef)))
		})
	}
}

// crash crashes b's simulated disk: a host crash (unsynced bytes lost) or a
// process kill (every written byte kept).
func crash(b *backend, mode string) {
	if mode == "host" {
		b.disk.CrashHost()
		return
	}
	b.disk.CrashProcess()
}
