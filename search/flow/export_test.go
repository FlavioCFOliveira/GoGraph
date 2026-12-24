package flow

// ResidualCapacities returns the residual capacity of every edge of g in
// insertion order, without the reverse arcs: after a run, the capacity an edge
// was added with minus its residual capacity is the flow it carries. It exists
// for the certificates of this package's tests only.
func ResidualCapacities(g *Network) []int {
	out := make([]int, len(g.cap)/2)
	for i := range out {
		out[i] = g.cap[2*i]
	}
	return out
}
