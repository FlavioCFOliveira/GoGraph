package bulk

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// build_rels.go — step 2 of the build (relationship records and adjacency
// entries) and the count aggregation (task 3462).

// Adjacency-sort records: owner, type<<2|dir, nbr, relID as big-endian words
// (so byte order is the canonical emission order of §8.5 and §12.10), then
// the weight copy word when the store copies weights.
const (
	adjKeyBytes      = 32
	adjWeightedBytes = adjKeyBytes + 8
)

// compareAdj orders adjacency records by their key.
func compareAdj(a, b []byte) int { return bytes.Compare(a[:adjKeyBytes], b[:adjKeyBytes]) }

// adjEntry is one decoded adjacency record.
type adjEntry struct {
	owner, nbr, rel, weight uint64
	typ                     uint32
	dir                     record.Dir
}

// appendAdj appends the sort record of e.
func appendAdj(dst []byte, e *adjEntry, weighted bool) []byte {
	dst = binary.BigEndian.AppendUint64(dst, e.owner)
	dst = binary.BigEndian.AppendUint64(dst, uint64(e.typ)<<2|uint64(e.dir))
	dst = binary.BigEndian.AppendUint64(dst, e.nbr)
	dst = binary.BigEndian.AppendUint64(dst, e.rel)
	if weighted {
		dst = binary.LittleEndian.AppendUint64(dst, e.weight)
	}
	return dst
}

// decodeAdj decodes a sort record into e.
func decodeAdj(r []byte, e *adjEntry, weighted bool) error {
	want := adjKeyBytes
	if weighted {
		want = adjWeightedBytes
	}
	if len(r) != want {
		return fmt.Errorf("bulk: adjacency record of %d bytes, want %d", len(r), want)
	}
	w0 := binary.BigEndian.Uint64(r[8:])
	d := record.Dir(w0 & 3)
	if !d.Valid() || w0>>34 != 0 {
		return fmt.Errorf("bulk: adjacency record type word %#x malformed", w0)
	}
	*e = adjEntry{
		owner: binary.BigEndian.Uint64(r), typ: uint32(w0 >> 2), dir: d,
		nbr: binary.BigEndian.Uint64(r[16:]), rel: binary.BigEndian.Uint64(r[24:]),
	}
	if weighted {
		e.weight = binary.LittleEndian.Uint64(r[32:])
	}
	return nil
}

// buildRels is step 2.
func (b *builder) buildRels(ctx context.Context) error {
	var err error
	if b.adj, err = newSorter(b.env.acctSort, b.scratch, "adjacency", b.cfg.sortChunk, compareAdj); err != nil {
		return err
	}
	b.freeRel.tree = uint16(btree.TreeFreeRelIDs)
	page := &recordPage{kind: pagefile.FileKindRels, header: relPageHeader()}
	hw := pagefile.FirstID // id 0 is reserved
	var n uint64
	if b.in.Rels != nil {
		var img record.RelSlotImage
		for r, serr := range b.in.Rels {
			if serr != nil {
				return fmt.Errorf("bulk: relationship stream: %w", serr)
			}
			if r == nil {
				return fmt.Errorf("%w: nil relationship", ErrInvalidInput)
			}
			n++
			if n%4096 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			id, err := b.nextID(r.ID, record.MaxRelID, &hw, &b.freeRel, "relationship")
			if err != nil {
				return err
			}
			if err := b.rel(ctx, page, &img, id, r); err != nil {
				return err
			}
		}
	}
	if err := page.flush(ctx, b.env); err != nil {
		return err
	}
	if err := page.fill(ctx, b.env, pagefile.RecordPagesEnd(page.kind, hw)); err != nil {
		return err
	}
	b.stats.Rels = n
	b.stats.RelHighWater = hw
	if err := b.flushTokenWords(b.typeWord, uint16(btree.TreeRelTypeIndex)); err != nil {
		return err
	}
	return b.flushFree(&b.freeRel)
}

// errNoNode reports relationship rel, whose endpoint node is no node of the
// input.
func errNoNode(rel, node uint64) error {
	return fmt.Errorf("%w: relationship %d has endpoint %d, which is not a node", ErrInvalidInput, rel, node)
}

// rel processes one relationship: its record (and run), its adjacency
// entries, the type index, E counts, constraints and property indexes.
func (b *builder) rel(ctx context.Context, page *recordPage, img *record.RelSlotImage, id uint64, r *Rel) error {
	if r.Src > record.MaxNodeID || r.Dst > record.MaxNodeID {
		return fmt.Errorf("%w: relationship %d endpoint above %d", ErrInvalidInput, id, uint64(record.MaxNodeID))
	}
	if r.Src < pagefile.FirstID || r.Dst < pagefile.FirstID {
		return fmt.Errorf("%w: relationship %d endpoint is the reserved node id 0", ErrInvalidInput, id)
	}
	src, dst := r.Src, r.Dst
	if !b.cfg.preserveIDs {
		var ok bool
		if src, ok = b.place.id(r.Src); !ok {
			return errNoNode(id, r.Src)
		}
		if dst, ok = b.place.id(r.Dst); !ok {
			return errNoNode(id, r.Dst)
		}
	}
	t, err := b.intern(record.TokenRelType, r.Type)
	if err != nil {
		return err
	}
	block, err := b.encodeProps(ctx, id, id, r.Props)
	if err != nil {
		return err
	}
	spec := record.RelSlotSpec{Header: frozenHeader(0), Src: src, Dst: dst, Type: t, Weight: r.Weight}
	if record.NeedsBlockChain(len(block)) {
		if spec.PropsChain, err = b.env.writeBlockChain(ctx, id, block); err != nil {
			return err
		}
	} else {
		spec.Props = block
	}
	if err := record.EncodeRelSlot(b.cfg.weight, &spec, b.bodyBuf[:0], img); err != nil {
		return fmt.Errorf("%w: relationship %d: %w", ErrInvalidInput, id, err)
	}
	if img.InRun {
		b.bodyBuf = img.Body
		ref, err := b.env.writeRun(ctx, id, record.OwnerRel, img.Body)
		if err != nil {
			return err
		}
		img.SetRun(ref)
	}
	pg, slot, ok := record.RelLocation(id)
	if !ok {
		return fmt.Errorf("%w: relationship id %d", ErrInvalidInput, id)
	}
	if err := page.at(ctx, b.env, pg); err != nil {
		return err
	}
	copy(page.words[record.RelSlotOffset(slot)/8:], img.Words[:])

	weighted := b.cfg.weight.Copy
	e := adjEntry{typ: t, rel: id}
	if weighted {
		e.weight = record.CopiedWeight(r.Weight)
	}
	if src == dst {
		e.owner, e.nbr, e.dir = src, src, record.DirLoop
		if err := b.adj.add(appendAdj(b.recBuf[:0], &e, weighted)); err != nil {
			return err
		}
	} else {
		e.owner, e.nbr, e.dir = src, dst, record.DirOut
		if err := b.adj.add(appendAdj(b.recBuf[:0], &e, weighted)); err != nil {
			return err
		}
		e.owner, e.nbr, e.dir = dst, src, record.DirIn
		if err := b.adj.add(appendAdj(b.recBuf[:0], &e, weighted)); err != nil {
			return err
		}
	}
	b.agg.add(count.EdgesKey(t), 1)
	b.agg.add(count.EdgesKey(count.AnyType), 1)
	if err := b.agg.err(); err != nil {
		return err
	}
	if err := b.addTokenWord(b.typeWord, uint16(btree.TreeRelTypeIndex), t, id); err != nil {
		return err
	}
	return b.entityIndexes(index.EntityRel, t, id, id)
}

// Count aggregation (§12.7). Counts are summed in a bounded RAM map and
// flushed as index-stream records (key words BE, delta LE) whenever the map
// is full; the load step sums the records of one key, so the map bounds
// memory, not the number of counters.
const aggEntryCharge = 64

// countAgg is the count aggregation of a build. It is owned by the build
// goroutine and is not safe for concurrent use.
type countAgg struct {
	m    map[count.Key]int64
	b    *builder
	acct *memtrack.Account
	e    error
	held int64
	max  int
}

// newCountAgg returns an empty aggregation of at most maxEntries counters,
// whose bound is charged to acct.
func newCountAgg(acct *memtrack.Account, b *builder, maxEntries int) (*countAgg, error) {
	held := int64(maxEntries) * aggEntryCharge
	if err := acct.Reserve(held); err != nil {
		return nil, fmt.Errorf("%w: count aggregation: %w", ErrBuildBudget, err)
	}
	return &countAgg{m: make(map[count.Key]int64), b: b, acct: acct, held: held, max: maxEntries}, nil
}

// add adds n to counter k; a failed flush is kept and returned by err.
func (a *countAgg) add(k count.Key, n int64) {
	if a.e != nil || n == 0 {
		return
	}
	a.m[k] += n
	if len(a.m) >= a.max {
		a.e = a.flush()
	}
}

// err returns the first flush error.
func (a *countAgg) err() error { return a.e }

// flush appends every pending counter to the index stream and empties the
// map.
func (a *countAgg) flush() error {
	var k [count.KeyBytes]byte
	var v [8]byte
	for key, n := range a.m {
		binary.BigEndian.PutUint64(k[0:], key[0])
		binary.BigEndian.PutUint64(k[8:], key[1])
		binary.BigEndian.PutUint64(k[16:], key[2])
		binary.LittleEndian.PutUint64(v[:], uint64(n)) //nolint:gosec // G115: counts are non-negative
		if err := a.b.ixAdd(uint16(btree.TreeCounts), k[:], 0, v[:]); err != nil {
			return err
		}
	}
	clear(a.m)
	return nil
}

// release returns the aggregation's budget.
func (a *countAgg) release() {
	if a.held > 0 {
		a.acct.Release(a.held)
		a.held = 0
	}
	a.m = nil
}
