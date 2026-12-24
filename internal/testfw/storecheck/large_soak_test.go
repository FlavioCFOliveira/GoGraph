package storecheck

// Runtime of the checker on a large store (tasks 3643 and 3644): a bulk
// build of 100 000 nodes and 500 000 relationships on the operating system
// (the RAM drive through TMPDIR), checked at level 2 and level 3; the
// durations are logged for the task records.
//
// Layer: soak (testlayers.RequireSoak).

import (
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Large-store sizes of the task acceptance criteria.
const (
	largeNodes = 100_000
	largeRels  = 500_000
)

// TestLargeStoreRuntime measures level 2 and level 3 on the large store.
func TestLargeStoreRuntime(t *testing.T) {
	testlayers.RequireSoak(t)
	env := testfw.Begin(t)
	b := osBackend(t, env)
	r := env.Rand()
	in := &bulk.Input{
		Nodes: func(yield func(*bulk.Node, error) bool) {
			var nd bulk.Node
			for i := range largeNodes {
				nd = bulk.Node{Labels: []string{"A"}, Props: []bulk.Property{{Key: "i", Value: lpg.Int64Value(int64(i))}}}
				if i%3 == 0 {
					nd.Labels = append(nd.Labels, "B")
				}
				if !yield(&nd, nil) {
					return
				}
			}
		},
		Rels: func(yield func(*bulk.Rel, error) bool) {
			var rel bulk.Rel
			for i := range largeRels {
				typ := "R"
				if i%2 == 0 {
					typ = "S"
				}
				rel = bulk.Rel{Type: typ, Src: 1 + r.Uint64N(largeNodes), Dst: 1 + r.Uint64N(largeNodes)}
				if !yield(&rel, nil) {
					return
				}
			}
		},
	}
	start := time.Now()
	if _, err := bulk.Build(t.Context(), b.dir, in, bulk.BuildOptions{UnnamedCodecs: true, Weight: pagefile.WeightEncoding{Kind: pagefile.WeightNone}, FS: b.fs, WALFS: b.wal}); err != nil {
		t.Fatalf("bulk build: %v", err)
	}
	t.Logf("bulk build of %d nodes and %d relationships: %v", largeNodes, largeRels, time.Since(start))
	for _, level := range []Level{LevelStructure, LevelCrossRef} {
		start := time.Now()
		rep := check(t, b.input(), level)
		d := time.Since(start)
		requireOK(t, rep)
		t.Logf("level %d (%s): %v; %+v", level, level, d, rep.Stats)
	}
}
