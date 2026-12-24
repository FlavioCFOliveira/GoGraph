package datasets

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/portalbase"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// extractTask is the name of the in-package perf task that projects the
// opened Portal BASE store into arcs.
const extractTask = "DatasetsExtract"

// loadPortalBase loads a Portal BASE row through the family's exported perf
// API, the only exported path to its ingestion: a script runs
// PortalBaseFetch (scale tiny: the seeded synthetic sample; scale large: the
// pinned snapshot in portalbase.DefaultCache, already verified on disk by
// ensure), PortalBaseIngest through store/bulk, PortalBaseOpen, then
// extractTask, which projects the opened store with storecsr.Build. data.dir
// is a directory of env.TempDir(), removed by env at test end. Node i is
// store node i+1 (store ids start at 1), and IDs keeps the store ids.
func loadPortalBase(ctx context.Context, env *testfw.Env, d *Dataset) (*ArcSet, error) {
	dataDir := env.TempDir()
	if strings.ContainsAny(dataDir, "\n#") {
		return nil, fmt.Errorf("temporary directory %q cannot be written as a script property", dataDir)
	}
	keys := portalbase.NewKeys()
	reg := perf.NewRegistry()
	out := &extracted{keys: keys}
	if err := errors.Join(fixture.Register(reg), portalbase.RegisterWith(reg, keys), reg.Register(out.taskType())); err != nil {
		return nil, err
	}
	text := fmt.Sprintf("seed = %d\nscale = %s\n%s = %s\n%s = %s\nfsync.latency = false\n---\n"+
		"PortalBaseFetch\nPortalBaseIngest(path: %q)\nPortalBaseOpen\n%s\n",
		syntheticSeed, d.gen, fixture.PropDataDir, dataDir, portalbase.PropCache, portalbase.DefaultCache, portalbase.PathBulk, extractTask)
	s, err := script.Parse("datasets-"+d.Name, strings.NewReader(text))
	if err != nil {
		return nil, err
	}
	plan, err := perf.Bind(s, reg)
	if err != nil {
		return nil, err
	}
	var e perf.Engine
	if err := e.Run(ctx, plan, discard{}); err != nil {
		return nil, err
	}
	if out.arcs == nil {
		return nil, fmt.Errorf("%s did not run", extractTask)
	}
	return out.arcs, nil
}

// discard is a perf.Sink that keeps nothing.
type discard struct{}

func (discard) Emit(perf.Record) error { return nil }
func (discard) ClearStats() error      { return nil }

// extracted is extractTask's type and its result. The engine runs the task
// on its main worker and returns from Run after it, so arcs is read only
// after the run.
type extracted struct {
	keys portalbase.Keys
	arcs *ArcSet
}

func (x *extracted) taskType() *perf.TaskType {
	return &perf.TaskType{
		Name: extractTask, Unit: "arc", Serial: true, Fixture: true,
		Packages: []string{"graph/csr/storecsr"},
		New:      func(perf.Params) (perf.Task, error) { return x, nil },
	}
}

// Setup implements perf.Task.
func (x *extracted) Setup(context.Context, *perf.RunContext) error { return nil }

// Teardown implements perf.Task.
func (x *extracted) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }

// Do implements perf.Task: it projects the opened store at one read
// snapshot into arcs.
func (x *extracted) Do(ctx context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
	st, err := x.keys.StoreOf(rc)
	if err != nil {
		return perf.Result{}, err
	}
	g := st.Graph()
	if g == nil {
		return perf.Result{}, errors.New("datasets: Portal BASE store is not open")
	}
	pg, ok := g.Backend().(*paged.Graph[string, float64])
	if !ok {
		return perf.Result{}, fmt.Errorf("datasets: Portal BASE backend %T is not the paged engine", g.Backend())
	}
	snap := g.BeginRead()
	defer g.EndRead(snap)
	v, ok := pg.PagedView(snap).(*paged.ReadView[string, float64])
	if !ok {
		return perf.Result{}, fmt.Errorf("datasets: Portal BASE read view %T", pg.PagedView(snap))
	}
	src := storecsr.Source[float64]{Kernel: pg.Kernel(), Snapshot: v.PagedSnapshot(),
		Revoked: func() bool { return pg.CheckSnapshot(snap) != nil }}
	if wc := pg.WeightCodec(); wc != nil {
		src.Decode = func(enc []byte) (float64, error) {
			w, _, err := wc.Decode(enc)
			return w, err
		}
	}
	budget, err := memtrack.NewBudget(0, 0)
	if err != nil {
		return perf.Result{}, err
	}
	acct, err := budget.Account("datasets-portalbase")
	if err != nil {
		return perf.Result{}, err
	}
	c, err := storecsr.Build(ctx, src, storecsr.Filter{}, acct)
	if err != nil {
		return perf.Result{}, err
	}
	defer c.Release()
	vertices, edges, weights := c.VerticesSlice(), c.EdgesSlice(), c.WeightsSlice()
	n := max(len(vertices)-2, 0) // vertices spans store ids 0..max; id 0 is reserved
	a := &ArcSet{N: n, Directed: true, Weighted: true, IDs: make([]int64, n),
		Src: make([]graph.NodeID, 0, len(edges)), Dst: make([]graph.NodeID, 0, len(edges)), W: make([]float64, 0, len(edges))}
	for i := range a.IDs {
		a.IDs[i] = int64(i) + 1
	}
	for s := 0; s+1 < len(vertices); s++ {
		for k := vertices[s]; k < vertices[s+1]; k++ {
			if s == 0 || edges[k] == 0 {
				return perf.Result{}, fmt.Errorf("datasets: Portal BASE relationship on reserved node id 0")
			}
			w := 1.0
			if weights != nil {
				w = weights[k]
			}
			a.Src, a.Dst, a.W = append(a.Src, nodeID(s-1)), append(a.Dst, edges[k]-1), append(a.W, w)
		}
	}
	x.arcs = a
	return perf.Result{Count: int64(a.Len())}, nil
}
