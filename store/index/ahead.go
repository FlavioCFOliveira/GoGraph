package index

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/maphash"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// Kept knowledge of the versions a snapshot may still need (rmp #4018, #4059).
//
// Purge removes an entry when no version from the head down to v(M), the newest one every
// reader sees, holds it (purge.go). Without a long reader that is a version or two. Behind a
// long reader, or under a transaction that writes one entity again and again, it is a long way
// to walk for each purged version. An [ahead] keeps what one walk learnt.
//
// # What is kept
//
// For an entry e, the death of the last version that holds it: the commit timestamp of the
// transaction that replaced that version. A version with a death at or below M is seen by no
// reader; so e is needed if and only if its death is above M. The versions of one transaction
// that replaced each other have its commit timestamp as their death, so they need no order.
//
// The death of a version is final when the version that replaced it is committed. Such versions
// are settled: nothing changes or frees them but purge, which is this goroutine. The three kinds
// of versions that are not settled are treated apart:
//
//   - the head: read by every purge, as its writer may change it in place;
//   - the older versions of the transaction in flight at the head: they do not change, and they
//     vanish together when it rolls back. Their entries carry its transaction id, which counts
//     as long as it is in flight. Once it has committed they are read again, as settled ones;
//   - the newest committed version: read by every purge.
//
// # Why no entry is removed too early
//
// The walk of a purge begins at the head and reads every version until it meets base, the newest
// settled version read before. It knows base by its undo pointer, which is not used again while
// the writer of base is not purged: purge has purged no writer above M, and an ahead whose base
// was committed at or below M is dropped. From base down to v(M) every version was read, and the
// death of its entries noted. The entries of a version depend on the registered indexes, so an
// ahead belongs to one catalogue.
//
// # Why no entry stays
//
// An entry that is kept is held by a version some reader may need or by one in flight. The first
// is purged later than the version at hand, and its entries are looked at then. For the second,
// rollback removes what it added and purge checks again what it found present (purge.go).
//
// # Bound
//
// An ahead that knows all entries of the versions it covers is complete. When they are too many
// it knows only those purge will ask about next, the entries of the versions just above the one
// being purged; for more it is made anew. The entries over all entities are bounded by maxAhead,
// some 10 MiB, of which each gets a share. A walk over n versions then serves as many purges as a
// share holds entries, so the cost of a purge is constant as long as the versions behind the
// reader are not many times maxAhead.

const (
	// maxAhead bounds the entries kept over all entities, minAhead is the least share of one.
	maxAhead, minAhead = 1 << 18, 64
	// maxAheads bounds the number of entities.
	maxAheads = maxAhead / minAhead
	// aheadAfter is the number of settled versions a purge reads under the stripe of the
	// entity; for more it notes them in an ahead first, without the stripe.
	aheadAfter = 8
)

// errAhead reports that the walk is too long to repeat: the settled versions are to be read into
// an ahead first ([Purger.lookAhead]).
var errAhead = errors.New("index: many versions to look at")

// entityKey names an entity.
type entityKey struct {
	id uint64
	e  Entity
	// recheck: an ahead for the entry of a re-check beside one that knows only the entries
	// purge will ask about.
	recheck bool
}

func (e Entity) target() undo.TargetKind {
	if e == EntityRel {
		return undo.TargetRel
	}
	return undo.TargetNode
}

// need tells which versions need an entry.
type need struct {
	death uint64 // of the last settled version that holds it; 0 for none
	fly   uint64 // the transaction in flight a version of which held it; 0 for none
}

// version names a version by the pointer of the undo record its write made.
type version struct {
	ptr   undo.Ptr
	stamp uint64
}

func versionOf(h record.Header) version { return version{ptr: h.UndoPtr, stamp: h.Stamp} }

// ahead is what purge knows of the versions of one entity above v(M).
type ahead struct {
	cat      *catalog
	needs    map[uint64]need // by entry hash
	complete bool            // an entry that is not in needs is held by no version read
	base     version         // the newest settled version read
	// The transaction in flight: its newest version read but the head, and the header of its
	// first one, below which the newest committed version lies.
	fly      uint64
	flyTop   undo.Ptr
	flyFirst record.Header
	// A walk over settled versions that is not done yet: the version whose predecessor is
	// next, and the version that becomes base.
	walking bool
	at      record.Header
	top     version
	used    uint64
}

func newAhead(cat *catalog) *ahead {
	return &ahead{cat: cat, complete: true, needs: make(map[uint64]need)}
}

// aheads is the set of them. It belongs to the purge goroutine.
type aheads struct {
	kept map[entityKey]*ahead
	n    int // entries over kept
	max  int // bound of n, maxAhead but in tests
	tick uint64
	// crowd is the number of entities that did not fit at the last eviction, at tick crowded:
	// each gets a share of so many. Without it two entities that need more than half each
	// would drop one another for ever, and every purge would read all versions again.
	crowd   int
	crowded uint64
}

func (s *aheads) drop(k entityKey) {
	if a := s.kept[k]; a != nil {
		s.n -= len(a.needs)
		delete(s.kept, k)
	}
}

// put keeps a as the ahead of k.
func (s *aheads) put(k entityKey, a *ahead) {
	s.drop(k)
	if len(s.kept) >= maxAheads {
		for o := range s.kept { // any of them
			s.drop(o)
			break
		}
	}
	if s.kept == nil {
		s.kept = make(map[entityKey]*ahead)
	}
	s.kept[k] = a
	s.n += len(a.needs)
}

// share is the number of entries an entity may have now.
func (s *aheads) share() int {
	if s.tick-s.crowded > maxAhead {
		s.crowd = 0 // that was long ago
	}
	return max(s.max/max(len(s.kept), s.crowd, 1), min(minAhead, s.max))
}

// room makes room for n entries more in the ahead of k and reports whether there is: it drops
// those that purge has not asked for a while, or else the ones above their share.
func (s *aheads) room(k entityKey, n int) bool {
	for s.n+n > s.max {
		if !s.evict(k) {
			return false
		}
	}
	return true
}

func (s *aheads) evict(k entityKey) bool {
	var victim entityKey
	most, idle := -1, false
	for o, b := range s.kept {
		old := s.tick-b.used > uint64(4*len(s.kept)+1024)
		if o != k && (old && !idle || old == idle && len(b.needs) > most) {
			victim, most, idle = o, len(b.needs), old
		}
	}
	if most < 0 || !idle && most <= s.share() {
		return false
	}
	if !idle {
		s.crowd, s.crowded = max(s.crowd, len(s.kept)), s.tick
	}
	s.drop(victim)
	return true
}

// alive reports whether v may still be met in the chain as the version it was, for a purge that
// has purged no writer above oldest: its writer is not purged, so its pointer is not used again.
//
// No test fails without this check: it takes a pointer that is used again by the same entity at the
// right moment. It stands on the reasoning at the top of this file (rmp #4059).
func (p *Purger) alive(v version, oldest uint64) bool {
	if v.stamp < mvcc.TxIDBase {
		return v.stamp > oldest
	}
	st, ts := p.x.status.Resolve(v.stamp)
	return st == mvcc.StatusCommitted && ts > oldest
}

// inFlight reports whether the transaction of stamp has not ended.
func (p *Purger) inFlight(stamp uint64) bool {
	st, _ := p.x.status.Resolve(stamp)
	return stamp >= mvcc.TxIDBase && (st == mvcc.StatusActive || st == mvcc.StatusAborting)
}

// aheadOf returns the ahead of k that a purge with the bound oldest may use, or nil.
func (p *Purger) aheadOf(k entityKey, cat *catalog, oldest uint64) *ahead {
	if p.ahead.max = maxAhead; p.x.seam.ahead.Load() > 0 {
		p.ahead.max = int(p.x.seam.ahead.Load())
	}
	a := p.ahead.kept[k]
	if a == nil {
		return nil
	}
	if a.cat != cat || !a.base.ptr.IsNull() && !p.alive(a.base, oldest) {
		p.ahead.drop(k)
		return nil
	}
	p.ahead.tick++
	a.used = p.ahead.tick
	if a.fly != 0 && !p.inFlight(a.fly) {
		a.fly, a.flyTop = 0, 0
	}
	return a
}

// note notes the entries gathered from a version of the entity k in a: death is the commit
// timestamp of the writer that replaced it, or fly the transaction in flight that wrote it. It
// returns false when a is complete and has no room for them.
func (p *Purger) note(k entityKey, a *ahead, death, fly uint64) bool {
	for _, e := range p.gathered {
		n, ok := a.needs[e]
		if !ok {
			if !a.complete {
				continue
			}
			if len(a.needs) >= p.ahead.share() || !p.ahead.room(k, 1) {
				return false
			}
			p.ahead.n++
		}
		if fly != 0 {
			n.fly = fly
		}
		n.death = max(n.death, death)
		a.needs[e] = n
	}
	return true
}

// ask justifies the candidates with a and reports whether a can answer for all of them.
func (p *Purger) ask(a *ahead, oldest uint64) bool {
	for i := range p.cands {
		c := &p.cands[i]
		if !c.live {
			continue
		}
		n, ok := a.needs[p.candHash(c)]
		if !ok && !a.complete {
			return false
		}
		if n.death > oldest || n.fly != 0 && mvcc.SameTx(n.fly, a.fly) {
			c.live = false
		}
	}
	return true
}

func (p *Purger) candHash(c *cand) uint64 {
	return p.entryHash(c.p, c.token, p.arena[c.off:c.off+c.n], c.over)
}

// lookAhead reads the settled versions of entity k from the version below from, a committed one,
// down to what its ahead knows or to v(oldest), and notes them; with a zero from it only makes an
// ahead that knows the candidates. It holds no stripe: nothing but purge changes these versions.
// rec is the record being purged, nil in a re-check. When a walk is interrupted by an error the
// next call goes on with it.
func (p *Purger) lookAhead(ctx context.Context, k entityKey, cat *catalog, rec *undo.Record, from record.Header, oldest uint64) error {
	p.forgetSeen()
	a := p.aheadOf(k, cat, oldest)
	if !from.InUse() {
		_, err := p.partial(ctx, k, cat, rec)
		return err
	}
	switch {
	case a == nil:
		a = newAhead(cat)
		p.ahead.put(k, a)
	case !a.walking && !p.ask(a, oldest):
		// The entries purge asked about were not known: the next ones.
		var err error
		if a, err = p.partial(ctx, k, cat, rec); err != nil {
			return err
		}
	}
	for {
		full, err := p.lookOver(ctx, k, a, from, oldest)
		if err != nil {
			return err
		}
		if p.x.cat.Load() != cat {
			p.ahead.drop(k)
			return errHeadMoved
		}
		if !full {
			return nil
		}
		if a, err = p.partial(ctx, k, cat, rec); err != nil {
			return err
		}
	}
}

// partial makes an ahead for k that knows the candidates and the entries of the versions purge
// will retire next, as many as fit in half a share.
func (p *Purger) partial(ctx context.Context, k entityKey, cat *catalog, rec *undo.Record) (*ahead, error) {
	p.ahead.drop(k)
	a := &ahead{cat: cat, needs: make(map[uint64]need)}
	for i := range p.cands {
		a.needs[p.candHash(&p.cands[i])] = need{}
	}
	p.ahead.put(k, a) // it counts for the share
	most := p.ahead.share() / 2
	if !p.ahead.room(k, most) {
		most = max(p.ahead.max-p.ahead.n, 1)
	}
	for n := most / max(len(p.cands), 1); rec != nil && n > 0; n /= 2 {
		s, ok := p.paths.Above(rec, n)
		if !ok {
			break
		}
		known := make(map[uint64]need, n)
		fits, err := p.known(ctx, k, rec, s.Ptr, s.Tx, known, most)
		if err != nil {
			return nil, err
		}
		if fits {
			for e := range a.needs {
				known[e] = need{}
			}
			p.ahead.n += len(known) - len(a.needs)
			a.needs = known
			break
		}
	}
	return a, nil
}

// known puts the entries of the versions that the records from at down to rec replaced into to. It
// returns false when they are more than most.
func (p *Purger) known(ctx context.Context, k entityKey, rec *undo.Record, at undo.Ptr, by uint64, to map[uint64]need, most int) (bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		p.walked.Add(1)
		p.x.seam.looked.Add(1)
		u, err := p.x.undo.Read(ctx, at, undo.Expect{Kind: undo.KindUpdate, TargetKind: rec.TargetKind, TargetID: k.id, TxID: by}, &p.rb)
		if err != nil {
			return false, err
		}
		prev := record.HeaderFromWords(u.PrevHeader)
		p.gathered = p.gathered[:0]
		if err := p.gather(ctx, k, prev, u.Image); err != nil {
			return false, err
		}
		for _, e := range p.gathered {
			to[e] = need{}
		}
		if len(to) > most {
			return false, nil
		}
		if u.Ptr == rec.Ptr {
			return true, nil
		}
		if u.BackLink().IsNull() || prev.Has(record.FlagInserted) {
			return false, corrupt("a kept path does not lead to the purged version")
		}
		at, by = u.BackLink(), 0
	}
}

// lookOver is the walk of [Purger.lookAhead]; full when a is complete and has no room.
func (p *Purger) lookOver(ctx context.Context, k entityKey, a *ahead, from record.Header, oldest uint64) (full bool, err error) {
	if !a.walking {
		a.walking, a.at, a.top = true, from, version{}
	}
	for steps := int64(0); ; steps++ {
		death, follow, err := p.deathBy(a.at, oldest)
		if err != nil {
			return false, err
		}
		if !follow || !a.base.ptr.IsNull() && a.at.UndoPtr == a.base.ptr {
			break
		}
		if a.at.Has(record.FlagInserted) || a.at.UndoPtr.IsNull() {
			break // no older version
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if steps > p.x.undo.RecordBound() {
			return false, corrupt(chainCycle)
		}
		want := undo.Expect{Kind: undo.KindUpdate, TargetKind: k.e.target(), TargetID: k.id}
		if a.at.Uncommitted() {
			want.TxID = a.at.Stamp
		}
		p.walked.Add(1)
		p.x.seam.looked.Add(1)
		u, err := p.x.undo.Read(ctx, a.at.UndoPtr, want, &p.rb)
		if err != nil {
			return false, err
		}
		prev := record.HeaderFromWords(u.PrevHeader)
		if err := prev.Validate(); err != nil {
			return false, err
		}
		p.gathered = p.gathered[:0]
		if err := p.gather(ctx, k, prev, u.Image); err != nil {
			return false, err
		}
		if !p.note(k, a, death, 0) && !p.sweep(k, a, oldest, death) {
			return true, nil
		}
		if a.top.ptr.IsNull() {
			a.top = versionOf(prev)
		}
		a.at = prev
	}
	a.walking = false
	if !a.top.ptr.IsNull() && p.alive(a.top, oldest) {
		a.base = a.top
	}
	return false, nil
}

// sweep forgets the entries of a complete ahead that no version needs any more, and notes the
// gathered ones. It returns false when it did not make enough room.
func (p *Purger) sweep(k entityKey, a *ahead, oldest, death uint64) bool {
	before := len(a.needs)
	for e, n := range a.needs {
		if n.death <= oldest && (n.fly == 0 || !mvcc.SameTx(n.fly, a.fly)) {
			delete(a.needs, e)
		}
	}
	p.ahead.n -= before - len(a.needs)
	return len(a.needs) < before/4*3 && p.note(k, a, death, 0)
}

// deathBy returns the commit timestamp of the writer of h, by which the version below h died,
// and whether a reader may need that version: whether h was committed above oldest. h is
// committed.
func (p *Purger) deathBy(h record.Header, oldest uint64) (ts uint64, needed bool, err error) {
	if !h.Uncommitted() {
		return h.Stamp, h.Stamp > oldest, nil
	}
	switch st, ts := p.x.status.Resolve(h.Stamp); st {
	case mvcc.StatusCommitted:
		return ts, ts > oldest, nil
	case mvcc.StatusAbsent:
		return 0, false, nil // purged, or before the restart: every reader sees h
	}
	return 0, false, corrupt("a version below a committed one is not committed")
}

// gather appends the entries of the version (h, img), which an undo record holds, to p.gathered.
func (p *Purger) gather(ctx context.Context, k entityKey, h record.Header, img []byte) error {
	if !h.InUse() || h.Has(record.FlagDeleted) {
		return nil
	}
	if k.e == EntityRel {
		rr, err := p.x.rels.ReadVersion(ctx, k.id, h, img, &p.relb)
		if err != nil {
			return err
		}
		return p.gatherRel(ctx, rr)
	}
	ni, err := record.DecodeNodeImage(h, img)
	if err != nil {
		return err
	}
	body, err := p.x.nodes.VersionBody(ctx, k.id, &ni, &p.nb)
	if err != nil {
		return err
	}
	return p.gatherNode(ctx, k.id, ni.Slot.Desc, body)
}

// entryHash returns the hash an entry is known by in an [ahead]; p is nil for a
// token bit, form the value part of the key otherwise.
func (p *Purger) entryHash(ix *PropIndex, token uint32, form []byte, over bool) uint64 {
	var tree uint32
	if ix != nil {
		tree = ix.def.TreeID
	}
	b := binary.LittleEndian.AppendUint32(p.hashBuf[:0], tree)
	b = binary.LittleEndian.AppendUint32(b, token)
	if over {
		b = append(b, 1)
	} else {
		b = append(b, 0)
	}
	b = append(b, form...)
	p.hashBuf = b
	return maphash.Bytes(p.seed, b)
}

// gatherNode gathers the entries of the node version (desc, raw): the same ones
// [Purger.collectNode] takes as candidates.
func (p *Purger) gatherNode(ctx context.Context, id uint64, desc record.NodeDescriptor, raw []byte) error {
	b, err := record.ParseNodeBody(desc, raw, p.x.nodes.EntryBytes(), id)
	if err != nil {
		return err
	}
	if p.lbls, err = p.labels(ctx, &b, id, p.lbls[:0]); err != nil {
		return err
	}
	var block []byte
	for _, l := range p.lbls {
		p.gathered = append(p.gathered, p.entryHash(nil, l, nil, false))
		for _, ix := range p.x.Indexed(EntityNode, l) {
			if block == nil {
				if block, err = p.gatherBlock(ctx, &b, id); err != nil {
					return err
				}
			}
			if err := p.gatherProp(ctx, ix, block, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// gatherBlock returns the property block of b. Versions that follow each other often name the same
// chained block, which is read once ([seenChain]).
func (p *Purger) gatherBlock(ctx context.Context, b *record.NodeBody, id uint64) ([]byte, error) {
	ref, chained := b.PropsChain()
	if chained && ref == p.gref {
		return p.gprops, nil
	}
	p.gref = record.ChainRef{}
	block, err := nodePropBlock(ctx, p.x.chains, b, id, &p.gprops)
	if err == nil && chained {
		p.gref = ref
	}
	return block, err
}

// gatherRel is gatherNode for a relationship ([Purger.collectRel]).
func (p *Purger) gatherRel(ctx context.Context, rr *record.RelRecord) error {
	t := rr.Slot.Type
	p.gathered = append(p.gathered, p.entryHash(nil, t, nil, false))
	indexed := p.x.Indexed(EntityRel, t)
	if len(indexed) == 0 {
		return nil
	}
	block, err := relPropBlock(ctx, p.x.chains, rr, &p.props)
	if err != nil {
		return err
	}
	for _, ix := range indexed {
		if err := p.gatherProp(ctx, ix, block, rr.ID); err != nil {
			return err
		}
	}
	return nil
}

// gatherProp gathers the entry of ix for the value block holds, if any.
func (p *Purger) gatherProp(ctx context.Context, ix *PropIndex, block []byte, id uint64) error {
	at, ok, err := record.FindProp(block, ix.def.PropKey)
	if err != nil || !ok {
		return err
	}
	if at.OutOfLine {
		if h, ok := p.seenBefore(ix, &at); ok {
			p.gathered = append(p.gathered, h)
			return nil
		}
	}
	has, err := p.propEnc(ctx, block, id, ix.def.PropKey)
	if err != nil || !has {
		return err
	}
	var buf [oversizeValueBytes]byte
	if at.OutOfLine {
		p.gathered = append(p.gathered, p.sawChain(ix, &at, buf[:0]))
		return nil
	}
	p.gathered = append(p.gathered, p.encHash(ix, buf[:0]))
	return nil
}

// encHash returns the hash of the entry of ix for the value p.enc.
func (p *Purger) encHash(ix *PropIndex, buf []byte) uint64 {
	if len(p.enc) <= MaxInlineValueBytes {
		return p.entryHash(ix, ix.def.Token, p.enc, false)
	}
	form, _ := appendKeyForm(buf, p.enc)
	return p.entryHash(ix, ix.def.Token, form, true)
}

// seenChain is the entry of an index for a value that lies in a chain. It holds while no version
// is purged, so for one walk: the chain cannot have been freed and its place used again
// ([Purger.nextHolds]).
type seenChain struct {
	ix    *PropIndex
	kind  record.Kind
	chain record.ChainRef
	hash  uint64
}

// forgetSeen begins a walk.
func (p *Purger) forgetSeen() { p.seen, p.gref = p.seen[:0], record.ChainRef{} }

// seenBefore returns the hash of the entry of ix for the value at, when this walk has read it.
func (p *Purger) seenBefore(ix *PropIndex, at *record.PropEntry) (uint64, bool) {
	for i := range p.seen {
		if s := &p.seen[i]; s.ix == ix && s.chain == at.Chain && s.kind == at.Kind {
			return s.hash, true
		}
	}
	return 0, false
}

// sawChain notes the entry of ix for the value at, whose encoding is p.enc, and returns its hash.
// It keeps the last one of each index: versions that name one chain follow each other.
func (p *Purger) sawChain(ix *PropIndex, at *record.PropEntry, buf []byte) uint64 {
	n := seenChain{ix: ix, kind: at.Kind, chain: at.Chain, hash: p.encHash(ix, buf)}
	for i := range p.seen {
		if p.seen[i].ix == ix {
			p.seen[i] = n
			return n.hash
		}
	}
	p.seen = append(p.seen, n)
	return n.hash
}
