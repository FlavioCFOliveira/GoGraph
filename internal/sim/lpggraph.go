package sim

// lpggraph.go — the simulator's constructors and read helpers for lpg graphs,
// every one of which runs on the paged engine's in-memory mode (lpg.New): a
// graph built here owns goroutines, a mapping and a temporary directory until
// its owner closes it.

import (
	"context"
	"fmt"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// newSimGraph returns an empty [string, float64] graph, the shape of every
// simulator engine. The caller closes it.
func newSimGraph() (*lpg.Graph[string, float64], error) {
	g, err := lpg.New[string, float64](lpg.Config{}, codec.String(), codec.Float64Weight())
	if err != nil {
		return nil, fmt.Errorf("sim: new graph: %w", err)
	}
	return g, nil
}

// newSimIOGraph returns an empty [string, int64] graph, the shape the graph
// interchange formats read and write. The caller closes it.
func newSimIOGraph() (*lpg.Graph[string, int64], error) {
	g, err := lpg.New[string, int64](lpg.Config{}, codec.String(), codec.Int64Weight())
	if err != nil {
		return nil, fmt.Errorf("sim: new graph: %w", err)
	}
	return g, nil
}

// lpgEdgeTriples returns g's edge multiset in [edgeTriples]' encoding
// ("src\x00dst\x00weight" → multiplicity), read at one snapshot, with the
// graph's order and size at that snapshot.
func lpgEdgeTriples(g *lpg.Graph[string, int64]) (triples map[string]int, order, size uint64, err error) {
	ctx := context.Background()
	v, err := g.View(ctx)
	if err != nil {
		return nil, 0, 0, err
	}
	defer v.Close()
	if order, err = v.Order(ctx); err != nil {
		return nil, 0, 0, err
	}
	if size, err = v.Size(ctx); err != nil {
		return nil, 0, 0, err
	}
	triples = make(map[string]int)
	for _, src := range v.Nodes(ctx) {
		for dst, w := range v.Neighbours(ctx, src) {
			triples[src+"\x00"+dst+"\x00"+strconv.FormatInt(w, 10)]++
		}
	}
	if err := v.Err(); err != nil {
		return nil, 0, 0, err
	}
	return triples, order, size, nil
}

// closeGraph closes g when it is not nil, for the deferred teardown of a
// graph the simulator built.
func closeGraph[W any](g *lpg.Graph[string, W]) error {
	if g == nil {
		return nil
	}
	return g.Close()
}

// simNodeID returns the store node id of the node keyed key at g's newest
// committed state.
func simNodeID[W any](g *lpg.Graph[string, W], key string) (graph.NodeID, bool, error) {
	bd, ok := g.Backend().(lpg.BackendData[string, W])
	if !ok {
		return 0, false, fmt.Errorf("sim: node id of a %T backend: %w", g.Backend(), lpg.ErrBackendUnsupported)
	}
	var (
		id    graph.NodeID
		found bool
	)
	ctx := context.Background()
	err := bd.ReadData(ctx, nil, func(r lpg.BackendReader[string]) error {
		var err error
		id, found, err = r.NodeIDOf(ctx, key)
		return err
	})
	return id, found, err
}

// simPopulation returns g's node and edge counts at its newest committed
// state.
func simPopulation[W any](g *lpg.Graph[string, W]) (nodes, edges uint64, err error) {
	ctx := context.Background()
	if nodes, err = g.Order(ctx); err != nil {
		return 0, 0, err
	}
	edges, err = g.Size(ctx)
	return nodes, edges, err
}

// simPropKeyInterned reports whether the paged store behind g has interned
// the property key name (its token exists), whether or not any value
// carries it.
func simPropKeyInterned(g *lpg.Graph[string, float64], name string) (bool, error) {
	pg, ok := g.Backend().(*paged.Graph[string, float64])
	if !ok {
		return false, fmt.Errorf("sim: property-key tokens of a %T backend: %w", g.Backend(), lpg.ErrBackendUnsupported)
	}
	_, found, err := pg.Tokens().Lookup(context.Background(), record.TokenPropKey, name)
	return found, err
}
