package oracle

import (
	"math"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// Direction is the direction in which a trail may follow an arc.
type Direction uint8

const (
	// Outgoing follows arcs from From to To: (a)-[]->(b).
	Outgoing Direction = iota
	// Incoming follows arcs from To to From: (a)<-[]-(b).
	Incoming
	// Both follows arcs either way: (a)-[]-(b). A self-loop is one step.
	Both
)

// TrailSpec selects the trails [Trails] enumerates.
type TrailSpec struct {
	Dir Direction
	// Types are the admitted relationship types ([Arc.Type]); empty admits
	// every type.
	Types []int
	// Min and Max bound the number of arcs, both inclusive.
	Min, Max int
	// Exclude, optional, bars arcs, such as those bound by sibling
	// relationship patterns.
	Exclude func(arc int) bool
}

// Trail is a walk that uses no arc twice: the relationship-unique path of
// Cypher. Arcs holds arc indexes; Nodes has one more element.
type Trail struct {
	Nodes []graph.NodeID
	Arcs  []int
}

// Trails calls yield for every trail from src that spec selects, by exhaustive
// depth-first search, until yield returns false. Parallel arcs give distinct
// trails and vertices may repeat. steps is the number of arcs traversed: the
// count that bounds a variable-length expansion.
func Trails[W Weight](g *Graph[W], src graph.NodeID, spec *TrailSpec, yield func(Trail) bool) (steps int) {
	if src >= nid(g.N) || spec.Max < spec.Min {
		return 0
	}
	inc := g.edges()
	used := make([]bool, len(g.Arcs))
	nodes := []graph.NodeID{src}
	var arcs []int
	var extend func() bool
	extend = func() bool {
		if len(arcs) >= spec.Min && !yield(Trail{Nodes: slices.Clone(nodes), Arcs: slices.Clone(arcs)}) {
			return false
		}
		if len(arcs) == spec.Max {
			return true
		}
		u := nodes[len(nodes)-1]
		for _, k := range inc[u] {
			a := g.Arcs[k]
			switch {
			case used[k], spec.Dir == Outgoing && a.From != u, spec.Dir == Incoming && a.To != u:
				continue
			case len(spec.Types) > 0 && !slices.Contains(spec.Types, a.Type):
				continue
			case spec.Exclude != nil && spec.Exclude(k):
				continue
			}
			steps++
			used[k] = true
			nodes, arcs = append(nodes, a.other(u)), append(arcs, k)
			more := extend()
			nodes, arcs = nodes[:len(nodes)-1], arcs[:len(arcs)-1]
			used[k] = false
			if !more {
				return false
			}
		}
		return true
	}
	extend()
	return steps
}

// ShortestTrails returns the minimum length L of a trail from src to dst that
// spec selects, and the arc sequence of every such trail of length L: the
// reference of shortestPath (any one of them) and allShortestPaths (all of them,
// as a bag). length is -1 when none exists.
func ShortestTrails[W Weight](g *Graph[W], src, dst graph.NodeID, spec *TrailSpec) (length int, trails [][]int) {
	length = math.MaxInt
	Trails(g, src, spec, func(t Trail) bool {
		if t.Nodes[len(t.Nodes)-1] != dst || len(t.Arcs) > length {
			return true
		}
		if len(t.Arcs) < length {
			length, trails = len(t.Arcs), nil
		}
		trails = append(trails, t.Arcs)
		return true
	})
	if length == math.MaxInt {
		return -1, nil
	}
	return length, trails
}
