package cypher

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// nodeWriter is a graph, whose every call is a transaction of its own, or the writer of one
// transaction, as [fillGraph] gives it.
type nodeWriter interface {
	AddNode(key string) error
	SetNodeLabel(key, label string) error
	SetNodeProperty(key, name string, v lpg.PropertyValue) error
}

// fillGraph runs fill in one transaction of g. A node with a label and a property costs three
// transactions through the methods of the graph, some 2 ms under the race detector, and most
// of the time of a test that needs thousands of nodes was that.
func fillGraph(tb testing.TB, g *lpg.Graph[string, float64], fill func(w nodeWriter)) {
	tb.Helper()
	err := g.ApplyVersioned(func(tx lpg.WriteTx) error {
		fill(g.Writer(tx))
		return nil
	})
	if err != nil {
		tb.Fatalf("fill the graph: %v", err)
	}
}
