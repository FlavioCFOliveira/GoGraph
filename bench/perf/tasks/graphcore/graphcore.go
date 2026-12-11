// Package graphcore is the benchmark task family of the structures every
// other GoGraph component stands on: the sharded adjacency list
// (graph/adjlist), the CSR builders (graph/csr), the generation publisher
// (graph/generation) and union-find (ds). Scripts live under
// bench/perf/scripts/graphcore.
//
// Responsibility: measure those structures and verify each result against a
// naive reference built from the same input feed; algorithms over a CSR
// belong to the paths, structure and analytics families.
//
// Verification (Lucene §11 #19): concurrent AddEdge calls assign NodeIDs in
// scheduling order, so every digest here is taken over node keys
// (graph.Mapper.Resolve) and summed per arc, order-independently: the same
// script does identical work whatever the width or the schedule.
//
// Concurrency: task instances are per worker (perf.Task). The family state
// (*Core) is shared through the RunContext: its AdjList and Publisher are safe
// for concurrent use by their own contracts, its reference data are immutable
// after CoreEdges, and the edge feed is read on distinct workers only.
package graphcore

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/feed"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/graphcore/csrfix"
	"github.com/FlavioCFOliveira/GoGraph/ds"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/generation"
)

// Core is the family state CoreEdges opens: the edge feed, the adjacency list
// the workers load, and the reference digests of the feed's arcs.
//
// Concurrency: see the package documentation.
type Core struct {
	feed  *feed.Gen[feed.Edge]
	arcs  []feed.Edge
	nodes int
	adj   *adjlist.AdjList[uint64, float64]
	// keys lists every node key that occurs in an arc, ascending.
	keys []uint64
	// ref is the arc-multiset digest, refSym that of the symmetric
	// projection, refDeg that of the out-degree multiset, comps the number of
	// weakly connected components among the keys.
	ref, refSym, refDeg uint64
	comps               int

	gen *genState
}

// Close implements io.Closer: it closes the publisher, when one is open.
func (c *Core) Close() error {
	if c.gen != nil {
		c.gen.pub.Close()
	}
	return c.feed.Close()
}

// Rewind implements perf.Input.
func (c *Core) Rewind() error { return c.feed.Rewind() }

// weight is the deterministic weight of the arc s→d.
func weight(s, d uint64) float64 { return float64(1 + csrfix.Mix(s<<32^d)%100) }

// arcHash is one arc's contribution to a multiset digest.
func arcHash(s, d uint64, w float64) uint64 {
	return csrfix.Mix(csrfix.Fold(csrfix.Fold(csrfix.Fold(0, s), d), math.Float64bits(w)))
}

// degHash is one node's contribution to the out-degree multiset digest.
func degHash(key uint64, deg int) uint64 {
	return csrfix.Mix(csrfix.Fold(key, uint64(deg))) //nolint:gosec // G115: deg >= 0
}

func newCore(seed uint64, nodes, degree, width int) (*Core, error) {
	scale := 0
	for 1<<scale < nodes {
		scale++
	}
	count := int64(1<<scale) * int64(degree)
	arcs, err := csrfix.RMATArcs(seed, scale, count)
	if err != nil {
		return nil, err
	}
	f, err := feed.NewEdges(seed, scale, count)
	if err != nil {
		return nil, err
	}
	if err := f.Bind(width); err != nil {
		return nil, err
	}
	c := &Core{feed: f, arcs: arcs, nodes: 1 << scale, adj: adjlist.New[uint64, float64](adjlist.Config{})}
	deg := make(map[uint64]int)
	seen := make(map[uint64]bool)
	for _, e := range arcs {
		w := weight(e.Src, e.Dst)
		c.ref += arcHash(e.Src, e.Dst, w)
		c.refSym += arcHash(e.Src, e.Dst, w)
		if e.Src != e.Dst {
			c.refSym += arcHash(e.Dst, e.Src, w)
		}
		deg[e.Src]++
		seen[e.Src], seen[e.Dst] = true, true
	}
	for k := range uint64(c.nodes) { //nolint:gosec // G115: nodes > 0
		if seen[k] {
			c.keys = append(c.keys, k)
		}
		if deg[k] > 0 {
			c.refDeg += degHash(k, deg[k])
		}
	}
	src := make([]graph.NodeID, len(arcs))
	dst := make([]graph.NodeID, len(arcs))
	for i, e := range arcs {
		src[i], dst[i] = graph.NodeID(e.Src), graph.NodeID(e.Dst)
	}
	ref := csrfix.NewAdj(c.nodes, src, dst, make([]float64, len(arcs)), true)
	mark := make([]bool, c.nodes)
	for _, k := range c.keys {
		mark[k] = true
	}
	_, c.comps = ref.Components(mark)
	return c, nil
}

// csrDigest returns the key-based arc-multiset digest and the out-degree
// digest of a CSR built from adj.
func csrDigest(c *csr.CSR[float64], m *graph.Mapper[uint64]) (arcs, degs uint64, err error) {
	verts, edges, ws := c.VerticesSlice(), c.EdgesSlice(), c.WeightsSlice()
	for u := range len(verts) - 1 {
		lo, hi := verts[u], verts[u+1]
		if lo == hi {
			continue
		}
		sk, ok := m.Resolve(graph.NodeID(u))
		if !ok {
			return 0, 0, fmt.Errorf("NodeID %d has arcs but no key", u)
		}
		degs += degHash(sk, int(hi-lo)) //nolint:gosec // G115: run length fits int
		for k := lo; k < hi; k++ {
			dk, ok := m.Resolve(edges[k])
			if !ok {
				return 0, 0, fmt.Errorf("NodeID %d is a target but has no key", edges[k])
			}
			var w float64
			if ws != nil {
				w = ws[k]
			}
			arcs += arcHash(sk, dk, w)
		}
	}
	return arcs, degs, nil
}

// Register declares the graphcore property and task types: CoreEdges,
// AdjAddEdges, AdjNeighbours, CSRBuild, CSRBuildSymmetric, UnionFind,
// GenerationOpen, GenerationPublish and GenerationAcquire.
func Register(reg *perf.Registry) error {
	key := perf.NewStateKey[*Core]("graphcore.core")
	get := func(rc *perf.RunContext) (*Core, error) {
		c, ok := key.Get(rc)
		if !ok {
			return nil, errors.New("graphcore: no core state is open; run CoreEdges first")
		}
		return c, nil
	}
	pkgs := func(p ...string) []string { return append([]string{"graph"}, p...) }
	return errors.Join(
		reg.Register(&perf.TaskType{
			Name: "CoreEdges", Unit: "arc", Fixture: true, Packages: pkgs("bench/perf/feed", "graph/adjlist"),
			Params: []perf.ParamSpec{
				{Name: "degree", Kind: perf.KindInt, Default: "8", Doc: "arcs per node"},
				{Name: "width", Kind: perf.KindInt, Default: "0", Doc: "width of the parallel block that loads (0: the workers property)"},
			},
			New: func(p perf.Params) (perf.Task, error) {
				degree, err1 := p.Int("degree")
				width, err2 := p.Int("width")
				if err := errors.Join(err1, err2); err != nil {
					return nil, err
				}
				if degree < 1 || width < 0 {
					return nil, errors.New("graphcore: CoreEdges needs degree >= 1 and width >= 0")
				}
				var c *Core
				return &csrfix.Task{
					DoFn: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
						c = nil
						seed, err := rc.Seed()
						if err != nil {
							return perf.Result{}, err
						}
						scale, err := rc.PropStr(perf.PropScale)
						if err != nil {
							return perf.Result{}, err
						}
						nodes, err := csrfix.ScaleNodes(scale)
						if err != nil {
							return perf.Result{}, err
						}
						wd := width
						if wd == 0 {
							if wd, err = rc.PropInt(perf.PropWorkers); err != nil {
								return perf.Result{}, err
							}
						}
						built, err := newCore(csrfix.Mix(seed^0x636f7265), nodes, int(degree), int(wd))
						if err != nil {
							return perf.Result{}, err
						}
						if err := key.Put(rc, built); err != nil {
							return perf.Result{}, err
						}
						rc.RegisterInput(built)
						c = built
						return perf.Result{Count: int64(len(c.arcs)), Digest: c.ref}, nil
					},
					// The fixture is annotated after the clock stops.
					VerifyFn: func(_ context.Context, rc *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
						if c == nil {
							return res.Digest, nil
						}
						return res.Digest, rc.Annotate("graphcore/adjlist", map[string]any{
							"shards": graph.MapperShardCount(), "nodes": c.nodes, "arcs": len(c.arcs),
							"note": "adjlist shard count is fixed by graph.MapperShardCount; declared, not configurable",
						})
					},
				}, nil
			},
		}),
		reg.Register(&perf.TaskType{
			Name: "AdjAddEdges", Unit: "arc", Packages: pkgs("graph/adjlist"),
			Params: []perf.ParamSpec{{Name: "batch", Kind: perf.KindInt, Default: "64", Doc: "arcs drawn and added per execution"}},
			New: func(p perf.Params) (perf.Task, error) {
				batch, err := p.Int("batch")
				if err != nil {
					return nil, err
				}
				if batch < 1 {
					return nil, errors.New("graphcore: AdjAddEdges needs batch >= 1")
				}
				var c *Core
				arcs := make([]feed.Edge, 0, batch)
				weights := make([]float64, 0, batch)
				return &csrfix.Task{
					// SetupWorkerFn draws the execution's batch and its
					// weights before the clock starts; a partial batch at the
					// end of the feed is added, and the next execution reports
					// the exhaustion.
					SetupWorkerFn: func(_ context.Context, rc *perf.RunContext, w perf.Worker) (err error) {
						if c, err = get(rc); err != nil {
							return err
						}
						arcs, weights = arcs[:0], weights[:0]
						for range batch {
							e, err := c.feed.Next(w.Index)
							if errors.Is(err, perf.ErrExhausted) && len(arcs) > 0 {
								break
							}
							if err != nil {
								return err
							}
							arcs, weights = append(arcs, e), append(weights, weight(e.Src, e.Dst))
						}
						return nil
					},
					DoFn: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
						for i, e := range arcs {
							if err := c.adj.AddEdge(e.Src, e.Dst, weights[i]); err != nil {
								return perf.Result{}, err
							}
						}
						return perf.Result{Count: int64(len(arcs))}, nil
					},
					VerifyFn: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
						var d uint64
						for i, e := range arcs {
							d += arcHash(e.Src, e.Dst, weights[i])
						}
						return d, nil
					},
				}, nil
			},
		}),
		reg.Register(&perf.TaskType{
			Name: "AdjNeighbours", Unit: "arc", Packages: pkgs("graph/adjlist"),
			New: func(perf.Params) (perf.Task, error) {
				var c *Core
				var serial bool
				return &csrfix.Task{
					SetupWorkerFn: func(_ context.Context, rc *perf.RunContext, w perf.Worker) (err error) {
						serial = w.Width <= 1
						c, err = get(rc)
						return err
					},
					// Do iterates every node's neighbours and counts the arcs
					// it is given, nothing else. The arc count is checked in
					// Teardown; the arcs themselves, which a re-run hashes,
					// only in a serial block, where the re-run loads no
					// concurrent worker.
					DoFn: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
						var n int64
						for _, k := range c.keys {
							for range c.adj.Neighbours(k) {
								n++
							}
						}
						return perf.Result{Count: n}, nil
					},
					VerifyFn: func(_ context.Context, _ *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
						return csrfix.Mix(uint64(res.Count)), nil //nolint:gosec // G115: count >= 0
					},
					TeardownFn: func(_ context.Context, _ *perf.RunContext, res perf.Result) error {
						if err := check("AdjNeighbours", res, len(c.arcs), csrfix.Mix(uint64(len(c.arcs)))); err != nil {
							return err
						}
						if !serial {
							return nil
						}
						var arcs, degs uint64
						for _, k := range c.keys {
							d := 0
							for dst, w := range c.adj.Neighbours(k) {
								arcs += arcHash(k, dst, w)
								d++
							}
							if d > 0 {
								degs += degHash(k, d)
							}
						}
						if got, want := csrfix.Fold(arcs, degs), csrfix.Fold(c.ref, c.refDeg); got != want {
							return fmt.Errorf("%w: AdjNeighbours: arc digest %#x, reference %#x", csrfix.ErrMismatch, got, want)
						}
						return nil
					},
				}, nil
			},
		}),
		reg.Register(buildTask("CSRBuild", get, false)),
		reg.Register(buildTask("CSRBuildSymmetric", get, true)),
		reg.Register(&perf.TaskType{
			Name: "UnionFind", Unit: "arc", Packages: []string{"ds"},
			Params: []perf.ParamSpec{{Name: "impl", Kind: perf.KindString, Default: "slice", Doc: "slice (ds.UnionFindSlice) or map (ds.UnionFind)"}},
			New: func(p perf.Params) (perf.Task, error) {
				impl, err := p.Str("impl")
				if err != nil {
					return nil, err
				}
				if impl != "slice" && impl != "map" {
					return nil, fmt.Errorf("graphcore: UnionFind impl %q is neither slice nor map", impl)
				}
				var c *Core
				var comps int
				return &csrfix.Task{
					SetupFn: func(_ context.Context, rc *perf.RunContext) (err error) { c, err = get(rc); return err },
					DoFn: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
						comps = unionFind(impl, c)
						return perf.Result{Count: int64(len(c.arcs))}, nil
					},
					VerifyFn: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
						return csrfix.Mix(uint64(comps)), nil //nolint:gosec // G115: comps >= 0
					},
					TeardownFn: func(context.Context, *perf.RunContext, perf.Result) error {
						if comps != c.comps {
							return fmt.Errorf("%w: UnionFind(%s): %d components, reference %d", csrfix.ErrMismatch, impl, comps, c.comps)
						}
						return nil
					},
				}, nil
			},
		}),
		reg.Register(genOpenTask(get)),
		reg.Register(genPublishTask(get)),
		reg.Register(genAcquireTask(get)),
	)
}

// check compares a result with its reference count and digest.
func check(name string, res perf.Result, count int, digest uint64) error {
	if res.Count != int64(count) || res.Digest != digest {
		return fmt.Errorf("%w: %s: count %d digest %#x, reference count %d digest %#x (has every AdjAddEdges run first?)",
			csrfix.ErrMismatch, name, res.Count, res.Digest, count, digest)
	}
	return nil
}

func unionFind(impl string, c *Core) int {
	comps := len(c.keys)
	if impl == "slice" {
		u := ds.NewSlice(c.nodes)
		for _, e := range c.arcs {
			if u.Union(int(e.Src), int(e.Dst)) { //nolint:gosec // G115: keys < nodes
				comps--
			}
		}
		return comps
	}
	u := ds.New[uint64]()
	for _, e := range c.arcs {
		if u.Union(e.Src, e.Dst) {
			comps--
		}
	}
	return comps
}

func buildTask(name string, get func(*perf.RunContext) (*Core, error), symmetric bool) *perf.TaskType {
	tt := &perf.TaskType{Name: name, Unit: "arc", Packages: []string{"graph/adjlist", "graph/csr"}}
	if symmetric {
		tt.Params = []perf.ParamSpec{{Name: "onepass", Kind: perf.KindBool, Default: "true",
			Doc: "true: csr.BuildSymmetricFromAdjList; false: csr.BuildFromAdjList then CSR.BuildSymmetric"}}
	}
	tt.New = func(p perf.Params) (perf.Task, error) {
		onepass := false
		if symmetric {
			var err error
			if onepass, err = p.Bool("onepass"); err != nil {
				return nil, err
			}
		}
		var c *Core
		var built *csr.CSR[float64]
		return &csrfix.Task{
			SetupFn: func(_ context.Context, rc *perf.RunContext) (err error) { c, err = get(rc); return err },
			DoFn: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
				switch {
				case !symmetric:
					built = csr.BuildFromAdjList(c.adj)
				case onepass:
					built = csr.BuildSymmetricFromAdjList(c.adj)
				default:
					built = csr.BuildFromAdjList(c.adj).BuildSymmetric()
				}
				return perf.Result{Count: int64(built.Size())}, nil //nolint:gosec // G115: arc count fits int64
			},
			TeardownFn: func(context.Context, *perf.RunContext, perf.Result) error {
				defer func() { built = nil }()
				if built == nil {
					return nil
				}
				arcs, _, err := csrDigest(built, c.adj.Mapper())
				if err != nil {
					return fmt.Errorf("%w: %s: %w", csrfix.ErrMismatch, name, err)
				}
				want := c.ref
				if symmetric {
					want = c.refSym
				}
				if arcs != want {
					return fmt.Errorf("%w: %s: arc-multiset digest %#x, reference %#x", csrfix.ErrMismatch, name, arcs, want)
				}
				return nil
			},
		}, nil
	}
	return tt
}

// genState is the generation publisher and the handshake that lets readers
// start only once a background publisher is running.
type genState struct {
	pub  *generation.Publisher[float64]
	a, b *csr.CSR[float64]
	ref  uint64

	mu     sync.Mutex
	ready  chan struct{}
	opened bool
}

func (s *genState) enter() {
	s.mu.Lock()
	if !s.opened {
		close(s.ready)
		s.opened = true
	}
	s.mu.Unlock()
}

func (s *genState) leave() {
	s.mu.Lock()
	if s.opened {
		s.ready = make(chan struct{})
		s.opened = false
	}
	s.mu.Unlock()
}

func (s *genState) wait(ctx context.Context) error {
	s.mu.Lock()
	ch := s.ready
	s.mu.Unlock()
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// genDigest is what a reader of any published generation observes.
func genDigest(c *csr.CSR[float64]) uint64 {
	return csrfix.Fold(csrfix.Fold(0, c.Size()), c.Order())
}

func genOpenTask(get func(*perf.RunContext) (*Core, error)) *perf.TaskType {
	return &perf.TaskType{
		Name: "GenerationOpen", Unit: "csr", Fixture: true, Packages: []string{"graph/csr", "graph/generation"},
		New: func(perf.Params) (perf.Task, error) {
			var gen *genState
			return &csrfix.Task{
				DoFn: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
					c, err := get(rc)
					if err != nil {
						return perf.Result{}, err
					}
					if c.gen != nil {
						return perf.Result{}, errors.New("graphcore: GenerationOpen ran twice in one core state")
					}
					a, b := csr.BuildFromAdjList(c.adj), csr.BuildFromAdjList(c.adj)
					c.gen = &genState{pub: generation.New(a), a: a, b: b, ready: make(chan struct{})}
					gen = c.gen
					return perf.Result{Count: 2}, nil
				},
				// The reference digest is taken after the clock stops.
				VerifyFn: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
					gen.ref = genDigest(gen.a)
					return gen.ref, nil
				},
			}, nil
		},
	}
}

func genPublishTask(get func(*perf.RunContext) (*Core, error)) *perf.TaskType {
	return &perf.TaskType{
		Name: "GenerationPublish", Unit: "publish", Packages: []string{"graph/generation"},
		Params: []perf.ParamSpec{
			{Name: "count", Kind: perf.KindInt, Default: "0", Doc: "publications per execution (0: until stopped, as a background item)"},
			{Name: "interval", Kind: perf.KindDuration, Default: "100us", Doc: "pause between publications when count is 0"},
		},
		New: func(p perf.Params) (perf.Task, error) {
			count, err1 := p.Int("count")
			interval, err2 := p.Duration("interval")
			if err := errors.Join(err1, err2); err != nil {
				return nil, err
			}
			if count < 0 || interval <= 0 {
				return nil, errors.New("graphcore: GenerationPublish needs count >= 0 and interval > 0")
			}
			var s *genState
			return &csrfix.Task{
				SetupFn: func(_ context.Context, rc *perf.RunContext) error {
					c, err := get(rc)
					if err == nil && c.gen == nil {
						err = errors.New("graphcore: GenerationPublish before GenerationOpen")
					}
					if err == nil {
						s = c.gen
					}
					return err
				},
				DoFn: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
					var res perf.Result
					next := func() error {
						c := s.a
						if res.Count%2 == 1 {
							c = s.b
						}
						_, err := s.pub.Publish(c)
						res.Count++
						return err
					}
					if count > 0 {
						for range count {
							if err := next(); err != nil {
								return perf.Result{}, err
							}
						}
						return res, nil
					}
					// Background mode: the count depends on timing, so a script
					// zeroes it with "-"; the digest stays 0.
					s.enter()
					defer s.leave()
					t := time.NewTimer(interval)
					defer t.Stop()
					for {
						if err := next(); err != nil {
							return perf.Result{}, err
						}
						select {
						case <-ctx.Done():
							return res, ctx.Err()
						case <-t.C:
							t.Reset(interval)
						}
					}
				},
			}, nil
		},
	}
}

func genAcquireTask(get func(*perf.RunContext) (*Core, error)) *perf.TaskType {
	return &perf.TaskType{
		Name: "GenerationAcquire", Unit: "acquire", Packages: []string{"graph/generation"},
		Params: []perf.ParamSpec{{Name: "wait", Kind: perf.KindBool, Default: "false",
			Doc: "wait in Setup until a background GenerationPublish is running"}},
		New: func(p perf.Params) (perf.Task, error) {
			wait, err := p.Bool("wait")
			if err != nil {
				return nil, err
			}
			var s *genState
			var size, order uint64
			return &csrfix.Task{
				SetupFn: func(ctx context.Context, rc *perf.RunContext) error {
					c, err := get(rc)
					if err != nil {
						return err
					}
					if c.gen == nil {
						return errors.New("graphcore: GenerationAcquire before GenerationOpen")
					}
					s = c.gen
					if wait {
						return s.wait(ctx)
					}
					return nil
				},
				// Do acquires, reads the held CSR's size and order (one real
				// read, so the acquire is not dead work) and releases; the
				// digest is folded after the clock stops.
				DoFn: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
					g := s.pub.Acquire()
					if g == nil {
						return perf.Result{}, generation.ErrClosed
					}
					held := g.CSR()
					size, order = held.Size(), held.Order()
					s.pub.Release(g)
					return perf.Result{Count: 1}, nil
				},
				VerifyFn: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
					return csrfix.Fold(csrfix.Fold(0, size), order), nil
				},
				TeardownFn: func(_ context.Context, _ *perf.RunContext, res perf.Result) error {
					if res.Count == 1 && res.Digest != s.ref {
						return fmt.Errorf("%w: GenerationAcquire: digest %#x, reference %#x", csrfix.ErrMismatch, res.Digest, s.ref)
					}
					return nil
				},
			}, nil
		},
	}
}
