package index

import (
	"context"
	"encoding/binary"
	"hash/maphash"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// Kept version histories (rmp #4018).
//
// Purge removes an entry of the version V0 it retires when no newer version of the
// entity holds it. Reading every newer version for every V0 costs as much as purge is
// behind. A [history] keeps what one walk learnt: for each entry, the newest version
// that holds it. The question then takes one lookup, and a walk reads only the versions
// written since the last one, so each version is read once however long the chain is.
//
// # Why no entry is removed too early
//
// Number the versions of an entity in chain order. A history holds a run of versions
// v(a)..v(b) without a gap and, for each entry e that one of them holds, last(e), the
// highest number of such a version. Purge of the record that retired v(i-1), a <= i <= b,
// removes e only when both hold, under the stripe of the entity:
//
//   - last(e) < i or e is not known: no version of v(i)..v(b) holds e;
//   - the walk from the newest version down to v(b), made now, met no version with e.
//
// Together they are every version from the head to v(i), which is the condition of the
// purge without a history (purge.go). They hold because of four facts:
//
//  1. A version in a history never changes. Only versions of committed transactions
//     enter, and nothing rewrites the content of a committed version. The versions of a
//     writer that may be in flight are read by every walk and never kept.
//  2. No version enters or leaves the run between v(i) and v(b). Writers and rollbacks
//     change the chain above its newest committed version only, and purge cuts it below
//     the version it handles, in commit order.
//  3. The walk stops at v(b) and not at another version. It knows v(b) by its undo
//     pointer, which is not reused while the writer of v(b) is unpurged. That is so when
//     purge handles a record of the run, because it retires writers in commit order, and
//     in a re-check when the commit timestamp of v(b) is above M (purge.go).
//  4. last covers every entry the versions hold. The entries of a version depend on the
//     registered indexes, so a history belongs to one catalogue and is dropped when an
//     index is registered or unregistered; an entity examined meanwhile is examined again.
//
// An entry is known by a 64-bit hash. Two entries with one hash can only make last(e)
// too high, which keeps an entry the reader's recheck rejects.
//
// A re-check asks for the versions from the head down to the newest one that every reader
// sees, v(m). It uses a history that begins at or below v(m), and compares last(e) with m.
//
// # Bound
//
// The versions and entries kept over all entities are bounded by [maxKept]; past it all
// histories are dropped, which costs new walks and nothing else.

const (
	// maxKept bounds the versions plus the entries in all histories: some 8 MiB.
	maxKept = 1 << 18
	// minKept is the shortest walk whose history is worth keeping.
	minKept = 8
	// compactAt is the number of retired versions a history may hold before they are
	// dropped; they are kept that long because a purge that was interrupted runs again.
	compactAt = 64
)

// keptVersion identifies one version of a history by the undo record its write made.
type keptVersion struct {
	ptr undo.Ptr
	tx  uint64 // the writer; 0 when the walk did not read the record
	ts  uint64 // its commit timestamp; 0 when every reader sees the version
}

// history is what purge knows of a run of versions of one entity.
type history struct {
	cat  *catalog
	vers []keptVersion     // oldest first
	base uint64            // the number of vers[0]
	last map[uint64]uint64 // entry hash -> number of the newest version that holds it
	at   int               // position of the version the last purge handled
	// whole: vers[0] was the oldest version of the entity.
	whole bool
}

func (h *history) size() int { return len(h.vers) + len(h.last) }

// top is the newest version of h.
func (h *history) top() keptVersion { return h.vers[len(h.vers)-1] }

// position returns where h holds the version the write of rec made, or -1.
func (h *history) position(rec *undo.Record) int {
	is := func(v keptVersion) bool { return v.ptr == rec.Ptr && v.tx == rec.TxID }
	if i := slices.IndexFunc(h.vers[h.at:], is); i >= 0 {
		return h.at + i
	}
	return slices.IndexFunc(h.vers[:h.at], is)
}

// holds reports whether a version of h at position from or above holds the entry.
func (h *history) holds(entry uint64, from int) bool {
	n, ok := h.last[entry]
	return ok && n >= h.base+uint64(from) //nolint:gosec // G115: from >= 0
}

// entityKey names an entity.
type entityKey struct {
	id uint64
	e  Entity
}

// histories is the set of kept histories. It belongs to the purge goroutine.
type histories struct {
	kept map[entityKey]*history
	n    int // sum of size over kept
}

func (s *histories) drop(k entityKey) {
	if h := s.kept[k]; h != nil {
		s.n -= h.size()
		delete(s.kept, k)
	}
}

// forPurge returns the history of k that holds the version made by rec, and its
// position; nil when there is none.
func (s *histories) forPurge(k entityKey, cat *catalog, rec *undo.Record) (*history, int) {
	h := s.kept[k]
	if h == nil {
		return nil, 0
	}
	if h.cat == cat {
		if i := h.position(rec); i >= 0 {
			h.at = i
			s.compact(h)
			return h, h.at
		}
	}
	s.drop(k)
	return nil, 0
}

// forRecheck returns the history of k that reaches down to the newest version every
// reader sees, given that no snapshot starts below oldest, and the position of that
// version; nil when there is none.
func (s *histories) forRecheck(k entityKey, cat *catalog, oldest uint64) (*history, int) {
	h := s.kept[k]
	if h != nil && h.cat != cat {
		s.drop(k)
		return nil, 0
	}
	if h == nil || h.top().ts <= oldest || !h.whole && h.vers[0].ts > oldest {
		return nil, 0 // purge may still need it
	}
	// Commit timestamps do not decrease along a chain.
	i, _ := slices.BinarySearchFunc(h.vers, oldest, func(v keptVersion, m uint64) int {
		if v.ts <= m {
			return -1
		}
		return 1
	})
	return h, max(i-1, 0)
}

// compact drops the versions of h that purge has retired, once they are the half of it.
func (s *histories) compact(h *history) {
	if h.at < compactAt || 2*h.at < len(h.vers) {
		return
	}
	s.n -= h.size()
	h.vers = slices.Clone(h.vers[h.at:])
	h.base += uint64(h.at)
	h.at, h.whole = 0, false
	for e, n := range h.last {
		if n < h.base {
			delete(h.last, e)
		}
	}
	s.n += h.size()
}

// add puts the versions of g on top of h, or in a new history of k when h is nil
// and k has none.
func (s *histories) add(k entityKey, cat *catalog, h *history, g *gathering, whole bool) {
	if h == nil {
		if len(g.vers) < minKept || s.kept[k] != nil {
			return
		}
		h = &history{cat: cat, whole: whole, last: make(map[uint64]uint64, len(g.vers))}
	} else {
		s.n -= h.size()
	}
	for i := len(g.vers) - 1; i >= 0; i-- {
		n := h.base + uint64(len(h.vers))
		end := len(g.entries)
		if i+1 < len(g.vers) {
			end = g.from[i+1]
		}
		for _, e := range g.entries[g.from[i]:end] {
			h.last[e] = n
		}
		h.vers = append(h.vers, g.vers[i])
	}
	if s.n+h.size() > maxKept {
		clear(s.kept)
		s.n = 0
		if h.size() > maxKept {
			return
		}
	}
	if s.kept == nil {
		s.kept = make(map[entityKey]*history)
	}
	s.kept[k] = h
	s.n += h.size()
}

// gathering is what a walk reads for a history: committed versions, newest first, with
// their entries.
type gathering struct {
	on bool
	// inFlight is the stamp of a head whose transaction may be in flight; its versions
	// are left out. 0 for none.
	inFlight uint64
	vers     []keptVersion
	from     []int    // where the entries of vers[i] begin
	entries  []uint64 // entry hashes
}

// start begins a gathering, or none when on is false.
func (g *gathering) start(on bool, inFlight uint64) {
	const retained = maxRetainedBytes / 8
	if cap(g.entries) > retained || cap(g.vers) > retained {
		*g = gathering{}
	}
	*g = gathering{on: on, inFlight: inFlight, vers: g.vers[:0], from: g.from[:0], entries: g.entries[:0]}
}

// version begins version h, of which the walk is about to read the entries, and reports
// whether they are wanted.
func (g *gathering) version(h record.Header, status *mvcc.CommitStatus) bool {
	if !g.on {
		return false
	}
	v := keptVersion{ptr: h.UndoPtr, ts: h.Stamp}
	if h.Uncommitted() {
		if g.inFlight != 0 && mvcc.SameTx(g.inFlight, h.Stamp) {
			return false
		}
		switch st, ts := status.Resolve(h.Stamp); st {
		case mvcc.StatusCommitted:
			v.ts = ts
		case mvcc.StatusAbsent:
			v.ts = 0 // purged, or before the restart: every reader sees it
		default:
			g.on = false // no such version lies below the head's writer
			return false
		}
	}
	if len(g.vers)+len(g.entries) >= maxKept {
		g.on = false
		return false
	}
	g.vers, g.from = append(g.vers, v), append(g.from, len(g.entries))
	return true
}

// writer notes the writer of the version whose undo record u is.
func (g *gathering) writer(u *undo.Record) {
	if n := len(g.vers); n > 0 && g.vers[n-1].ptr == u.Ptr {
		g.vers[n-1].tx = u.TxID
	}
}

// inFlight returns the stamp of head h when its transaction may be in flight, and 0
// when it has ended by a commit and h is still the head: the version h was read as is
// then final, because each write of a transaction changes the header.
func (p *Purger) inFlight(ctx context.Context, e Entity, id uint64, h record.Header) (uint64, error) {
	if !h.Uncommitted() {
		return 0, nil
	}
	if st, _ := p.x.status.Resolve(h.Stamp); st != mvcc.StatusCommitted {
		return h.Stamp, nil
	}
	now, err := p.x.header(ctx, e, id)
	if err != nil || now != h {
		return h.Stamp, err
	}
	return 0, nil
}

// drop takes the oldest version out again when it is the one at ptr.
func (g *gathering) drop(ptr undo.Ptr) {
	if n := len(g.vers); n > 0 && g.vers[n-1].ptr == ptr {
		g.entries, g.vers, g.from = g.entries[:g.from[n-1]], g.vers[:n-1], g.from[:n-1]
	}
}

// entryHash returns the hash an entry is known by in the histories; p is nil for a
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

// justifyKept justifies the candidates with the versions of h from position from up.
func (p *Purger) justifyKept(h *history, from int) {
	for i := range p.cands {
		c := &p.cands[i]
		if c.live && h.holds(p.entryHash(c.p, c.token, p.arena[c.off:c.off+c.n], c.over), from) {
			c.live = false
		}
	}
}

// gatherHead gathers the head version hv.
func (p *Purger) gatherHead(ctx context.Context, e Entity, id uint64, hv headVersion) error {
	if !p.g.version(hv.h, p.x.status) || !hv.h.InUse() || hv.h.Has(record.FlagDeleted) {
		return nil
	}
	if e == EntityNode {
		return p.gatherNode(ctx, id, hv.nr.Slot.Desc, hv.nr.Body)
	}
	return p.gatherRel(ctx, hv.rr)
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
		p.g.entries = append(p.g.entries, p.entryHash(nil, l, nil, false))
		for _, ix := range p.x.Indexed(EntityNode, l) {
			if block == nil {
				if block, err = nodePropBlock(ctx, p.x.chains, &b, id, &p.props); err != nil {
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

// gatherRel is gatherNode for a relationship ([Purger.collectRel]).
func (p *Purger) gatherRel(ctx context.Context, rr *record.RelRecord) error {
	t := rr.Slot.Type
	p.g.entries = append(p.g.entries, p.entryHash(nil, t, nil, false))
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
	has, err := propEnc(ctx, p.x.chains, block, id, ix.def.PropKey, &p.val, &p.enc)
	if err != nil || !has {
		return err
	}
	if len(p.enc) <= MaxInlineValueBytes {
		p.g.entries = append(p.g.entries, p.entryHash(ix, ix.def.Token, p.enc, false))
		return nil
	}
	var buf [oversizeValueBytes]byte
	form, _ := appendKeyForm(buf[:0], p.enc)
	p.g.entries = append(p.g.entries, p.entryHash(ix, ix.def.Token, form, true))
	return nil
}
