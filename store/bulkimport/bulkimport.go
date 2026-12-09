// Package bulkimport builds a labelled property graph from a stream of node and
// edge records, at bulk-loader speed, so that the result can be published as a
// store snapshot.
//
// # Why it exists
//
// The round-3 comparative audit measured GoGraph's Cypher write path at
// 35 m 33 s on a dataset Memgraph loads in 977 ms and Neo4j in 2.39 s — a 2184x
// deficit that dominates any first evaluation of the module — while store/bulk
// ingested the same edge volume in tens of milliseconds and was unreachable from
// anything a user could call. See docs/design-bulk-import.md for the spike that
// measured the alternatives (rmp #2177, #2178).
//
// # Why not store/bulk
//
// store/bulk is deliberately untouched. It ingests adjacency only — its record is
// (src, dst, weight) with no labels and no properties — and it emits a Tier-2
// csrfile, which is exactly what its consumers (bench/ldbc, bench/rmat) want.
// Extending it to carry labels and properties would reimplement, in a second
// place, storage that [lpg.Graph] already owns and that is already tested.
//
// The spike measured the cost of that reuse: driving lpg.Graph inside one
// adjacency commit window reaches 2.72 M edges/s against store/bulk's
// 3.92 M edges/s for adjacency alone — 44 % more time to carry a label and a
// property on every node and every edge.
//
// This package measures 2.068 M edges/s (BenchmarkImport_LabelsAndProperties,
// ±2 % over 6 runs), 24 % below the spike's figure, and the gap is deliberate.
// The spike used the fused AddEdgeLabeledWithProperty; this package addresses
// each edge by its stable HANDLE, because in a multigraph a pair may carry
// several edges and a pair-addressed write would silently overwrite the first
// edge's type and properties with the second's. That figure was measured with
// one write per edge for the handle, the type and each property; since rmp
// #3306 the handle, the type and every property are written by ONE fused append
// per edge (see "Private build" below).
//
// # Private build (rmp #3306)
//
// The graph under construction is private: no reader can reach it before
// [Builder.Finish]. The Builder therefore builds it through internal/lpgbuild,
// which switches the graph's MVCC versioning off for the build — no version,
// commit record or write stamp is kept for a state no reader can ever see — and
// back on in Finish, before the graph is handed out. The published graph is an
// ordinary, fully versioned graph, and publication stays one atomic rename. This
// is a deliberate, bounded exception to rmp #2311 (MVCC is mandatory), approved
// for this package only: lpgbuild refuses a graph that has ever been written,
// and nothing can switch an armed graph's versioning off.
//
// Each edge is appended with its stable handle, its relationship type in the
// slot's label cell (rmp #3305) and all its properties in the slot's columnar
// cells, in one O(1)-amortised append: no per-edge copy of the source's label
// or property columns.
//
// # Concurrency
//
// A [Builder] is NOT safe for concurrent use. It holds an adjacency commit
// window open for its whole life, which is an exclusive-build mode: it assumes
// no concurrent reader and no concurrent writer on the graph it is building.
// Build on one goroutine, call [Builder.Finish], and only then share the result.
package bulkimport

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgbuild"
)

// ErrFinished is returned by every ingest method once [Builder.Finish] has run.
var ErrFinished = errors.New("bulkimport: builder already finished")

// Node is one node record: its natural key, its labels, and its properties.
//
// Labels and Properties may both be empty; a node with neither is still created,
// which matters because an edge endpoint must exist. Duplicate keys are
// idempotent: the second record adds its labels and properties to the node the
// first created rather than failing, which is what a CSV split across files
// needs.
//
// Every label and property key is bounded at [lpg.MaxTokenLen] (65535) bytes,
// the same limit every other write path enforces: [Builder.AddNode] refuses a
// record carrying a longer one with an error wrapping [lpg.ErrTokenTooLong] and
// adds none of it (rmp #2748). [Edge] is bounded the same way.
type Node struct {
	// Properties are applied in ascending key order, never in map-iteration
	// order. Each key is written once, so the order cannot change the LOGICAL
	// result; it fixes the PHYSICAL one. The graph interns property keys and
	// lays out each item's property bag in the order they are first set, and the
	// snapshot writer serialises both, so applying a map in iteration order made
	// two publishes of identical records differ byte for byte (rmp #2519).
	Properties map[string]lpg.PropertyValue
	Key        string
	Labels     []string
}

// Edge is one edge record: its endpoints, its weight, its relationship type, and
// its properties.
//
// Src and Dst must have been added with [Builder.AddNode] first. That is a
// deliberate precondition rather than an implicit create: a typo in an edge file
// would otherwise silently produce a labelless, propertyless node, which is the
// class of silent-wrong-result the audit's correctness findings were about.
type Edge[W any] struct {
	// Properties are applied in ascending key order, as on [Node].
	Properties map[string]lpg.PropertyValue
	Src        string
	Dst        string
	// Type is the relationship type. Empty means an untyped edge.
	Type string
	// Weight is the edge weight. A [Options.Weightless] build ignores it.
	Weight W
}

// Options configures a [Builder].
type Options struct {
	// ExpectNodes, when > 0, pre-sizes the interning table to that cardinality.
	// It is a pure capacity hint with no effect on the result.
	ExpectNodes int
	// Weightless builds a graph that stores no per-edge weight
	// (adjlist.Config.Weightless): every [Edge.Weight] is ignored and every edge
	// reads back as the zero weight, which saves one W per relationship in memory
	// and in the published CSR. The published snapshot records the choice — its
	// csr.bin carries no weight column (hasWeights = 0) and its manifest marks
	// the graph weightless — so the store reopens, checkpoints and recovers as a
	// weightless graph. Use it when the edges carry no weight; a weighted
	// algorithm then sees the zero weight on every edge (rmp #3308).
	Weightless bool
}

// Stats reports what an import ingested.
type Stats struct {
	// Nodes is the number of DISTINCT node keys created.
	Nodes int
	// Edges is the number of edge records ingested.
	Edges int
	// NodeRecords is the number of node records consumed, which exceeds Nodes
	// when the input repeats a key.
	NodeRecords int
}

// Builder accumulates node and edge records into an [lpg.Graph].
//
// The graph is built inside ONE adjacency commit window, opened at construction
// and closed by [Builder.Finish]. That is the same exclusive-build mode WAL
// replay uses, and snapshot recovery since rmp #2170: within a window a shard's
// slot array is cloned once on first touch and mutated in place thereafter,
// instead of once per edge. Outside a window the same import would cost
// O(edges x shard size).
//
// Builder is NOT safe for concurrent use. See the package documentation.
type Builder[W any] struct {
	g        *lpg.Graph[string, W]
	build    lpgbuild.Builder[string, W, lpg.PropertyValue]
	seen     map[string]struct{}
	props    []lpgbuild.Prop[lpg.PropertyValue] // AddEdge's reused property buffer
	stats    Stats
	finished bool
}

// New returns a Builder over a fresh graph configured by opts.
func New[W any](opts Options) *Builder[W] {
	g := lpg.New[string, W](adjlist.Config{Weightless: opts.Weightless})
	// The private build (see the package documentation): versioning off until
	// Finish. The graph was created on the line above, so it is fresh and Begin
	// cannot refuse it.
	build, err := lpgbuild.Begin[string, W, lpg.PropertyValue](g)
	if err != nil {
		panic(fmt.Sprintf("bulkimport: private build of a fresh graph refused: %v", err))
	}
	// Open the exclusive-build window for the whole import. Finish closes it,
	// which freezes every touched shard's builder before the graph is handed out.
	g.AdjList().BeginExclusiveBuild()
	hint := opts.ExpectNodes
	if hint < 0 {
		hint = 0
	}
	return &Builder[W]{g: g, build: build, seen: make(map[string]struct{}, hint)}
}

// AddNode ingests one node record, creating the node on first sight and merging
// labels and properties into it on any later sight of the same key.
func (b *Builder[W]) AddNode(n Node) error {
	if b.finished {
		return ErrFinished
	}
	if n.Key == "" {
		return fmt.Errorf("bulkimport: node record has an empty key")
	}
	// Every token is checked BEFORE the record touches the graph (rmp #2748):
	// a refused record adds no node, no label and no property, so nothing the
	// WAL could not carry ever reaches a published snapshot.
	if err := checkNodeTokens(n); err != nil {
		return fmt.Errorf("bulkimport: node %q: %w", n.Key, err)
	}
	b.stats.NodeRecords++
	if _, ok := b.seen[n.Key]; !ok {
		if err := b.g.AddNode(n.Key); err != nil {
			return fmt.Errorf("bulkimport: add node %q: %w", n.Key, err)
		}
		b.seen[n.Key] = struct{}{}
		b.stats.Nodes++
	}
	for _, l := range n.Labels {
		if l == "" {
			continue
		}
		if err := b.g.SetNodeLabel(n.Key, l); err != nil {
			return fmt.Errorf("bulkimport: label node %q as %q: %w", n.Key, l, err)
		}
	}
	for _, k := range sortedKeys(n.Properties) {
		if err := b.g.SetNodeProperty(n.Key, k, n.Properties[k]); err != nil {
			return fmt.Errorf("bulkimport: set property %q on node %q: %w", k, n.Key, err)
		}
	}
	return nil
}

// sortedKeys returns the keys of props in ascending byte order, the order in
// which [Builder.AddNode] and [Builder.AddEdge] apply properties so that a
// publish is a deterministic function of its records (rmp #2519). It follows
// the precedent of the GraphML writer, which emits property keys sorted for the
// same reason. A nil or empty map yields nil.
func sortedKeys(props map[string]lpg.PropertyValue) []string {
	if len(props) == 0 {
		return nil
	}
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// checkNodeTokens refuses a node record carrying a label or a property key
// longer than [lpg.MaxTokenLen] bytes, with an error wrapping
// [lpg.ErrTokenTooLong].
func checkNodeTokens(n Node) error {
	for _, l := range n.Labels {
		if err := lpg.CheckToken("node label", l); err != nil {
			return err
		}
	}
	for k := range n.Properties {
		if err := lpg.CheckToken("node property key", k); err != nil {
			return err
		}
	}
	return nil
}

// checkEdgeTokens is [checkNodeTokens] for an edge record's relationship type
// and property keys.
func checkEdgeTokens(relType string, props map[string]lpg.PropertyValue) error {
	if err := lpg.CheckToken("relationship type", relType); err != nil {
		return err
	}
	for k := range props {
		if err := lpg.CheckToken("edge property key", k); err != nil {
			return err
		}
	}
	return nil
}

// AddNodes ingests a batch of node records, stopping at the first error.
func (b *Builder[W]) AddNodes(ns []Node) error {
	for i := range ns {
		if err := b.AddNode(ns[i]); err != nil {
			return err
		}
	}
	return nil
}

// AddEdge ingests one edge record. Both endpoints must already exist; an unknown
// endpoint is an error rather than an implicit node creation, so a mistyped key
// cannot silently produce a bare node.
//
// The edge gets a stable handle, and its type and properties are attached to
// that one relationship, in one fused append (rmp #3306). That is what makes
// parallel edges correct: in a multigraph, addressing an edge by (src, dst)
// alone is ambiguous, so a second edge between the same pair would otherwise
// overwrite the first one's type and properties. The result is the one of
// [lpg.Graph.AddEdgeH], then [lpg.Graph.SetEdgeLabelByHandle], then one
// [lpg.Graph.SetEdgePropertyByHandle] per property in ascending key order.
func (b *Builder[W]) AddEdge(e Edge[W]) error {
	if b.finished {
		return ErrFinished
	}
	if _, ok := b.seen[e.Src]; !ok {
		return fmt.Errorf("bulkimport: edge source %q was never added as a node", e.Src)
	}
	if _, ok := b.seen[e.Dst]; !ok {
		return fmt.Errorf("bulkimport: edge target %q was never added as a node", e.Dst)
	}
	// As in AddNode: every token is checked before the edge is added (rmp #2748).
	if err := checkEdgeTokens(e.Type, e.Properties); err != nil {
		return fmt.Errorf("bulkimport: edge %q->%q: %w", e.Src, e.Dst, err)
	}
	// Ascending key order, as every write of this package: the order keys are
	// interned in, and so a publish, is a function of the records (rmp #2519).
	b.props = b.props[:0]
	for _, k := range sortedKeys(e.Properties) {
		b.props = append(b.props, lpgbuild.Prop[lpg.PropertyValue]{Key: k, Value: e.Properties[k]})
	}
	_, err := b.build.AddEdge(e.Src, e.Dst, e.Weight, e.Type, b.props)
	clear(b.props) // drop the values' references until the next edge
	if err != nil {
		return fmt.Errorf("bulkimport: add edge %q->%q: %w", e.Src, e.Dst, err)
	}
	b.stats.Edges++
	return nil
}

// AddEdges ingests a batch of edge records, stopping at the first error.
func (b *Builder[W]) AddEdges(es []Edge[W]) error {
	for i := range es {
		if err := b.AddEdge(es[i]); err != nil {
			return err
		}
	}
	return nil
}

// Finish closes the adjacency commit window and returns what was ingested. It
// must be called exactly once, before [Builder.Graph] is used: the window's close
// is what freezes each touched shard's builder, so a graph handed out before it
// could still be mutated in place under a reader.
//
// Finish also right-sizes the adjacency ([adjlist.AdjList.Compact]): the build
// grows every node's columns by doubling, and the slack it leaves — measured at
// 25 B per relationship on Portal BASE, plus the edge-property columns' own —
// would otherwise stay resident for the graph's life (rmp #3307). The graph is
// still private here, so the pass races no reader and no writer.
//
// Finish is idempotent in the sense that a second call returns [ErrFinished]
// rather than closing the window twice.
func (b *Builder[W]) Finish() (Stats, error) {
	if b.finished {
		return b.stats, ErrFinished
	}
	b.finished = true
	b.g.AdjList().EndExclusiveBuild()
	// No caller can cancel a Finish, and the pass is bounded by the graph.
	b.g.AdjList().Compact(context.Background())
	// Versioning back on before anyone can see the graph (rmp #3306).
	b.build.Arm()
	return b.stats, nil
}

// Graph returns the built graph. It is only valid after [Builder.Finish]; before
// that it returns nil, because the adjacency commit window is still open and the
// shards' builders are still mutable.
func (b *Builder[W]) Graph() *lpg.Graph[string, W] {
	if !b.finished {
		return nil
	}
	return b.g
}

// Stats returns the running counts. They are valid at any time.
func (b *Builder[W]) Stats() Stats { return b.stats }
