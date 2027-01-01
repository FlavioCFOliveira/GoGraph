// Package tier2 is the benchmark task family of GoGraph's out-of-core (Tier 2)
// path: the bulk loader (store/bulk) writing a csrfile, the memory-mapped
// csrfile reader (store/csrfile), and the external-memory algorithms over it
// (search/extern). Scripts live under bench/perf/scripts/tier2.
//
// Responsibility: measure load, open, scan and the external BFS and PageRank,
// and verify each against its in-memory counterpart (Lucene §11 #19):
//
//   - the csrfile's arc multiset, read back through the mapping and resolved
//     to node keys, equals the edge feed's;
//   - ExternBFS depths equal search.BFS on the loader's in-memory CSR;
//   - ExternPageRank is within 10 × the tolerance (L1) of centrality.PageRank
//     with the same options.
//
// The file lives under <data.dir>/proc/<pid>/tier2; the run header records the
// data directory's mount (annotation "tier2/medium"). A run on the RAM drive
// supports no production I/O conclusion (CLAUDE.md, Tests and validation).
// DiskBytes records the csrfile's size as its count, unit "byte".
//
// Concurrency: task instances are per worker (perf.Task). The family state
// (*Tier) is shared: the reader is safe for concurrent reads (Reader.Read
// holds its read lock), every other field is written only by the serial
// BulkLoad and CSRFileOpen executions that precede the readers.
package tier2

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/report"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/graphcore/csrfix"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
	"github.com/FlavioCFOliveira/GoGraph/search/extern"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/csrfile"
)

// Tier is the family state: the csrfile, the loader's in-memory CSR (the
// reference of the readers), the reader when CSRFileOpen(keep: true) opened
// it, and the feed's reference arc digest.
//
// Concurrency: see the package documentation.
type Tier struct {
	dir, path string
	edges     []bulk.Edge
	mapper    *graph.Mapper[string]
	ref       uint64
	mem       *csr.CSR[int64]
	live      []graph.NodeID

	degree int // arcs per node of the feed

	mu     sync.Mutex
	reader *csrfile.Reader
}

// Close closes the reader, when one is open.
func (t *Tier) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.reader == nil {
		return nil
	}
	err := t.reader.Close()
	t.reader = nil
	return err
}

// Erase deletes the family's directory under data.dir; ResetSystem(erase:
// true) calls it after Close.
func (t *Tier) Erase() error { return os.RemoveAll(t.dir) }

func (t *Tier) open() (*csrfile.Reader, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.reader == nil {
		return nil, errors.New("tier2: no csrfile is open; run CSRFileOpen(keep: true) first")
	}
	return t.reader, nil
}

// arcHash is one arc's contribution to the key-based multiset digest.
func arcHash(s, d string, w int64) uint64 {
	return csrfix.Mix(csrfix.Fold(csrfix.Fold(csrfix.HashString(s), csrfix.HashString(d)), uint64(w))) //nolint:gosec // G115: bit pattern
}

// newTier draws the edge feed (R-MAT over the engine scale, degree arcs per
// node) and computes its reference digest and the NodeIDs the loader's
// graph.Mapper assigns (first seen, per shard, source before target).
func newTier(dir string, seed uint64, nodes, degree int) (*Tier, error) {
	scale := 0
	for 1<<scale < nodes {
		scale++
	}
	arcs, err := csrfix.RMATArcs(seed, scale, int64(1<<scale)*int64(degree))
	if err != nil {
		return nil, err
	}
	t := &Tier{degree: degree, dir: dir, path: filepath.Join(dir, "graph.csr"), edges: make([]bulk.Edge, len(arcs)), mapper: graph.NewMapper[string]()}
	for i, e := range arcs {
		s, d := strconv.FormatUint(e.Src, 10), strconv.FormatUint(e.Dst, 10)
		w := int64(1 + csrfix.Mix(seed^uint64(i))%100)
		t.edges[i] = bulk.Edge{Src: s, Dst: d, Weight: w}
		t.ref += arcHash(s, d, w)
		t.mapper.Intern(s)
		t.mapper.Intern(d)
	}
	return t, nil
}

// fileDigest reads the csrfile through its mapping and returns its key-based
// arc-multiset digest.
func (t *Tier) fileDigest(r *csrfile.Reader) (uint64, error) {
	var h uint64
	err := r.Read(func(verts []uint64, edges []graph.NodeID, weights []byte) error {
		ws := csrfile.Reinterpret[int64](weights, len(edges))
		for u := range len(verts) - 1 {
			if verts[u] == verts[u+1] {
				continue
			}
			sk, ok := t.mapper.Resolve(graph.NodeID(u))
			if !ok {
				return fmt.Errorf("NodeID %d has arcs but no feed key", u)
			}
			for k := verts[u]; k < verts[u+1]; k++ {
				dk, ok := t.mapper.Resolve(edges[k])
				if !ok {
					return fmt.Errorf("NodeID %d is a target but has no feed key", edges[k])
				}
				h += arcHash(sk, dk, ws[k])
			}
		}
		return nil
	})
	return h, err
}

// rawDigest is an order-dependent digest of CSR arrays.
// rawSum is CSRFileScan's measured consumer of the mapped arrays: one add per
// element, the least work that still reads every vertex offset and edge.
func rawSum(verts []uint64, edges []graph.NodeID) uint64 {
	var s uint64
	for _, v := range verts {
		s += v
	}
	for _, e := range edges {
		s += uint64(e)
	}
	return s
}

func rawDigest(verts []uint64, edges []graph.NodeID) uint64 {
	h := csrfix.Fold(0, uint64(len(verts)))
	for _, v := range verts {
		h = csrfix.Fold(h, v)
	}
	for _, e := range edges {
		h = csrfix.Fold(h, uint64(e))
	}
	return h
}

// Register declares the tier2 property tier2.iters and task
// types: Tier2Sources, BulkLoad, DiskBytes, CSRFileOpen, CSRFileScan,
// ExternBFS and ExternPageRank.
func Register(reg *perf.Registry) error {
	f := csrfix.NewFamily("tier2", "Tier2")
	key := perf.NewStateKey[*Tier]("tier2.tier")
	get := func(rc *perf.RunContext) (*Tier, error) {
		t, ok := key.Get(rc)
		if !ok || t.mem == nil {
			return nil, errors.New("tier2: no csrfile is loaded; run BulkLoad first")
		}
		return t, nil
	}
	return errors.Join(
		f.Register(reg, ""),
		reg.Register(bulkLoadTask(key)),
		reg.Register(&perf.TaskType{
			Name: "DiskBytes", Unit: "byte",
			New: func(perf.Params) (perf.Task, error) {
				var t *Tier
				return &csrfix.Task{
					SetupFn: func(_ context.Context, rc *perf.RunContext) (err error) { t, err = get(rc); return err },
					DoFn: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
						fi, err := os.Stat(t.path)
						if err != nil {
							return perf.Result{}, err
						}
						return perf.Result{Count: fi.Size()}, nil
					},
					// The size is annotated and digested after the clock stops.
					VerifyFn: func(_ context.Context, rc *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
						return csrfix.Mix(uint64(res.Count)), rc.Annotate("tier2/disk-bytes", res.Count) //nolint:gosec // G115: size >= 0
					},
				}, nil
			},
		}),
		reg.Register(openTask(get)),
		reg.Register(scanTask(get)),
		reg.Register(externBFSTask(f, get)),
		reg.Register(externPageRankTask(get)),
	)
}

func bulkLoadTask(key perf.StateKey[*Tier]) *perf.TaskType {
	return &perf.TaskType{
		Name: "BulkLoad", Unit: "edge", Packages: []string{"store/bulk", "store/csrfile"},
		Params: []perf.ParamSpec{{Name: "degree", Kind: perf.KindInt, Default: "8", Doc: "edges per node"}},
		New: func(p perf.Params) (perf.Task, error) {
			degree, err := p.Int("degree")
			if err != nil {
				return nil, err
			}
			if degree < 1 {
				return nil, errors.New("tier2: BulkLoad needs degree >= 1")
			}
			var t *Tier
			var built *csr.CSR[int64]
			return &csrfix.Task{
				SetupFn: func(_ context.Context, rc *perf.RunContext) error {
					built = nil
					if s, ok := key.Get(rc); ok {
						if s.degree != int(degree) {
							return fmt.Errorf("%w: BulkLoad(degree: %d): this run has loaded its feed with degree %d; ResetSystem comes before another one",
								perf.ErrInvalidValue, degree, s.degree)
						}
						t = s
						return nil
					}
					dataDir, err := rc.PropStr(fixture.PropDataDir)
					if err != nil {
						return err
					}
					if dataDir == "" {
						return fixture.ErrNoDataDir
					}
					seed, err := rc.Seed()
					if err != nil {
						return err
					}
					scale, err := rc.PropStr(perf.PropScale)
					if err != nil {
						return err
					}
					nodes, err := csrfix.ScaleNodes(scale)
					if err != nil {
						return err
					}
					dir := filepath.Join(fixture.ProcDir(dataDir), "tier2")
					if err := os.MkdirAll(dir, 0o750); err != nil {
						return err
					}
					if t, err = newTier(dir, csrfix.Mix(seed^0x74696572), nodes, int(degree)); err != nil {
						return err
					}
					if err := key.Put(rc, t); err != nil {
						return err
					}
					return rc.Annotate("tier2/medium", map[string]any{
						"data_dir": report.StatMount(dataDir),
						"note":     "measured on the data.dir medium; a RAM-drive run supports no production I/O conclusion (CLAUDE.md)",
					})
				},
				DoFn: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
					l := bulk.New(bulk.Options{OutputPath: t.path, MaxRows: len(t.edges)})
					if err := l.AddBatch(t.edges); err != nil {
						return perf.Result{}, err
					}
					rows, c, err := l.Finalise()
					if err != nil {
						return perf.Result{}, err
					}
					built = c
					return perf.Result{Count: int64(rows)}, nil
				},
				VerifyFn: func(_ context.Context, _ *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
					return csrfix.Fold(uint64(res.Count), built.Size()), nil //nolint:gosec // G115: rows >= 0
				},
				TeardownFn: func(context.Context, *perf.RunContext, perf.Result) error {
					if built == nil {
						return nil
					}
					// Verification: the published file, read back through the
					// mapping, holds the feed's arc multiset.
					r, err := csrfile.Open(t.path)
					if err != nil {
						return err
					}
					h, err := t.fileDigest(r)
					if err = errors.Join(err, r.Close()); err != nil {
						return fmt.Errorf("%w: BulkLoad: %w", csrfix.ErrMismatch, err)
					}
					if h != t.ref {
						return fmt.Errorf("%w: BulkLoad: csrfile arc digest %#x, feed %#x", csrfix.ErrMismatch, h, t.ref)
					}
					t.mem, t.live = built, built.LiveNodes()
					return nil
				},
			}, nil
		},
	}
}

func openTask(get func(*perf.RunContext) (*Tier, error)) *perf.TaskType {
	return &perf.TaskType{
		Name: "CSRFileOpen", Unit: "open", Packages: []string{"store/csrfile"},
		Params: []perf.ParamSpec{{Name: "keep", Kind: perf.KindBool, Default: "false", Doc: "keep the reader open for the scan and extern tasks"}},
		New: func(p perf.Params) (perf.Task, error) {
			keep, err := p.Bool("keep")
			if err != nil {
				return nil, err
			}
			var t *Tier
			var r *csrfile.Reader
			return &csrfix.Task{
				SetupFn: func(_ context.Context, rc *perf.RunContext) (err error) { t, err = get(rc); return err },
				DoFn: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
					var err error
					if r, err = csrfile.Open(t.path); err != nil {
						return perf.Result{}, err
					}
					return perf.Result{Count: 1}, nil
				},
				VerifyFn: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
					h := r.Header()
					return csrfix.Fold(csrfix.Fold(0, h.NVertices), h.NEdges), nil
				},
				TeardownFn: func(context.Context, *perf.RunContext, perf.Result) error {
					if r == nil {
						return nil
					}
					defer func() { r = nil }()
					h := r.Header()
					if h.NEdges != t.mem.Size() || h.NVertices != uint64(len(t.mem.VerticesSlice())) {
						return errors.Join(fmt.Errorf("%w: CSRFileOpen: header %d vertices %d edges, loader %d and %d",
							csrfix.ErrMismatch, h.NVertices, h.NEdges, len(t.mem.VerticesSlice()), t.mem.Size()), r.Close())
					}
					if !keep {
						return r.Close()
					}
					t.mu.Lock()
					old := t.reader
					t.reader = r
					t.mu.Unlock()
					if old != nil {
						return old.Close()
					}
					return nil
				},
			}, nil
		},
	}
}

func scanTask(get func(*perf.RunContext) (*Tier, error)) *perf.TaskType {
	return &perf.TaskType{
		Name: "CSRFileScan", Unit: "edge", Packages: []string{"store/csrfile"},
		New: func(perf.Params) (perf.Task, error) {
			var t *Tier
			var r *csrfile.Reader
			return &csrfix.Task{
				SetupFn: func(_ context.Context, rc *perf.RunContext) (err error) {
					if t, err = get(rc); err == nil {
						r, err = t.open()
					}
					return err
				},
				// Do reads every mapped element once (rawSum); Verify reads the
				// immutable mapping again and digests it, after the clock stops.
				DoFn: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
					var res perf.Result
					err := r.Read(func(verts []uint64, edges []graph.NodeID, _ []byte) error {
						res = perf.Result{Count: int64(len(edges)), Digest: rawSum(verts, edges)}
						return nil
					})
					return res, err
				},
				VerifyFn: func(_ context.Context, _ *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
					if want := rawSum(t.mem.VerticesSlice(), t.mem.EdgesSlice()); res.Count > 0 && res.Digest != want {
						return 0, fmt.Errorf("%w: CSRFileScan: sum %#x, loader CSR %#x", csrfix.ErrMismatch, res.Digest, want)
					}
					var d uint64
					err := r.Read(func(verts []uint64, edges []graph.NodeID, _ []byte) error {
						d = rawDigest(verts, edges)
						return nil
					})
					return d, err
				},
				TeardownFn: func(_ context.Context, _ *perf.RunContext, res perf.Result) error {
					if want := rawDigest(t.mem.VerticesSlice(), t.mem.EdgesSlice()); res.Count > 0 && res.Digest != want {
						return fmt.Errorf("%w: CSRFileScan: digest %#x, loader CSR %#x", csrfix.ErrMismatch, res.Digest, want)
					}
					return nil
				},
			}, nil
		},
	}
}

func depthDigest(src graph.NodeID, depth []int32) uint64 { return csrfix.DepthDigest(src, depth) }

// reachDigest folds a traversal's source and the count of nodes it visited:
// the recorded digest of a kernel whose visitor only counts.
func reachDigest(src graph.NodeID, n int64) uint64 {
	return csrfix.Fold(csrfix.Fold(0, uint64(src)), uint64(n)) //nolint:gosec // G115: n >= 0
}

func externBFSTask(f *csrfix.Family, get func(*perf.RunContext) (*Tier, error)) *perf.TaskType {
	return &perf.TaskType{
		Name: "ExternBFS", Unit: "node", Packages: []string{"search/extern", "store/csrfile"},
		New: func(perf.Params) (perf.Task, error) {
			var t *Tier
			var r *csrfile.Reader
			var depth []int32
			var src graph.NodeID
			ok, serial := false, false
			// The measured visitor only counts the nodes it is given; the
			// count is checked against search.BFS in Teardown, and the depth
			// of every node, which a re-run of the same kernel records, only in
			// a serial block, where the re-run loads no concurrent worker.
			var count int64
			visit := func(graph.NodeID, int) bool {
				count++
				return true
			}
			return &csrfix.Task{
				// SetupWorkerFn draws the execution's source before the clock
				// starts.
				SetupWorkerFn: func(_ context.Context, rc *perf.RunContext, w perf.Worker) (err error) {
					ok, serial, count = false, w.Width <= 1, 0
					if t, err = get(rc); err != nil {
						return err
					}
					if r, err = t.open(); err != nil {
						return err
					}
					s, found := f.Sources.Get(rc)
					if !found {
						return errors.New("tier2: no source feed is open; run Tier2Sources first")
					}
					g, err := s.Stream("ExternBFS")
					if err != nil {
						return err
					}
					item, err := g.Next(w.Index)
					if err != nil {
						return err
					}
					src = t.live[uint64(item[0])%uint64(len(t.live))] //nolint:gosec // G115: items >= 0
					return nil
				},
				DoFn: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
					err := extern.BFSCtx(ctx, r, src, visit)
					return perf.Result{Count: count}, err
				},
				// The engine calls VerifyFn only after Do succeeded (the task
				// type declares no expected error).
				VerifyFn: func(_ context.Context, _ *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
					ok = true
					return reachDigest(src, res.Count), nil
				},
				TeardownFn: func(ctx context.Context, _ *perf.RunContext, res perf.Result) error {
					if !ok {
						return nil
					}
					n := len(t.mem.VerticesSlice()) - 1
					ref := make([]int32, n)
					for i := range ref {
						ref[i] = -1
					}
					var reached int64
					if err := search.BFSCtx(ctx, t.mem, src, func(v graph.NodeID, d int) bool {
						ref[v] = int32(d) //nolint:gosec // G115: depth < n
						reached++
						return true
					}); err != nil {
						return err
					}
					if want := reachDigest(src, reached); res.Digest != want {
						return fmt.Errorf("%w: ExternBFS from %d: digest %#x (%d nodes), search.BFS %#x (%d nodes)", csrfix.ErrMismatch, src, res.Digest, res.Count, want, reached)
					}
					if !serial {
						return nil
					}
					if len(depth) != n {
						depth = make([]int32, n)
					}
					for i := range depth {
						depth[i] = -1
					}
					if err := extern.BFSCtx(ctx, r, src, func(v graph.NodeID, d int) bool {
						depth[v] = int32(d) //nolint:gosec // G115: depth < n
						return true
					}); err != nil {
						return err
					}
					if got, want := depthDigest(src, depth), depthDigest(src, ref); got != want {
						return fmt.Errorf("%w: ExternBFS from %d: depth digest %#x, search.BFS %#x", csrfix.ErrMismatch, src, got, want)
					}
					return nil
				},
			}, nil
		},
	}
}

func externPageRankTask(get func(*perf.RunContext) (*Tier, error)) *perf.TaskType {
	return &perf.TaskType{
		Name: "ExternPageRank", Unit: "node", Packages: []string{"search/extern", "store/csrfile"},
		Params: []perf.ParamSpec{{Name: "tolerance", Kind: perf.KindFloat, Default: "1e-6", Doc: "convergence tolerance (L1)"}},
		New: func(p perf.Params) (perf.Task, error) {
			tol, err := p.Float("tolerance")
			if err != nil {
				return nil, err
			}
			var t *Tier
			var r *csrfile.Reader
			var ranks []float64
			var it int
			opts := extern.DefaultPageRankOptions() // built once: Do calls the kernel alone
			opts.Tolerance = tol
			return &csrfix.Task{
				SetupFn: func(_ context.Context, rc *perf.RunContext) (err error) {
					ranks = nil
					if t, err = get(rc); err == nil {
						r, err = t.open()
					}
					return err
				},
				DoFn: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
					var err error
					ranks, it, err = extern.PageRankCtx(ctx, r, opts)
					return perf.Result{Count: int64(len(t.live))}, err
				},
				VerifyFn: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
					h := csrfix.Fold(0, uint64(it)) //nolint:gosec // G115: it >= 0
					for _, x := range ranks {
						h = csrfix.Fold(h, math.Float64bits(x))
					}
					return h, nil
				},
				TeardownFn: func(ctx context.Context, _ *perf.RunContext, _ perf.Result) error {
					if ranks == nil {
						return nil
					}
					eo := extern.DefaultPageRankOptions()
					opts := centrality.DefaultPageRankOptions()
					opts.Damping, opts.MaxIterations, opts.Tolerance = eo.Damping, eo.MaxIterations, tol
					ref, _, err := centrality.PageRankCtx(ctx, t.mem, opts)
					if err != nil {
						return err
					}
					var d float64
					for i := range max(len(ref), len(ranks)) {
						var x, y float64
						if i < len(ranks) {
							x = ranks[i]
						}
						if i < len(ref) {
							y = ref[i]
						}
						d += math.Abs(x - y)
					}
					if d > 10*tol {
						return fmt.Errorf("%w: ExternPageRank: L1 distance to centrality.PageRank %.3g > 10 × tolerance %.3g", csrfix.ErrMismatch, d, tol)
					}
					return nil
				},
			}, nil
		},
	}
}
