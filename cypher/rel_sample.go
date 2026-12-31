package cypher

// rel_sample.go — the sample of the relationships of one type that a planning takes for itself
// (rmp #4247).
//
// A decision that needs D(label, type, direction) finds it in the statistics of the last
// [Engine.RefreshStatistics] (rel_stats.go) while they are fresh, and else in a sample of the
// type that the engine keeps. When there is none that is fresh, the planning takes one.
//
// # The size
//
// A type with at most relSampleSize (128) relationships is read whole, and its answers are
// exact at that instant. Of a larger one about 128 are read, with the labels of their ends: a
// few hundred reads of pages that are most often in the cache.
//
// # The error
//
// Each number comes with the Wilson interval of two standard errors of its share, some 95 in 100.
// For 128 relationships it is at most 9 points of 100 to each side; a label that the sample
// never met is on fewer than 3.1 in 100. So the anchor swap, which wants twice the gain at the
// ends of the intervals that speak against it, goes from a label with 12 in 100 of the
// relationships to one with none.
// Relationships drawn from one block of ids may be alike, since they were created together: the
// interval then counts as if those of a block were one ([effectiveSize]).
//
// # The choice
//
// The sample covers the whole range of ids: it is cut into as many equal parts as blocks are
// drawn, and each part gives one block at a random place. Every relationship is as likely as any
// other, old or new. Where the type has a quarter of the ids or more, a block is one id, whose record
// tells the type. Where it has fewer, the token index of the type first says which parts of the range
// hold none ([relDraw.narrow]), so relationships that were loaded together are found, and if the
// rest is still sparse, a block is as many ids as hold one relationship on average.
//
// # When
//
// A sample serves until the exact number of relationships of the type, or of nodes with the label,
// drifted from that at the sample by the bound of [statsSnapshotFresh] in the newest committed state.
// Then the next planning that asks takes a new one. So the plans of an engine stay as they are while the
// counts do. The estimate scales with the exact number of relationships that the statement sees.

import (
	"context"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
)

const (
	// relSampleSize is the number of relationships that a sample aims at.
	relSampleSize = 128
	// relSampleMost ends a draw whose blocks hold far more than expected: the relationships are too
	// unevenly spread to say anything of the type in this time.
	relSampleMost = 4 * relSampleSize
	// relSampleDense: a type with at least one id in relSampleDense is drawn id by id.
	relSampleDense = 4
	// relSampleParts and relSampleRounds bound the search for the ids of a sparse type.
	relSampleParts  = 16
	relSampleRounds = 4
	// relSampleLabels bounds the labels that a sample holds, over its distinct sets of labels.
	relSampleLabels = 1 << 14
	// relSampleNodes is the number of nodes whose labels a draw remembers.
	relSampleNodes = 1 << 6
	// relSampleTypes bounds the types that an engine keeps a sample of, and relSampleCounted the
	// labels whose number of nodes one sample keeps.
	relSampleTypes   = 1 << 10
	relSampleCounted = 1 << 10
)

// relSample is what one draw found of a type. It is safe for concurrent use.
type relSample struct {
	sets  [][]uint32 // the distinct label sets of the ends, each ascending
	ends  []setEnds  // of each set
	share relShare   // without the number of one label
	at    uint64     // timestamp of the snapshot it was drawn at
	known bool       // false when the draw says nothing of the type

	nodes   sync.Map // label to the number of nodes with it at that snapshot, an int64
	counted atomic.Int32
}

// setEnds is how many relationships of a sample start and end at nodes with one label set.
type setEnds struct{ out, in int64 }

// estimate estimates the relationships of k's direction at the nodes with k's label, for a statement
// that sees rels of the type.
func (x *relSample) estimate(k relEndKey, rels int64) (relEstimate, bool) {
	if !x.known {
		return relEstimate{}, false
	}
	n := int64(0)
	for i, set := range x.sets {
		if _, has := slices.BinarySearch(set, k.label); !has {
			continue
		}
		if k.dir == count.In {
			n += x.ends[i].in
		} else {
			n += x.ends[i].out
		}
	}
	return x.share.estimate(n, rels, estSample), true
}

// fresh reports whether the sample serves a state with rels relationships of the type and nodes nodes
// with label.
func (x *relSample) fresh(ctx context.Context, k *kernel.Kernel, label uint32, nodes, rels int64) (bool, error) {
	if !relCountFresh(rels, x.share.total) {
		return false, nil
	}
	if then, ok := x.nodes.Load(label); ok {
		return relCountFresh(nodes, then.(int64)), nil //nolint:forcetypeassert // only int64 is stored
	}
	// The counter still answers at the snapshot of the sample unless it changed long since.
	then, exact, err := k.Counts(mvcc.Snapshot{StartTS: x.at}, nil).Nodes(ctx, label)
	if err != nil || !exact || x.counted.Load() >= relSampleCounted {
		return false, err
	}
	if _, had := x.nodes.LoadOrStore(label, then); !had {
		x.counted.Add(1)
	}
	return relCountFresh(nodes, then), nil
}

// relSampler keeps the newest sample of each type that a planning of one engine asked for. The zero
// value is ready. It is safe for concurrent use: a planning that finds a fresh sample takes no lock,
// and of several that need one at a time, one draws it and the others wait for that one.
type relSampler struct {
	kept   atomic.Pointer[map[uint32]*relSample] // replaced as a whole, under mu
	mu     sync.Mutex
	taking map[uint32]chan struct{} // closed when the draw of the type ends
	drawn  atomic.Uint64            // draws that ended well, for tests
}

func (r *relSampler) get(relType uint32) *relSample {
	if m := r.kept.Load(); m != nil {
		return (*m)[relType]
	}
	return nil
}

// ends estimates k for a statement that sees nodes nodes with the label and rels relationships of the
// type. It draws a sample when the kept one is not fresh. ok is false when there is no estimate. An error
// is that of a read, or of ctx; the draw then leaves nothing.
func (r *relSampler) ends(ctx context.Context, pg *paged.Graph[string, float64], k relEndKey, nodes, rels int64) (est relEstimate, ok bool, err error) {
	for waited := false; ; {
		x := r.get(k.relType)
		if x != nil {
			if fresh, err := x.fresh(ctx, pg.Kernel(), k.label, nodes, rels); err != nil {
				return relEstimate{}, false, err
			} else if fresh {
				est, ok = x.estimate(k, rels)
				return est, ok, nil
			}
		}
		if due, err := r.due(ctx, pg, x, k); err != nil || !due {
			return relEstimate{}, false, err
		}
		done, mine := r.claim(k.relType, x)
		switch {
		case done == nil:
			continue // another draw has just ended
		case !mine && !waited:
			select {
			case <-done:
			case <-ctx.Done():
				return relEstimate{}, false, ctx.Err()
			}
			waited = true
			continue
		}
		// Whoever waited once and found nothing, because that draw failed or was cancelled, draws
		// for itself and waits no more.
		if x, err = r.draw(ctx, pg, k.relType, done, mine); err != nil {
			return relEstimate{}, false, err
		}
		fresh, err := x.fresh(ctx, pg.Kernel(), k.label, nodes, rels)
		if err != nil || !fresh {
			return relEstimate{}, false, err
		}
		est, ok = x.estimate(k, rels)
		return est, ok, nil
	}
}

// due reports whether the newest committed state asks for another sample than x, which is nil when there is
// none. A statement whose own snapshot or own writes x does not fit does not ask for one: the next
// statement would have to draw again.
func (r *relSampler) due(ctx context.Context, pg *paged.Graph[string, float64], x *relSample, k relEndKey) (bool, error) {
	cc := pg.Kernel().Counts(mvcc.Snapshot{StartTS: pg.Components().Clock.ReadTS()}, nil)
	rels, exact, err := cc.Relationships(ctx, k.relType)
	if err != nil || !exact || rels == 0 {
		return false, err
	}
	nodes, exact, err := cc.Nodes(ctx, k.label)
	if err != nil || !exact || nodes == 0 {
		return false, err
	}
	if x == nil {
		return true, nil
	}
	fresh, err := x.fresh(ctx, pg.Kernel(), k.label, nodes, rels)
	return !fresh, err
}

// claim returns the channel of the draw of relType that runs now, or of one that the caller is to make
// (mine). It is nil when the kept sample is no longer x, which the caller judged.
func (r *relSampler) claim(relType uint32, x *relSample) (done chan struct{}, mine bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.get(relType) != x {
		return nil, false
	}
	if done = r.taking[relType]; done != nil {
		return done, false
	}
	if r.taking == nil {
		r.taking = map[uint32]chan struct{}{}
	}
	done = make(chan struct{})
	r.taking[relType] = done
	return done, true
}

// draw takes a sample of relType at the newest committed state and keeps it. mine says that done is the
// channel of this draw, which its end closes, a panic included.
func (r *relSampler) draw(ctx context.Context, pg *paged.Graph[string, float64], relType uint32, done chan struct{}, mine bool) (*relSample, error) {
	if mine {
		defer func() {
			r.mu.Lock()
			delete(r.taking, relType)
			r.mu.Unlock()
			close(done)
		}()
	}
	snap := pg.BeginRead()
	defer pg.EndRead(snap)
	x, err := drawRelSample(ctx, pg, relType, mvcc.Snapshot{StartTS: snap.StartTS()})
	if err != nil {
		return nil, err
	}
	cmetrics.IncCounter(relSampleMetric, 1)
	r.drawn.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	if old := r.get(relType); old != nil && old.at > x.at {
		return x, nil
	}
	next := map[uint32]*relSample{}
	if m := r.kept.Load(); m != nil && len(*m) < relSampleTypes {
		for t, s := range *m {
			next[t] = s
		}
	}
	next[relType] = x
	r.kept.Store(&next)
	return x, nil
}

// idRange is the relationship ids in [lo, hi).
type idRange struct{ lo, hi uint64 }

// relDraw is one draw.
type relDraw struct {
	ctx     context.Context //nolint:containedctx // of one call
	s       mvcc.Snapshot
	rc      *kernel.RelCursor
	ids     *kernel.LabelScanCursor // of the type
	sets    *labelSets
	out     *relSample
	ranges  []idRange // that hold every relationship of the type
	relType uint32
	labels  int   // of the sets met
	squares int64 // sum of the squares of what the blocks held
}

// drawRelSample draws a sample of relType at s.
func drawRelSample(ctx context.Context, pg *paged.Graph[string, float64], relType uint32, s mvcc.Snapshot) (*relSample, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	k := pg.Kernel()
	x := &relSample{at: s.StartTS}
	total, exact, err := k.Counts(s, nil).Relationships(ctx, relType)
	if err != nil || !exact || total == 0 {
		return x, err
	}
	x.share.total = total
	d := &relDraw{ctx: ctx, s: s, rc: k.RelCursor(), ids: k.LabelScanCursor(), sets: newLabelSets(ctx, k, s, relSampleNodes), out: x, relType: relType}
	defer d.rc.Close()
	defer d.ids.Close()
	defer d.sets.close()
	if total <= relSampleSize {
		_, err = d.block(idRange{})
		x.share.complete = x.share.sampled == total
	} else {
		d.ranges = []idRange{{lo: 1, hi: pg.Components().RelIDs.HighWater()}}
		if err = d.narrow(uint64(total)); err == nil { //nolint:gosec // G115: a count is not negative
			err = d.spread(uint64(total), rand.New(rand.NewPCG(s.StartTS, uint64(relType)))) //nolint:gosec // G115 as above, G404: sampling, not security
		}
	}
	if err != nil {
		return nil, err
	}
	x.sets = d.sets.sets
	x.share.effective = effectiveSize(x.share.sampled, d.squares)
	x.known = !d.over() && x.share.known()
	return x, nil
}

// over reports whether the draw met more than a sample may hold.
func (d *relDraw) over() bool {
	return d.out.share.sampled > relSampleMost || d.labels > relSampleLabels
}

func (d *relDraw) size() (n uint64) {
	for _, r := range d.ranges {
		n += r.hi - r.lo
	}
	return n
}

// at returns the ids of the ranges from the place off on, up to the end of the range it is in.
func (d *relDraw) at(off uint64) idRange {
	for _, r := range d.ranges {
		if n := r.hi - r.lo; off >= n {
			off -= n
			continue
		}
		return idRange{lo: r.lo + off, hi: r.hi}
	}
	return idRange{}
}

// narrow cuts the ranges into parts and drops those without a relationship of the type, until
// the total of them has its share of the ids that relSampleDense asks for, or dropping does not halve
// the ids any more.
func (d *relDraw) narrow(total uint64) error {
	for range relSampleRounds {
		size := d.size()
		if total*relSampleDense >= size {
			return nil
		}
		if err := d.ctx.Err(); err != nil {
			return err
		}
		part := (size + relSampleParts - 1) / relSampleParts
		var kept []idRange
		for off := uint64(0); off < size; {
			r := d.at(off)
			r.hi = min(r.hi, r.lo+part)
			off += r.hi - r.lo
			d.ids.InitRelType(d.ctx, d.s, d.relType, r.lo, r.hi)
			switch holds := d.ids.Next(); {
			case d.ids.Err() != nil:
				return d.ids.Err()
			case !holds:
			case len(kept) > 0 && kept[len(kept)-1].hi == r.lo:
				kept[len(kept)-1].hi = r.hi
			default:
				kept = append(kept, r)
			}
		}
		d.ranges = kept
		if d.size()*2 > size {
			return nil
		}
	}
	return nil
}

// spread draws blocks at random places, one from each of as many equal parts of the ranges.
func (d *relDraw) spread(total uint64, rng *rand.Rand) error {
	size := d.size()
	if size == 0 {
		return nil // nothing was found: the draw says nothing
	}
	block, blocks := uint64(1), (relSampleSize*size+total-1)/total
	if total*relSampleDense < size {
		block, blocks = size/total, relSampleSize
	}
	units := (size + block - 1) / block
	blocks = min(blocks, units)
	for i := range blocks {
		if i%16 == 0 {
			if err := d.ctx.Err(); err != nil {
				return err
			}
		}
		from, to := i*units/blocks, (i+1)*units/blocks
		r := d.at((from + rng.Uint64N(to-from)) * block)
		n := int64(0)
		if block == 1 {
			found, err := d.rc.Single(d.ctx, d.s, r.lo)
			if err != nil {
				return err
			}
			if found && d.rc.Type() == d.relType {
				n = 1
				if err := d.take(); err != nil {
					return err
				}
			}
		} else {
			r.hi = min(r.hi, r.lo+block)
			var err error
			if n, err = d.block(r); err != nil {
				return err
			}
		}
		d.squares += n * n
		if d.over() {
			return nil
		}
	}
	return nil
}

// block takes the relationships of the type with ids in r, all of them for the zero r, and returns
// their number. It stops when the draw is over.
func (d *relDraw) block(r idRange) (n int64, err error) {
	d.ids.InitRelType(d.ctx, d.s, d.relType, r.lo, r.hi)
	for !d.over() && d.ids.Next() {
		found, err := d.rc.Single(d.ctx, d.s, d.ids.ID())
		if err != nil {
			return n, err
		}
		if !found {
			continue
		}
		if err := d.take(); err != nil {
			return n, err
		}
		n++
	}
	return n, d.ids.Err()
}

// take adds the relationship that rc stands on.
func (d *relDraw) take() error {
	src, err := d.sets.of(d.ctx, d.rc.Source())
	if err != nil {
		return err
	}
	dst, err := d.sets.of(d.ctx, d.rc.Target())
	if err != nil {
		return err
	}
	for n := len(d.out.ends); n < len(d.sets.sets); n++ {
		d.labels += len(d.sets.sets[n])
		d.out.ends = append(d.out.ends, setEnds{})
	}
	d.out.ends[src].out++
	d.out.ends[dst].in++
	d.out.share.sampled++
	return nil
}
