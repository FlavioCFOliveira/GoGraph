package bulk

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"math/rand/v2"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// build_index.go — step 4 of the build: triple counts and the statistics
// sample (one pass over the node spool), the token, schema and stream-fed
// trees of index.bin, the UNIQUE checks, the meta high-waters and statistics
// generation 1 (task 3462; §5.2, §12.1–§12.9).

// buildIndexes is step 4.
func (b *builder) buildIndexes(ctx context.Context) error {
	if err := b.triplesAndSample(ctx); err != nil {
		return err
	}
	if err := b.agg.flush(); err != nil {
		return err
	}
	b.agg.release()
	if err := b.loadTokens(ctx); err != nil {
		return err
	}
	if err := b.loadSchema(ctx); err != nil {
		return err
	}
	if err := b.loadIndexStream(ctx); err != nil {
		return err
	}
	if err := b.writeMeta(ctx); err != nil {
		return err
	}
	return b.writeStatistics(ctx)
}

// triplesAndSample walks the node spool once, in id order: it joins the
// triple halves (dst, type, srcLabel) with the labels of dst into the
// T(labelA, type, labelB) counts, and feeds the statistics sample, drawn by
// Knuth's selection sampling (Algorithm S, TAOCP vol. 2 §3.4.2) as the paged
// statistics refresh draws pages.
func (b *builder) triplesAndSample(ctx context.Context) error {
	cur, err := b.tri.finish(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = cur.close() }() // its runs are scratch
	rd, err := b.openSpool()
	if err != nil {
		return err
	}
	defer func() { _ = rd.close() }() // read-only scratch file
	total := b.stats.Nodes
	want := min(total, uint64(b.cfg.sample)) //nolint:gosec // G115: non-negative, checked by resolveOptions
	sb := b.cfg.statistics
	rng := rand.New(rand.NewPCG(total, want)) //nolint:gosec // G404: sampling, not security
	var seen, chosen uint64
	var run [triRecBytes]byte
	for rd.next() {
		n := &rd.node
		if seen%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if sb != nil && chosen < want && rng.Uint64N(total-seen) < want-chosen {
			chosen++
			if err := b.observe(sb, n); err != nil {
				return err
			}
		}
		seen++
		for cur.valid {
			dst := binary.BigEndian.Uint64(cur.rec)
			if dst < n.id {
				return fmt.Errorf("%w: relationship target %d is not a node", ErrInvalidInput, dst)
			}
			if dst > n.id {
				break
			}
			copy(run[:], cur.rec)
			var times int64
			for cur.valid && bytes.Equal(cur.rec, run[:]) {
				times++
				cur.advance()
			}
			t := binary.BigEndian.Uint32(run[8:])
			a := binary.BigEndian.Uint32(run[12:])
			for _, l := range count.Narrow(n.labels) {
				b.agg.add(count.TripleKey(a, t, l), times)
				b.agg.add(count.TripleKey(a, count.AnyType, l), times)
			}
			if err := b.agg.err(); err != nil {
				return err
			}
		}
		if cur.err != nil {
			return cur.err
		}
	}
	if rd.err != nil {
		return rd.err
	}
	if cur.valid {
		return fmt.Errorf("%w: relationship target %d is not a node", ErrInvalidInput, binary.BigEndian.Uint64(cur.rec))
	}
	b.sampled = chosen < total
	return cur.err
}

// observe hands the labels and inline property values of sampled node n to
// the statistics builder.
func (b *builder) observe(sb StatsBuilder, n *spoolNode) error {
	b.props = b.props[:0]
	it := record.NewPropIter(n.props)
	for it.Next() {
		e := it.Entry()
		if e.OutOfLine {
			continue
		}
		v, err := record.DecodeValue(e.Kind, e.Data)
		if err != nil {
			return fmt.Errorf("bulk: node %d property %d: %w", n.id, e.Key, err)
		}
		b.props = append(b.props, record.Prop{Key: e.Key, Value: v})
	}
	if err := it.Err(); err != nil {
		return fmt.Errorf("bulk: node %d property block: %w", n.id, err)
	}
	return sb.Observe(n.labels, b.props)
}

// loadTokens bulk loads the TOKENS and TOKEN_NAMES trees (§12.2). Long names
// are written to chains first.
func (b *builder) loadTokens(ctx context.Context) error {
	eb := record.EntryBytesFor(b.cfg.weight)
	type tok struct {
		key   []byte
		chain record.ChainRef
		id    uint32
		kind  record.TokenKind
		flags btree.EntryFlags
	}
	var toks []tok
	for kind := record.TokenLabel; kind <= record.TokenPropKey; kind++ {
		for i, name := range b.tokens[kind].names {
			id := uint32(i) + record.FirstTokenID
			t := tok{id: id, kind: kind}
			if record.TokenNameChained(name) {
				ref, err := b.env.writeChain(ctx, record.TokenChainOwner(kind, id), []byte(name))
				if err != nil {
					return err
				}
				t.chain = ref
			}
			t.key, t.flags = record.AppendTokenNameKey(nil, kind, name, id)
			toks = append(toks, t)
		}
	}
	b.stats.Labels = len(b.tokens[record.TokenLabel].names)
	b.stats.RelTypes = len(b.tokens[record.TokenRelType].names)
	b.stats.PropKeys = len(b.tokens[record.TokenPropKey].names)
	tree, err := b.env.dir.Open(ctx, btree.TreeTokens)
	if err != nil {
		return err
	}
	var key, val []byte
	err = tree.BulkLoad(ctx, func(yield func(btree.Entry, error) bool) {
		for i := range toks {
			t := &toks[i]
			tk := record.Token{Name: b.tokenName(t.kind, t.id), ID: t.id, Kind: t.kind}
			if t.kind == record.TokenRelType {
				tk.DenseThreshold = uint16(record.Threshold(eb)) //nolint:gosec // G115: at most 255
				tk.EntryBytes = uint8(eb)                        //nolint:gosec // G115: 16 or 24
			}
			key = record.AppendTokenKey(key[:0], t.kind, t.id)
			val = record.AppendTokenValue(val[:0], tk, t.chain)
			if !yield(btree.Entry{Key: key, Value: val}, nil) {
				return
			}
		}
	})
	if err != nil {
		return fmt.Errorf("bulk: TOKENS tree: %w", err)
	}
	slices.SortFunc(toks, func(x, y tok) int { return bytes.Compare(x.key, y.key) })
	names, err := b.env.dir.Open(ctx, btree.TreeTokenNames)
	if err != nil {
		return err
	}
	err = names.BulkLoad(ctx, func(yield func(btree.Entry, error) bool) {
		for i := range toks {
			t := &toks[i]
			val = record.AppendTokenNamesValue(val[:0], t.id)
			if !yield(btree.Entry{Key: t.key, Value: val, Flags: t.flags}, nil) {
				return
			}
		}
	})
	if err != nil {
		return fmt.Errorf("bulk: TOKEN_NAMES tree: %w", err)
	}
	b.stats.TreeEntries += 2 * uint64(len(toks))
	return nil
}

// loadSchema creates the backing trees and bulk loads the SCHEMA tree
// (§12.3): every definition ONLINE, committed at FrozenTS.
func (b *builder) loadSchema(ctx context.Context) error {
	for _, it := range b.schema {
		if it.def.TreeID != 0 {
			if err := b.env.dir.Create(ctx, it.def.TreeID, index.PropertyDescriptor()); err != nil {
				return fmt.Errorf("bulk: create tree %d of %q: %w", it.def.TreeID, it.def.Name, err)
			}
		}
	}
	if len(b.schema) == 0 {
		return nil
	}
	chains := make([]record.ChainRef, len(b.schema))
	for i, it := range b.schema {
		if record.SchemaTextChained(&it.def) {
			ref, err := b.env.writeChain(ctx, record.SchemaChainOwner(it.def.ID), record.AppendSchemaText(nil, &it.def))
			if err != nil {
				return err
			}
			chains[i] = ref
		}
	}
	tree, err := b.env.dir.Open(ctx, btree.TreeSchema)
	if err != nil {
		return err
	}
	var val []byte
	var encErr error
	err = tree.BulkLoad(ctx, func(yield func(btree.Entry, error) bool) {
		for i, it := range b.schema {
			key := record.SchemaKey(it.def.ID)
			val, encErr = record.AppendSchemaValue(val[:0], frozenHeader(0), &it.def, chains[i])
			if encErr != nil {
				yield(btree.Entry{}, fmt.Errorf("%w: %q: %w", ErrInvalidInput, it.def.Name, encErr))
				return
			}
			if !yield(btree.Entry{Key: key[:], Value: val}, nil) {
				return
			}
		}
	})
	if err != nil {
		return fmt.Errorf("bulk: SCHEMA tree: %w", err)
	}
	b.stats.TreeEntries += uint64(len(b.schema))
	return nil
}

// loadIndexStream sorts the index stream and bulk loads each tree's group of
// records, checking the UNIQUE groups.
func (b *builder) loadIndexStream(ctx context.Context) error {
	cur, err := b.ix.finish(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = cur.close() }() // its runs are scratch
	for cur.valid {
		if err := ctx.Err(); err != nil {
			return err
		}
		tag := indexRecTag(cur.rec)
		if tag&uniqueTagBit != 0 {
			if err := b.checkUnique(cur, tag); err != nil {
				return err
			}
			continue
		}
		if err := b.loadGroup(ctx, cur, tag); err != nil {
			return err
		}
	}
	return cur.err
}

// loadGroup bulk loads the records of tag (a tree id) into that tree.
func (b *builder) loadGroup(ctx context.Context, cur *sortCursor, tag uint16) error {
	id := uint32(tag)
	tree, err := b.env.dir.Open(ctx, id)
	if err != nil {
		return fmt.Errorf("bulk: tree %d: %w", id, err)
	}
	fixed := tree.Descriptor().Layout == btree.LayoutFixed
	counts := id == btree.TreeCounts
	userKeys := id == btree.TreeIDByKey
	var key, val, prev, orig []byte
	var prevID uint64
	var loaded uint64
	var groupErr error
	err = tree.BulkLoad(ctx, func(yield func(btree.Entry, error) bool) {
		for cur.valid && indexRecTag(cur.rec) == tag {
			k := indexRecKey(cur.rec)
			flags := indexRecFlags(cur.rec)
			v := indexRecValue(cur.rec)
			if fixed {
				key = beWordsToLE(key[:0], k)
			} else {
				key = append(key[:0], k...)
			}
			switch {
			case counts:
				if len(v) != 8 {
					groupErr = fmt.Errorf("bulk: count record value of %d bytes", len(v))
					yield(btree.Entry{}, groupErr)
					return
				}
				n := binary.LittleEndian.Uint64(v)
				orig = append(orig[:0], k...)
				cur.advance()
				for cur.valid && indexRecTag(cur.rec) == tag && bytes.Equal(indexRecKey(cur.rec), orig) {
					n += binary.LittleEndian.Uint64(indexRecValue(cur.rec))
					cur.advance()
				}
				val = binary.LittleEndian.AppendUint64(val[:0], n)
				val = binary.LittleEndian.AppendUint64(val, 0) // lastChangeTS: FrozenTS
			case userKeys:
				p := record.UserKeyTreePrefixBytes(key, flags)
				node := uint64(0)
				if len(v) == record.UserKeyValueBytes {
					node = binary.LittleEndian.Uint64(v[record.RecordHeaderBytes:])
				}
				if prev != nil && bytes.Equal(prev, key[:p]) {
					groupErr = fmt.Errorf("%w: nodes %d and %d", ErrDuplicateKey, prevID, node)
					yield(btree.Entry{}, groupErr)
					return
				}
				prev, prevID = append(prev[:0], key[:p]...), node
				val = append(val[:0], v...)
				cur.advance()
			default:
				val = append(val[:0], v...)
				cur.advance()
			}
			if !yield(btree.Entry{Key: key, Value: val, Flags: flags}, nil) {
				return
			}
			loaded++
			if loaded%4096 == 0 {
				if err := ctx.Err(); err != nil {
					groupErr = err
					yield(btree.Entry{}, err)
					return
				}
			}
		}
		if cur.err != nil {
			groupErr = cur.err
			yield(btree.Entry{}, cur.err)
		}
	})
	if err != nil {
		if groupErr != nil && errors.Is(err, groupErr) {
			return groupErr
		}
		return fmt.Errorf("bulk: load tree %d: %w", id, err)
	}
	b.stats.TreeEntries += loaded
	return nil
}

// beWordsToLE appends the big-endian words of b as little-endian words.
func beWordsToLE(dst, b []byte) []byte {
	for i := 0; i+8 <= len(b); i += 8 {
		dst = binary.LittleEndian.AppendUint64(dst, binary.BigEndian.Uint64(b[i:]))
	}
	return dst
}

// checkUnique walks the UNIQUE check records of tag: two neighbours with the
// same value form are a violation.
func (b *builder) checkUnique(cur *sortCursor, tag uint16) error {
	ord := int(tag &^ uniqueTagBit)
	if ord >= len(b.uniques) {
		return fmt.Errorf("bulk: UNIQUE check stream %d unknown", ord)
	}
	it := b.uniques[ord]
	var prev []byte
	var prevID uint64
	have := false
	for cur.valid && indexRecTag(cur.rec) == tag {
		k := indexRecKey(cur.rec)
		if len(k) < 9 {
			return fmt.Errorf("bulk: UNIQUE check record of %d bytes", len(k))
		}
		form, id := k[:len(k)-8], binary.BigEndian.Uint64(k[len(k)-8:])
		if have && bytes.Equal(form, prev) {
			return &ConstraintViolationError{
				Constraint: it.def.Name, Kind: index.ConstraintUnique, Entity: it.entity,
				EntityID: id, Holder: prevID, Reason: index.ReasonDuplicate,
			}
		}
		prev, prevID, have = append(prev[:0], form...), id, true
		cur.advance()
	}
	return cur.err
}

// writeMeta stores the id and token high-waters (§5.2): every id at or above
// a high-water was never allocated.
func (b *builder) writeMeta(ctx context.Context) error {
	set := func(k pagefile.FileKind, slot int, v uint64) error {
		if v == 0 {
			return nil
		}
		return b.env.setMeta(ctx, k, slot, v)
	}
	hw := func(n int) uint64 {
		if n == 0 {
			return 0
		}
		return uint64(n) + uint64(record.FirstTokenID) //nolint:gosec // G115: n >= 0
	}
	if err := set(pagefile.FileKindNodes, pagefile.MetaSlotIDHighWater, b.stats.NodeHighWater); err != nil {
		return err
	}
	if err := set(pagefile.FileKindRels, pagefile.MetaSlotIDHighWater, b.stats.RelHighWater); err != nil {
		return err
	}
	if err := set(pagefile.FileKindIndex, pagefile.MetaSlotLabelTokenHighWater, hw(len(b.tokens[record.TokenLabel].names))); err != nil {
		return err
	}
	if err := set(pagefile.FileKindIndex, pagefile.MetaSlotRelTypeTokenHighWater, hw(len(b.tokens[record.TokenRelType].names))); err != nil {
		return err
	}
	if err := set(pagefile.FileKindIndex, pagefile.MetaSlotPropKeyTokenHighWater, hw(len(b.tokens[record.TokenPropKey].names))); err != nil {
		return err
	}
	if n := len(b.schema); n > 0 {
		if err := set(pagefile.FileKindIndex, pagefile.MetaSlotSchemaHighWater, uint64(n)+uint64(record.FirstSchemaID)); err != nil {
			return err
		}
	}
	if b.nextTree > btree.FirstUserTree {
		if err := set(pagefile.FileKindIndex, pagefile.MetaSlotUserTreeHighWater, uint64(b.nextTree)); err != nil {
			return err
		}
	}
	return nil
}

// writeStatistics persists statistics generation 1 (§12.8, D545) with
// record.StatsStore: the bundles of the statistics builder, or none.
func (b *builder) writeStatistics(ctx context.Context) error {
	e := b.env
	ss, err := record.NewStatsStore(ctx, &record.StatsStoreConfig{
		Dir: e.dir, Chains: e.chains, Pager: e.pager, Frames: e.frames, Arena: e.arena,
		Logger: e.logger, WAL: e.wal, Reclaimer: e.reclaimer, Horizon: e.horizon, Clock: e.clock,
	})
	if err != nil {
		return fmt.Errorf("bulk: statistics store: %w", err)
	}
	var bundles iter.Seq2[record.StatsBundle, error] = func(func(record.StatsBundle, error) bool) {}
	if sb := b.cfg.statistics; sb != nil {
		bundles = sb.Bundles(b.labelN, b.sampled)
	}
	if err := ss.Replace(ctx, bundles); err != nil {
		return fmt.Errorf("bulk: statistics generation 1: %w", err)
	}
	return nil
}

// closeAll releases the sorters, the aggregation and the environment.
func (b *builder) closeAll(ctx context.Context) error {
	for _, s := range []*sorter{b.ix, b.adj, b.tri} {
		if s != nil {
			s.release()
		}
	}
	b.ix, b.adj, b.tri = nil, nil, nil
	if b.agg != nil {
		b.agg.release()
	}
	if b.env == nil {
		return nil
	}
	err := b.env.close(ctx)
	b.env = nil
	return err
}
