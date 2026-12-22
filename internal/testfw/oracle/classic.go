package oracle

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
)

// Facts are the closed-form answers of a classic shape, in the undirected
// reading of its arcs. A field that the shape does not determine is -1.
type Facts struct {
	// Shape names the shape and its parameters, for example "grid(3,4)".
	Shape string
	// Diameter is the diameter of the shape, Triangles its number of
	// triangles, Components its number of connected components and Degeneracy
	// its largest coreness.
	Diameter, Triangles, Components, Degeneracy int
	// Bipartite is 1 when the shape is bipartite, 0 when it is not.
	Bipartite int
}

// Classic returns the shapegen shape s as a graph with weight w() on every arc
// (weight 1 when w is nil). The shape's integer keys, in ascending order, become
// the ids. The closed-form facts are left nil.
func Classic[W Weight](s shapegen.Shape[int, int64], w func() W) (_ *Graph[W], err error) {
	sg, err := s.Build(adjlist.Config{})
	if err != nil {
		return nil, fmt.Errorf("oracle: shape %s: %w", s.Name(), err)
	}
	defer func() {
		if cerr := sg.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("oracle: shape %s: close: %w", s.Name(), cerr)
		}
	}()
	ctx := context.Background()
	v, err := sg.View(ctx)
	if err != nil {
		return nil, fmt.Errorf("oracle: shape %s: view: %w", s.Name(), err)
	}
	defer v.Close()
	var keys []int
	for _, k := range v.Nodes(ctx) {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	g := &Graph[W]{N: len(keys), Domain: DomainClassic}
	for i, k := range keys {
		for d := range v.Neighbours(ctx, k) {
			j, ok := slices.BinarySearch(keys, d)
			if !ok {
				return nil, fmt.Errorf("oracle: shape %s: arc to unknown node %d", s.Name(), d)
			}
			g.Arcs = append(g.Arcs, Arc[W]{From: nid(i), To: nid(j)})
		}
	}
	if err := v.Err(); err != nil {
		return nil, fmt.Errorf("oracle: shape %s: read: %w", s.Name(), err)
	}
	sortRuns(g.Arcs) // the weights are drawn in this order, not in the store's
	for i := range g.Arcs {
		g.Arcs[i].W = 1
		if w != nil {
			g.Arcs[i].W = w()
		}
	}
	return g, nil
}

// classic draws one of the classic shapes with at most n nodes.
func (b *gen[W]) classic(n int) {
	r := b.r
	size := func(lo int) int { return lo + r.IntN(max(1, n-lo+1)) }
	f := &Facts{}
	var s shapegen.Shape[int, int64]
	pool := []string{"path", "cycle", "star", "complete", "grid", "bipartite", "ba", "er", "sbm"}
	if n >= 10 {
		pool = append(pool, "petersen")
	}
	if n >= 50 {
		pool = append(pool, "lfr")
	}
	switch pool[r.IntN(len(pool))] {
	case "path":
		k := size(2)
		s = shapegen.Path(k)
		f = &Facts{Shape: fmt.Sprintf("path(%d)", k), Diameter: k - 1, Components: 1, Degeneracy: 1, Bipartite: 1}
	case "cycle":
		k := size(3)
		s = shapegen.Cycle(k, true)
		f = &Facts{Shape: fmt.Sprintf("cycle(%d)", k), Diameter: k / 2, Components: 1, Degeneracy: 2, Bipartite: 1 - k%2}
		if k == 3 {
			f.Triangles = 1
		}
	case "star":
		k := size(3)
		out := r.IntN(2) == 0
		s = shapegen.Star(k, out)
		f = &Facts{Shape: fmt.Sprintf("star(%d,out=%t)", k, out), Diameter: 2, Components: 1, Degeneracy: 1, Bipartite: 1}
	case "complete":
		k := min(size(3), 16)
		s = shapegen.Complete(k, false)
		f = &Facts{Shape: fmt.Sprintf("complete(%d)", k), Diameter: 1, Triangles: k * (k - 1) * (k - 2) / 6, Components: 1, Degeneracy: k - 1}
	case "grid":
		rows := 2 + r.IntN(max(1, int(math.Sqrt(float64(n)))-1))
		cols := 2 + r.IntN(max(1, n/rows-1))
		s = shapegen.Grid(rows, cols, false)
		f = &Facts{Shape: fmt.Sprintf("grid(%d,%d)", rows, cols), Diameter: rows + cols - 2, Components: 1, Degeneracy: 2, Bipartite: 1}
	case "bipartite":
		m := 2 + r.IntN(max(1, n/2-1))
		k := 2 + r.IntN(max(1, n-m-1))
		s = shapegen.CompleteBipartite(m, k)
		f = &Facts{Shape: fmt.Sprintf("bipartite(%d,%d)", m, k), Diameter: 2, Components: 1, Degeneracy: min(m, k), Bipartite: 1}
	case "petersen":
		s = shapegen.Petersen()
		f = &Facts{Shape: "petersen", Diameter: 2, Components: 1, Degeneracy: 3}
	case "ba":
		m0 := 1 + r.IntN(max(1, min(3, n/3)))
		s = shapegen.BarabasiAlbert(n, m0, r.Uint64())
		f = &Facts{Shape: fmt.Sprintf("ba(%d,%d)", n, m0), Diameter: -1, Triangles: -1, Components: -1, Degeneracy: -1, Bipartite: -1}
	case "er":
		m := 1 + r.IntN(n*(n-1)/2)
		s = shapegen.ErdosRenyiNM(n, m, r.Uint64())
		f = &Facts{Shape: fmt.Sprintf("er(%d,%d)", n, m), Diameter: -1, Triangles: -1, Components: -1, Degeneracy: -1, Bipartite: -1}
	case "sbm":
		sizes := []int{n / 2, n - n/2}
		s = shapegen.SBM(sizes, [][]int{{70, 10}, {10, 70}}, r.Uint64())
		f = &Facts{Shape: fmt.Sprintf("sbm(%d,%d)", sizes[0], sizes[1]), Diameter: -1, Triangles: -1, Components: -1, Degeneracy: -1, Bipartite: -1}
	case "lfr":
		s = shapegen.LFR(n, 300, 150, 4, 12, 10, 25, 20, r.Uint64())
		f = &Facts{Shape: fmt.Sprintf("lfr(%d)", n), Diameter: -1, Triangles: -1, Components: -1, Degeneracy: -1, Bipartite: -1}
	}
	g, err := Classic(s, b.w)
	for range 16 { // LFR's community assignment can fail for a seed
		if !errors.Is(err, shapegen.ErrLFRAssignmentFailed) {
			break
		}
		g, err = Classic(shapegen.LFR(n, 300, 150, 4, 12, 10, 25, 20, r.Uint64()), b.w)
	}
	if err != nil {
		// A shape inside its documented parameter range builds; a failure is
		// a defect of this generator or of shapegen.
		panic(err)
	}
	g.Facts = f
	b.g = g
}
