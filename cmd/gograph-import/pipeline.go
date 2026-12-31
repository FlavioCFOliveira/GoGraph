package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/internal/csvguard"
	"github.com/FlavioCFOliveira/GoGraph/internal/synthkey"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// pipeline.go — the bounded-memory import pipeline (sprint 382 task 3510).
//
// The CSV files are streamed, never loaded whole, and the edge endpoints are
// resolved to node ids without any in-memory key map:
//
//  1. Every node row becomes a record (key, row number, cells) of an external
//     sort by key. The sorted stream is grouped by key — duplicate keys merge
//     as before: labels add up, a later property value replaces an earlier
//     one — and yielded to bulk.Build. The distinct keys are written, in that
//     same (sorted) order, to a scratch key file: the n-th key there (from 0)
//     is the node at position 1+n of the stream, the number by which a
//     bulk.Rel names it.
//  2. Every edge row becomes a record of an external sort by source key. A
//     merge-join of that stream with the key file replaces the source key by
//     its position and feeds a sort by target key; a second merge-join
//     replaces the target key and feeds a sort by row number, which yields
//     the relationships to bulk.Build in the edges file's order.
//
// Each sort holds at most sortChunkBytes in memory and at most two sorts hold
// a buffer at once. The scratch files live in a 0700 directory beside the
// target, removed by [run] on every exit path.

// Record layouts (uvarint-length-prefixed fields; numbers big-endian so the
// row number orders bytewise):
//
//	node:        key | seq u64 | (col uvarint, cell)…
//	edge by src: src | seq u64 | dst | type | weight u64 | (col, cell)…
//	edge by dst: dst | seq u64 | srcID u64 | type | weight u64 | (col, cell)…
//	edge by seq: seq u64 | srcID u64 | dstID u64 | type | weight u64 | (col, cell)…
const seqBytes = 8

// ctxCheckEvery is the number of records between two context polls.
const ctxCheckEvery = 4096

// errBadRecord reports a scratch record that does not decode: the scratch
// files were changed underneath the import.
var errBadRecord = errors.New("scratch record does not decode")

// appendField appends a uvarint-length-prefixed field.
func appendField(dst []byte, f string) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(f)))
	return append(dst, f...)
}

// appendFieldBytes is appendField for a byte slice.
func appendFieldBytes(dst, f []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(f)))
	return append(dst, f...)
}

// splitField returns the leading length-prefixed field of b and the rest.
func splitField(b []byte) (field, rest []byte, ok bool) {
	n, k := binary.Uvarint(b)
	if k <= 0 || n > uint64(len(b)-k) { //nolint:gosec // G115: len(b)-k is non-negative (k <= len(b))
		return nil, nil, false
	}
	end := k + int(n) //nolint:gosec // G115: n <= len(b)-k, checked above
	return b[k:end], b[end:], true
}

// cmpKeySeq orders records that start with a key field and a row number: by
// key bytes, then by row number.
func cmpKeySeq(a, b []byte) int {
	ka, ra, oka := splitField(a)
	kb, rb, okb := splitField(b)
	if !oka || !okb || len(ra) < seqBytes || len(rb) < seqBytes {
		// Unreachable for records this process encoded; the join's decoder
		// reports the corruption.
		return bytes.Compare(a, b)
	}
	if c := bytes.Compare(ka, kb); c != 0 {
		return c
	}
	return bytes.Compare(ra[:seqBytes], rb[:seqBytes])
}

// cmpSeq orders records that start with a row number.
func cmpSeq(a, b []byte) int {
	return bytes.Compare(a[:min(len(a), seqBytes)], b[:min(len(b), seqBytes)])
}

// csvFile is an open CSV input read row by row.
type csvFile struct {
	f      *os.File
	r      *csv.Reader
	path   string
	header []string
}

// maxColumns bounds the cells of a row. encoding/csv needs some 40 bytes for each,
// whatever it holds, so the limit on the size of a record does not bound them.
const maxColumns = 1 << 18

// maxNodeLabels is the most labels of a node that bulk.Build accepts. The import stops
// there, so the rows of one key cannot fill the memory with labels.
const maxNodeLabels = 1<<16 - 1

// ctxReader fails with the error of ctx once it is done, so that an interrupt takes
// effect within a row, however long.
type ctxReader struct {
	ctx context.Context //nolint:containedctx // it lives as long as the import that owns it
	r   io.Reader
}

// Read implements [io.Reader].
func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// openCSV opens path and reads its header row. A record of more than maxRecord bytes
// (0: no limit) or maxColumns cells is refused.
func openCSV(ctx context.Context, path string, maxRecord int64) (*csvFile, error) {
	f, err := os.Open(path) //nolint:gosec // path is an operator-supplied CLI argument
	if err != nil {
		return nil, fmt.Errorf("open %q: %w", path, err)
	}
	br := bufio.NewReaderSize(ctxReader{ctx, f}, runBufBytes)
	// A byte order mark is no part of the first column's name.
	if bom, _ := br.Peek(3); string(bom) == "\xEF\xBB\xBF" {
		_, _ = br.Discard(3) // cannot fail: the three bytes are buffered
	}
	r := csv.NewReader(csvguard.New(br, ',', 0, csvguard.Limits{RecordBytes: maxRecord, Fields: maxColumns}))
	r.FieldsPerRecord = -1 // tolerate ragged rows; missing cells are treated as absent
	header, err := r.Read()
	if err != nil {
		_ = f.Close() // read-only file; the read error is the one reported
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%q is empty; a header row is required", path)
		}
		return nil, readError(path, err)
	}
	r.ReuseRecord = true // rows are copied into sort records; the header was read before
	return &csvFile{f: f, r: r, path: path, header: header}, nil
}

// row returns the next row, valid until the following call; ok is false at
// the end of the file.
func (c *csvFile) row() (row []string, ok bool, err error) {
	row, err = c.r.Read()
	switch {
	case errors.Is(err, io.EOF):
		return nil, false, nil
	case err != nil:
		return nil, false, readError(c.path, err)
	}
	return row, true, nil
}

// readError wraps an error of reading path. It names the flag that lifts the limit.
func readError(path string, err error) error {
	if errors.Is(err, csvguard.ErrRecordTooLarge) {
		return fmt.Errorf("read %q: %w (-max-record sets the limit)", path, err)
	}
	return fmt.Errorf("read %q: %w", path, err)
}

// close closes the file.
func (c *csvFile) close() {
	_ = c.f.Close() // read-only file; close error is not actionable
}

// propNames maps the columns of a header to property-name ids: columns with
// the same header text share an id, so a later cell of a row replaces an
// earlier one of the same name, as the per-row property map of the previous
// importer did.
type propNames struct {
	names []string // name of each id
	ids   []int    // id of each column
	slot  []int    // per id: index of the property in the record being built, or -1
	used  []int    // ids set in the record being built
}

// newPropNames builds the name ids of header.
func newPropNames(header []string) *propNames {
	p := &propNames{ids: make([]int, len(header))}
	known := make(map[string]int, len(header))
	for i, h := range header {
		id, ok := known[h]
		if !ok {
			id = len(p.names)
			known[h] = id
			p.names = append(p.names, h)
		}
		p.ids[i] = id
	}
	p.slot = make([]int, len(p.names))
	for i := range p.slot {
		p.slot[i] = -1
	}
	return p
}

// set sets the property of column col to cell in props, replacing an earlier
// value of the same name.
func (p *propNames) set(props []bulk.Property, col int, cell string, asString bool) []bulk.Property {
	id := p.ids[col]
	v := propertyValue(cell, asString)
	if s := p.slot[id]; s >= 0 {
		props[s].Value = v
		return props
	}
	p.slot[id] = len(props)
	p.used = append(p.used, id)
	return append(props, bulk.Property{Key: p.names[id], Value: v})
}

// reset forgets the properties of the record just built.
func (p *propNames) reset() {
	for _, id := range p.used {
		p.slot[id] = -1
	}
	p.used = p.used[:0]
}

// pipeline is one import. It is owned by run's goroutine and is not safe for
// concurrent use.
type pipeline struct {
	cfg     *config
	scratch string
	keyPath string

	nodeCols  *propNames
	labelCol  []bool
	edgeCols  *propNames
	weightEnc txn.WeightCodec[int64]

	// cursors and sorters still owning scratch files or memory; closed by
	// close.
	open []*sortCursor
}

// newPipeline returns a pipeline whose scratch files live under scratch.
func newPipeline(cfg *config, scratch string) *pipeline {
	return &pipeline{
		cfg:       cfg,
		scratch:   scratch,
		keyPath:   filepath.Join(scratch, "keys"),
		weightEnc: txn.NewInt64WeightCodec(),
	}
}

// track registers c for close.
func (p *pipeline) track(c *sortCursor) *sortCursor {
	p.open = append(p.open, c)
	return c
}

// close releases every cursor still open.
func (p *pipeline) close() error {
	var errs []error
	for _, c := range p.open {
		if err := c.close(); err != nil {
			errs = append(errs, err)
		}
	}
	p.open = nil
	return errors.Join(errs...)
}

// finishSort finishes s and tracks its cursor.
func (p *pipeline) finishSort(ctx context.Context, s *extSorter) (*sortCursor, error) {
	c, err := s.finish(ctx)
	if err != nil {
		return nil, err
	}
	return p.track(c), nil
}

// sortNodes streams the nodes file into an external sort by key.
func (p *pipeline) sortNodes(ctx context.Context) (*sortCursor, error) {
	cfg := p.cfg
	in, err := openCSV(ctx, cfg.nodesPath, cfg.maxRecord)
	if err != nil {
		return nil, err
	}
	defer in.close()
	header := in.header
	keyIdx := columnIndex(header, cfg.keyCol)
	if keyIdx < 0 {
		return nil, fmt.Errorf("nodes file %q has no column %q (columns: %s)",
			cfg.nodesPath, cfg.keyCol, columnList(header))
	}
	p.labelCol = make([]bool, len(header))
	for _, name := range cfg.labelCols {
		i := columnIndex(header, name)
		if i < 0 {
			return nil, fmt.Errorf("nodes file %q has no label column %q (columns: %s)",
				cfg.nodesPath, name, columnList(header))
		}
		p.labelCol[i] = true
	}
	p.nodeCols = newPropNames(header)

	s := newExtSorter(p.scratch, cmpKeySeq)
	var rec []byte
	for seq := uint64(0); ; seq++ {
		if seq%ctxCheckEvery == 0 {
			if err := ctx.Err(); err != nil {
				return nil, s.abort(err)
			}
		}
		row, ok, err := in.row()
		if err != nil {
			return nil, s.abort(err)
		}
		if !ok {
			break
		}
		if keyIdx >= len(row) || strings.TrimSpace(row[keyIdx]) == "" {
			return nil, s.abort(fmt.Errorf("nodes file %q line %d: empty key", cfg.nodesPath, seq+2))
		}
		rec = appendField(rec[:0], row[keyIdx])
		rec = binary.BigEndian.AppendUint64(rec, seq)
		// A row longer than the header has cells without a name; the previous
		// importer indexed the header with them and failed, so they are
		// refused here explicitly.
		if len(row) > len(header) {
			return nil, s.abort(fmt.Errorf("nodes file %q line %d: %d cells for %d columns",
				cfg.nodesPath, seq+2, len(row), len(header)))
		}
		for i, cell := range row {
			if i == keyIdx || cell == "" {
				continue
			}
			rec = binary.AppendUvarint(rec, uint64(i))
			rec = appendField(rec, cell)
		}
		if err := s.add(rec); err != nil {
			return nil, s.abort(err)
		}
	}
	return p.finishSort(ctx, s)
}

// sortEdges streams the edges file into an external sort by source key. It
// returns nil when no edges file was given.
func (p *pipeline) sortEdges(ctx context.Context) (*sortCursor, error) {
	cfg := p.cfg
	if cfg.edgesPath == "" {
		return nil, nil
	}
	in, err := openCSV(ctx, cfg.edgesPath, cfg.maxRecord)
	if err != nil {
		return nil, err
	}
	defer in.close()
	header := in.header
	srcIdx, dstIdx := columnIndex(header, cfg.srcCol), columnIndex(header, cfg.dstCol)
	if srcIdx < 0 || dstIdx < 0 {
		return nil, fmt.Errorf("edges file %q needs columns %q and %q (columns: %s)",
			cfg.edgesPath, cfg.srcCol, cfg.dstCol, columnList(header))
	}
	typeIdx, weightIdx := columnIndex(header, cfg.typeCol), columnIndex(header, cfg.weightCol)
	p.edgeCols = newPropNames(header)

	s := newExtSorter(p.scratch, cmpKeySeq)
	var rec []byte
	for seq := uint64(0); ; seq++ {
		if seq%ctxCheckEvery == 0 {
			if err := ctx.Err(); err != nil {
				return nil, s.abort(err)
			}
		}
		row, ok, err := in.row()
		if err != nil {
			return nil, s.abort(err)
		}
		if !ok {
			break
		}
		line := seq + 2
		if srcIdx >= len(row) || dstIdx >= len(row) {
			return nil, s.abort(fmt.Errorf("edges file %q line %d: missing endpoint", cfg.edgesPath, line))
		}
		if len(row) > len(header) {
			return nil, s.abort(fmt.Errorf("edges file %q line %d: %d cells for %d columns",
				cfg.edgesPath, line, len(row), len(header)))
		}
		var relType string
		if typeIdx >= 0 && typeIdx < len(row) {
			relType = row[typeIdx]
		}
		var weight int64
		if weightIdx >= 0 && weightIdx < len(row) && row[weightIdx] != "" {
			w, perr := strconv.ParseInt(strings.TrimSpace(row[weightIdx]), 10, 64)
			if perr != nil {
				return nil, s.abort(fmt.Errorf("edges file %q line %d: weight %q is not an integer: %w",
					cfg.edgesPath, line, row[weightIdx], perr))
			}
			weight = w
		}
		rec = appendField(rec[:0], row[srcIdx])
		rec = binary.BigEndian.AppendUint64(rec, seq)
		rec = appendField(rec, row[dstIdx])
		rec = appendField(rec, relType)
		rec = binary.BigEndian.AppendUint64(rec, uint64(weight)) //nolint:gosec // G115: two's-complement round trip, decoded back to int64
		for i, cell := range row {
			if i == srcIdx || i == dstIdx || i == typeIdx || i == weightIdx || cell == "" {
				continue
			}
			rec = binary.AppendUvarint(rec, uint64(i))
			rec = appendField(rec, cell)
		}
		if err := s.add(rec); err != nil {
			return nil, s.abort(err)
		}
	}
	return p.finishSort(ctx, s)
}

// nodeSeq yields the nodes of the sorted node stream, one per distinct key,
// and writes the distinct keys to the key file in the same order.
func (p *pipeline) nodeSeq(ctx context.Context, cur *sortCursor) iter.Seq2[*bulk.Node, error] {
	return func(yield func(*bulk.Node, error) bool) {
		stopped := false
		y := func(n *bulk.Node, err error) bool {
			stopped = !yield(n, err)
			return !stopped
		}
		// After a refused yield the iterator must not yield again.
		if err := p.yieldNodes(ctx, cur, y); err != nil && !stopped {
			yield(nil, err)
		}
	}
}

// yieldNodes is the body of nodeSeq; a non-nil error is yielded by the
// caller.
func (p *pipeline) yieldNodes(ctx context.Context, cur *sortCursor, yield func(*bulk.Node, error) bool) (err error) {
	kf, err := os.OpenFile(p.keyPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // G703: a fixed name inside the private scratch directory from os.MkdirTemp
	if err != nil {
		return fmt.Errorf("key file: %w", err)
	}
	kw := bufio.NewWriterSize(kf, runBufBytes)
	defer func() {
		if ferr := kw.Flush(); err == nil && ferr != nil {
			err = fmt.Errorf("key file: %w", ferr)
		}
		if cerr := kf.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("key file: %w", cerr)
		}
		if cerr := cur.close(); err == nil {
			err = cerr
		}
	}()

	var (
		codec   = txn.NewStringCodec() // the key codec of the previous importer's stores
		cols    = p.nodeCols
		key     []byte // the current group's key
		keyEnc  []byte
		labels  labelSet
		props   []bulk.Property
		node    bulk.Node
		pending bool
		stopped bool
	)
	emit := func() error {
		if err := writeRecord(kw, key); err != nil {
			return fmt.Errorf("key file: %w", err)
		}
		var err error
		if keyEnc, err = codec.Encode(keyEnc[:0], string(key)); err != nil {
			return err
		}
		node = bulk.Node{Key: keyEnc, Labels: labels.list, Props: props}
		if !yield(&node, nil) {
			stopped = true
		}
		cols.reset()
		clear(props) // drop the values' references until the next node
		labels.reset()
		props = props[:0]
		return nil
	}
	for n := 0; ; n++ {
		if n%ctxCheckEvery == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		rec, ok, err := cur.next()
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		k, rest, ok := splitField(rec)
		if !ok || len(rest) < seqBytes {
			return errBadRecord
		}
		if pending && !bytes.Equal(k, key) {
			if err := emit(); err != nil || stopped {
				return err
			}
		}
		if !pending || !bytes.Equal(k, key) {
			key = append(key[:0], k...)
			pending = true
		} else if synthkey.Generated(string(key)) {
			return fmt.Errorf("nodes file %q has two rows with the key %q, which Cypher generated: the rows of two graphs "+
				"name different nodes with one such key and cannot be joined", p.cfg.nodesPath, key)
		}
		for cells := rest[seqBytes:]; len(cells) > 0; {
			col, w := binary.Uvarint(cells)
			if w <= 0 || col >= uint64(len(p.labelCol)) {
				return errBadRecord
			}
			cell, tail, ok := splitField(cells[w:])
			if !ok {
				return errBadRecord
			}
			cells = tail
			if p.labelCol[col] {
				labels.add(cell)
				if len(labels.list) > maxNodeLabels {
					return fmt.Errorf("node %q has more than %d labels", key, maxNodeLabels)
				}
				continue
			}
			props = cols.set(props, int(col), string(cell), p.cfg.stringProps) //nolint:gosec // G115: col < len(cols.ids), checked above
		}
	}
	if pending {
		return emit()
	}
	return nil
}

// labelSet collects the distinct labels of one node, in the order of their first
// appearance.
type labelSet struct {
	list []string
	seen map[string]struct{} // the labels of list once they are many, else nil
}

// fewLabels is the number of labels up to which a set compares a label with each: for
// so few that is faster than a map.
const fewLabels = 16

// add adds label unless it is already there.
func (s *labelSet) add(label []byte) {
	if s.seen == nil {
		if slices.ContainsFunc(s.list, func(l string) bool { return l == string(label) }) {
			return
		}
		if len(s.list) == fewLabels {
			s.seen = make(map[string]struct{}, 4*fewLabels)
			for _, l := range s.list {
				s.seen[l] = struct{}{}
			}
		}
	} else if _, ok := s.seen[string(label)]; ok {
		return
	}
	l := string(label)
	s.list = append(s.list, l)
	if s.seen != nil {
		s.seen[l] = struct{}{}
	}
}

// reset empties the set for the next node. It drops the map, whose clearing would cost
// its size again for each later node.
func (s *labelSet) reset() { s.list, s.seen = s.list[:0], nil }

// keyReader reads the key file: the distinct node keys in ascending order,
// the n-th (from 0) being the node at position 1+n of the node stream.
type keyReader struct {
	f   *os.File
	r   *bufio.Reader
	key []byte
	ord uint64
	ok  bool
	eof bool
}

// openKeys opens the key file positioned before its first key.
func (p *pipeline) openKeys() (*keyReader, error) {
	f, err := os.Open(p.keyPath) //nolint:gosec // G703: a fixed name inside the private scratch directory from os.MkdirTemp
	if err != nil {
		return nil, fmt.Errorf("key file: %w", err)
	}
	return &keyReader{f: f, r: bufio.NewReaderSize(f, runBufBytes)}, nil
}

// advance reads the next key.
func (k *keyReader) advance() error {
	if k.eof {
		k.ok = false
		return nil
	}
	if k.ok {
		k.ord++
	}
	n, err := binary.ReadUvarint(k.r)
	if errors.Is(err, io.EOF) {
		k.ok, k.eof = false, true
		return nil
	}
	if err != nil {
		return fmt.Errorf("key file: %w", err)
	}
	if n > uint64(maxInt) {
		return fmt.Errorf("key file: %w", errBadRecord)
	}
	k.key = slices.Grow(k.key[:0], int(n))[:n]
	if _, err := io.ReadFull(k.r, k.key); err != nil {
		return fmt.Errorf("key file: %w", err)
	}
	k.ok = true
	return nil
}

// resolve returns the position of the node with key in the node stream, from 1. Keys must be asked in ascending order.
func (k *keyReader) resolve(key []byte) (id uint64, found bool, err error) {
	if !k.ok && !k.eof {
		if err := k.advance(); err != nil {
			return 0, false, err
		}
	}
	for k.ok && bytes.Compare(k.key, key) < 0 {
		if err := k.advance(); err != nil {
			return 0, false, err
		}
	}
	if !k.ok || !bytes.Equal(k.key, key) {
		return 0, false, nil
	}
	return pagefile.FirstID + k.ord, true, nil
}

// close closes the key file.
func (k *keyReader) close() {
	_ = k.f.Close() // read-only file; close error is not actionable
}

// joinEndpoint merges the stream of cur (ordered by its leading key field)
// with the key file, rewrites each record with rewrite, given the key's node
// id, and feeds the result to a new sort ordered by cmp. role names the
// endpoint in the unknown-key error.
func (p *pipeline) joinEndpoint(ctx context.Context, cur *sortCursor, role string,
	cmp func(a, b []byte) int, rewrite func(dst, rest []byte, id uint64) ([]byte, error),
) (*sortCursor, error) {
	keys, err := p.openKeys()
	if err != nil {
		return nil, err
	}
	defer keys.close()
	s := newExtSorter(p.scratch, cmp)
	var out []byte
	for n := 0; ; n++ {
		if n%ctxCheckEvery == 0 {
			if err := ctx.Err(); err != nil {
				return nil, s.abort(err)
			}
		}
		rec, ok, err := cur.next()
		if err != nil {
			return nil, s.abort(err)
		}
		if !ok {
			break
		}
		key, rest, ok := splitField(rec)
		if !ok {
			return nil, s.abort(errBadRecord)
		}
		id, found, err := keys.resolve(key)
		if err != nil {
			return nil, s.abort(err)
		}
		if !found {
			return nil, s.abort(fmt.Errorf("edge %s %q was never added as a node", role, key))
		}
		if out, err = rewrite(out[:0], rest, id); err != nil {
			return nil, s.abort(err)
		}
		if err := s.add(out); err != nil {
			return nil, s.abort(err)
		}
	}
	if err := cur.close(); err != nil {
		return nil, s.abort(err)
	}
	return p.finishSort(ctx, s)
}

// bySrcToByDst rewrites an edge-by-src record's tail (seq | dst | tail) into
// an edge-by-dst record (dst | seq | srcID | tail).
func bySrcToByDst(dst, rest []byte, srcID uint64) ([]byte, error) {
	if len(rest) < seqBytes {
		return nil, errBadRecord
	}
	dstKey, tail, ok := splitField(rest[seqBytes:])
	if !ok {
		return nil, errBadRecord
	}
	dst = appendFieldBytes(dst, dstKey)
	dst = append(dst, rest[:seqBytes]...)
	dst = binary.BigEndian.AppendUint64(dst, srcID)
	return append(dst, tail...), nil
}

// byDstToBySeq rewrites an edge-by-dst record's tail (seq | srcID | tail)
// into an edge-by-seq record (seq | srcID | dstID | tail).
func byDstToBySeq(dst, rest []byte, dstID uint64) ([]byte, error) {
	if len(rest) < seqBytes+8 {
		return nil, errBadRecord
	}
	dst = append(dst, rest[:seqBytes+8]...)
	dst = binary.BigEndian.AppendUint64(dst, dstID)
	return append(dst, rest[seqBytes+8:]...), nil
}

// relSeq resolves the endpoints of the sorted edge stream and yields the
// relationships in the edges file's order. It runs after nodeSeq completed,
// as bulk.Build reads the node stream before the relationship stream.
func (p *pipeline) relSeq(ctx context.Context, cur *sortCursor) iter.Seq2[*bulk.Rel, error] {
	return func(yield func(*bulk.Rel, error) bool) {
		stopped := false
		y := func(r *bulk.Rel, err error) bool {
			stopped = !yield(r, err)
			return !stopped
		}
		// After a refused yield the iterator must not yield again.
		if err := p.yieldRels(ctx, cur, y); err != nil && !stopped {
			yield(nil, err)
		}
	}
}

// yieldRels is the body of relSeq; a non-nil error is yielded by the caller.
func (p *pipeline) yieldRels(ctx context.Context, cur *sortCursor, yield func(*bulk.Rel, error) bool) error {
	byDst, err := p.joinEndpoint(ctx, cur, "source", cmpKeySeq, bySrcToByDst)
	if err != nil {
		return err
	}
	bySeq, err := p.joinEndpoint(ctx, byDst, "target", cmpSeq, byDstToBySeq)
	if err != nil {
		return err
	}
	defer func() { _ = bySeq.close() }() // also closed by pipeline.close, which reports the error

	var (
		cols   = p.edgeCols
		props  []bulk.Property
		weight []byte
		rel    bulk.Rel
	)
	for n := 0; ; n++ {
		if n%ctxCheckEvery == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		rec, ok, err := bySeq.next()
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		if len(rec) < seqBytes+16 {
			return errBadRecord
		}
		src := binary.BigEndian.Uint64(rec[seqBytes:])
		dst := binary.BigEndian.Uint64(rec[seqBytes+8:])
		relType, tail, ok := splitField(rec[seqBytes+16:])
		if !ok || len(tail) < 8 {
			return errBadRecord
		}
		w := int64(binary.BigEndian.Uint64(tail)) //nolint:gosec // G115: the two's-complement image encoded by sortEdges
		if weight, err = p.weightEnc.Encode(weight[:0], w); err != nil {
			return err
		}
		for cells := tail[8:]; len(cells) > 0; {
			col, w := binary.Uvarint(cells)
			if w <= 0 || col >= uint64(len(cols.ids)) {
				return errBadRecord
			}
			cell, rest, ok := splitField(cells[w:])
			if !ok {
				return errBadRecord
			}
			cells = rest
			props = cols.set(props, int(col), string(cell), p.cfg.stringProps) //nolint:gosec // G115: col < len(cols.ids), checked above
		}
		rel = bulk.Rel{Type: string(relType), Weight: weight, Props: props, Src: src, Dst: dst}
		if !yield(&rel, nil) {
			return nil
		}
		cols.reset()
		clear(props) // drop the values' references until the next relationship
		props = props[:0]
	}
}
