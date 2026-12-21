package graph_test

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// distinctKeys returns n distinct biased int64 keys.
func distinctKeys(r *rand.Rand, n int) []int64 {
	seen := make(map[int64]struct{}, n)
	keys := make([]int64, 0, n)
	for len(keys) < n {
		v := randgen.Int64(r, math.MinInt64, math.MaxInt64)
		if _, dup := seen[v]; !dup {
			seen[v] = struct{}{}
			keys = append(keys, v)
		}
	}
	return keys
}

// TestMapperShardOf requires MapperShardOf to be deterministic: the same id
// always maps to the same shard below MapperShards, and one key lands in the
// same shard in two mappers that intern keys in different orders.
func TestMapperShardOf(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	if graph.MapperShardCount() != graph.MapperShards {
		t.Fatalf("MapperShardCount() = %d, MapperShards = %d", graph.MapperShardCount(), graph.MapperShards)
	}
	keys := distinctKeys(r, testfw.AtLeast(r, 300))
	m1, m2 := graph.NewMapper[int64](), graph.NewMapper[int64]()
	for _, k := range keys {
		m1.Intern(k)
	}
	perm := r.Perm(len(keys))
	for _, i := range perm {
		m2.Intern(keys[i])
	}
	for _, k := range keys {
		id1, _ := m1.Lookup(k)
		id2, _ := m2.Lookup(k)
		s := graph.MapperShardOf(id1)
		switch {
		case s >= graph.MapperShards:
			t.Fatalf("MapperShardOf(%d) = %d, want below %d", id1, s, graph.MapperShards)
		case graph.MapperShardOf(id1) != s:
			t.Fatalf("MapperShardOf(%d) changed between calls", id1)
		case graph.MapperShardOf(id2) != s:
			t.Fatalf("key %d: shard %d in one mapper, %d in another", k, s, graph.MapperShardOf(id2))
		}
	}
}

// coverer is the read surface of graph.MapperWatermark.
type coverer interface {
	Covers(id graph.NodeID) bool
	Next() [graph.MapperShards]uint64
}

// checkWatermark requires w to cover every id of before, none of after, and
// its marks not to fall below prev's.
func checkWatermark(w coverer, prev *[graph.MapperShards]uint64, before, after []graph.NodeID) error {
	next := w.Next()
	for s := range next {
		if next[s] < prev[s] {
			return fmt.Errorf("shard %d mark fell from %d to %d", s, prev[s], next[s])
		}
	}
	for _, id := range before {
		if !w.Covers(id) {
			return fmt.Errorf("id %d interned before the watermark is not covered", id)
		}
	}
	for _, id := range after {
		if w.Covers(id) {
			return fmt.Errorf("id %d interned after the watermark is covered", id)
		}
	}
	return nil
}

// TestMapperWatermark interns keys in rounds, taking a watermark after each,
// and requires every watermark to be monotone with the previous one and to
// cover exactly the ids interned before it, Unplace included.
func TestMapperWatermark(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	m := graph.NewMapper[int64]()
	keys := distinctKeys(r, testfw.AtLeast(r, 200))
	var marks []*graph.MapperWatermark
	var rounds [][]graph.NodeID // ids first interned in each round
	next := 0
	for next < len(keys) {
		var ids []graph.NodeID
		for range testfw.IntBetween(r, 1, 40) {
			if next < len(keys) && (next == 0 || r.IntN(4) > 0) {
				id, created := m.InternNew(keys[next])
				if !created {
					t.Fatalf("InternNew(%d) of a new key reported created=false", keys[next])
				}
				ids = append(ids, id)
				next++
			} else {
				m.Intern(keys[r.IntN(next)]) // a known key, or a released one taking a fresh id
			}
		}
		if r.IntN(5) == 0 && next > 0 { // a release leaves a hole; the mark stays
			k := keys[r.IntN(next)]
			if id, ok := m.Lookup(k); ok {
				m.Unplace(k, id)
			}
		}
		rounds = append(rounds, ids)
		marks = append(marks, m.Watermark())
	}
	for i, w := range marks {
		var before, after []graph.NodeID
		for j, ids := range rounds {
			if j <= i {
				before = append(before, ids...)
			} else {
				after = append(after, ids...)
			}
		}
		var prev [graph.MapperShards]uint64
		if i > 0 {
			prev = marks[i-1].Next()
		}
		if err := checkWatermark(w, &prev, before, after); err != nil {
			t.Fatalf("watermark %d of %d: %v", i, len(marks), err)
		}
	}
}

// chunkReserver is an IDReserver that records, per shard, the reservations
// it publishes: each call grants need plus chunk.
type chunkReserver struct {
	m     *graph.Mapper[int64]
	chunk uint64
	calls atomic.Int64
	limit [graph.MapperShards]atomic.Uint64
}

// ReserveIDs implements graph.IDReserver.
func (c *chunkReserver) ReserveIDs(shard int, need uint64) {
	c.calls.Add(1)
	l := need + c.chunk
	for {
		cur := c.limit[shard].Load()
		if cur >= l || c.limit[shard].CompareAndSwap(cur, l) {
			break
		}
	}
	c.m.PublishReservation(shard, l)
}

// internRec is one InternNew result.
type internRec struct {
	key     int64
	id      graph.NodeID
	created bool
}

// checkInterned requires the InternNew results of all goroutines to give one
// id per key, distinct ids to distinct keys, exactly one created=true per
// key, and resolve(id) == key.
func checkInterned(results [][]internRec, resolve func(graph.NodeID) (int64, bool)) error {
	idOf := map[int64]graph.NodeID{}
	keyOf := map[graph.NodeID]int64{}
	created := map[int64]int{}
	for g, rs := range results {
		for _, rec := range rs {
			if id, ok := idOf[rec.key]; ok && id != rec.id {
				return fmt.Errorf("goroutine %d: key %d interned as %d and as %d", g, rec.key, id, rec.id)
			}
			if k, ok := keyOf[rec.id]; ok && k != rec.key {
				return fmt.Errorf("goroutine %d: id %d handed out twice, to keys %d and %d", g, rec.id, k, rec.key)
			}
			idOf[rec.key], keyOf[rec.id] = rec.id, rec.key
			if rec.created {
				created[rec.key]++
			}
		}
	}
	for k, id := range idOf {
		if created[k] != 1 {
			return fmt.Errorf("key %d: %d InternNew calls reported created=true, want 1", k, created[k])
		}
		if got, ok := resolve(id); !ok || got != k {
			return fmt.Errorf("Resolve(%d) = %d, %v, want %d", id, got, ok, k)
		}
	}
	return nil
}

// TestMapperIDReserverConcurrent interns a shared key pool from the published
// concurrency levels (eight goroutines in the short layer) with an IDReserver
// installed, and requires no id to be handed out twice, one id per key,
// one creation per key, and every shard's high-water mark within the
// reservation the reserver published.
func TestMapperIDReserverConcurrent(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, level := range stress.Levels(env) {
		m := graph.NewMapper[int64]()
		res := &chunkReserver{m: m, chunk: uint64(testfw.IntBetween(r, 0, 8))}
		m.SetIDReserver(res)
		pool := distinctKeys(r, testfw.IntBetween(r, 64, 1024))
		results := make([][]internRec, level)
		stress.Run(t, env, stress.Config{
			Workers: []stress.Worker{func(_ context.Context, g *stress.Goroutine) error {
				recs := make([]internRec, 0, g.Ops)
				for range g.Ops {
					if g.Stopped() {
						break
					}
					k := pool[g.Rand.IntN(len(pool))]
					id, created := m.InternNew(k)
					recs = append(recs, internRec{k, id, created})
				}
				results[g.Index] = recs
				return nil
			}},
			Ops:    testfw.AtLeast(r, 4000),
			Levels: []int{level},
		})
		if err := checkInterned(results, m.Resolve); err != nil {
			t.Fatalf("level %d: %v", level, err)
		}
		marks := m.Watermark().Next()
		for s, mark := range marks {
			if lim := m.ReservedLimit(s); mark > 0 && lim != math.MaxUint64 && mark > lim {
				t.Fatalf("level %d: shard %d issued ids up to %d beyond its reserved limit %d", level, s, mark, lim)
			}
		}
		if res.calls.Load() == 0 {
			t.Fatalf("level %d: the IDReserver was never called", level)
		}
	}
}

// TestMapperDetectors feeds the Mapper checks deliberately broken results and
// watermarks and requires each to report the defect with the expected message.
func TestMapperDetectors(t *testing.T) {
	testfw.Begin(t)
	cases := []struct {
		name   string
		detect func(r *rand.Rand) error
		want   string
	}{
		{"mapper-id-handed-out-twice", func(r *rand.Rand) error {
			return checkInterned([][]internRec{{{1, 7, true}}, {{2, 7, true}}}, func(graph.NodeID) (int64, bool) { return 0, false })
		}, "id 7 handed out twice"},
		{"mapper-two-creations", func(r *rand.Rand) error {
			return checkInterned([][]internRec{{{1, 7, true}}, {{1, 7, true}}}, func(graph.NodeID) (int64, bool) { return 1, true })
		}, "2 InternNew calls reported created=true"},
		{"watermark-covers-later-id", func(r *rand.Rand) error {
			return checkWatermark(coversAll{}, &[graph.MapperShards]uint64{}, nil, []graph.NodeID{9})
		}, "interned after the watermark is covered"},
		{"watermark-mark-falls", func(r *rand.Rand) error {
			var prev [graph.MapperShards]uint64
			prev[3] = 1
			return checkWatermark(coversAll{}, &prev, nil, nil)
		}, "shard 3 mark fell"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			err := tc.detect(env.Rand())
			if err == nil {
				t.Fatal("the check accepted the broken input")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("report %q lacks %q", err, tc.want)
			}
		})
	}
}

// coversAll is a watermark that covers every id and records no mark.
type coversAll struct{}

func (coversAll) Covers(graph.NodeID) bool         { return true }
func (coversAll) Next() [graph.MapperShards]uint64 { return [graph.MapperShards]uint64{} }
