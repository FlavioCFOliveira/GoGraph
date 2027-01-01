package index

import (
	"bytes"
	"context"
	"errors"
	"math"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
)

// PropIndex is one property index (docs/storage-format-v1.md §12.6, N55;
// decisions D9a, D10a, D21): one ordered B+tree of `(enc(value), id)` keys
// that serves both the hash and the range index kinds. Entries are candidates
// (D9a): a writer inserts the entry of every value it writes; only purge
// ([Purger]) and the rollback of the insert ([Indexes.UndoInsert]) remove
// one; every seek rechecks each candidate against the version its reader's
// snapshot sees.
//
// PropIndex is safe for concurrent use by any number of goroutines. Inserts
// of one entity serialise on its stripe; seeks take no lock.
type PropIndex struct {
	x    *Indexes
	tree *btree.Tree
	def  PropDef
	// populating is set while the index is being built (schema state
	// POPULATING, populate.go): writers maintain it, readers do not use it.
	populating atomic.Bool
	// onlineTS is the commit timestamp of the transaction that made the
	// index ONLINE ([Indexes.MarkOnline]); 0 for an index registered online
	// (complete for every snapshot). Stored before populating is cleared.
	onlineTS atomic.Uint64
}

// Def returns the index definition.
func (p *PropIndex) Def() PropDef { return p.def }

// Insert adds the entry (v, id) as part of w's transaction. An absent entry
// is inserted in one WRITE record with its IDXINS undo record, prepared under
// the leaf's exclusive latch; rollback deletes it. An existing entry is not
// changed (FINDING 4274: rollback must not delete what another version may
// need), and an undo-only WRITE record logs the no-flip IDXINS record, whose
// rollback changes nothing and which purge of the transaction, if it rolls
// back, re-checks (rmp #3739); for a writer of a build see [Writer.Build]. An encoding longer than MaxInlineValueBytes
// takes the oversize form (D21); no write is refused for its size.
//
// The caller has already written the record version that holds v (the
// write-before-index protocol, doc.go) and holds no page latch. Insert waits
// for id's stripe, page I/O, undo space and WAL credits, honouring ctx. It
// fails with an error wrapping record.ErrInvalidValue for a value the property
// store refuses, btree.ErrTreeDropped or btree.ErrTreeNotFound once purge has
// dropped or released the tree of an index the caller still holds, and the
// errors of the undo handle, the tree and the WAL. A transaction that takes the
// index from the registry does not meet that error: a DROP unregisters the
// index before it is published, and purge waits for the older transactions
// (rmp #3962).
func (p *PropIndex) Insert(ctx context.Context, w *Writer, v value.PropertyValue, id uint64) error {
	if w == nil {
		return ErrInvalidConfig
	}
	key, flags, err := AppendEntryKey(w.key[:0], v, id)
	w.key = key
	if cap(w.key) > maxRetainedBytes {
		defer func() { w.key = nil }()
	}
	if err != nil {
		return err
	}
	if err := w.begin(ctx, insertReserve(len(key))); err != nil {
		return err
	}
	defer w.end(p.x)
	mu := p.x.lockEntity(p.def.Entity, id)
	defer mu.Unlock()
	if err := w.takeCredits(ctx, p.x); err != nil {
		return err
	}
	w.log = writeLog{tx: w.Tx, credits: &w.credits, treeID: p.def.TreeID, cid: w.CID, kind: writeInsert, key: key}
	err = p.tree.Insert(ctx, btree.Entry{Key: key, Flags: flags}, &w.log)
	w.log.AbandonFill()
	if errors.Is(err, btree.ErrKeyExists) {
		return w.present(ctx, p, id, key)
	}
	return err
}

// Present reports whether the entry (v, id) is there and stays there for a writer of a build:
// where it returns true, [PropIndex.Insert] with [Writer.Build] would have written nothing. It
// decides as that does, under the same stripe, and fails with [ErrEntryUnsettled] where that
// does; but it only reads the leaf, so w needs no transaction handle yet. Of w it uses the
// scratch alone.
func (p *PropIndex) Present(ctx context.Context, w *Writer, v value.PropertyValue, id uint64) (bool, error) {
	key, _, err := AppendEntryKey(w.key[:0], v, id)
	w.key = key
	if cap(w.key) > maxRetainedBytes {
		defer func() { w.key = nil }()
	}
	if err != nil {
		return false, err
	}
	mu := p.x.lockEntity(p.def.Entity, id)
	defer mu.Unlock()
	if _, _, found, err := p.tree.Get(ctx, key, nil); err != nil || !found {
		return false, err
	}
	if err := p.settled(ctx, id); err != nil {
		return false, err
	}
	return true, nil
}

// Bound is one end of a range seek: a value and whether the range excludes
// it. A nil *Bound is an unbounded end.
//
// A Bound is a plain value and safe for concurrent reads.
type Bound struct {
	Value     value.PropertyValue
	Exclusive bool
}

// span is a slice of a cursor's scratch, by offset, so the scratch may grow
// while ranges are built.
type span struct {
	off, n int
	set    bool
}

// seekRange is one key range of a seek: the tree bounds [treeLo, treeHi) and
// the exact bounds on the full encoding, each optional.
type seekRange struct {
	treeLo, treeHi span
	lo, hi         span
	loExcl, hiExcl bool
}

// maxSeekRanges bounds the key ranges of one seek: one per numeric class.
const maxSeekRanges = 2

// group is the comparability group of a seek value: the classes whose values
// openCypher compares with it.
type group uint8

const (
	groupNone group = iota
	groupNumeric
	groupString
	groupBool
	groupTime
	groupTemporal // + the temporal kind, see temporalGroup
)

// seekGroup returns the group of v and the temporal kind of a temporal; ok is
// false for a kind openCypher does not order (byte arrays, lists, points,
// durations).
func seekGroup(v value.PropertyValue) (group, value.TemporalKind, bool) {
	switch v.Kind() {
	case value.PropInt64, value.PropFloat64:
		return groupNumeric, 0, true
	case value.PropString:
		return groupString, 0, true
	case value.PropBool:
		return groupBool, 0, true
	case value.PropTime:
		return groupTime, 0, true
	case value.PropTemporal:
		t, _ := v.Temporal()
		if t.Kind == value.TemporalDuration {
			return groupNone, 0, false
		}
		return groupTemporal, t.Kind, true
	}
	return groupNone, 0, false
}

// SeekEqual returns a cursor over the entities whose value of the indexed
// property equals v at snapshot s, under openCypher equality: an integer and
// a float are equal when they are the same number, −0.0 equals 0.0, NaN
// equals nothing, and two DateTime, or two Time, of one instant are equal
// whatever their offsets and zones (rmp #4025): the seek covers the keys of all
// of them. Each candidate is rechecked against the version s sees
// (D9a). Ids come in ascending order within one encoded value. It fails with
// ErrUnsupportedSeek for a list holding numbers, DateTime or Time, whose equal
// lists have many encodings, and with an error wrapping
// record.ErrInvalidValue for a value the property store refuses.
func (p *PropIndex) SeekEqual(ctx context.Context, v value.PropertyValue, s mvcc.Snapshot) (c *PropCursor, err error) {
	var h PropCursor
	if h.propScan, err = p.seekEqual(ctx, v, s); err == nil {
		c = &h
	}
	return // small enough to be inlined, as btree.Tree.Seek is
}

func (p *PropIndex) seekEqual(ctx context.Context, v value.PropertyValue, s mvcc.Snapshot) (*propScan, error) {
	c := p.cursor(ctx, s)
	var err error
	switch v.Kind() {
	case value.PropInt64:
		i, _ := v.Int64()
		c.addIntRange(i, i)
		if f := float64(i); f >= -twoTo63 && f < twoTo63 && int64(f) == i {
			c.addFloatRange(f, f)
		}
	case value.PropFloat64:
		f, _ := v.Float64()
		if math.IsNaN(f) {
			break
		}
		c.addFloatRange(f, f)
		if f >= -twoTo63 && f < twoTo63 && f == math.Trunc(f) {
			c.addIntRange(int64(f), int64(f))
		}
	case value.PropList:
		elems, _ := v.List()
		for _, e := range elems {
			if k := e.Kind(); k == value.PropInt64 || k == value.PropFloat64 || zoned(e) {
				c.release()
				return nil, ErrUnsupportedSeek
			}
		}
		err = c.addPoint(v)
	case value.PropTemporal:
		if zoned(v) {
			err = c.addClassRange(&Bound{Value: v}, &Bound{Value: v})
			break
		}
		err = c.addPoint(v)
	default:
		err = c.addPoint(v)
	}
	if err != nil {
		c.release()
		return nil, err
	}
	return c, nil
}

// SeekRange returns a cursor over the entities whose value of the indexed
// property lies between lo and hi at snapshot s, under openCypher ordering:
// integers and floats in one numeric order (one key range per numeric kind),
// NaN in no range, strings by byte order, temporals of one kind by their
// instant. A nil bound is unbounded; with both nil the cursor returns every
// entity that holds the property. Bounds of two different groups admit
// nothing. Each candidate is rechecked against the version s sees (D9a). It
// fails with ErrUnsupportedSeek for a bound of a kind openCypher does not
// order (byte arrays, lists, points, durations).
func (p *PropIndex) SeekRange(ctx context.Context, lo, hi *Bound, s mvcc.Snapshot) (c *PropCursor, err error) {
	var h PropCursor
	if h.propScan, err = p.seekRange(ctx, lo, hi, s); err == nil {
		c = &h
	}
	return // small enough to be inlined, as btree.Tree.Seek is
}

func (p *PropIndex) seekRange(ctx context.Context, lo, hi *Bound, s mvcc.Snapshot) (*propScan, error) {
	c := p.cursor(ctx, s)
	if lo == nil && hi == nil {
		c.ranges[0] = seekRange{}
		c.nr = 1
		return c, nil
	}
	var g group
	var tk value.TemporalKind
	for _, b := range []*Bound{lo, hi} {
		if b == nil {
			continue
		}
		bg, btk, ok := seekGroup(b.Value)
		if !ok {
			c.release()
			return nil, ErrUnsupportedSeek
		}
		if g != groupNone && (bg != g || btk != tk) {
			return c, nil // different groups: nothing compares with both
		}
		g, tk = bg, btk
	}
	var err error
	if g == groupNumeric {
		c.addNumericRange(lo, hi)
	} else {
		err = c.addClassRange(lo, hi)
	}
	if err != nil {
		c.release()
		return nil, err
	}
	return c, nil
}

// PropCursor iterates the entities a [PropIndex.SeekEqual] or
// [PropIndex.SeekRange] admits, in key order (by value, then id) within each
// key range.
//
// A PropCursor is owned by one goroutine and is not safe for concurrent use.
// ID is valid after a Next that returned true. A closed cursor returns nothing, its Err is
// not nil, and a second Close does nothing ([btree.Cursor]).
type PropCursor struct{ *propScan }

// closedPropScan is the state of every closed cursor. Nothing writes to it.
var closedPropScan = &propScan{err: errCursorClosed, done: true}

// propScan is the pooled state of a [PropCursor].
type propScan struct {
	p      *PropIndex
	ctx    context.Context //nolint:containedctx // the seek's context, checked by every Next
	bc     btree.Cursor    // set while open
	lk     *lookup
	err    error
	buf    []byte
	s      mvcc.Snapshot
	ranges [maxSeekRanges]seekRange
	id     uint64
	nr, ri int
	open   bool
	done   bool
}

// cursor takes a pooled cursor for a seek of p at s.
func (p *PropIndex) cursor(ctx context.Context, s mvcc.Snapshot) *propScan {
	c, _ := p.x.propCursors.Get().(*propScan)
	if c == nil {
		c = new(propScan)
	}
	lk, _ := p.x.lookups.Get().(*lookup)
	if lk == nil {
		lk = new(lookup)
	}
	buf := c.buf[:0]
	*c = propScan{p: p, ctx: ctx, s: s, lk: lk, buf: buf}
	return c
}

// twoTo63 is 2^63 as a float64: the first float above every int64.
const twoTo63 = 9223372036854775808.0

// push appends b to the cursor's scratch and returns its span.
func (c *propScan) push(b []byte) span {
	off := len(c.buf)
	c.buf = append(c.buf, b...)
	return span{off: off, n: len(b), set: true}
}

// bytesOf returns the bytes of sp.
func (c *propScan) bytesOf(sp span) []byte {
	if !sp.set {
		return nil
	}
	return c.buf[sp.off : sp.off+sp.n]
}

// addEncRange adds the range of full encodings [lo, hi] (each end optional,
// with its exclusivity): the tree scans from lo's 256-byte prefix to the
// successor of hi's, so an oversize entry whose prefix overlaps the bounds is
// visited, and every entry is then filtered on its full encoding. An exclusive end of at
// most 256 bytes leaves out the entries of its own value, which are the keys that start
// with it (no encoding is a prefix of another).
func (c *propScan) addEncRange(lo, hi []byte, loExcl, hiExcl bool) {
	if c.nr == maxSeekRanges {
		return
	}
	r := seekRange{loExcl: loExcl, hiExcl: hiExcl}
	if lo != nil {
		r.lo = c.push(lo)
		var stack [PrefixBytes]byte
		if succ, ok := prefixSuccessor(stack[:0], lo[:min(len(lo), PrefixBytes)]); ok && loExcl && len(lo) <= PrefixBytes {
			r.treeLo = c.push(succ)
		} else {
			r.treeLo = c.push(lo[:min(len(lo), PrefixBytes)])
		}
	}
	if hi != nil {
		r.hi = c.push(hi)
		var stack [PrefixBytes]byte
		if hiExcl && len(hi) <= PrefixBytes {
			r.treeHi = c.push(hi)
		} else if succ, ok := prefixSuccessor(stack[:0], hi[:min(len(hi), PrefixBytes)]); ok {
			r.treeHi = c.push(succ)
		}
	}
	c.ranges[c.nr] = r
	c.nr++
}

// addIntRange adds the Int64 range [lo, hi] when it is not empty.
func (c *propScan) addIntRange(lo, hi int64) {
	if lo > hi {
		return
	}
	var a, b [9]byte
	c.addEncRange(appendSigned(append(a[:0], classInt), lo), appendSigned(append(b[:0], classInt), hi), false, false)
}

// addFloatRange adds the Float64 range [lo, hi] when it is not empty; neither
// end is NaN.
func (c *propScan) addFloatRange(lo, hi float64) {
	if lo > hi {
		return
	}
	var a, b [9]byte
	c.addEncRange(appendFloat(append(a[:0], classFloat), lo), appendFloat(append(b[:0], classFloat), hi), false, false)
}

// addPoint adds the equality range of v's encoding.
func (c *propScan) addPoint(v value.PropertyValue) error {
	mark := len(c.buf)
	enc, err := appendKeyVia(c.buf, &c.lk.val, v)
	if err != nil {
		return err
	}
	c.buf = enc
	e := c.buf[mark:]
	if len(e) <= MaxInlineValueBytes {
		c.addEncRange(e, e, false, false)
		return nil
	}
	// Oversize: scan exactly the entries of the value's prefix and hash.
	r := seekRange{lo: span{off: mark, n: len(e), set: true}, hi: span{off: mark, n: len(e), set: true}}
	var formBuf [oversizeValueBytes]byte
	form, _ := appendKeyForm(formBuf[:0], e)
	r.treeLo = c.push(form)
	var succBuf [oversizeValueBytes]byte
	if succ, ok := prefixSuccessor(succBuf[:0], form); ok {
		r.treeHi = c.push(succ)
	}
	c.ranges[c.nr] = r
	c.nr++
	return nil
}

// addClassRange adds the range of a non-numeric class between the encodings
// of lo and hi; an unbounded end stops at the class boundary.
func (c *propScan) addClassRange(lo, hi *Bound) error {
	var class byte
	var loEnc, hiEnc []byte
	mark := len(c.buf)
	if lo != nil {
		enc, err := appendKeyVia(c.buf, &c.lk.val, lo.Value)
		if err != nil {
			return err
		}
		c.buf = enc
		class = enc[mark]
	}
	loEnd := len(c.buf)
	if hi != nil {
		enc, err := appendKeyVia(c.buf, &c.lk.val, hi.Value)
		if err != nil {
			return err
		}
		c.buf = enc
		class = enc[loEnd]
	}
	if lo != nil {
		loEnc = c.buf[mark:loEnd]
	}
	if hi != nil {
		hiEnc = c.buf[loEnd:]
	}
	var lob, hib [1]byte
	loExcl, hiExcl := lo != nil && lo.Exclusive, hi != nil && hi.Exclusive
	if n := instantEnc(class); n != 0 {
		// The offset and the zone after the instant do not count: the range begins and
		// ends between two instants.
		if lo != nil {
			loEnc, loExcl = instantEnd(loEnc[:n], lo.Exclusive), false
		}
		if hi != nil {
			hiEnc, hiExcl = instantEnd(hiEnc[:n], !hi.Exclusive), true
		}
	}
	if loEnc == nil {
		lob[0] = class
		loEnc = lob[:]
	}
	if hiEnc == nil {
		// Every encoding of the class starts with the class byte and is
		// below class+1.
		hib[0] = class + 1
		hiEnc, hiExcl = hib[:], true
	}
	if lo != nil && hi != nil {
		if cmp := bytes.Compare(loEnc, hiEnc); cmp > 0 || (cmp == 0 && (loExcl || hiExcl)) {
			return nil
		}
	}
	c.addEncRange(loEnc, hiEnc, loExcl, hiExcl)
	return nil
}

// zoned reports whether v is a DateTime or a Time: a value whose encoding goes on after
// its instant.
func zoned(v value.PropertyValue) bool {
	t, ok := v.Temporal()
	return ok && (t.Kind == value.TemporalDateTime || t.Kind == value.TemporalTime)
}

// instantEnc returns the length of the encoding of a class up to its instant, 0 for a class
// that is not zoned.
func instantEnc(class byte) int {
	switch class {
	case classZonedTime:
		return temporalTimeEnc
	case classZonedDateTime:
		return temporalDateTimeEnc
	}
	return 0
}

// instantEnd returns the lower end of the encodings that begin with the instant enc, or,
// when after is set, the lowest encoding past all of them.
func instantEnd(enc []byte, after bool) []byte {
	if !after {
		return enc
	}
	end, _ := prefixSuccessor(nil, enc) // the class byte is below 0xFF
	return end
}

// addNumericRange adds one Int64 and one Float64 range admitting exactly the
// numbers between lo and hi (openCypher compares integers and floats as
// numbers); an unbounded end spans its kind, NaN excluded.
func (c *propScan) addNumericRange(lo, hi *Bound) {
	iLo, iHi := int64(math.MinInt64), int64(math.MaxInt64)
	fLo, fHi := math.Inf(-1), math.Inf(1)
	intOK, floatOK := true, true
	if lo != nil {
		iLo, intOK = intLower(lo.Value, lo.Exclusive)
		fLo, floatOK = floatLower(lo.Value, lo.Exclusive)
	}
	if hi != nil {
		var ok bool
		if iHi, ok = intUpper(hi.Value, hi.Exclusive); !ok {
			intOK = false
		}
		if fHi, ok = floatUpper(hi.Value, hi.Exclusive); !ok {
			floatOK = false
		}
	}
	if intOK {
		c.addIntRange(iLo, iHi)
	}
	if floatOK {
		c.addFloatRange(fLo, fHi)
	}
}

// numeric returns the integer or float of a numeric value.
func numeric(v value.PropertyValue) (i int64, f float64, isInt bool) {
	if i, ok := v.Int64(); ok {
		return i, 0, true
	}
	f, _ = v.Float64()
	return 0, f, false
}

// intLower returns the smallest int64 a lower bound admits; false when none.
func intLower(v value.PropertyValue, excl bool) (int64, bool) {
	i, f, isInt := numeric(v)
	if isInt {
		if excl {
			if i == math.MaxInt64 {
				return 0, false
			}
			return i + 1, true
		}
		return i, true
	}
	switch {
	case math.IsNaN(f) || f >= twoTo63:
		return 0, false
	case f < -twoTo63:
		return math.MinInt64, true
	}
	c := math.Ceil(f)
	r := int64(c)
	if excl && c == f {
		if r == math.MaxInt64 {
			return 0, false
		}
		r++
	}
	return r, true
}

// intUpper returns the largest int64 an upper bound admits; false when none.
func intUpper(v value.PropertyValue, excl bool) (int64, bool) {
	i, f, isInt := numeric(v)
	if isInt {
		if excl {
			if i == math.MinInt64 {
				return 0, false
			}
			return i - 1, true
		}
		return i, true
	}
	switch {
	case math.IsNaN(f) || f < -twoTo63:
		return 0, false
	case f >= twoTo63:
		return math.MaxInt64, true
	}
	fl := math.Floor(f)
	r := int64(fl)
	if excl && fl == f {
		if r == math.MinInt64 {
			return 0, false
		}
		r--
	}
	return r, true
}

// floatLower returns the smallest float a lower bound admits; false when none.
func floatLower(v value.PropertyValue, excl bool) (float64, bool) {
	i, f, isInt := numeric(v)
	if !isInt {
		switch {
		case math.IsNaN(f) || (excl && math.IsInf(f, 1)):
			return 0, false
		case excl:
			return math.Nextafter(f, math.Inf(1)), true
		}
		return f, true
	}
	g := float64(i)
	if c := cmpIntFloat(i, g); c > 0 || (excl && c == 0) {
		g = math.Nextafter(g, math.Inf(1))
	}
	return g, true
}

// floatUpper returns the largest float an upper bound admits; false when none.
func floatUpper(v value.PropertyValue, excl bool) (float64, bool) {
	i, f, isInt := numeric(v)
	if !isInt {
		switch {
		case math.IsNaN(f) || (excl && math.IsInf(f, -1)):
			return 0, false
		case excl:
			return math.Nextafter(f, math.Inf(-1)), true
		}
		return f, true
	}
	g := float64(i)
	if c := cmpIntFloat(i, g); c < 0 || (excl && c == 0) {
		g = math.Nextafter(g, math.Inf(-1))
	}
	return g, true
}

// cmpIntFloat compares i with the non-NaN float f exactly, as numbers.
func cmpIntFloat(i int64, f float64) int {
	switch {
	case f >= twoTo63:
		return -1
	case f < -twoTo63:
		return 1
	}
	t := math.Trunc(f)
	ti := int64(t)
	switch {
	case i < ti:
		return -1
	case i > ti:
		return 1
	case f > t:
		return -1
	case f < t:
		return 1
	}
	return 0
}

// admits reports whether the full encoding enc lies within r's exact bounds.
func (c *propScan) admits(r *seekRange, enc []byte) bool {
	if r.lo.set {
		if cmp := bytes.Compare(enc, c.bytesOf(r.lo)); cmp < 0 || (cmp == 0 && r.loExcl) {
			return false
		}
	}
	if r.hi.set {
		if cmp := bytes.Compare(enc, c.bytesOf(r.hi)); cmp > 0 || (cmp == 0 && r.hiExcl) {
			return false
		}
	}
	return true
}

// Next advances to the next admitted entity and reports whether there is
// one. It returns false at the end of the seek or on an error (see Err).
func (c *propScan) Next() bool {
	for !c.done {
		if err := readable(c.ctx, c.s); err != nil {
			return c.fail(err)
		}
		if !c.open {
			if c.ri >= c.nr {
				c.done = true
				return false
			}
			r := &c.ranges[c.ri]
			c.bc, c.open = *c.p.tree.Seek(c.ctx, c.bytesOf(r.treeLo), c.bytesOf(r.treeHi)), true
		}
		if !c.bc.Next() {
			err := c.bc.Err()
			c.bc.Close()
			c.open = false
			c.ri++
			if err != nil {
				return c.fail(err)
			}
			continue
		}
		r := &c.ranges[c.ri]
		key, f := c.bc.Key(), c.bc.Flags()
		part, id, ok := splitEntryKey(key, f)
		if !ok {
			return c.fail(corrupt("property-index entry key of the wrong shape"))
		}
		oversize := f&btree.FlagOversize != 0
		if !oversize && !c.admits(r, part) {
			continue
		}
		has, err := c.lk.value(c.ctx, c.p.x, &c.p.def, id, c.s)
		if err != nil {
			return c.fail(err)
		}
		if !has || !formMatches(part, f, c.lk.enc) || (oversize && !c.admits(r, c.lk.enc)) {
			continue
		}
		c.id = id
		return true
	}
	return false
}

// fail ends the iteration with err.
func (c *propScan) fail(err error) bool {
	c.err, c.done = err, true
	return false
}

// ID returns the current entity id.
func (c *propScan) ID() uint64 { return c.id }

// Err returns the error that ended the iteration, or nil.
func (c *propScan) Err() error { return c.err }

// Close ends the iteration and returns its state to the pool. Closing a closed or zero
// cursor does nothing.
func (h *PropCursor) Close() {
	c := h.propScan
	if c == nil || c == closedPropScan {
		return
	}
	h.propScan = closedPropScan
	c.release()
}

// release returns c to the pool.
func (c *propScan) release() {
	x := c.p.x
	c.bc.Close()
	c.lk.trim()
	x.lookups.Put(c.lk)
	buf := c.buf[:0]
	if cap(buf) > maxRetainedBytes {
		buf = nil
	}
	*c = propScan{buf: buf}
	x.propCursors.Put(c)
}
