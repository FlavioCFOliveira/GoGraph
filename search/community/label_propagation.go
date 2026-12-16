package community

import (
	"context"
	"math/bits"
	"math/rand/v2"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/search/internal/storeproj"
)

// LabelPropagationMode selects the update rule of [LabelPropagation].
//
// A LabelPropagationMode is an immutable value: it is safe for concurrent use
// by any number of goroutines.
type LabelPropagationMode uint8

const (
	// LabelPropagationAsynchronous is the Raghavan-Albert-Kumara 2007
	// algorithm, and the zero value: vertices update in place, in a random
	// order drawn afresh every iteration, and ties are broken at random.
	LabelPropagationAsynchronous LabelPropagationMode = iota
	// LabelPropagationSynchronous is the LDBC Graphalytics CDLP algorithm
	// (specification v1.0.5, §2.3.4): every vertex reads only the labels of
	// the previous iteration, ties go to the smallest label, and exactly
	// MaxIterations iterations run.
	LabelPropagationSynchronous
)

// lpaStream is the second PCG word of the per-call generator. It is a fixed
// constant so that the output depends on [LabelPropagationOptions.Seed] only.
const lpaStream = 0x4c50_4132_3030_37 // "LPA2007"

// LabelPropagationOptions configures [LabelPropagation].
//
// It holds only scalars and is taken by value, so [LabelPropagationCtx] applies
// its default to its own copy and never writes the caller's. Concurrency: one
// value may configure any number of concurrent runs; it carries no
// synchronisation, so do not mutate it while a call that is copying it is in
// flight.
type LabelPropagationOptions struct {
	// MaxIterations bounds the number of sweeps. In asynchronous mode it is a
	// safety cap: the run normally stops earlier, after the first sweep that
	// changes no label. In synchronous mode it is the exact iteration count
	// of the Graphalytics CDLP definition. A value <= 0 means 16.
	MaxIterations int
	// Seed seeds the random update order and tie-break of asynchronous mode.
	// Equal seeds on equal input give equal output. Synchronous mode is
	// deterministic and ignores it.
	Seed uint64
	// Mode selects the update rule; the zero value is
	// [LabelPropagationAsynchronous].
	Mode LabelPropagationMode
}

// DefaultLabelPropagationOptions returns reasonable defaults: asynchronous
// mode, Seed 0 and a cap of 16 iterations.
func DefaultLabelPropagationOptions() LabelPropagationOptions {
	return LabelPropagationOptions{MaxIterations: 16}
}

// LabelPropagation detects communities by label propagation. Every live node
// starts with its own NodeID as label and repeatedly adopts the label that is
// most frequent among its neighbours. [LabelPropagationOptions.Mode] selects
// one of two update rules.
//
// # Asynchronous mode (default)
//
// The algorithm of Raghavan, Albert and Kumara 2007 (Phys. Rev. E 76,
// 036106, §III): each iteration visits the nodes in a fresh uniformly random
// order and updates each label in place. A node keeps its current label when
// that label is tied for the highest neighbour count; otherwise it takes one
// of the most frequent labels chosen uniformly at random. The run stops after
// the first iteration that changes no label, which is the paper's stopping
// condition (every node holds a most frequent neighbour label), or after
// MaxIterations iterations, a safety cap the paper does not have. Randomness
// comes from one PCG generator per call seeded by
// [LabelPropagationOptions.Seed], so the output is reproducible per seed and
// different seeds may give different partitions.
//
// # Synchronous mode
//
// The LDBC Graphalytics CDLP algorithm (specification v1.0.5, §2.3.4): every
// iteration computes all new labels from the labels of the previous
// iteration, a tie goes to the smallest label, and a node without neighbours
// keeps its label. Exactly MaxIterations iterations are applied; the run
// returns early only when an iteration changes no label, after which every
// further iteration would return the same labels. To reproduce Graphalytics
// output pass the symmetric projection [csr.CSR.BuildSymmetric] of the
// dataset as stored (directed, or undirected with each edge stored once): it
// holds each neighbour once per arc, which counts a neighbour that is both
// an in- and an out-neighbour twice, as the specification requires. One
// difference remains: the projection keeps a self-loop once, while the
// specification counts it twice. Use [LabelPropagationLabelsCtx] to obtain
// the raw labels that Graphalytics validates.
//
// # Edge weights
//
// Edge weights are ignored: a neighbour contributes a unit vote to its
// label regardless of the CSR's weight type W, which is accepted only so
// the same entry point works for any CSR instantiation. The weights in
// c.WeightsSlice() are NOT consulted, and there is no weighted variant.
// (Reliability audit #1758.)
//
// Only live NodeIDs participate; ghost slots receive the sentinel -1
// in the returned partition. Communities are numbered 0..K-1 in ascending
// order of their raw label.
//
// Complexity is O(k * (V + E)) time for k iterations and O(V) extra memory.
// Concurrency: c is only read, so any number of calls may run concurrently
// on the same CSR.
func LabelPropagation[W any](c *csr.CSR[W], opts LabelPropagationOptions) Partition {
	defer metrics.Time("search.community.LabelPropagation").Stop()
	out, _ := LabelPropagationCtx(context.Background(), c, opts)
	return out
}

// LabelPropagationCtx is the context-aware variant of [LabelPropagation].
// ctx.Err() is checked at every iteration boundary; on cancellation
// returns (zero Partition, ctx.Err()).
func LabelPropagationCtx[W any](ctx context.Context, c *csr.CSR[W], opts LabelPropagationOptions) (Partition, error) {
	defer metrics.Time("search.community.LabelPropagationCtx").Stop()
	labels, err := labelPropagation(ctx, c, opts)
	if err != nil {
		metrics.IncCounter("search.community.LabelPropagationCtx.errors", 1)
		return Partition{}, err
	}
	if labels == nil {
		return Partition{}, nil
	}
	return relabel(labels), nil
}

// LabelPropagationLabelsCtx runs [LabelPropagation] and returns the raw final
// labels instead of a compacted [Partition]: labels[v] is the NodeID whose
// initial label node v holds at the end, and -1 for a ghost slot. The slice
// has length c.MaxNodeID(), and is nil for an empty CSR.
//
// A node with no incident arc is not live and also reports -1; under the
// Graphalytics CDLP definition such an isolated vertex keeps its own
// identifier, so a caller validating against CDLP output maps -1 at a
// vertex's index back to that vertex.
//
// ctx.Err() is checked at every iteration boundary; on cancellation it
// returns (nil, ctx.Err()). Complexity and concurrency are those of
// [LabelPropagation].
func LabelPropagationLabelsCtx[W any](ctx context.Context, c *csr.CSR[W], opts LabelPropagationOptions) ([]int, error) {
	defer metrics.Time("search.community.LabelPropagationLabelsCtx").Stop()
	labels, err := labelPropagation(ctx, c, opts)
	if err != nil {
		metrics.IncCounter("search.community.LabelPropagationLabelsCtx.errors", 1)
		return nil, err
	}
	return labels, nil
}

// labelPropagation returns the raw labels of a run (nil for an empty CSR),
// with -1 on ghost slots.
func labelPropagation[W any](ctx context.Context, c *csr.CSR[W], opts LabelPropagationOptions) ([]int, error) {
	if opts.MaxIterations <= 0 {
		opts.MaxIterations = 16
	}
	maxID := int(c.MaxNodeID())
	if maxID == 0 {
		return nil, nil
	}
	verts := c.VerticesSlice()
	mask := c.LiveMask()
	labels := make([]int, maxID)
	// active holds the live nodes with at least one arc: the only ones whose
	// label can change.
	active := make([]int, 0, maxID)
	for i := range maxID {
		if !mask[i] {
			labels[i] = -1
			continue
		}
		labels[i] = i
		if verts[i+1] > verts[i] {
			active = append(active, i)
		}
	}
	edges := c.EdgesSlice()
	// counts is zero-initialised and touched records which labels were
	// counted, so the reset per node is O(distinct neighbour labels) rather
	// than O(maxID).
	counts := make([]int, maxID)
	touched := make([]int, 0, 32)
	if opts.Mode == LabelPropagationSynchronous {
		next := make([]int, maxID)
		copy(next, labels)
		for range opts.MaxIterations {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			changed := false
			for _, v := range active {
				touched = countLabels(verts, edges, labels, counts, touched[:0], v)
				best, bestCount := labels[v], 0
				for _, l := range touched {
					if n := counts[l]; n > bestCount || n == bestCount && l < best {
						best, bestCount = l, n
					}
					counts[l] = 0
				}
				next[v] = best
				if best != labels[v] {
					changed = true
				}
			}
			labels, next = next, labels
			if !changed {
				// labels == next == F(labels): every further iteration
				// returns the same labels.
				break
			}
		}
		return labels, nil
	}

	pcg := rand.NewPCG(opts.Seed, lpaStream)
	for range opts.MaxIterations {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Fisher-Yates shuffle: a fresh uniform update order (RAK step 3).
		for i := len(active) - 1; i > 0; i-- {
			j := boundedRand(pcg, uint64(i+1))
			active[i], active[j] = active[j], active[i]
		}
		changed := false
		for _, v := range active {
			touched = countLabels(verts, edges, labels, counts, touched[:0], v)
			best, bestCount, ties := -1, 0, 0
			for _, l := range touched {
				switch n := counts[l]; {
				case n > bestCount:
					best, bestCount, ties = l, n, 1
				case n == bestCount:
					ties++
				}
			}
			// Keep the current label when it is tied for the lead (so a
			// sweep with no change is exactly RAK step 5's stopping
			// condition); otherwise take a most frequent label uniformly
			// at random (RAK step 4), drawing only when several tie.
			cur := labels[v]
			if counts[cur] != bestCount {
				if ties > 1 {
					r := boundedRand(pcg, uint64(ties))
					for _, l := range touched {
						if counts[l] == bestCount {
							if r == 0 {
								best = l
								break
							}
							r--
						}
					}
				}
				labels[v] = best
				changed = true
			}
			for _, l := range touched {
				counts[l] = 0
			}
		}
		if !changed {
			break
		}
	}
	return labels, nil
}

// boundedRand returns a uniform integer in [0, n), n > 0, from p by Lemire's
// multiply-shift with rejection ("Fast Random Integer Generation in an
// Interval", ACM TOMACS 2019), calling the concrete *rand.PCG directly so the
// hot loop pays no interface dispatch.
func boundedRand(p *rand.PCG, n uint64) int {
	hi, lo := bits.Mul64(p.Uint64(), n)
	if lo < n {
		thresh := -n % n
		for lo < thresh {
			hi, lo = bits.Mul64(p.Uint64(), n)
		}
	}
	return int(hi)
}

// countLabels adds one vote per out-neighbour u of v for labels[u] to
// counts, appends every label it counts for the first time to touched, and
// returns touched. The caller resets counts for every label in touched. Every
// neighbour is live (it has an incident arc), so no live-mask test is needed.
func countLabels(verts []uint64, edges []graph.NodeID, labels, counts, touched []int, v int) []int {
	for _, w := range edges[verts[v]:verts[v+1]] {
		l := labels[w]
		if counts[l] == 0 {
			touched = append(touched, l)
		}
		counts[l]++
	}
	return touched
}

// relabel compacts the label values of live nodes into [0, K), in ascending
// label order. Ghost slots (label -1) remain -1. Every label is a NodeID
// below len(labels), so a dense remap slice replaces a map and a sort.
func relabel(labels []int) Partition {
	remap := make([]int, len(labels))
	for _, l := range labels {
		if l >= 0 {
			remap[l] = 1
		}
	}
	k := 0
	for l, used := range remap {
		if used != 0 {
			remap[l] = k
			k++
		}
	}
	out := make([]int, len(labels))
	for i, l := range labels {
		if l < 0 {
			out[i] = -1
			continue
		}
		out[i] = remap[l]
	}
	return Partition{Community: out, NumCommunities: k}
}

// Element sizes, in bytes, of the working arrays the store-backed entry
// points of this package declare to a working set.
const (
	stateWord = 8 // int, uint64, float64, graph.NodeID on 64-bit targets
	stateFlag = 1 // bool
)

// LabelPropagationStore is [LabelPropagationCtx] over the undirected
// projection of the paged store (the symmetric input that
// [LabelPropagation] documents), built from src through filter and run under the
// shared budget (D11a). Community labels are indexed by store node id.
//
// Working state reserved before the run: the live mask (n bytes); the label,
// active-list, count and next-label arrays and the relabel remap and output
// (8n bytes each); and the touched-label list, grown by append up to n.
//
// Errors: search.ErrNoBudget for a nil budget; an error wrapping
// memtrack.ErrPoolExhausted, with nothing allocated past the refusal, when
// budget refuses the projection or the working state; the projection's
// errors (cancellation, a revoked
// snapshot wrapping mvcc.ErrSnapshotTooOld, a nil kernel wrapping
// csr.ErrProjectionConfig); and the errors of [LabelPropagationCtx].
//
// Concurrency: safe to call concurrently with itself, with any other
// store-backed entry point and with writers of the store; the projection is
// private to the call and released, with the working-state reservation,
// before it returns. The result is not charged after return.
func LabelPropagationStore[W any](ctx context.Context, src storecsr.Source[W], filter storecsr.Filter,
	budget *memtrack.Account, opts LabelPropagationOptions) (Partition, error) {
	var out Partition
	err := storeproj.Run(ctx, src, filter, storeproj.Undirected, budget,
		func(c *csr.CSR[W], ws *storeproj.WorkingSet) {
			n, _, _ := storeproj.Dims(c)
			ws.Array(n, stateFlag+6*stateWord)
			ws.Grown(n, stateWord)
		},
		func(c *csr.CSR[W]) error {
			var rerr error
			out, rerr = LabelPropagationCtx(ctx, c, opts)
			return rerr
		})
	if err != nil {
		return Partition{}, err
	}
	return out, nil
}
