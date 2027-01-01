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
// exact at that instant. Of a larger one 8 are read, with the labels of their ends, then two more at a time and
// later a quarter more, up to 128, until they decide the question ([relTypeCount.decide]): most often the first
// ones do, some thirty reads of pages that are most often in the cache. The sample is kept as it is. A later question that it
// leaves open is answered from a new one of at least twice the size, so a type is drawn a few times at most.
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
// drawn, and each part gives one block at a random place, in an order that spreads any number of the
// first ones over the range. Every relationship is as likely as any
// other, old or new. Where the type has a sixteenth of the ids or more, a block is one id, whose record
// tells the type. Where it has fewer, a block is as many ids as hold one relationship on average. When
// the first blocks find few, the relationships lie together, and the token index says which
// parts of the range hold none ([relDraw.narrow]): the draw begins again in the others.
//
// # When
//
// A sample serves until the exact number of relationships of the type, or of nodes with the label,
// drifted from that at the sample by the bound of [statsSnapshotFresh] in the newest committed state.
// Then the next planning that asks takes a new one. So the plans of an engine stay as they are while the
// counts do. The estimate scales with the exact number of relationships that the statement sees.

import (
	"context"
	"math/bits"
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
	// relSampleDense: a type with at least one id in relSampleDense is drawn id by id. A record of another type
	// costs the look at one word of a page, a block of ids some four and what it holds, and the relationships of a
	// block count for one where they are alike.
	relSampleDense = 16
	// relSampleParts and relSampleRounds bound the search for the ids of a sparse type.
	relSampleParts  = 16
	relSampleRounds = 4
	// relSampleFirst is the effective size from which a sample answers, and at which a draw asks first
	// whether it does.
	relSampleFirst = 8
	// relSampleTry is the number of blocks of a sparse type after which a draw judges whether it has to
	// narrow the range first, and relSampleHits the number of them that must hold a relationship.
	relSampleTry  = 16
	relSampleHits = 4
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
	pairs []setPair  // the pairs of sets that the relationships join
	share relShare   // without the number of one label
	at    uint64     // timestamp of the snapshot it was drawn at
	known bool       // false when the draw says nothing of the type
	full  bool       // no draw would say more: it reached relSampleSize, read all or gave up

	nodes   sync.Map // label to the number of nodes with it at that snapshot, an int64
	counted atomic.Int32
}

// setPair is how many relationships of a sample go from a node with one label set to one with another.
type setPair struct {
	src, dst uint32
	n        int64
}

// holds returns for each label set whether it has label.
func (x *relSample) holds(buf []bool, label uint32) []bool {
	for _, set := range x.sets {
		_, has := slices.BinarySearch(set, label)
		buf = append(buf, has)
	}
	return buf
}

// at reports whether the relationships of p are at the nodes that k names, whose sets has tells.
func (p *setPair) at(k *relEndKey, has []bool) bool {
	if k.dir == count.In {
		return has[p.dst]
	}
	return has[p.src]
}

// estimate estimates the relationships of k's direction at the nodes with k's label, for a statement
// that sees rels of the type.
func (x *relSample) estimate(k relEndKey, rels int64) (relEstimate, bool) {
	if !x.known {
		return relEstimate{}, false
	}
	var buf [16]bool
	has := x.holds(buf[:0], k.label)
	n := int64(0)
	for i := range x.pairs {
		if x.pairs[i].at(&k, has) {
			n += x.pairs[i].n
		}
	}
	return x.share.estimate(n, rels, estSample), true
}

// apart estimates how many relationships are at a and not at b, and how many at b and not at a.
func (x *relSample) apart(a, b relEndKey, rels int64) (onlyA, onlyB relEstimate) {
	var bufA, bufB [16]bool
	hasA, hasB := x.holds(bufA[:0], a.label), x.holds(bufB[:0], b.label)
	nA, nB := int64(0), int64(0)
	for i := range x.pairs {
		p := &x.pairs[i]
		switch atA, atB := p.at(&a, hasA), p.at(&b, hasB); {
		case atA && !atB:
			nA += p.n
		case atB && !atA:
			nB += p.n
		}
	}
	return x.share.estimate(nA, rels, estSample), x.share.estimate(nB, rels, estSample)
}

// labelNodes is a label and the number of nodes with it that a statement sees.
type labelNodes struct {
	label uint32
	nodes int64
}

// freshAll reports whether the sample serves a state with rels relationships of the type and these nodes.
func (x *relSample) freshAll(ctx context.Context, k *kernel.Kernel, at []labelNodes, rels int64) (bool, error) {
	if !relCountFresh(rels, x.share.total) {
		return false, nil
	}
	for _, l := range at {
		if fresh, err := x.fresh(ctx, k, l.label, l.nodes); err != nil || !fresh {
			return false, err
		}
	}
	return true, nil
}

// fresh reports whether the number of nodes with label is now about what it was at the sample.
func (x *relSample) fresh(ctx context.Context, k *kernel.Kernel, label uint32, nodes int64) (bool, error) {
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

// take returns a sample of the type for a statement that sees rels relationships of it and the nodes of
// at. It is the kept one when that is fresh and full, or enough says that it will do; otherwise it draws
// one. It returns nil when there is none that is fresh for the statement. An error is that of a read, or
// of ctx; the draw then leaves nothing.
func (r *relSampler) take(ctx context.Context, pg *paged.Graph[string, float64], relType uint32, rels int64, at []labelNodes, enough func(*relSample) bool) (*relSample, error) {
	for waited := false; ; {
		x := r.get(relType)
		least := float64(relSampleFirst)
		if x != nil {
			fresh, err := x.freshAll(ctx, pg.Kernel(), at, rels)
			if err != nil {
				return nil, err
			}
			if fresh {
				if x.full || enough(x) {
					return x, nil
				}
				least = 2 * x.share.effective
			}
		}
		if due, err := r.due(ctx, pg, x, relType, at, least > relSampleFirst); err != nil || !due {
			return nil, err
		}
		done, mine := r.claim(relType, x)
		switch {
		case done == nil:
			continue // another draw has just ended
		case !mine && !waited:
			select {
			case <-done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			waited = true
			continue
		}
		// Whoever waited once and found nothing, because that draw failed or was cancelled, draws
		// for itself and waits no more.
		x, err := r.draw(ctx, pg, relType, least, enough, done, mine)
		if err != nil {
			return nil, err
		}
		if fresh, err := x.freshAll(ctx, pg.Kernel(), at, rels); err != nil || !fresh {
			return nil, err
		}
		return x, nil
	}
}

// due reports whether the newest committed state asks for another sample than x, which is nil when there is
// none; larger says that x serves the statement and is too small. A statement whose own snapshot or own
// writes x does not fit does not ask for one: the next statement would have to draw again.
func (r *relSampler) due(ctx context.Context, pg *paged.Graph[string, float64], x *relSample, relType uint32, at []labelNodes, larger bool) (bool, error) {
	if x == nil || larger {
		return true, nil // the draw counts the relationships itself, and is done at once when there are none
	}
	cc := pg.Kernel().Counts(mvcc.Snapshot{StartTS: pg.Components().Clock.ReadTS()}, nil)
	rels, exact, err := cc.Relationships(ctx, relType)
	if err != nil || !exact || rels == 0 {
		return false, err
	}
	now := make([]labelNodes, len(at))
	for i, l := range at {
		if l.nodes, exact, err = cc.Nodes(ctx, l.label); err != nil || !exact || l.nodes == 0 {
			return false, err
		}
		now[i] = l
	}
	fresh, err := x.freshAll(ctx, pg.Kernel(), now, rels)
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
	if running := r.taking[relType]; running != nil {
		return running, false
	}
	if r.taking == nil {
		r.taking = map[uint32]chan struct{}{}
	}
	done = make(chan struct{})
	r.taking[relType] = done
	return done, true
}

// draw takes a sample of relType at the newest committed state and keeps it ([drawRelSample]). mine says that done is the
// channel of this draw, which its end closes, a panic included.
func (r *relSampler) draw(ctx context.Context, pg *paged.Graph[string, float64], relType uint32, least float64, enough func(*relSample) bool, done chan struct{}, mine bool) (*relSample, error) {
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
	x, err := drawRelSample(ctx, pg, relType, mvcc.Snapshot{StartTS: snap.StartTS()}, least, enough)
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
	k       *kernel.Kernel
	rc      *kernel.RelCursor
	ids     *kernel.LabelScanCursor // of the type
	sets    *labelSets
	out     *relSample
	ranges  []idRange // that hold every relationship of the type
	relType uint32
	labels  int // of the first counted sets met
	counted int
	squares int64 // sum of the squares of what the blocks held

	least  float64               // the effective size at which enough is asked next
	enough func(*relSample) bool // nil for a full draw
}

// drawRelSample draws a sample of relType at s. It ends when enough says that the sample will do, which it
// asks at an effective size of least and again after each two more, later each quarter more; for a nil enough it goes on to the full size.
func drawRelSample(ctx context.Context, pg *paged.Graph[string, float64], relType uint32, s mvcc.Snapshot, least float64, enough func(*relSample) bool) (*relSample, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	k := pg.Kernel()
	x := &relSample{at: s.StartTS, full: true}
	total, exact, err := k.Counts(s, nil).Relationships(ctx, relType)
	if err != nil || !exact || total == 0 {
		return x, err
	}
	x.share.total = total
	d := &relDraw{ctx: ctx, s: s, k: k, rc: k.RelCursor(), ids: k.LabelScanCursor(), sets: newLabelSets(ctx, k, s, relSampleNodes), out: x, relType: relType, least: least, enough: enough}
	defer d.rc.Close()
	defer d.ids.Close()
	defer d.sets.close()
	if total <= relSampleSize {
		_, err = d.block(idRange{})
		x.share.complete = x.share.sampled == total
	} else {
		d.ranges = []idRange{{lo: 1, hi: pg.Components().RelIDs.HighWater()}}
		rng := rand.New(rand.NewPCG(s.StartTS, uint64(relType))) //nolint:gosec // G404: sampling, not security
		var clustered bool
		if clustered, err = d.spread(uint64(total), rng, true); err == nil && clustered {
			if err = d.narrow(uint64(total)); err == nil {
				d.squares, x.share.sampled = 0, 0
				x.pairs = x.pairs[:0]
				_, err = d.spread(uint64(total), rng, false)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	d.settle()
	return x, nil
}

// settle makes the sample say what was drawn so far.
func (d *relDraw) settle() {
	x := d.out
	x.sets = d.sets.sets
	x.share.effective = effectiveSize(x.share.sampled, d.squares)
	x.known = !d.over() && (x.share.complete || x.share.effective >= relSampleFirst)
}

// decided reports whether the draw can end before its full size.
func (d *relDraw) decided() bool {
	if d.enough == nil || effectiveSize(d.out.share.sampled, d.squares) < d.least {
		return false
	}
	d.settle()
	if d.out.known && d.enough(d.out) {
		d.out.full = false
		return true
	}
	d.least = max(d.least+2, d.least*1.25)
	return false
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

// spread draws blocks at random places, one from each of as many equal parts of the ranges, until all
// are drawn or the draw is decided. Where try is set and the type is sparse, it ends early and reports
// true when the first blocks find that the relationships lie together.
func (d *relDraw) spread(total uint64, rng *rand.Rand, try bool) (clustered bool, err error) {
	size := d.size()
	if size == 0 {
		return false, nil // nothing was found: the draw says nothing
	}
	block, blocks := uint64(1), (relSampleSize*size+total-1)/total
	if total*relSampleDense < size {
		block, blocks = size/total, relSampleSize
	} else {
		try = false
	}
	units := (size + block - 1) / block
	blocks = min(blocks, units)
	// The parts are taken in the order of their bits read backwards, so that the first ones, however
	// many are drawn, come from all of the range.
	shift := bits.LeadingZeros64(blocks - 1)
	n, hits := uint64(0), 0
	for turn := uint64(0); n < blocks; turn++ {
		i := uint64(0)
		if blocks > 1 {
			i = bits.Reverse64(turn) >> shift
		}
		if i >= blocks {
			continue
		}
		if n%16 == 0 {
			if err := d.ctx.Err(); err != nil {
				return false, err
			}
		}
		n++
		from, to := i*units/blocks, (i+1)*units/blocks
		r := d.at((from + rng.Uint64N(to-from)) * block)
		held := int64(0)
		if block == 1 {
			relType, err := d.k.RelTypeInSlot(d.ctx, r.lo)
			found := false
			if err == nil && relType == d.relType {
				found, err = d.rc.Single(d.ctx, d.s, r.lo)
			}
			if err != nil {
				return false, err
			}
			if found {
				held = 1
				if err := d.take(); err != nil {
					return false, err
				}
			}
		} else {
			r.hi = min(r.hi, r.lo+block)
			if held, err = d.block(r); err != nil {
				return false, err
			}
		}
		d.squares += held * held
		if held > 0 {
			hits++
		}
		if try && n == relSampleTry && hits < relSampleHits {
			return true, nil
		}
		if d.over() || held > 0 && d.decided() {
			return false, nil
		}
	}
	return false, nil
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
	for ; d.counted < len(d.sets.sets); d.counted++ {
		d.labels += len(d.sets.sets[d.counted])
	}
	i := slices.IndexFunc(d.out.pairs, func(p setPair) bool { return p.src == src && p.dst == dst })
	if i < 0 {
		i = len(d.out.pairs)
		d.out.pairs = append(d.out.pairs, setPair{src: src, dst: dst})
	}
	d.out.pairs[i].n++
	d.out.share.sampled++
	return nil
}
