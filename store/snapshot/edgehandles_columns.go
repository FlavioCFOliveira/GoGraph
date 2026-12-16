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
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

// Row-group bounds. The writer closes a group before any of them would be
// exceeded; the reader refuses a group that exceeds them.
const (
	// ehGroupMaxRecords bounds the records of one group.
	ehGroupMaxRecords = 1 << 16
	// ehGroupMaxCells bounds the property values of one group, so a group whose
	// values cost no bytes (a CONST column) cannot ask for unbounded work.
	ehGroupMaxCells = 1 << 24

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

// unzigzag inverts [zigzag].
func unzigzag(u uint64) int64 {
	return int64(u>>1) ^ -int64(u&1)
}

// ehDictEntry is one decoded CONST or dictionary cell. A scalar value is decoded
// once and shared by every relationship that holds it; a Bytes or List value is
// decoded per use from raw, so no relationship shares another's slice.
type ehDictEntry struct {
	raw    []byte
	val    value.PropertyValue
	kind   value.PropertyKind
	shared bool
}

// value returns the entry's value for one use.
func (e *ehDictEntry) value() (value.PropertyValue, error) {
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
func (c *ehCursor) next() (value.PropertyValue, error) {
	switch c.enc {
	case ehColConst:
		return c.dict[0].value()
	case ehColDict:
		id, err := c.uvarint()
		if err != nil {
			return value.PropertyValue{}, err
		}
		if id >= uint64(len(c.dict)) {
			return value.PropertyValue{}, fmt.Errorf("dictionary index %d >= %d", id, len(c.dict))
		}
		return c.dict[id].value()
	case ehColDictRLE:
		if c.runLeft == 0 {
			run, err := c.uvarint()
			if err != nil {
				return value.PropertyValue{}, err
			}
			id, err := c.uvarint()
			if err != nil {
				return value.PropertyValue{}, err
			}
			if run == 0 {
				return value.PropertyValue{}, errors.New("empty dictionary run")
			}
			if id >= uint64(len(c.dict)) {
				return value.PropertyValue{}, fmt.Errorf("dictionary index %d >= %d", id, len(c.dict))
			}
			c.runLeft, c.runID = run, id
		}
		c.runLeft--
		return c.dict[c.runID].value()
	case ehColDelta:
		d, err := c.uvarint()
		if err != nil {
			return value.PropertyValue{}, err
		}
		c.prev += unzigzag(d)
		return value.Int64Value(c.prev), nil
	default: // ehColPlain
		kind, raw, err := c.cell()
		if err != nil {
			return value.PropertyValue{}, err
		}
		return decodePropertyValue(kind, raw)
	}
}

// cell reads one cell: a valid kind byte, a uvarint length within the value cap
// and the block, and the value bytes, which alias the group buffer.
func (c *ehCursor) cell() (value.PropertyKind, []byte, error) {
	if len(c.b) == 0 {
		return 0, nil, errors.New("truncated cell")
	}
	kind := value.PropertyKind(c.b[0])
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
	if kind != value.PropBytes && kind != value.PropList {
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
