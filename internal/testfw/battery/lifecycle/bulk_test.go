package lifecycle_test

// Bulk creation against incremental creation (sprint 384 task 3663): one
// random graph (randgen.Graph) is built by store/bulk.Build and by
// transactions; both stores must equal the same reference model and pass
// storecheck level 3, BuildStats must count the input, and the Loader fed the
// relationships as a stream must build the same adjacency.
//
// Layer: short (3 rows); soak (24 rows).

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// incrementalBatch is the number of creations per transaction of the
// incremental build.
const incrementalBatch = 64

// bulkRows returns the row count of the active layer.
func bulkRows() int {
	if testfw.Layer() >= testfw.Soak {
		return 24
	}
	return 3
}

// drawGraph draws the graph of one row.
func drawGraph(env *testfw.Env) *randgen.GraphData {
	r := env.Rand()
	return randgen.Graph(r, randgen.GraphSpec{
		Nodes: testfw.IntBetween(r, 20, 400), AvgDegree: 0.5 + 3*r.Float64(),
		SelfLoopProb: 0.05, ParallelProb: 0.1, HubSkew: 0.2, DuplicateValueProb: 0.2, MaxValueBytes: 300,
	})
}

// TestBulkVersusIncremental runs the rows of the layer.
func TestBulkVersusIncremental(t *testing.T) {
	testfw.Begin(t)
	sem := make(chan struct{}, maxParallel)
	for row := range bulkRows() {
		t.Run(fmt.Sprintf("row=%d", row), func(t *testing.T) {
			env := testfw.Begin(t)
			env.Parallel()
			sem <- struct{}{}
			t.Cleanup(func() { <-sem }) // after the store's epilogue
			ctx := ctxFor(t)
			gd := drawGraph(env)
			env.AddNote(fmt.Sprintf("bulk{nodes=%d rels=%d}", len(gd.Nodes), len(gd.Rels)))
			bulkSide(ctx, t, env, gd)
			incrementalSide(ctx, t, env, gd)
			loaderSide(ctx, t, gd)
		})
	}
}

// bulkModel returns the model of gd as Build stored it in g: relationship j has
// id j+1, in stream order, and the nodes have the ids that Build chose, which
// their keys give.
func bulkModel(ctx context.Context, t testing.TB, gd *randgen.GraphData, g *paged.Graph[string, int64]) (*model.Graph[string, int64], uint64) {
	t.Helper()
	ids := make([]uint64, len(gd.Nodes))
	rtx, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = rtx.Rollback(ctx) }() // it read only
	for i, n := range gd.Nodes {
		id, ok, err := rtx.NodeID(ctx, n.Key)
		if err != nil || !ok {
			t.Fatalf("node %d, key %q, is not in the built store: %v", i, n.Key, err)
		}
		ids[i] = id
	}
	m := model.New[string, int64]()
	tx := m.Begin()
	for i, n := range gd.Nodes {
		if _, _, err := tx.CreateKeyedNode(ids[i], n.Key, n.Labels, n.Props); err != nil {
			t.Fatalf("model node %d: %v", i, err)
		}
	}
	for j, r := range gd.Rels {
		if err := tx.CreateRel(uint64(j+1), ids[r.Src], ids[r.Dst], r.Type, r.Weight, r.Props); err != nil {
			t.Fatalf("model relationship %d: %v", j, err)
		}
	}
	return m, tx.Commit()
}

// bulkInput returns the Build input of gd.
func bulkInput(t testing.TB, gd *randgen.GraphData) *bulk.Input {
	t.Helper()
	kc, wc := txn.NewStringCodec(), txn.NewInt64WeightCodec()
	props := func(ps []paged.Property) []bulk.Property {
		out := make([]bulk.Property, len(ps))
		for i, p := range ps {
			out[i] = bulk.Property{Key: p.Key, Value: p.Value}
		}
		return out
	}
	nodes := make([]bulk.Node, len(gd.Nodes))
	for i, n := range gd.Nodes {
		key, err := kc.Encode(nil, n.Key)
		if err != nil {
			t.Fatalf("encode key %q: %v", n.Key, err)
		}
		nodes[i] = bulk.Node{Key: key, Labels: n.Labels, Props: props(n.Props)}
	}
	rels := make([]bulk.Rel, len(gd.Rels))
	for j, r := range gd.Rels {
		w, err := wc.Encode(nil, r.Weight)
		if err != nil {
			t.Fatalf("encode weight %d: %v", r.Weight, err)
		}
		rels[j] = bulk.Rel{Type: r.Type, Weight: w, Props: props(r.Props), Src: uint64(r.Src + 1), Dst: uint64(r.Dst + 1)}
	}
	return &bulk.Input{
		Nodes: func(yield func(*bulk.Node, error) bool) {
			for i := range nodes {
				if !yield(&nodes[i], nil) {
					return
				}
			}
		},
		Rels: func(yield func(*bulk.Rel, error) bool) {
			for j := range rels {
				if !yield(&rels[j], nil) {
					return
				}
			}
		},
	}
}

// buildOptions returns the Build options of a store on d whose weights are
// the int64 codec's, with the weight copy of the store open's default.
func buildOptions(t testing.TB, d *simdisk.Disk) bulk.BuildOptions {
	t.Helper()
	we, err := record.DetectWeightEncoding[int64](txn.NewInt64WeightCodec(), record.WeightCopyDefault)
	if err != nil {
		t.Fatalf("weight encoding: %v", err)
	}
	return bulk.BuildOptions{
		Codecs: pagefile.CodecNames{Key: "gograph/string-u32", Weight: "gograph/varint"},
		Weight: we, MemoryBytes: 2 * bulk.MinBuildPageCacheBytes, PageCacheBytes: bulk.MinBuildPageCacheBytes,
		FS: d.PageFS(), WALFS: d.WALFS(),
	}
}

// openSim opens the store in dir on d.
func openSim(ctx context.Context, d *simdisk.Disk, dir string) (*store.Opened[string, int64], error) {
	return store.OpenPagedCtx(ctx, dir, storeOpts(), &paged.Options{FS: d.PageFS(), WALFS: d.WALFS()})
}

// distinct returns the number of distinct values f yields over gd.
func distinct(gd *randgen.GraphData) (labels, relTypes, propKeys int) {
	l, rt, pk := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, n := range gd.Nodes {
		for _, x := range n.Labels {
			l[x] = true
		}
		for _, p := range n.Props {
			pk[p.Key] = true
		}
	}
	for _, r := range gd.Rels {
		rt[r.Type] = true
		for _, p := range r.Props {
			pk[p.Key] = true
		}
	}
	return len(l), len(rt), len(pk)
}

// bulkSide builds gd with Build on a simulated disk and checks the store and
// the build statistics.
func bulkSide(ctx context.Context, t *testing.T, env *testfw.Env, gd *randgen.GraphData) {
	t.Helper()
	d := simdisk.NewDisk(env.Rand().Uint64(), 0)
	dir := simDir(t, env, d)
	st, err := bulk.Build(ctx, dir, bulkInput(t, gd), buildOptions(t, d))
	if err != nil {
		t.Fatalf("bulk.Build: %v", err)
	}
	labels, relTypes, propKeys := distinct(gd)
	if st.Nodes != uint64(len(gd.Nodes)) || st.Rels != uint64(len(gd.Rels)) ||
		st.Labels != labels || st.RelTypes != relTypes || st.PropKeys != propKeys {
		t.Fatalf("BuildStats{Nodes %d Rels %d Labels %d RelTypes %d PropKeys %d}, want {%d %d %d %d %d}",
			st.Nodes, st.Rels, st.Labels, st.RelTypes, st.PropKeys, len(gd.Nodes), len(gd.Rels), labels, relTypes, propKeys)
	}
	if st.NodeHighWater < st.Nodes || st.RelHighWater < st.Rels {
		t.Fatalf("BuildStats high-waters node %d rel %d below the records written (%d, %d)", st.NodeHighWater, st.RelHighWater, st.Nodes, st.Rels)
	}
	o, err := openSim(ctx, d, dir)
	if err != nil {
		t.Fatalf("open the built store: %v", err)
	}
	m, v := bulkModel(ctx, t, gd, o.Paged())
	requireModel(ctx, t, "bulk-built store", m, v, o.Paged())
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatalf("close the built store: %v", err)
	}
	requireClean(ctx, t, "bulk-built store", simInput(d, dir))
}

// incrementalSide builds gd by transactions of incrementalBatch creations
// through a storetest store and checks it against a model of the ids the
// engine assigned; the storetest epilogue runs storecheck level 3.
func incrementalSide(ctx context.Context, t *testing.T, env *testfw.Env, gd *randgen.GraphData) {
	t.Helper()
	s := storetest.Open[string, int64](t, env)
	g := s.Graph()
	m := model.New[string, int64]()
	ids := make([]uint64, len(gd.Nodes))
	var v uint64
	for lo := 0; lo < len(gd.Nodes)+len(gd.Rels); lo += incrementalBatch {
		hi := min(lo+incrementalBatch, len(gd.Nodes)+len(gd.Rels))
		mt := m.Begin()
		err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
			mt.Rollback()
			mt = m.Begin()
			for k := lo; k < hi; k++ {
				if k < len(gd.Nodes) {
					n := gd.Nodes[k]
					id, _, err := tx.CreateKeyedNode(ctx, n.Key, n.Labels, n.Props)
					if err != nil {
						return err
					}
					ids[k] = id
					if _, _, err := mt.CreateKeyedNode(id, n.Key, n.Labels, n.Props); err != nil {
						return fmt.Errorf("model node %d: %w", k, err)
					}
					continue
				}
				r := gd.Rels[k-len(gd.Nodes)]
				id, err := tx.CreateRel(ctx, ids[r.Src], ids[r.Dst], r.Type, r.Weight, r.Props)
				if err != nil {
					return err
				}
				if err := mt.CreateRel(id, ids[r.Src], ids[r.Dst], r.Type, r.Weight, r.Props); err != nil {
					return fmt.Errorf("model relationship %d: %w", k-len(gd.Nodes), err)
				}
			}
			return nil
		})
		if err != nil {
			mt.Rollback()
			t.Fatalf("incremental batch [%d, %d): %v", lo, hi, err)
		}
		v = mt.Commit()
	}
	requireModel(ctx, t, "incrementally built store", m, v, g)
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close the incremental store: %v", err)
	}
}

// loaderSide streams gd's relationships into a bulk.Loader through Drain and
// requires the CSR to hold the same relationships as Build stored: the same
// count, weights and out-degrees.
func loaderSide(ctx context.Context, t *testing.T, gd *randgen.GraphData) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan bulk.Edge)
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		defer close(ch)
		for _, r := range gd.Rels {
			select {
			case ch <- bulk.Edge{Src: gd.Nodes[r.Src].Key, Dst: gd.Nodes[r.Dst].Key, Weight: r.Weight}:
			case <-ctx.Done():
				return
			}
		}
	}()
	l := bulk.New(bulk.Options{})
	n, err := l.Drain(ctx, ch)
	cancel()
	<-sent
	if err != nil || n != len(gd.Rels) {
		t.Fatalf("Loader.Drain = %d, %v; want %d edges", n, err, len(gd.Rels))
	}
	_, c, err := l.Finalise()
	if err != nil {
		t.Fatalf("Loader.Finalise: %v", err)
	}
	if c.Size() != uint64(len(gd.Rels)) {
		t.Fatalf("Loader CSR holds %d edges, Build stored %d relationships", c.Size(), len(gd.Rels))
	}
	want := make([]int64, len(gd.Rels))
	deg := map[int]int{}
	for j, r := range gd.Rels {
		want[j] = r.Weight
		deg[r.Src]++
	}
	got := slices.Clone(c.WeightsSlice())
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("Loader CSR weights differ from the relationships' weights")
	}
	wantDeg := make([]int, 0, len(deg))
	var gotDeg []int
	for _, k := range deg {
		wantDeg = append(wantDeg, k)
	}
	v := c.VerticesSlice()
	for i := 0; i+1 < len(v); i++ {
		if d := int(v[i+1] - v[i]); d > 0 {
			gotDeg = append(gotDeg, d)
		}
	}
	slices.Sort(wantDeg)
	slices.Sort(gotDeg)
	if !slices.Equal(gotDeg, wantDeg) {
		t.Fatalf("Loader CSR out-degrees %v differ from the relationships' %v", gotDeg, wantDeg)
	}
}
