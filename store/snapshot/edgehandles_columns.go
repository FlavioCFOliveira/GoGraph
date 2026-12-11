package snapshot

// edgehandles_columns.go — the column-encoded payload of edgehandles.bin format
// versions 3 to 5 (rmp #3153, #3305): the row-group writer and the bounded group
// reader both loaders decode it through.
//
// # Layout
//
// The decompressed version-3 and version-4 payload is a uint64 LE record count
// followed by row groups; the version-5 payload is the row groups followed by an
// end marker (uvarint 0) and the uint64 LE record count. A group carries n
// records (1..[ehGroupMaxRecords]):
//
//	uvarint n
//	uvarint groupLen                   byte length of the rest of the group
//	label sets:  uvarint m; m × (uvarint k; k × string)
//	key names:   uvarint m; m × string
//	key sets:    uvarint m; m × (uvarint k; k × uvarint keyIndex)
//	columns:     each uvarint blockLen, then blockLen bytes:
//	  src        n × zigzag uvarint, delta from the previous src (0 first)
//	  dst        n × uvarint
//	  handle     n × zigzag uvarint, delta from the previous handle (0 first)
//	  labelSet   n × uvarint label-set index
//	  keySet     n × uvarint key-set index
//	  one column per key name, in key-name order, holding the values of that
//	  key for the records whose key set names it, in record order
//
// A string is a uvarint length and its bytes. A key set lists its keys in the
// order the record's properties are restored (ascending key name, as the writer
// sorts them). A key column's block is one encoding byte and its body; a cell is
// a property kind byte, a uvarint value length and the value bytes the
// properties.bin codec writes ([encodePropertyValueInto]):
//
//	CONST    one cell, repeated for every value of the column
//	DICT     uvarint d; d cells; one uvarint dictionary index per value
//	DICTRLE  uvarint d; d cells; runs of (uvarint runLen >= 1, uvarint index)
//	DELTA    every value an Int64: zigzag uvarint delta from the previous (0 first)
//	PLAIN    one cell per value
//
// The writer emits, per column, the smallest of the encodings that apply (the
// rule DuckDB's column_data_checkpointer applies; rmp #3138 comments 1696-1697).

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// Row-group bounds. The writer closes a group before any of them would be
// exceeded; the reader refuses a group that exceeds them.
const (
	// ehGroupMaxRecords bounds the records of one group.
	ehGroupMaxRecords = 1 << 16
	// ehGroupMaxCells bounds the property values of one group, so a group whose
	// values cost no bytes (a CONST column) cannot ask for unbounded work.
	ehGroupMaxCells = 1 << 24
	// ehGroupTargetBytes is the raw size (names and encoded values) at which the
	// writer closes a group of two or more records.
	ehGroupTargetBytes = 4 << 20
	// ehGroupMaxLen bounds the encoded length of a group of two or more
	// records. A group of one record is bounded only by the per-record caps, as
	// the record of a row-layout file is.
	ehGroupMaxLen = 64 << 20
	// ehMinColumnarRecordLen is the fewest payload bytes a record occupies: one
	// byte in each of the five record columns.
	ehMinColumnarRecordLen = 5
	// ehGroupReadChunk is the step by which a group buffer grows while its
	// bytes are read, so a declared length allocates only as data arrives.
	ehGroupReadChunk = 1 << 20
	// ehPooledGroupCap is the largest group buffer a pooled reader keeps.
	ehPooledGroupCap = 8 << 20
	// ehDictProbe is the number of leading values the writer samples before it
	// builds a dictionary: a column whose sample is almost all distinct (more
	// than ehDictProbeDistinct) is not dictionary-encoded.
	ehDictProbe         = 64
	ehDictProbeDistinct = 56
)

// Key-column encodings.
const (
	ehColConst   byte = 1
	ehColDict    byte = 2
	ehColDictRLE byte = 3
	ehColDelta   byte = 4
	ehColPlain   byte = 5
)

// ehRecordColumns is the number of record columns ahead of the key columns.
const ehRecordColumns = 5

// ehColumn accumulates the values of one key of an open group: each cell is a
// kind byte followed by the value bytes, and ends[i] is the end of cell i.
type ehColumn struct {
	cells  []byte
	ends   []int
	allInt bool
}

// reset empties c, keeping its storage.
func (c *ehColumn) reset() {
	c.cells, c.ends, c.allInt = c.cells[:0], c.ends[:0], true
}

// cell returns cell i: its kind byte and value bytes.
func (c *ehColumn) cell(i int) []byte {
	start := 0
	if i > 0 {
		start = c.ends[i-1]
	}
	return c.cells[start:c.ends[i]]
}

// add appends one value.
func (c *ehColumn) add(kind lpg.PropertyKind, value []byte) {
	c.cells = append(c.cells, byte(kind))
	c.cells = append(c.cells, value...)
	c.ends = append(c.ends, len(c.cells))
	if kind != lpg.PropInt64 {
		c.allInt = false
	}
}

// ehGroupWriter builds the row groups of a version-3 payload. It is used by one
// goroutine; it is not safe for concurrent use.
type ehGroupWriter struct {
	srcs, dsts, handles    []uint64
	labelSetIDs, keySetIDs []uint32

	labelSetIdx map[string]uint32
	labelSets   [][]string
	keyIdx      map[string]uint32
	keyNames    []string
	keySetIdx   map[string]uint32
	keySets     [][]uint32
	cols        []ehColumn

	raw   int // raw bytes of the open group
	cells int // property values of the open group

	arena   propValueArena
	vals    [][]byte // the current record's encoded values
	setKey  []byte   // scratch encoding of a label or key set
	keyIDs  []uint32 // scratch key indices of the current record
	enc     []byte   // the group being encoded
	blk     []byte   // the column block being encoded
	dictIDs []uint32 // scratch dictionary index per value
}

func newEhGroupWriter() *ehGroupWriter {
	return &ehGroupWriter{
		labelSetIdx: make(map[string]uint32),
		keyIdx:      make(map[string]uint32),
		keySetIdx:   make(map[string]uint32),
	}
}

// add appends the record r to the open group, first writing the group to body
// when r does not fit it. It refuses, before anything is buffered, a record the
// reader would refuse: more than [maxPerRecordCount] labels or properties, a
// label or key longer than [maxStringTableLen], or a value longer than
// [maxValueLen].
func (g *ehGroupWriter) add(r *edgeHandleRaw, body io.Writer) error {
	if err := checkSnapshotPerRecordCount("edge handle label count", len(r.labels)); err != nil {
		return err
	}
	if err := checkSnapshotPerRecordCount("edge handle property count", len(r.propKeys)); err != nil {
		return err
	}
	g.arena.reset()
	g.vals = g.vals[:0]
	size := 24
	for _, l := range r.labels {
		if err := checkSnapshotStringLen("edge handle string-table entry", len(l)); err != nil {
			return err
		}
		size += 1 + len(l)
	}
	for j, k := range r.propKeys {
		if err := checkSnapshotStringLen("edge handle string-table entry", len(k)); err != nil {
			return err
		}
		v, err := encodePropertyValueInto(&g.arena, r.propVals[j])
		if err != nil {
			return err
		}
		if err := checkSnapshotValueLen("edge handle property value", len(v)); err != nil {
			return err
		}
		g.vals = append(g.vals, v)
		size += 3 + len(k) + len(v)
	}
	n := len(g.srcs)
	if n > 0 && (n >= ehGroupMaxRecords || g.cells+len(r.propKeys) > ehGroupMaxCells || g.raw+size > ehGroupTargetBytes) {
		if err := g.flush(body); err != nil {
			return err
		}
	}

	lsID := g.labelSetID(r.labels)
	ksID := g.keySetID(r.propKeys)
	g.srcs = append(g.srcs, r.src)
	g.dsts = append(g.dsts, r.dst)
	g.handles = append(g.handles, r.handle)
	g.labelSetIDs = append(g.labelSetIDs, lsID)
	g.keySetIDs = append(g.keySetIDs, ksID)
	for j, ki := range g.keySets[ksID] {
		g.cols[ki].add(r.propVals[j].Kind(), g.vals[j])
	}
	g.raw += size
	g.cells += len(r.propKeys)
	return nil
}

// labelSetID returns the index of the label set labels in the open group,
// adding it when it is new.
func (g *ehGroupWriter) labelSetID(labels []string) uint32 {
	g.setKey = binary.AppendUvarint(g.setKey[:0], uint64(len(labels)))
	for _, l := range labels {
		g.setKey = appendEhString(g.setKey, l)
	}
	if id, ok := g.labelSetIdx[string(g.setKey)]; ok {
		return id
	}
	id := uint32(len(g.labelSets)) //nolint:gosec // G115: at most one set per record, and a group holds at most ehGroupMaxRecords records
	g.labelSetIdx[string(g.setKey)] = id
	g.labelSets = append(g.labelSets, slices.Clone(labels))
	return id
}

// keySetID returns the index of the key set keys in the open group, adding the
// set, and any key name it introduces with its column, when it is new.
func (g *ehGroupWriter) keySetID(keys []string) uint32 {
	g.keyIDs = g.keyIDs[:0]
	for _, k := range keys {
		ki, ok := g.keyIdx[k]
		if !ok {
			ki = uint32(len(g.keyNames)) //nolint:gosec // G115: bounded by the group's cells, at most ehGroupMaxCells
			g.keyIdx[k] = ki
			g.keyNames = append(g.keyNames, k)
			if len(g.cols) < cap(g.cols) {
				g.cols = g.cols[:len(g.cols)+1]
				g.cols[ki].reset()
			} else {
				g.cols = append(g.cols, ehColumn{allInt: true})
			}
		}
		g.keyIDs = append(g.keyIDs, ki)
	}
	g.setKey = binary.AppendUvarint(g.setKey[:0], uint64(len(g.keyIDs)))
	for _, ki := range g.keyIDs {
		g.setKey = binary.AppendUvarint(g.setKey, uint64(ki))
	}
	if id, ok := g.keySetIdx[string(g.setKey)]; ok {
		return id
	}
	id := uint32(len(g.keySets)) //nolint:gosec // G115: at most one set per record, and a group holds at most ehGroupMaxRecords records
	g.keySetIdx[string(g.setKey)] = id
	g.keySets = append(g.keySets, slices.Clone(g.keyIDs))
	return id
}

// flush writes the open group to body, if it holds a record, and empties it.
func (g *ehGroupWriter) flush(body io.Writer) error {
	n := len(g.srcs)
	if n == 0 {
		return nil
	}
	e := g.enc[:0]
	e = binary.AppendUvarint(e, uint64(len(g.labelSets)))
	for _, set := range g.labelSets {
		e = binary.AppendUvarint(e, uint64(len(set)))
		for _, l := range set {
			e = appendEhString(e, l)
		}
	}
	e = binary.AppendUvarint(e, uint64(len(g.keyNames)))
	for _, k := range g.keyNames {
		e = appendEhString(e, k)
	}
	e = binary.AppendUvarint(e, uint64(len(g.keySets)))
	for _, set := range g.keySets {
		e = binary.AppendUvarint(e, uint64(len(set)))
		for _, ki := range set {
			e = binary.AppendUvarint(e, uint64(ki))
		}
	}
	e = g.appendBlock(e, appendDeltaColumn(g.blk[:0], g.srcs))
	e = g.appendBlock(e, appendUvarintColumn(g.blk[:0], g.dsts))
	e = g.appendBlock(e, appendDeltaColumn(g.blk[:0], g.handles))
	e = g.appendBlock(e, appendIDColumn(g.blk[:0], g.labelSetIDs))
	e = g.appendBlock(e, appendIDColumn(g.blk[:0], g.keySetIDs))
	for i := range g.keyNames {
		e = g.appendBlock(e, g.appendKeyColumn(g.blk[:0], &g.cols[i]))
	}
	g.enc = e
	if n > 1 && len(e) > ehGroupMaxLen {
		return fmt.Errorf("snapshot: edge handle group of %d records encodes to %d bytes, over the %d-byte bound", n, len(e), ehGroupMaxLen)
	}
	var hdr [2 * binary.MaxVarintLen64]byte
	h := binary.AppendUvarint(hdr[:0], uint64(n))
	h = binary.AppendUvarint(h, uint64(len(e)))
	if _, err := body.Write(h); err != nil {
		return err
	}
	if _, err := body.Write(e); err != nil {
		return err
	}
	g.reset()
	return nil
}

// appendBlock appends the length-prefixed column block blk to e. blk is kept as
// the scratch for the next block.
func (g *ehGroupWriter) appendBlock(e, blk []byte) []byte {
	g.blk = blk
	e = binary.AppendUvarint(e, uint64(len(blk)))
	return append(e, blk...)
}

// reset empties the open group, keeping its storage.
func (g *ehGroupWriter) reset() {
	g.srcs, g.dsts, g.handles = g.srcs[:0], g.dsts[:0], g.handles[:0]
	g.labelSetIDs, g.keySetIDs = g.labelSetIDs[:0], g.keySetIDs[:0]
	clear(g.labelSetIdx)
	clear(g.keyIdx)
	clear(g.keySetIdx)
	clear(g.labelSets)
	g.labelSets = g.labelSets[:0]
	clear(g.keyNames)
	g.keyNames = g.keyNames[:0]
	g.keySets = g.keySets[:0]
	g.cols = g.cols[:0]
	g.raw, g.cells = 0, 0
	if cap(g.enc) > ehPooledGroupCap {
		g.enc = nil
	}
}

// appendEhString appends s as a uvarint length and its bytes.
func appendEhString(b []byte, s string) []byte {
	b = binary.AppendUvarint(b, uint64(len(s)))
	return append(b, s...)
}

// zigzag maps a signed delta onto an unsigned varint-friendly value.
func zigzag(v int64) uint64 {
	return uint64(v<<1) ^ uint64(v>>63) //nolint:gosec // G115: zigzag encoding is a deliberate bit reinterpretation
}

// unzigzag inverts [zigzag].
func unzigzag(u uint64) int64 {
	return int64(u>>1) ^ -int64(u&1)
}

// appendDeltaColumn appends vs as zigzag deltas from the previous value, the
// first from 0. The subtraction wraps, and so does the reader's addition.
func appendDeltaColumn(b []byte, vs []uint64) []byte {
	prev := uint64(0)
	for _, v := range vs {
		b = binary.AppendUvarint(b, zigzag(int64(v-prev))) //nolint:gosec // G115: a wrapping difference, inverted by a wrapping addition
		prev = v
	}
	return b
}

// appendUvarintColumn appends vs as uvarints.
func appendUvarintColumn(b []byte, vs []uint64) []byte {
	for _, v := range vs {
		b = binary.AppendUvarint(b, v)
	}
	return b
}

// appendIDColumn appends ids as uvarints.
func appendIDColumn(b []byte, ids []uint32) []byte {
	for _, v := range ids {
		b = binary.AppendUvarint(b, uint64(v))
	}
	return b
}

// uvarintLen is the encoded length of v as a uvarint.
func uvarintLen(v uint64) int {
	n := 1
	for v >= 0x80 {
		v >>= 7
		n++
	}
	return n
}

// cellLen is the encoded length of a cell: kind byte, uvarint length, value.
func cellLen(cell []byte) int {
	v := len(cell) - 1
	return 1 + uvarintLen(uint64(v)) + v //nolint:gosec // G115: a cell holds its kind byte, so v >= 0
}

// appendCell appends cell (kind byte and value) with its value length.
func appendCell(b, cell []byte) []byte {
	b = append(b, cell[0])
	b = binary.AppendUvarint(b, uint64(len(cell)-1)) //nolint:gosec // G115: a cell holds its kind byte, so the length is >= 0
	return append(b, cell[1:]...)
}

// cellInt returns the value of an Int64 cell.
func cellInt(cell []byte) int64 {
	return int64(binary.LittleEndian.Uint64(cell[1:])) //nolint:gosec // G115: the inverse of the uint64(int64) the value codec writes
}

// appendKeyColumn appends the block of key column c: CONST when every value is
// equal, otherwise the smallest of DICTRLE, DICT, DELTA and PLAIN. On a tie
// DICTRLE wins; DELTA and DICT win only when strictly smaller.
func (g *ehGroupWriter) appendKeyColumn(b []byte, c *ehColumn) []byte {
	n := len(c.ends)
	plain := 0
	isConst := n > 0
	for i := range n {
		cell := c.cell(i)
		plain += cellLen(cell)
		if isConst && i > 0 && !bytes.Equal(cell, c.cell(0)) {
			isConst = false
		}
	}
	if isConst {
		return appendCell(append(b, ehColConst), c.cell(0))
	}
	best, bestSize := ehColPlain, plain

	if c.allInt {
		delta := 0
		prev := int64(0)
		for i := range n {
			v := cellInt(c.cell(i))
			delta += uvarintLen(zigzag(v - prev))
			prev = v
		}
		if delta < bestSize {
			best, bestSize = ehColDelta, delta
		}
	}

	dict := g.buildDict(c)
	var dictLen, idxLen, rleLen int
	if dict != nil {
		dictLen = uvarintLen(uint64(len(dict)))
		for _, i := range dict {
			dictLen += cellLen(c.cell(i))
		}
		for i := 0; i < n; {
			id := g.dictIDs[i]
			j := i + 1
			for j < n && g.dictIDs[j] == id {
				j++
			}
			idLen := uvarintLen(uint64(id))
			idxLen += (j - i) * idLen
			rleLen += uvarintLen(uint64(j-i)) + idLen //nolint:gosec // G115: a run length, positive
			i = j
		}
		if dictLen+rleLen <= bestSize {
			best, bestSize = ehColDictRLE, dictLen+rleLen
		}
		if dictLen+idxLen < bestSize {
			best = ehColDict
		}
	}

	b = append(b, best)
	switch best {
	case ehColDictRLE, ehColDict:
		b = binary.AppendUvarint(b, uint64(len(dict)))
		for _, i := range dict {
			b = appendCell(b, c.cell(i))
		}
		for i := 0; i < n; {
			id := g.dictIDs[i]
			if best == ehColDict {
				b = binary.AppendUvarint(b, uint64(id))
				i++
				continue
			}
			j := i + 1
			for j < n && g.dictIDs[j] == id {
				j++
			}
			b = binary.AppendUvarint(b, uint64(j-i)) //nolint:gosec // G115: a run length, positive
			b = binary.AppendUvarint(b, uint64(id))
			i = j
		}
	case ehColDelta:
		prev := int64(0)
		for i := range n {
			v := cellInt(c.cell(i))
			b = binary.AppendUvarint(b, zigzag(v-prev))
			prev = v
		}
	default:
		for i := range n {
			b = appendCell(b, c.cell(i))
		}
	}
	return b
}

// buildDict returns the dictionary of column c as the index of the first cell
// holding each distinct value, in first-seen order, and fills g.dictIDs with each
// cell's dictionary index. It returns nil when a dictionary cannot pay: more
// than half the cells are distinct, or the leading sample is almost all
// distinct.
func (g *ehGroupWriter) buildDict(c *ehColumn) []int {
	n := len(c.ends)
	if n < 2 {
		return nil
	}
	if n >= ehDictProbe && probeDistinct(c) > ehDictProbeDistinct {
		return nil
	}
	// One copy of the column, so every map key is a substring of it and an
	// insertion allocates no key of its own.
	all := string(c.cells)
	idx := make(map[string]uint32)
	var dict []int
	g.dictIDs = g.dictIDs[:0]
	start := 0
	for i := range n {
		end := c.ends[i]
		cell := all[start:end]
		start = end
		id, ok := idx[cell]
		if !ok {
			if len(dict) >= n/2 {
				return nil
			}
			id = uint32(len(dict)) //nolint:gosec // G115: at most n/2, n <= ehGroupMaxCells
			idx[cell] = id
			dict = append(dict, i)
		}
		g.dictIDs = append(g.dictIDs, id)
	}
	return dict
}

// probeDistinct counts the distinct values among the first [ehDictProbe] cells
// of c, stopping once it exceeds [ehDictProbeDistinct]. It compares cells
// directly, so the probe allocates nothing.
func probeDistinct(c *ehColumn) int {
	var distinct [ehDictProbeDistinct + 1]int
	k := 0
	for i := range ehDictProbe {
		cell := c.cell(i)
		seen := false
		for _, j := range distinct[:k] {
			if bytes.Equal(c.cell(j), cell) {
				seen = true
				break
			}
		}
		if seen {
			continue
		}
		if k == len(distinct) {
			return k + 1
		}
		distinct[k] = i
		k++
	}
	return k
}

// ehDictEntry is one decoded CONST or dictionary cell. A scalar value is decoded
// once and shared by every relationship that holds it; a Bytes or List value is
// decoded per use from raw, so no relationship shares another's slice.
type ehDictEntry struct {
	raw    []byte
	val    lpg.PropertyValue
	kind   lpg.PropertyKind
	shared bool
}

// value returns the entry's value for one use.
func (e *ehDictEntry) value() (lpg.PropertyValue, error) {
	if e.shared {
		return e.val, nil
	}
	return decodePropertyValue(e.kind, e.raw)
}

// ehCursor reads one column block of the current group.
type ehCursor struct {
	b       []byte
	dict    []ehDictEntry // CONST (one entry), DICT and DICTRLE
	prev    int64         // DELTA
	runLeft uint64        // DICTRLE
	runID   uint64        // DICTRLE
	enc     byte
}

// uvarint reads one uvarint from the block.
func (c *ehCursor) uvarint() (uint64, error) {
	v, n := binary.Uvarint(c.b)
	if n <= 0 {
		return 0, errors.New("truncated or overlong uvarint in a column")
	}
	c.b = c.b[n:]
	return v, nil
}

// next returns the next value of a key column.
func (c *ehCursor) next() (lpg.PropertyValue, error) {
	switch c.enc {
	case ehColConst:
		return c.dict[0].value()
	case ehColDict:
		id, err := c.uvarint()
		if err != nil {
			return lpg.PropertyValue{}, err
		}
		if id >= uint64(len(c.dict)) {
			return lpg.PropertyValue{}, fmt.Errorf("dictionary index %d >= %d", id, len(c.dict))
		}
		return c.dict[id].value()
	case ehColDictRLE:
		if c.runLeft == 0 {
			run, err := c.uvarint()
			if err != nil {
				return lpg.PropertyValue{}, err
			}
			id, err := c.uvarint()
			if err != nil {
				return lpg.PropertyValue{}, err
			}
			if run == 0 {
				return lpg.PropertyValue{}, errors.New("empty dictionary run")
			}
			if id >= uint64(len(c.dict)) {
				return lpg.PropertyValue{}, fmt.Errorf("dictionary index %d >= %d", id, len(c.dict))
			}
			c.runLeft, c.runID = run, id
		}
		c.runLeft--
		return c.dict[c.runID].value()
	case ehColDelta:
		d, err := c.uvarint()
		if err != nil {
			return lpg.PropertyValue{}, err
		}
		c.prev += unzigzag(d)
		return lpg.Int64Value(c.prev), nil
	default: // ehColPlain
		kind, raw, err := c.cell()
		if err != nil {
			return lpg.PropertyValue{}, err
		}
		return decodePropertyValue(kind, raw)
	}
}

// cell reads one cell: a valid kind byte, a uvarint length within the value cap
// and the block, and the value bytes, which alias the group buffer.
func (c *ehCursor) cell() (lpg.PropertyKind, []byte, error) {
	if len(c.b) == 0 {
		return 0, nil, errors.New("truncated cell")
	}
	kind := lpg.PropertyKind(c.b[0])
	if !validKind(kind) {
		return 0, nil, fmt.Errorf("unknown property kind %d", c.b[0])
	}
	c.b = c.b[1:]
	n, err := c.uvarint()
	if err != nil {
		return 0, nil, err
	}
	if n > maxValueLen || n > uint64(len(c.b)) {
		return 0, nil, fmt.Errorf("implausible value length %d", n)
	}
	raw := c.b[:n:n]
	c.b = c.b[n:]
	return kind, raw, nil
}

// done reports whether the cursor consumed its block exactly.
func (c *ehCursor) done() bool {
	return len(c.b) == 0 && c.runLeft == 0
}

// ehGroupReader reads the row groups of a version-3 payload and yields its
// records. It is pooled with the payload decoder and used by one goroutine.
type ehGroupReader struct {
	group     []byte
	labels    []string // every label of the group's label sets, in order
	labelSets []int    // label set i is labels[labelSets[2i]:labelSets[2i+1]]
	keyNames  []string
	keyIdx    []uint32 // every key index of the group's key sets, in order
	keySets   []int    // key set i is keyIdx[keySets[2i]:keySets[2i+1]]
	rec       [ehRecordColumns]ehCursor
	cols      []ehCursor
	dict      []ehDictEntry
	prevSrc   uint64
	prevH     uint64
	left      int    // records of the current group not yet read
	remaining uint64 // records of the payload not yet in a group
	// streamed is a version-5 payload: no declared count, the groups end at an
	// end marker followed by the count, checked against total, the records
	// grouped so far; ended is set once the marker has been read.
	streamed bool
	ended    bool
	total    uint64
}

// reset prepares r for a payload of count records.
func (r *ehGroupReader) reset(count uint64) {
	r.left, r.remaining = 0, count
	r.streamed, r.ended, r.total = false, false, 0
}

// resetStreamed prepares r for a version-5 payload (rmp #3305).
func (r *ehGroupReader) resetStreamed() {
	r.left, r.remaining = 0, 0
	r.streamed, r.ended, r.total = true, false, 0
}

// release drops what r references, keeping a group buffer of bounded size.
func (r *ehGroupReader) release() {
	if cap(r.group) > ehPooledGroupCap {
		r.group = nil
	}
	r.group = r.group[:0]
	clear(r.labels)
	clear(r.keyNames)
	clear(r.dict)
	r.labels, r.keyNames, r.dict = r.labels[:0], r.keyNames[:0], r.dict[:0]
	r.cols = r.cols[:0]
	r.rec = [ehRecordColumns]ehCursor{}
}

// next reads the next record into row, reading the next group when the current
// one is exhausted.
func (r *ehGroupReader) next(br *bufio.Reader, row *edgeHandleRow) error {
	clear(row.props)
	row.labels, row.props = row.labels[:0], row.props[:0]
	if r.left == 0 {
		if r.ended {
			return errEdgeHandlesEnd
		}
		if err := r.readGroup(br); err != nil {
			return err
		}
		if r.ended {
			return errEdgeHandlesEnd
		}
	}
	d, err := r.rec[0].uvarint()
	if err != nil {
		return err
	}
	r.prevSrc += uint64(unzigzag(d)) //nolint:gosec // G115: a wrapping delta, the inverse of the writer's wrapping difference
	row.src = r.prevSrc
	if row.dst, err = r.rec[1].uvarint(); err != nil {
		return err
	}
	if d, err = r.rec[2].uvarint(); err != nil {
		return err
	}
	r.prevH += uint64(unzigzag(d)) //nolint:gosec // G115: as for src
	row.handle = r.prevH
	ls, err := r.rec[3].uvarint()
	if err != nil {
		return err
	}
	if ls >= uint64(len(r.labelSets)/2) {
		return fmt.Errorf("label set %d >= %d", ls, len(r.labelSets)/2)
	}
	row.labels = append(row.labels, r.labels[r.labelSets[2*ls]:r.labelSets[2*ls+1]]...)
	ks, err := r.rec[4].uvarint()
	if err != nil {
		return err
	}
	if ks >= uint64(len(r.keySets)/2) {
		return fmt.Errorf("key set %d >= %d", ks, len(r.keySets)/2)
	}
	for _, ki := range r.keyIdx[r.keySets[2*ks]:r.keySets[2*ks+1]] {
		v, err := r.cols[ki].next()
		if err != nil {
			return fmt.Errorf("key %q: %w", r.keyNames[ki], err)
		}
		row.props = append(row.props, edgeHandleProp{Key: r.keyNames[ki], Value: v})
	}
	r.left--
	if r.left == 0 {
		for i := range r.rec {
			if !r.rec[i].done() {
				return fmt.Errorf("record column %d holds bytes past the group's last record", i)
			}
		}
		for i := range r.cols {
			if !r.cols[i].done() {
				return fmt.Errorf("column of key %q holds values past the group's last record", r.keyNames[i])
			}
		}
	}
	return nil
}

// finish verifies that the payload's last group ended with its last record.
func (r *ehGroupReader) finish() error {
	if r.streamed && !r.ended {
		return errors.New("payload ends before its end marker")
	}
	if r.left != 0 || r.remaining != 0 {
		return fmt.Errorf("%d records of the last group were not read", r.left)
	}
	return nil
}

// readGroup reads and indexes the next group: its header, its tables and the
// bounds of its column blocks.
func (r *ehGroupReader) readGroup(br *bufio.Reader) error {
	n, err := binary.ReadUvarint(br)
	if err != nil {
		if r.streamed && errors.Is(err, io.EOF) {
			return fmt.Errorf("payload ends before its end marker: %w", err)
		}
		return fmt.Errorf("group record count: %w", err)
	}
	if r.streamed {
		if n == 0 {
			// The end marker: the record count follows and must be the
			// number of records the groups held.
			var c [8]byte
			if _, err := io.ReadFull(br, c[:]); err != nil {
				return fmt.Errorf("record count after the end marker: %w", err)
			}
			if got := binary.LittleEndian.Uint64(c[:]); got != r.total {
				return fmt.Errorf("record count %d after the end marker, %d records in the groups", got, r.total)
			}
			r.ended = true
			return nil
		}
		if n > ehGroupMaxRecords {
			return fmt.Errorf("implausible group record count %d (max %d)", n, ehGroupMaxRecords)
		}
		r.remaining = n // the group's records, so the shared checks below apply
	} else if n == 0 || n > ehGroupMaxRecords || n > r.remaining {
		return fmt.Errorf("implausible group record count %d (max %d, %d records left)", n, ehGroupMaxRecords, r.remaining)
	}
	glen, err := binary.ReadUvarint(br)
	if err != nil {
		return fmt.Errorf("group length: %w", err)
	}
	if (n > 1 && glen > ehGroupMaxLen) || glen > edgeHandlesMaxPayload {
		return fmt.Errorf("implausible group length %d for %d records", glen, n)
	}
	if err := r.readGroupBytes(br, glen); err != nil {
		return err
	}
	p := ehCursor{b: r.group}
	if err := r.readTables(&p); err != nil {
		return err
	}
	for i := range r.rec {
		if r.rec[i], err = nextBlock(&p); err != nil {
			return fmt.Errorf("record column %d: %w", i, err)
		}
	}
	r.cols = r.cols[:0]
	r.dict = r.dict[:0]
	for range r.keyNames {
		blk, err := nextBlock(&p)
		if err != nil {
			return fmt.Errorf("key column %d: %w", len(r.cols), err)
		}
		if err := r.openKeyColumn(&blk); err != nil {
			return fmt.Errorf("key %q: %w", r.keyNames[len(r.cols)], err)
		}
		r.cols = append(r.cols, blk)
	}
	if len(p.b) != 0 {
		return fmt.Errorf("%d bytes past the group's last column", len(p.b))
	}
	// Bound the work the group can ask for before any record is produced: the
	// values it holds are the sizes of its records' key sets.
	scan := r.rec[4]
	cells := uint64(0)
	for range n {
		ks, err := scan.uvarint()
		if err != nil {
			return err
		}
		if ks >= uint64(len(r.keySets)/2) {
			return fmt.Errorf("key set %d >= %d", ks, len(r.keySets)/2)
		}
		cells += uint64(r.keySets[2*ks+1] - r.keySets[2*ks]) //nolint:gosec // G115: a set length, non-negative
		if cells > ehGroupMaxCells {
			return fmt.Errorf("group holds more than %d property values", ehGroupMaxCells)
		}
	}
	// The pointers into the dictionary storage are taken only now: appending
	// to r.dict may have moved it while the columns were opened.
	off := 0
	for i := range r.cols {
		k := len(r.cols[i].dict)
		r.cols[i].dict = r.dict[off : off+k : off+k]
		off += k
	}
	r.prevSrc, r.prevH = 0, 0
	r.left = int(n) //nolint:gosec // G115: n <= ehGroupMaxRecords (65,536), checked above on both paths
	r.remaining -= n
	r.total += n
	return nil
}

// readGroupBytes reads the group's glen bytes into r.group, growing it as the
// bytes arrive so a declared length allocates no more than the data present.
func (r *ehGroupReader) readGroupBytes(br *bufio.Reader, glen uint64) error {
	r.group = r.group[:0]
	for uint64(len(r.group)) < glen {
		step := min(glen-uint64(len(r.group)), ehGroupReadChunk)
		start := len(r.group)
		r.group = slices.Grow(r.group, int(step))[:start+int(step)]
		if _, err := io.ReadFull(br, r.group[start:]); err != nil {
			return fmt.Errorf("group bytes: %w", err)
		}
	}
	return nil
}

// readTables reads the group's label-set, key-name and key-set tables.
func (r *ehGroupReader) readTables(p *ehCursor) error {
	r.labels, r.labelSets = r.labels[:0], r.labelSets[:0]
	m, err := tableLen(p)
	if err != nil {
		return fmt.Errorf("label sets: %w", err)
	}
	for range m {
		k, err := setLen(p)
		if err != nil {
			return fmt.Errorf("label set: %w", err)
		}
		r.labelSets = append(r.labelSets, len(r.labels))
		for range k {
			s, err := ehString(p)
			if err != nil {
				return fmt.Errorf("label: %w", err)
			}
			r.labels = append(r.labels, s)
		}
		r.labelSets = append(r.labelSets, len(r.labels))
	}
	r.keyNames = r.keyNames[:0]
	if m, err = tableLen(p); err != nil {
		return fmt.Errorf("key names: %w", err)
	}
	for range m {
		s, err := ehString(p)
		if err != nil {
			return fmt.Errorf("key name: %w", err)
		}
		r.keyNames = append(r.keyNames, s)
	}
	r.keyIdx, r.keySets = r.keyIdx[:0], r.keySets[:0]
	if m, err = tableLen(p); err != nil {
		return fmt.Errorf("key sets: %w", err)
	}
	for range m {
		k, err := setLen(p)
		if err != nil {
			return fmt.Errorf("key set: %w", err)
		}
		r.keySets = append(r.keySets, len(r.keyIdx))
		for range k {
			ki, err := p.uvarint()
			if err != nil {
				return fmt.Errorf("key set: %w", err)
			}
			if ki >= uint64(len(r.keyNames)) {
				return fmt.Errorf("key index %d >= %d", ki, len(r.keyNames))
			}
			r.keyIdx = append(r.keyIdx, uint32(ki)) //nolint:gosec // G115: below len(r.keyNames), which the group's bytes bound
		}
		r.keySets = append(r.keySets, len(r.keyIdx))
	}
	return nil
}

// tableLen reads a table's entry count, which cannot exceed the bytes left,
// since every entry takes at least one.
func tableLen(p *ehCursor) (uint64, error) {
	m, err := p.uvarint()
	if err != nil {
		return 0, err
	}
	if m > uint64(len(p.b)) {
		return 0, fmt.Errorf("implausible table length %d", m)
	}
	return m, nil
}

// setLen reads a set's member count, bounded like a record's labels or
// properties and by the bytes left.
func setLen(p *ehCursor) (uint64, error) {
	k, err := p.uvarint()
	if err != nil {
		return 0, err
	}
	if k > maxPerRecordCount || k > uint64(len(p.b)) {
		return 0, fmt.Errorf("implausible set length %d (max %d)", k, maxPerRecordCount)
	}
	return k, nil
}

// ehString reads a uvarint-length-prefixed string of at most
// [maxStringTableLen] bytes.
func ehString(p *ehCursor) (string, error) {
	n, err := p.uvarint()
	if err != nil {
		return "", err
	}
	if n > maxStringTableLen || n > uint64(len(p.b)) {
		return "", fmt.Errorf("implausible string length %d", n)
	}
	s := string(p.b[:n])
	p.b = p.b[n:]
	return s, nil
}

// nextBlock reads a uvarint block length and returns a cursor over the block.
func nextBlock(p *ehCursor) (ehCursor, error) {
	n, err := p.uvarint()
	if err != nil {
		return ehCursor{}, err
	}
	if n > uint64(len(p.b)) {
		return ehCursor{}, fmt.Errorf("block length %d exceeds the %d bytes left", n, len(p.b))
	}
	blk := ehCursor{b: p.b[:n:n]}
	p.b = p.b[n:]
	return blk, nil
}

// openKeyColumn reads the encoding of a key column block and, for CONST, DICT
// and DICTRLE, its cells, appending them to r.dict (they are attached to the
// cursor once every column is open).
func (r *ehGroupReader) openKeyColumn(c *ehCursor) error {
	if len(c.b) == 0 {
		return errors.New("empty column block")
	}
	c.enc = c.b[0]
	c.b = c.b[1:]
	start := len(r.dict)
	switch c.enc {
	case ehColConst:
		if err := r.readDictEntry(c); err != nil {
			return err
		}
	case ehColDict, ehColDictRLE:
		d, err := c.uvarint()
		if err != nil {
			return err
		}
		if d == 0 || d > uint64(len(c.b)) {
			return fmt.Errorf("implausible dictionary size %d", d)
		}
		for range d {
			if err := r.readDictEntry(c); err != nil {
				return err
			}
		}
	case ehColDelta, ehColPlain:
	default:
		return fmt.Errorf("unknown column encoding %d", c.enc)
	}
	// Only the length matters until every column is open: a later append may
	// move r.dict, so readGroup re-points each cursor at its entries then.
	c.dict = r.dict[start:len(r.dict):len(r.dict)]
	return nil
}

// readDictEntry reads one cell of a CONST or dictionary column into r.dict,
// decoding a scalar value now so every use shares it.
func (r *ehGroupReader) readDictEntry(c *ehCursor) error {
	kind, raw, err := c.cell()
	if err != nil {
		return err
	}
	e := ehDictEntry{kind: kind, raw: raw}
	if kind != lpg.PropBytes && kind != lpg.PropList {
		if e.val, err = decodePropertyValue(kind, raw); err != nil {
			return err
		}
		e.shared, e.raw = true, nil
	} else if _, err := decodePropertyValue(kind, raw); err != nil {
		return err
	}
	r.dict = append(r.dict, e)
	return nil
}
