package bulk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/proptype"
	"github.com/FlavioCFOliveira/GoGraph/internal/temporalbound"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// build_nodes.go — the builder state, the schema and token dictionaries, the
// node spool and step 1 of the build (task 3462).

// builder is the state of one build. It is owned by the build goroutine and is
// not safe for concurrent use.
type builder struct {
	packs     int // packed chains the record being encoded may still take
	in        *Input
	cfg       *buildConfig
	log       *slog.Logger
	env       *env
	ix        *sorter // tagged streams of every index.bin tree
	adj       *sorter // adjacency entries
	agg       *countAgg
	propIdx   [3]map[tokenProp][]uint16 // entity → (token, key) → backing tree ids
	uniqIdx   [3]map[tokenProp][]uint16 // entity → (token, key) → unique-check ordinals
	checks    [3]map[uint32][]*schemaItem
	labelWord map[uint32]*tokenWord
	typeWord  map[uint32]*tokenWord
	labelN    map[uint32]int64
	fs        *buildFS
	scratch   *scratchSpace
	dir       string
	staging   string
	published bool // the control file has been moved out of staging
	nameLost  bool // the fsync that makes the name of dir durable failed
	spoolPath string
	schema    []*schemaItem
	uniques   []*schemaItem // by unique-check ordinal
	tokens    [4]tokenDict  // by record.TokenKind
	place     *placement    // node ids and groups
	freeNode  freeWords
	freeRel   freeWords
	recBuf    []byte
	keyBuf    []byte
	valBuf    []byte
	blockBuf  []byte
	bodyBuf   []byte
	props     []record.Prop
	labels    []uint32
	stats     BuildStats
	nextTree  uint32
	sampled   bool
}

// tokenProp is an index key: a label or relationship type and a property key.
type tokenProp struct{ token, prop uint32 }

// tokenWord is the token-index word being accumulated for one token: the ids
// of the current 64-id range (§12.5).
type tokenWord struct {
	w1   uint64
	bits uint64
}

// schemaItem is one index or constraint definition of the build.
type schemaItem struct {
	def    record.SchemaDef
	typ    proptype.Type
	entity index.Entity
	ckind  index.ConstraintKind // 0 for an index
}

// tokenDict is the dictionary of one token kind: ids are assigned from
// record.FirstTokenID in first-use order.
type tokenDict struct {
	ids   map[string]uint32
	names []string
}

// tokenCharge is the budget charge of one dictionary entry beyond its name.
const tokenCharge = 96

// intern returns the id of token kind/name, assigning the next one on first
// use.
func (b *builder) intern(kind record.TokenKind, name string) (uint32, error) {
	d := &b.tokens[kind]
	if id, ok := d.ids[name]; ok {
		return id, nil
	}
	if err := record.CheckTokenName(kind, name); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	if uint64(len(d.names)) >= uint64(record.MaxTokenID) {
		return 0, fmt.Errorf("%w: %s token ids exhausted", ErrInvalidInput, kind)
	}
	if err := b.env.acctDict.Reserve(2*int64(len(name)) + tokenCharge); err != nil {
		return 0, fmt.Errorf("%w: token dictionary: %w", ErrBuildBudget, err)
	}
	if d.ids == nil {
		d.ids = make(map[string]uint32)
	}
	id := uint32(len(d.names)) + record.FirstTokenID //nolint:gosec // G115: below MaxTokenID, checked above
	d.ids[name] = id
	d.names = append(d.names, name)
	return id, nil
}

// tokenKindOf returns the token kind of an entity's scoping token.
func tokenKindOf(e index.Entity) record.TokenKind {
	if e == index.EntityRel {
		return record.TokenRelType
	}
	return record.TokenLabel
}

// schemaEntity maps an entity kind to its schema record entity.
func schemaEntity(e index.Entity) record.SchemaEntity {
	if e == index.EntityRel {
		return record.SchemaRelationships
	}
	return record.SchemaNodes
}

// Index-stream tags: the tree id of the tree an index-stream record belongs
// to (system trees 1–11, user trees 16–4 095), or uniqueTagBit | ordinal for
// a UNIQUE check stream, which no tree receives.
const (
	uniqueTagBit uint16 = 0x8000
	maxUniques   int    = 0x7FFF
)

// prepareSchema validates the index and constraint definitions, interns their
// tokens, assigns schema ids and backing tree ids, and creates the sorters.
func (b *builder) prepareSchema() error {
	for i := range b.propIdx {
		b.propIdx[i] = make(map[tokenProp][]uint16)
		b.uniqIdx[i] = make(map[tokenProp][]uint16)
		b.checks[i] = make(map[uint32][]*schemaItem)
	}
	b.labelWord = make(map[uint32]*tokenWord)
	b.typeWord = make(map[uint32]*tokenWord)
	b.labelN = make(map[uint32]int64)
	b.nextTree = btree.FirstUserTree
	names := make(map[string]struct{}, len(b.in.Indexes)+len(b.in.Constraints))
	addName := func(name string) error {
		if name == "" {
			return fmt.Errorf("%w: unnamed index or constraint", ErrInvalidInput)
		}
		if _, dup := names[name]; dup {
			return fmt.Errorf("%w: index or constraint name %q used twice", ErrInvalidInput, name)
		}
		names[name] = struct{}{}
		return nil
	}
	for i := range b.in.Indexes {
		d := &b.in.Indexes[i]
		if err := addName(d.Name); err != nil {
			return err
		}
		if err := b.addIndex(d); err != nil {
			return err
		}
	}
	for i := range b.in.Constraints {
		d := &b.in.Constraints[i]
		if err := addName(d.Name); err != nil {
			return err
		}
		if err := b.addConstraint(d); err != nil {
			return err
		}
	}
	var err error
	if b.ix, err = newSorter(b.env.acctSort, b.scratch, "index", b.cfg.sortChunk, compareIndexRecords); err != nil {
		return err
	}
	b.agg, err = newCountAgg(b.env.acctDict, b, b.cfg.aggEntries)
	return err
}

// nextSchemaID returns the schema id of the next definition.
func (b *builder) nextSchemaID() (uint32, error) {
	if uint64(len(b.schema)) >= uint64(record.MaxSchemaID) {
		return 0, fmt.Errorf("%w: schema ids exhausted", ErrInvalidInput)
	}
	return uint32(len(b.schema)) + record.FirstSchemaID, nil //nolint:gosec // G115: checked above
}

// allocTree returns the next user tree id.
func (b *builder) allocTree() (uint32, error) {
	if b.nextTree >= btree.MaxTrees {
		return 0, fmt.Errorf("%w: more than %d indexes and UNIQUE constraints, the most a store holds", ErrInvalidInput, btree.MaxTrees-btree.FirstUserTree)
	}
	id := b.nextTree
	b.nextTree++
	return id, nil
}

// addIndex registers index definition d.
func (b *builder) addIndex(d *IndexDef) error {
	e, ok := d.Kind.entity()
	if !ok {
		return fmt.Errorf("%w: index %q has kind %d", ErrInvalidInput, d.Name, d.Kind)
	}
	id, err := b.nextSchemaID()
	if err != nil {
		return err
	}
	it := &schemaItem{entity: e, def: record.SchemaDef{
		Name: d.Name, ID: id, PropKeyID: record.NoPropKey, Kind: record.SchemaIndex,
		Entity: schemaEntity(e), SubKind: uint8(d.Kind), State: record.SchemaOnline,
	}}
	if d.Kind == IndexRelLookup {
		if d.Token != "" || d.PropKey != "" {
			return fmt.Errorf("%w: lookup index %q names a token or property", ErrInvalidInput, d.Name)
		}
		return b.addItem(it)
	}
	if d.Token == "" || d.PropKey == "" {
		return fmt.Errorf("%w: index %q needs a token and a property key", ErrInvalidInput, d.Name)
	}
	if it.def.TokenID, err = b.intern(tokenKindOf(e), d.Token); err != nil {
		return err
	}
	if it.def.PropKeyID, err = b.intern(record.TokenPropKey, d.PropKey); err != nil {
		return err
	}
	if it.def.TreeID, err = b.allocTree(); err != nil {
		return err
	}
	if err := b.addItem(it); err != nil {
		return err
	}
	k := tokenProp{it.def.TokenID, it.def.PropKeyID}
	b.propIdx[e][k] = append(b.propIdx[e][k], uint16(it.def.TreeID)) //nolint:gosec // G115: tree ids < 4096
	return nil
}

// addItem validates the schema record of it and appends it.
func (b *builder) addItem(it *schemaItem) error {
	if err := it.def.Validate(); err != nil {
		return fmt.Errorf("%w: %q: %w", ErrInvalidInput, it.def.Name, err)
	}
	b.schema = append(b.schema, it)
	return nil
}

// addConstraint registers constraint definition d.
func (b *builder) addConstraint(d *ConstraintDef) error {
	if d.Entity != index.EntityNode && d.Entity != index.EntityRel {
		return fmt.Errorf("%w: constraint %q has entity %d", ErrInvalidInput, d.Name, d.Entity)
	}
	if d.Token == "" || d.PropKey == "" {
		return fmt.Errorf("%w: constraint %q needs a token and a property key", ErrInvalidInput, d.Name)
	}
	id, err := b.nextSchemaID()
	if err != nil {
		return err
	}
	it := &schemaItem{entity: d.Entity, ckind: d.Kind, def: record.SchemaDef{
		Name: d.Name, ID: id, Kind: record.SchemaConstraint, Entity: schemaEntity(d.Entity),
		SubKind: uint8(d.Kind), State: record.SchemaOnline,
	}}
	switch d.Kind {
	case index.ConstraintUnique, index.ConstraintNotNull:
		if d.TypeText != "" {
			return fmt.Errorf("%w: constraint %q carries a type but is not a property-type constraint", ErrInvalidInput, d.Name)
		}
	case index.ConstraintPropertyType:
		t, err := proptype.Parse(d.TypeText)
		if err != nil {
			return fmt.Errorf("%w: constraint %q: %w", ErrInvalidInput, d.Name, err)
		}
		it.typ = t
		it.def.TypeText = d.TypeText
	default:
		return fmt.Errorf("%w: constraint %q has kind %d", ErrInvalidInput, d.Name, d.Kind)
	}
	if it.def.TokenID, err = b.intern(tokenKindOf(d.Entity), d.Token); err != nil {
		return err
	}
	if it.def.PropKeyID, err = b.intern(record.TokenPropKey, d.PropKey); err != nil {
		return err
	}
	k := tokenProp{it.def.TokenID, it.def.PropKeyID}
	if d.Kind == index.ConstraintUnique {
		if it.def.TreeID, err = b.allocTree(); err != nil {
			return err
		}
	}
	if err := b.addItem(it); err != nil {
		return err
	}
	switch d.Kind {
	case index.ConstraintUnique:
		if len(b.uniques) >= maxUniques {
			return fmt.Errorf("%w: more than %d UNIQUE constraints", ErrInvalidInput, maxUniques)
		}
		ord := uint16(len(b.uniques)) //nolint:gosec // G115: below maxUniques
		b.uniques = append(b.uniques, it)
		b.propIdx[d.Entity][k] = append(b.propIdx[d.Entity][k], uint16(it.def.TreeID)) //nolint:gosec // G115: tree ids < 4096
		b.uniqIdx[d.Entity][k] = append(b.uniqIdx[d.Entity][k], ord)
	default:
		b.checks[d.Entity][it.def.TokenID] = append(b.checks[d.Entity][it.def.TokenID], it)
	}
	return nil
}

// ConstraintViolationError reports a constraint the build input violates. It
// wraps index.ErrConstraintViolation.
//
// A ConstraintViolationError is immutable once returned and safe for
// concurrent reads.
type ConstraintViolationError struct {
	// Value is the offending value (ReasonType); null otherwise.
	Value lpg.PropertyValue
	// Constraint is the violated constraint's name.
	Constraint string
	// EntityID is the violating entity; Holder the entity that already holds
	// the value (ReasonDuplicate), 0 otherwise. Both are ids as the input knows
	// them: positions in the stream, from 1, or preserved ids.
	EntityID, Holder uint64
	// Key is the encoded key of the violating node; nil for a relationship, a node
	// without one, and ReasonDuplicate.
	Key []byte
	// Entity is the entity kind.
	Entity index.Entity
	// Kind is the constraint kind.
	Kind index.ConstraintKind
	// Reason is the violated rule.
	Reason index.ViolationReason
}

// Error implements error.
func (e *ConstraintViolationError) Error() string {
	what := "node"
	if e.Entity == index.EntityRel {
		what = "relationship"
	}
	switch e.Reason {
	case index.ReasonDuplicate:
		return fmt.Sprintf("bulk: constraint %q: %s %d holds the value of %s %d", e.Constraint, what, e.EntityID, what, e.Holder)
	case index.ReasonMissing:
		return fmt.Sprintf("bulk: constraint %q: %s %d lacks the property", e.Constraint, what, e.EntityID)
	default:
		return fmt.Sprintf("bulk: constraint %q: %s %d holds a value of another type", e.Constraint, what, e.EntityID)
	}
}

// Unwrap returns index.ErrConstraintViolation.
func (e *ConstraintViolationError) Unwrap() error { return index.ErrConstraintViolation }

// encodeProps interns the keys of props, sorts them and encodes the property
// block of record owner into b.blockBuf (§8.4), spilling big values to
// chains. It returns the block and the decoded properties (b.props). Errors name
// the record by input, the id the input knows it by.
func (b *builder) encodeProps(ctx context.Context, owner, input uint64, props []Property) ([]byte, error) {
	b.props = b.props[:0]
	for i := range props {
		p := &props[i]
		// The openCypher year range of a temporal (rmp #3767), as the
		// graph/lpg/paged write boundary applies it; a migration copying an
		// existing store keeps every value it holds (temporalbound.KeepStored).
		if err := temporalbound.Check(p.Key, p.Value); err != nil && !temporalbound.Keeping(ctx) {
			return nil, fmt.Errorf("%w: record %d: %w", ErrInvalidInput, input, err)
		}
		k, err := b.intern(record.TokenPropKey, p.Key)
		if err != nil {
			return nil, err
		}
		b.props = append(b.props, record.Prop{Key: k, Value: p.Value})
	}
	slices.SortFunc(b.props, func(x, y record.Prop) int {
		switch {
		case x.Key < y.Key:
			return -1
		case x.Key > y.Key:
			return 1
		}
		return 0
	})
	for i := 1; i < len(b.props); i++ {
		if b.props[i].Key == b.props[i-1].Key {
			return nil, fmt.Errorf("%w: record %d sets property %q twice", ErrInvalidInput, input, b.tokens[record.TokenPropKey].names[b.props[i].Key-1])
		}
	}
	b.packs = record.MaxPackedChains
	block, err := record.EncodeProps(ctx, b.blockBuf[:0], b.props, spiller{e: b.env, owner: owner, packs: &b.packs})
	if err != nil {
		if errors.Is(err, record.ErrInvalidValue) {
			return nil, fmt.Errorf("%w: record %d: %w", ErrInvalidInput, input, err)
		}
		return nil, err
	}
	b.blockBuf = block
	return block, nil
}

// spiller writes the out-of-line property values of one record (§8.4) as
// chains owned by the record, packed (§10.5) while *packs is above zero; each
// packed chain takes one from it.
type spiller struct {
	e     *env
	packs *int
	owner uint64
}

// SpillValue implements record.Spiller.
func (s spiller) SpillValue(ctx context.Context, data []byte) (record.ChainRef, error) {
	if *s.packs <= 0 {
		return s.e.writeChain(ctx, s.owner, data)
	}
	ref, err := s.e.writePackedChain(ctx, s.owner, data)
	if err == nil && ref.Packed() {
		*s.packs--
	}
	return ref, err
}

// writeBlockChain stores the property block block of record owner whole in a
// chain (PROPS_CHAIN), packed while the record stays within
// record.MaxPackedChains packed chains (its values' packed chains count).
func (e *env) writeBlockChain(ctx context.Context, owner uint64, block []byte) (record.ChainRef, error) {
	if record.PackBudget(block) == 0 {
		return e.writeChain(ctx, owner, block)
	}
	return e.writePackedChain(ctx, owner, block)
}

// ixAdd appends one record to the index stream: tag u16 BE, key length u16
// BE, key, entry flags u8, value.
func (b *builder) ixAdd(tag uint16, key []byte, flags btree.EntryFlags, value []byte) error {
	if len(key) > btree.MaxKeyBytes {
		return fmt.Errorf("%w: index key of %d bytes", ErrInvalidInput, len(key))
	}
	r := b.recBuf[:0]
	r = binary.BigEndian.AppendUint16(r, tag)
	r = binary.BigEndian.AppendUint16(r, uint16(len(key))) //nolint:gosec // G115: <= MaxKeyBytes
	r = append(r, key...)
	r = append(r, byte(flags&0xFF)) // §11.3 entry flags use bits 0–1
	r = append(r, value...)
	b.recBuf = r
	return b.ix.add(r)
}

// compareIndexRecords orders index-stream records by tag, then key bytes.
func compareIndexRecords(a, b []byte) int {
	if c := bytes.Compare(a[:2], b[:2]); c != 0 {
		return c
	}
	return bytes.Compare(indexRecKey(a), indexRecKey(b))
}

// indexRecTag, indexRecKey, indexRecFlags and indexRecValue split an
// index-stream record.
func indexRecTag(r []byte) uint16 { return binary.BigEndian.Uint16(r) }
func indexRecKey(r []byte) []byte {
	n := int(binary.BigEndian.Uint16(r[2:]))
	return r[4 : 4+n]
}
func indexRecFlags(r []byte) btree.EntryFlags {
	n := int(binary.BigEndian.Uint16(r[2:]))
	return btree.EntryFlags(r[4+n])
}
func indexRecValue(r []byte) []byte {
	n := int(binary.BigEndian.Uint16(r[2:]))
	return r[5+n:]
}

// addTokenWord records id under token in words, flushing the previous 64-id
// range of the token to the index stream (tag tree) when id leaves it. Ids
// arrive ascending, so every (token, range) is flushed once.
func (b *builder) addTokenWord(words map[uint32]*tokenWord, tree uint16, token uint32, id uint64) error {
	w := words[token]
	if w == nil {
		if err := b.env.acctDict.Reserve(tokenCharge); err != nil {
			return fmt.Errorf("%w: token-index words: %w", ErrBuildBudget, err)
		}
		w = &tokenWord{w1: id >> 6}
		words[token] = w
	} else if w.w1 != id>>6 {
		if err := b.flushTokenWord(tree, token, w); err != nil {
			return err
		}
		w.w1, w.bits = id>>6, 0
	}
	w.bits |= uint64(1) << (id & 63)
	return nil
}

// flushTokenWord appends one token-index entry: key (token<<32 | stripe 0,
// id>>6) as BE words for the sort, value the bitset.
func (b *builder) flushTokenWord(tree uint16, token uint32, w *tokenWord) error {
	var k [16]byte
	binary.BigEndian.PutUint64(k[0:], uint64(token)<<32)
	binary.BigEndian.PutUint64(k[8:], w.w1)
	var v [8]byte
	binary.LittleEndian.PutUint64(v[:], w.bits)
	return b.ixAdd(tree, k[:], 0, v[:])
}

// flushTokenWords flushes every token's last range.
func (b *builder) flushTokenWords(words map[uint32]*tokenWord, tree uint16) error {
	keys := make([]uint32, 0, len(words))
	for t := range words {
		keys = append(keys, t)
	}
	slices.Sort(keys)
	for _, t := range keys {
		if w := words[t]; w.bits != 0 {
			if err := b.flushTokenWord(tree, t, w); err != nil {
				return err
			}
		}
	}
	return nil
}

// freeWords accumulates the free-id bits of one id kind (§12.9): ids in
// [lo, hi) holes between preserved ids. Ranges arrive ascending.
type freeWords struct {
	w    uint64
	bits uint64
	tree uint16
	any  bool
}

// addFreeRange marks ids [lo, hi) free, one 64-id word at a time.
func (b *builder) addFreeRange(f *freeWords, lo, hi uint64) error {
	for lo < hi {
		w := lo >> 6
		if f.any && w != f.w {
			if err := b.flushFree(f); err != nil {
				return err
			}
		}
		f.w, f.any = w, true
		from := lo & 63
		to := min(hi-w<<6, 64)
		mask := ^uint64(0)
		if span := to - from; span < 64 {
			mask = (uint64(1)<<span - 1) << from
		}
		f.bits |= mask
		lo = w<<6 + to
	}
	return nil
}

// flushFree appends the pending free-id word.
func (b *builder) flushFree(f *freeWords) error {
	if !f.any || f.bits == 0 {
		f.any, f.bits = false, 0
		return nil
	}
	var k [8]byte
	binary.BigEndian.PutUint64(k[:], f.w)
	var v [8]byte
	binary.LittleEndian.PutUint64(v[:], f.bits)
	f.any, f.bits = false, 0
	return b.ixAdd(f.tree, k[:], 0, v[:])
}

// nextID returns the id of the next record of a stream: the preserved id,
// checked ascending and within [pagefile.FirstID, maxID], or the next dense id
// (of relationships only: build_place.go assigns node ids). *hw starts at
// pagefile.FirstID (id 0 is reserved, format §5.4). free receives the ids
// skipped since the previous record.
func (b *builder) nextID(preserved, maxID uint64, hw *uint64, free *freeWords, what string) (uint64, error) {
	if !b.cfg.preserveIDs {
		id := *hw
		if id > maxID {
			return 0, fmt.Errorf("%w: more than %d %ss", ErrInvalidInput, maxID+1, what)
		}
		*hw = id + 1
		return id, nil
	}
	switch {
	case preserved < pagefile.FirstID:
		return 0, fmt.Errorf("%w: preserved %s id 0 is reserved", ErrInvalidInput, what)
	case preserved > maxID:
		return 0, fmt.Errorf("%w: preserved %s id %d above %d", ErrInvalidInput, what, preserved, maxID)
	case preserved < *hw:
		return 0, fmt.Errorf("%w: preserved %s id %d is not above %d", ErrInvalidInput, what, preserved, *hw)
	}
	if err := b.addFreeRange(free, *hw, preserved); err != nil {
		return 0, err
	}
	*hw = preserved + 1
	return preserved, nil
}

// buildNodes is step 1.
func (b *builder) buildNodes(ctx context.Context) error {
	f, err := b.scratch.create("nodes", "spool")
	if err != nil {
		return fmt.Errorf("bulk: create node spool: %w", err)
	}
	b.spoolPath = f.path
	b.place = newPlacement(b.env.acctDict, b.env.placeRoom, !b.cfg.preserveIDs)
	sw := &spoolWriter{file: spoolFile{f: f, extent: b.place.extent}}
	err = b.nodeLoop(ctx, sw)
	for i := 0; i < len(b.place.groups) && err == nil; i++ {
		err = sw.file.flush(&b.place.groups[i].spool)
	}
	if cerr := f.Close(); cerr != nil && err == nil {
		err = fmt.Errorf("bulk: close node spool: %w", cerr)
	}
	if err != nil {
		return err
	}
	if err := b.flushGroupPages(ctx); err != nil {
		return err
	}
	if !b.cfg.preserveIDs {
		if b.stats.NodeHighWater, err = b.finishIDs(); err != nil {
			return err
		}
	}
	return b.flushFree(&b.freeNode)
}

// flushGroupPages writes the dynamic pages of the groups beside group 0, whose page takes the runs
// that follow.
func (b *builder) flushGroupPages(ctx context.Context) error {
	first := b.env.dyn
	for _, g := range b.place.groups[1:] {
		b.env.dyn = g.dyn
		if err := b.env.flushDyn(ctx); err != nil {
			return err
		}
		g.dyn = nil
	}
	b.env.dyn = first
	return nil
}

// nodeLoop reads the node stream and processes each node.
func (b *builder) nodeLoop(ctx context.Context, sw *spoolWriter) error {
	b.freeNode.tree = uint16(btree.TreeFreeNodeIDs)
	b.place.groups[0].dyn = b.env.dyn
	hw := pagefile.FirstID // of preserved ids; id 0 is reserved
	var n uint64
	for nd, err := range b.in.Nodes {
		if err != nil {
			return fmt.Errorf("bulk: node stream: %w", err)
		}
		if nd == nil {
			return fmt.Errorf("%w: nil node", ErrInvalidInput)
		}
		n++
		if n%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if err := b.node(ctx, sw, n, &hw, nd); err != nil {
			return err
		}
	}
	b.env.dyn = b.place.groups[0].dyn
	b.stats.Nodes = n
	b.stats.NodeHighWater = hw
	return nil
}

// placeNode gives node nd, whose labels are interned in stream order in b.labels, its id and its
// group.
func (b *builder) placeNode(nd *Node, hw *uint64) (id uint64, g int, err error) {
	if b.cfg.preserveIDs {
		id, err = b.nextID(nd.ID, record.MaxNodeID, hw, &b.freeNode, "node")
		b.place.groups[0].n++
		return id, 0, err
	}
	var first uint32
	if len(b.labels) > 0 {
		first = b.labels[0]
	}
	return b.place.take(first)
}

// node processes the node at position pos of the stream: tokens, id, property
// block, chains, user key, counts, constraints, property indexes, spool record.
// The token index waits for step 3, which meets the ids in ascending order.
func (b *builder) node(ctx context.Context, sw *spoolWriter, pos uint64, hw *uint64, nd *Node) error {
	b.labels = b.labels[:0]
	for _, name := range nd.Labels {
		l, err := b.intern(record.TokenLabel, name)
		if err != nil {
			return err
		}
		b.labels = append(b.labels, l)
	}
	id, g, err := b.placeNode(nd, hw)
	if err != nil {
		return err
	}
	input := pos // the id by which the input knows the node
	if b.cfg.preserveIDs {
		input = id
	}
	b.env.dyn = b.place.groups[g].dyn
	slices.Sort(b.labels)
	b.labels = slices.Compact(b.labels)
	if len(b.labels) > 0xFFFF {
		return fmt.Errorf("%w: node %d has %d labels", ErrInvalidInput, input, len(b.labels))
	}
	block, err := b.encodeProps(ctx, id, input, nd.Props)
	if err != nil {
		return err
	}
	rec := spoolNode{id: id, labels: b.labels, props: block}
	if record.NeedsLabelChain(len(b.labels)) {
		b.valBuf = record.AppendLabelList(b.valBuf[:0], b.labels)
		if rec.labelChain, err = b.env.writeChain(ctx, id, b.valBuf); err != nil {
			return err
		}
		rec.labelsChained = true
	}
	if record.NeedsBlockChain(len(block)) {
		if rec.propsChain, err = b.env.writeBlockChain(ctx, id, block); err != nil {
			return err
		}
		rec.propsChained = true
	}
	if len(nd.Key) > 0 {
		if err := b.userKey(ctx, id, input, nd.Key); err != nil {
			return err
		}
	}
	for k := range count.NodeKeys(b.labels) {
		b.agg.add(k, 1)
	}
	for _, l := range b.labels {
		b.labelN[l]++
		if err := b.entityIndexes(index.EntityNode, l, id, input); err != nil {
			var ce *ConstraintViolationError
			if errors.As(err, &ce) {
				ce.Key = bytes.Clone(nd.Key)
			}
			return err
		}
	}
	if err := b.agg.err(); err != nil {
		return err
	}
	return sw.write(&b.place.groups[g].spool, &rec)
}

// userKey feeds the ID_BY_KEY and KEY_BY_ID entries of node id's key enc; an
// error names the node by input.
func (b *builder) userKey(ctx context.Context, id, input uint64, enc []byte) error {
	if err := record.CheckUserKey(enc); err != nil {
		return fmt.Errorf("%w: node %d: %w", ErrInvalidInput, input, err)
	}
	key, flags := record.AppendUserKeyTreeKey(b.keyBuf[:0], enc, id)
	b.keyBuf = key
	b.valBuf = record.AppendUserKeyValue(b.valBuf[:0], frozenHeader(0), id)
	if err := b.ixAdd(uint16(btree.TreeIDByKey), key, flags, b.valBuf); err != nil {
		return err
	}
	k := record.KeyByIDKey(id)
	if len(enc) <= record.KeyByIDInlineMaxBytes {
		return b.ixAdd(uint16(btree.TreeKeyByID), k[:], 0, enc)
	}
	ref, err := b.env.writeChain(ctx, record.UserKeyChainOwner(id), enc)
	if err != nil {
		return err
	}
	b.valBuf = record.AppendChainRef(b.valBuf[:0], ref)
	return b.ixAdd(uint16(btree.TreeKeyByID), k[:], btree.FlagValueChain, b.valBuf)
}

// frozenHeader returns the header of a bulk-built version: committed at
// FrozenTS (visible to every snapshot), no undo, in use, with flags extra.
func frozenHeader(extra record.Flags) record.Header {
	return record.Header{Flags: record.FlagInUse | extra}
}

// entityIndexes applies the definitions scoped by token to entity id of kind
// e, whose sorted properties are b.props: NOT NULL and PROPERTY TYPE checks,
// property-index entries and UNIQUE check records. Errors name the entity by
// input.
func (b *builder) entityIndexes(e index.Entity, token uint32, id, input uint64) error {
	for _, it := range b.checks[e][token] {
		p, found := findProp(b.props, it.def.PropKeyID)
		switch {
		case it.ckind == index.ConstraintNotNull && !found:
			return &ConstraintViolationError{Constraint: it.def.Name, Kind: it.ckind, Entity: e, EntityID: input, Reason: index.ReasonMissing}
		case it.ckind == index.ConstraintPropertyType && found && !it.typ.Accepts(p.Value):
			return &ConstraintViolationError{Constraint: it.def.Name, Kind: it.ckind, Entity: e, EntityID: input, Value: p.Value, Reason: index.ReasonType}
		}
	}
	if len(b.propIdx[e]) == 0 {
		return nil
	}
	for i := range b.props {
		p := &b.props[i]
		k := tokenProp{token, p.Key}
		for _, tree := range b.propIdx[e][k] {
			key, flags, err := index.AppendEntryKey(b.keyBuf[:0], p.Value, id)
			if err != nil {
				return fmt.Errorf("%w: entity %d: %w", ErrInvalidInput, input, err)
			}
			b.keyBuf = key
			if err := b.ixAdd(tree, key, flags, nil); err != nil {
				return err
			}
		}
		for _, ord := range b.uniqIdx[e][k] {
			if err := b.uniqueRecord(ord, p.Value, id, input); err != nil {
				return err
			}
		}
	}
	return nil
}

// uniqueFoldInline is the longest folded encoding a UNIQUE check record keeps
// whole; a longer one is replaced by its SHA-256.
const uniqueFoldInline = 256

// uniqueRecord feeds the UNIQUE check record of value v of entity id for
// check ordinal ord: key = form ‖ id BE, where form is 0x00 ‖ folded
// encoding, or 0x01 ‖ SHA-256(folded) for a long one. Equal values have equal
// forms, so a violation is two neighbours with equal forms.
func (b *builder) uniqueRecord(ord uint16, v lpg.PropertyValue, id, input uint64) error {
	folded, err := index.AppendFoldedKey(b.valBuf[:0], v)
	if err != nil {
		return fmt.Errorf("%w: entity %d: %w", ErrInvalidInput, input, err)
	}
	b.valBuf = folded
	key := b.keyBuf[:0]
	if len(folded) <= uniqueFoldInline {
		key = append(append(key, 0x00), folded...)
	} else {
		sum := sha256.Sum256(folded)
		key = append(append(key, 0x01), sum[:]...)
	}
	key = binary.BigEndian.AppendUint64(key, id)
	b.keyBuf = key
	return b.ixAdd(uniqueTagBit|ord, key, 0, nil)
}

// findProp returns the property of key k in the sorted props.
func findProp(props []record.Prop, k uint32) (record.Prop, bool) {
	i, ok := slices.BinarySearchFunc(props, k, func(p record.Prop, k uint32) int {
		switch {
		case p.Key < k:
			return -1
		case p.Key > k:
			return 1
		}
		return 0
	})
	if !ok {
		return record.Prop{}, false
	}
	return props[i], true
}

// spoolNode is one node of the spool: what step 3 needs to write its record
// and step 4 its statistics. The property block is kept
// unchained even when the record references its chain.
type spoolNode struct {
	labels        []uint32
	props         []byte
	labelChain    record.ChainRef
	propsChain    record.ChainRef
	id            uint64
	labelsChained bool
	propsChained  bool
}

// Spool flags.
const (
	spoolLabelsChained = 1 << 0
	spoolPropsChained  = 1 << 1
	// maxSpoolProps bounds a spooled property block on read (§1.4: a length
	// read from a file is checked before use). Out-of-line values keep a
	// block far below it.
	maxSpoolProps = 1 << 28
)

// spoolWriter writes spool records: id u64, flags u8, labelCount u32, labels
// u32 each, [label chain ref], blockLen u32, block, [props chain ref]; little
// endian.
type spoolWriter struct {
	file spoolFile
	buf  []byte
}

// write appends n to the stream of its group: straight into the buffer of the stream, unless the
// record goes over the end of an extent.
func (s *spoolWriter) write(st *spoolStream, n *spoolNode) error {
	most := spoolNodeBytes + 4*len(n.labels) + len(n.props)
	if b := s.file.reserve(st, most); b != nil {
		st.appended(n.append(b))
		return nil
	}
	s.buf = n.append(s.buf[:0])
	return s.file.write(st, s.buf)
}

// spoolNodeBytes is the most that a spool record holds beside its labels and its block.
const spoolNodeBytes = 8 + 1 + 4 + 4 + 2*record.ChainRefBytes

// append appends the spool record of n to b.
func (n *spoolNode) append(b []byte) []byte {
	b = binary.LittleEndian.AppendUint64(b, n.id)
	var flags byte
	if n.labelsChained {
		flags |= spoolLabelsChained
	}
	if n.propsChained {
		flags |= spoolPropsChained
	}
	b = append(b, flags)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(n.labels))) //nolint:gosec // G115: <= 0xFFFF, checked by the caller
	b = record.AppendLabelList(b, n.labels)
	if n.labelsChained {
		b = record.AppendChainRef(b, n.labelChain)
	}
	b = binary.LittleEndian.AppendUint32(b, uint32(len(n.props))) //nolint:gosec // G115: a block of one record, far below 4 GiB
	b = append(b, n.props...)
	if n.propsChained {
		b = record.AppendChainRef(b, n.propsChain)
	}
	return b
}

// spoolReader reads the spool written by step 1, in id order: segment by
// segment, each from the stream of its group.
type spoolReader struct {
	f       *scratchFile
	r       *streamReader // stream of the segment
	err     error
	streams []streamReader // by group
	segs    segmentCursor
	node    spoolNode
	props   []byte // memory of a block that lies in two extents
	left    uint64 // nodes of the segment not read yet
	hdr     [17]byte
}

// openSpool opens the node spool. One reader is open at a time: the readers
// share the buffers of the groups.
func (b *builder) openSpool() (*spoolReader, error) {
	f, err := b.scratch.open(b.spoolPath)
	if err != nil {
		return nil, fmt.Errorf("bulk: open node spool: %w", err)
	}
	s := &spoolReader{f: f, segs: segmentCursor{p: b.place}, streams: make([]streamReader, len(b.place.groups))}
	for i, g := range b.place.groups {
		s.streams[i] = g.spool.reader(f)
	}
	return s, nil
}

// next reads the next node into s.node; false at the end or on error (err).
func (s *spoolReader) next() bool {
	if s.err != nil {
		return false
	}
	for s.left == 0 {
		seg, ok := s.segs.next()
		if !ok {
			return false
		}
		s.r, s.left = &s.streams[seg.group], seg.used
		if seg.base == 0 {
			s.left-- // id 0 names no node
		}
	}
	s.left--
	if _, err := io.ReadFull(s.r, s.hdr[:13]); err != nil {
		s.err = fmt.Errorf("bulk: read node spool: %w", err)
		return false
	}
	n := &s.node
	n.id = binary.LittleEndian.Uint64(s.hdr[0:])
	flags := s.hdr[8]
	nl := binary.LittleEndian.Uint32(s.hdr[9:])
	if nl > 0xFFFF {
		s.err = fmt.Errorf("bulk: node spool record %d has %d labels", n.id, nl)
		return false
	}
	n.labelsChained = flags&spoolLabelsChained != 0
	n.propsChained = flags&spoolPropsChained != 0
	n.labels = slices.Grow(n.labels[:0], int(nl))
	var w [4]byte
	for range nl {
		if _, err := io.ReadFull(s.r, w[:]); err != nil {
			s.err = fmt.Errorf("bulk: read node spool: %w", err)
			return false
		}
		n.labels = append(n.labels, binary.LittleEndian.Uint32(w[:]))
	}
	var err error
	if n.labelsChained {
		if n.labelChain, err = s.chainRef(); err != nil {
			s.err = err
			return false
		}
	}
	if _, err := io.ReadFull(s.r, w[:]); err != nil {
		s.err = fmt.Errorf("bulk: read node spool: %w", err)
		return false
	}
	np := binary.LittleEndian.Uint32(w[:])
	if np > maxSpoolProps {
		s.err = fmt.Errorf("bulk: node spool record %d has a property block of %d bytes", n.id, np)
		return false
	}
	most := int(np)
	if n.propsChained {
		most += record.ChainRefBytes // the rest of the record, whose reading must not replace the block
	}
	if n.props = s.r.window(int(np), most); n.props == nil {
		s.props = slices.Grow(s.props[:0], int(np))[:np]
		n.props = s.props
		if _, err := io.ReadFull(s.r, n.props); err != nil {
			s.err = fmt.Errorf("bulk: read node spool: %w", err)
			return false
		}
	}
	if n.propsChained {
		if n.propsChain, err = s.chainRef(); err != nil {
			s.err = err
			return false
		}
	}
	return true
}

// chainRef reads one chain reference.
func (s *spoolReader) chainRef() (record.ChainRef, error) {
	var b [record.ChainRefBytes]byte
	if _, err := io.ReadFull(s.r, b[:]); err != nil {
		return record.ChainRef{}, fmt.Errorf("bulk: read node spool: %w", err)
	}
	return record.DecodeChainRef(b[:])
}

// close closes the spool file.
func (s *spoolReader) close() error { return s.f.Close() }

// nodePageHeader returns the header words of a node record page.
func nodePageHeader() [4]uint64 {
	return pagefile.PageHeader{Type: pagefile.PageTypeNodeRecords, FormatVersion: pagefile.PageFormatVersion}.Words()
}

// relPageHeader returns the header words of a relationship record page.
func relPageHeader() [4]uint64 {
	return pagefile.PageHeader{Type: pagefile.PageTypeRelRecords, FormatVersion: pagefile.PageFormatVersion}.Words()
}

// recordPage accumulates the image of one record page of nodes.bin or
// rels.bin; records arrive in id order, so each page is written once.
type recordPage struct {
	words  [pagefile.PageSize / 8]uint64
	header [4]uint64 // of every page of the file
	kind   pagefile.FileKind
	page   uint64
	next   uint64 // the first page not written yet; 0 before the first
	used   bool
}

// at returns the image of page, writing the previous page first.
func (p *recordPage) at(ctx context.Context, e *env, page uint64) error {
	if p.used && p.page == page {
		return nil
	}
	if err := p.flush(ctx, e); err != nil {
		return err
	}
	if err := p.fill(ctx, e, page); err != nil {
		return err
	}
	p.words = [pagefile.PageSize / 8]uint64{}
	copy(p.words[:4], p.header[:])
	p.page, p.used = page, true
	return nil
}

// flush writes the page being filled.
func (p *recordPage) flush(ctx context.Context, e *env) error {
	if !p.used {
		return nil
	}
	p.used = false
	p.next = p.page + 1
	return e.putPage(ctx, p.kind, p.page, &p.words)
}

// fill writes the pages before end that hold no record, with their header only: every
// page below the id high-water exists (§1.8).
func (p *recordPage) fill(ctx context.Context, e *env, end uint64) error {
	first := max(p.next, pagefile.RecordPagesEnd(p.kind, 0))
	if first >= end {
		return nil
	}
	p.words = [pagefile.PageSize / 8]uint64{}
	copy(p.words[:4], p.header[:])
	for pg := first; pg < end; pg++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := e.putPage(ctx, p.kind, pg, &p.words); err != nil {
			return err
		}
	}
	p.next = end
	return nil
}

// tokenName returns the name of token kind/id.
func (b *builder) tokenName(kind record.TokenKind, id uint32) string {
	if names := b.tokens[kind].names; id >= record.FirstTokenID && int(id-record.FirstTokenID) < len(names) {
		return names[id-record.FirstTokenID]
	}
	return "?"
}
