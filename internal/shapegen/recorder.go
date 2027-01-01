package shapegen

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"os"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// The recording constructor (sprint 382 task 3532, decision D648): a
// catalogue shape writes its nodes, labels, properties and edges into a
// [recorder] instead of a live graph, and the recorder is then materialised
// in one step. [Shape.Build] materialises it through the bulk builder
// (store/bulk.Build) into a store opened in the paged engine's in-memory mode
// ([paged.OpenInMemoryDir]): one build instead of one implicit transaction
// per write. [BuildWith] replays it into the caller's graph, write by write,
// so a caller-supplied constructor sees the same insertion sequence it saw
// before.
//
// Both paths yield the same graph at key level: nodes are created in
// first-appearance order (the order the live graph interned them in; the node
// ids agree too while no first label has more nodes than a record page beside
// another label), edges in insertion order.

// recordConstructor is the constructor a catalogue build closure calls: it
// returns the empty recorder the shape writes into.
type recordConstructor[N comparable, W any] func(cfg adjlist.Config) (*recorder[N, W], error)

// newRecorder is the [recordConstructor] of every build.
func newRecorder[N comparable, W any](adjlist.Config) (*recorder[N, W], error) {
	return &recorder[N, W]{ids: make(map[N]uint32)}, nil
}

// recNode is one recorded node: its key, labels (in first-set order, without
// duplicates) and properties (in first-set order, a later value replacing an
// earlier one).
type recNode[N comparable] struct {
	key    N
	labels []string
	props  []bulk.Property
}

// recEdge is one recorded edge between the nodes of indexes src and dst.
type recEdge[W any] struct {
	w        W
	src, dst uint32
}

// recorder records the writes of a shape build. Like the live graph it
// stands in for, every write creates its missing nodes. It is owned by one
// goroutine and is not safe for concurrent use.
type recorder[N comparable, W any] struct {
	// fail, when non-nil, is returned by every write, which records nothing:
	// the test seam through which the build helpers' error propagation is
	// proven (a live graph's writes fail the same way once it is closed).
	fail  error
	ids   map[N]uint32
	nodes []recNode[N]
	edges []recEdge[W]
}

// node returns the index of the node keyed n, appending it when new.
func (r *recorder[N, W]) node(n N) (uint32, error) {
	if r.fail != nil {
		return 0, r.fail
	}
	if i, ok := r.ids[n]; ok {
		return i, nil
	}
	if len(r.nodes) >= math.MaxUint32 {
		return 0, errors.New("shapegen: recorder: too many nodes")
	}
	i := uint32(len(r.nodes)) // #nosec G115 -- bounded by the check above
	r.ids[n] = i
	r.nodes = append(r.nodes, recNode[N]{key: n})
	return i, nil
}

// AddNode records n when absent, like lpg.Graph.AddNode.
func (r *recorder[N, W]) AddNode(n N) error {
	_, err := r.node(n)
	return err
}

// AddEdge records an edge from src to dst with weight w, creating missing
// endpoints (src first), like lpg.Graph.AddEdge. Parallel edges are kept.
func (r *recorder[N, W]) AddEdge(src, dst N, w W) error {
	s, err := r.node(src)
	if err != nil {
		return err
	}
	d, err := r.node(dst)
	if err != nil {
		return err
	}
	r.edges = append(r.edges, recEdge[W]{src: s, dst: d, w: w})
	return nil
}

// SetNodeLabel records label on n, creating n when missing, like
// lpg.Graph.SetNodeLabel; an invalid label is refused before anything is
// recorded.
func (r *recorder[N, W]) SetNodeLabel(n N, label string) error {
	if err := lpg.CheckToken("node label", label); err != nil {
		return err
	}
	i, err := r.node(n)
	if err != nil {
		return err
	}
	rn := &r.nodes[i]
	for _, l := range rn.labels {
		if l == label {
			return nil
		}
	}
	rn.labels = append(rn.labels, label)
	return nil
}

// SetNodeProperty records the property key = v on n, creating n when
// missing, like lpg.Graph.SetNodeProperty; an invalid key is refused before
// anything is recorded.
func (r *recorder[N, W]) SetNodeProperty(n N, key string, v lpg.PropertyValue) error {
	if err := lpg.CheckToken("property key", key); err != nil {
		return err
	}
	i, err := r.node(n)
	if err != nil {
		return err
	}
	rn := &r.nodes[i]
	for j := range rn.props {
		if rn.props[j].Key == key {
			rn.props[j].Value = v
			return nil
		}
	}
	rn.props = append(rn.props, bulk.Property{Key: key, Value: v})
	return nil
}

// materialise runs build and turns its recorder into a graph: through the
// bulk builder when newGraph is nil ([Shape.Build]), by replay into the graph
// newGraph constructs otherwise ([BuildWith], which closes that graph when
// the replay fails).
func materialise[N comparable, W any](
	build func(recordConstructor[N, W], adjlist.Config) (*recorder[N, W], error),
	newGraph GraphConstructor[N, W], cfg adjlist.Config,
) (*lpg.Graph[N, W], error) {
	r, err := build(newRecorder[N, W], cfg)
	if err != nil {
		return nil, err
	}
	if newGraph == nil {
		return r.bulkGraph(cfg)
	}
	return r.replay(newGraph, cfg)
}

// replay writes the recorded nodes (with their labels and properties) and
// then the edges into the graph newGraph constructs. On error the graph is
// returned with the error, for the caller to close.
func (r *recorder[N, W]) replay(newGraph GraphConstructor[N, W], cfg adjlist.Config) (*lpg.Graph[N, W], error) {
	g, err := newGraph(cfg)
	if err != nil {
		return nil, err
	}
	for i := range r.nodes {
		n := &r.nodes[i]
		if err := g.AddNode(n.key); err != nil {
			return g, err
		}
		for _, l := range n.labels {
			if err := g.SetNodeLabel(n.key, l); err != nil {
				return g, err
			}
		}
		for _, p := range n.props {
			if err := g.SetNodeProperty(n.key, p.Key, p.Value); err != nil {
				return g, err
			}
		}
	}
	for _, e := range r.edges {
		if err := g.AddEdge(r.nodes[e.src].key, r.nodes[e.dst].key, e.w); err != nil {
			return g, err
		}
	}
	return g, nil
}

// buildMemory returns the memory budget and the page cache of the bulk build of a shape. Most
// fixtures are small and many, so they get the smallest that store/bulk accepts; a larger one gets
// more, because the token dictionary and the page table grow with the input.
func buildMemory(nodes, edges int) (memory, cache int64) {
	switch size := nodes + edges; {
	case size <= 1<<14:
		memory = 2 * bulk.MinBuildPageCacheBytes
	case size <= 1<<20:
		memory = 8 * bulk.MinBuildPageCacheBytes
	default:
		memory = bulk.DefaultBuildMemoryBytes
	}
	return memory, memory / 2
}

// bulkGraph builds the recorded graph with store/bulk.Build in a private
// temporary directory and opens it with [paged.OpenInMemoryDir], which owns
// the directory from then on (deleted at Close). The store is sized by
// [fixtureOptions]. On error nothing remains.
func (r *recorder[N, W]) bulkGraph(cfg adjlist.Config) (*lpg.Graph[N, W], error) {
	keys, ok := keyCodec[N]()
	if !ok {
		return nil, fmt.Errorf("%w: key type %T", ErrNoCodec, *new(N))
	}
	weights, ok := weightCodec[W]()
	if !ok {
		return nil, fmt.Errorf("%w: weight type %T", ErrNoCodec, *new(W))
	}
	if cfg.Weightless {
		weights = nil
	}
	var enc record.WeightEncoder[W]
	if weights != nil {
		enc = weights
	}
	weight, err := record.DetectWeightEncoding[W](enc, record.WeightCopyDefault)
	if err != nil {
		return nil, fmt.Errorf("shapegen: weight encoding: %w", err)
	}
	dir, err := os.MkdirTemp("", "gograph-shape-*")
	if err != nil {
		return nil, fmt.Errorf("shapegen: fixture directory: %w", err)
	}
	ctx := context.Background()
	memory, cache := buildMemory(len(r.nodes), len(r.edges))
	in := &bulk.Input{Nodes: r.bulkNodes(keys), Rels: r.bulkRels(weights)}
	if _, err := bulk.Build(ctx, dir, in, bulk.BuildOptions{
		Weight: weight, Codecs: pagefile.CodecNames{Key: codec.Name(keys), Weight: codec.Name(weights)}, MemoryBytes: memory, PageCacheBytes: cache,
	}); err != nil {
		return nil, errors.Join(fmt.Errorf("shapegen: bulk build: %w", err), os.RemoveAll(dir))
	}
	// OpenInMemoryDir owns dir from here: it deletes it on failure and at
	// Close.
	pg, err := paged.OpenInMemoryDir[N, W](ctx, dir,
		paged.Config[N, W]{Codec: keys, WeightCodec: weights, Weightless: weights == nil}, fixtureOptions())
	if err != nil {
		return nil, fmt.Errorf("shapegen: open fixture: %w", err)
	}
	g, err := lpg.NewWithBackend[N, W](pg)
	if err != nil {
		return nil, errors.Join(err, pg.Close(ctx))
	}
	return g, nil
}

// bulkNodes yields the recorded nodes in index order (a bulk.Rel names the
// node of index i by pagefile.FirstID+i), their keys encoded with keys.
func (r *recorder[N, W]) bulkNodes(keys codec.Codec[N]) iter.Seq2[*bulk.Node, error] {
	return func(yield func(*bulk.Node, error) bool) {
		var (
			n   bulk.Node
			buf []byte
		)
		for i := range r.nodes {
			rn := &r.nodes[i]
			var err error
			if buf, err = keys.Encode(buf[:0], rn.key); err != nil {
				yield(nil, fmt.Errorf("shapegen: encode key %v: %w", rn.key, err))
				return
			}
			n = bulk.Node{Key: buf, Labels: rn.labels, Props: rn.props}
			if !yield(&n, nil) {
				return
			}
		}
	}
}

// bulkRels yields the recorded edges in insertion order, their weights
// encoded with weights (none for a nil codec).
func (r *recorder[N, W]) bulkRels(weights codec.WeightCodec[W]) iter.Seq2[*bulk.Rel, error] {
	return func(yield func(*bulk.Rel, error) bool) {
		var (
			rel bulk.Rel
			buf []byte
		)
		for _, e := range r.edges {
			rel = bulk.Rel{Type: paged.DefaultRelType, Src: pagefile.FirstID + uint64(e.src), Dst: pagefile.FirstID + uint64(e.dst)}
			if weights != nil {
				var err error
				if buf, err = weights.Encode(buf[:0], e.w); err != nil {
					yield(nil, fmt.Errorf("shapegen: encode weight: %w", err))
					return
				}
				rel.Weight = buf
			}
			if !yield(&rel, nil) {
				return
			}
		}
	}
}
