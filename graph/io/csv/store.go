package csv

import (
	"bufio"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph/io/internal/storeio"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/csvguard"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// Store-backed entry points (sprint 382 task 3459, D16a): the edge list of a
// paged store is exported from one read snapshot through store/kernel
// cursors, and imported into an open store in one transaction or into a
// new store through the bulk builder. The adjlist entry points above are
// unchanged.

var (
	// ErrUnkeyedNode reports a node without a user key at the export's
	// snapshot; the CSV edge list cannot name it, so [WriteStore] fails
	// closed.
	ErrUnkeyedNode = storeio.ErrUnkeyedNode
	// ErrUnsupportedWeight reports a store whose weights cannot be decoded
	// with the graph's weight codec (a weight encoding without a codec).
	ErrUnsupportedWeight = storeio.ErrUnsupportedWeight
	// ErrGeneratedKey reports a node key that Cypher generated and that already names another
	// node, of the store or, except in CSV, of the same input. Nothing was imported.
	ErrGeneratedKey = storeio.ErrGeneratedKey
	// ErrLossy reports an export that would leave out a part of the graph; its text names
	// the part. Nothing was written.
	ErrLossy = storeio.ErrLossy
)

// WriteStore streams every relationship of the paged store g to w as
// src,dst,weight rows, in the same cell encoding as [Write] (delimiter,
// comment-rune quoting, formula sanitisation). It returns the number of rows
// written.
//
// A row holds two keys and a weight. When g has anything else, a label, a property, a
// relationship type or a node without a relationship, WriteStore writes nothing and fails
// with [ErrLossy], which names what would be lost, unless [Options.AllowLoss] is set. To
// know, it reads the whole graph first.
//
// The rows are read at one snapshot, pinned for the whole export, so the
// output is a transactionally consistent image of the store whatever writers
// run concurrently. Rows come in node-id order of the source and, within a
// source, in the store's traversal order (relationship type, then the
// relationships to other nodes before the self-loops, then target id, then
// relationship id). Every node must carry a user key; otherwise the
// export stops with [ErrUnkeyedNode]. Memory is independent of the graph's
// size.
//
// The paged store keeps no insertion order, so this order — node id, then the
// store's relationship order — can differ from the order [Write] emits for
// the same graph built in memory; each record's bytes are identical. Weights
// are decoded with the store's own weight codec (paged.Graph.WeightCodec),
// whatever the store's weight encoding — codec bytes or fixed width; a
// weightless store exports weight 0.
//
// Concurrency: WriteStore is safe to call concurrently with any reader or
// writer of g.
func WriteStore(w io.Writer, g *paged.Graph[string, int64], opts Options) (int, error) {
	n, err := WriteStoreCtx(context.Background(), w, g, opts)
	if err != nil {
		metrics.IncCounter("graph.io.csv.WriteStore.errors", 1)
	}
	return n, err
}

// WriteStoreCtx is the context-aware variant of [WriteStore]. ctx is checked
// every 4096 records read; on cancellation the rows already encoded are
// flushed and ctx's error is returned with the number of rows written.
func WriteStoreCtx(ctx context.Context, w io.Writer, g *paged.Graph[string, int64], opts Options) (int, error) {
	defer metrics.Time("graph.io.csv.WriteStore").Stop()
	n, err := writeStore(ctx, w, g, opts)
	if err != nil {
		metrics.IncCounter("graph.io.csv.WriteStoreCtx.errors", 1)
	}
	return n, err
}

func writeStore(ctx context.Context, w io.Writer, g *paged.Graph[string, int64], opts Options) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	src, err := storeio.Open(ctx, g)
	if err != nil {
		return 0, err
	}
	defer src.Close()
	if !opts.AllowLoss {
		if err := src.CheckLoss(ctx, false); err != nil {
			return 0, fmt.Errorf("csv: %w (Options.AllowLoss leaves them out)", err)
		}
	}
	rw := newRowWriter(w, opts)
	if opts.HasHeader {
		if err := rw.cw.Write([]string{"src", "dst", "weight"}); err != nil {
			return 0, err
		}
	}
	nodes := src.Nodes(ctx)
	defer nodes.Close()
	for nodes.Next(ctx) {
		srcKey := nodes.Key()
		err := src.OutRels(ctx, nodes.ID(), func(r *storeio.Rel) error {
			return rw.write(srcKey, r.Dst, r.Weight)
		})
		if err != nil {
			return rw.written, rw.abort(err)
		}
	}
	if err := nodes.Err(); err != nil {
		return rw.written, rw.abort(err)
	}
	return rw.written, rw.flush()
}

// rowWriter encodes edge rows exactly as [WriteCtx] does.
type rowWriter struct {
	bw            *bufio.Writer
	cw            *csv.Writer
	opts          Options
	row           []string
	weightScratch []byte
	quoteScratch  []byte
	written       int
}

func newRowWriter(w io.Writer, opts Options) *rowWriter {
	if opts.Delimiter == 0 {
		opts.Delimiter = ','
	}
	if opts.Comment == 0 {
		opts.Comment = '#'
	}
	bw := bufio.NewWriter(w)
	cw := csv.NewWriter(bw)
	cw.Comma = opts.Delimiter
	return &rowWriter{bw: bw, cw: cw, opts: opts, row: make([]string, 3)}
}

// write encodes one row; see the cell rules of [WriteCtx].
func (rw *rowWriter) write(srcCell, dstCell string, weight int64) error {
	if err := checkKeyCells(srcCell, dstCell); err != nil {
		return err
	}
	rw.weightScratch = strconv.AppendInt(rw.weightScratch[:0], weight, 10)
	//nolint:gosec // zero-copy view of weightScratch; csv.Writer.Write consumes it synchronously (see WriteCtx)
	weightCell := unsafe.String(unsafe.SliceData(rw.weightScratch), len(rw.weightScratch))
	if rw.opts.SanitizeFormulae {
		srcCell = sanitizeFormulaCell(srcCell)
		dstCell = sanitizeFormulaCell(dstCell)
		weightCell = sanitizeFormulaCell(weightCell)
	}
	if err := rw.opts.checkRecord(srcCell, dstCell, weightCell); err != nil {
		return err
	}
	c := rw.opts.Comment
	if startsWithRune(srcCell, c) || startsWithRune(dstCell, c) || startsWithRune(weightCell, c) ||
		(rw.written == 0 && strings.HasPrefix(srcCell, bom)) {
		rw.cw.Flush()
		if err := rw.cw.Error(); err != nil {
			return err
		}
		rw.quoteScratch = appendForceQuotedRecord(rw.quoteScratch[:0], rw.opts.Delimiter, srcCell, dstCell, weightCell)
		if _, err := rw.bw.Write(rw.quoteScratch); err != nil {
			return err
		}
	} else {
		rw.row[0], rw.row[1], rw.row[2] = srcCell, dstCell, weightCell
		if err := rw.cw.Write(rw.row); err != nil {
			return err
		}
	}
	rw.written++
	return nil
}

// abort flushes the rows already encoded and returns err.
func (rw *rowWriter) abort(err error) error {
	rw.cw.Flush()
	// Best effort: persist the rows already emitted; err is the result.
	_ = rw.bw.Flush()
	return err
}

// flush flushes every encoded row.
func (rw *rowWriter) flush() error {
	rw.cw.Flush()
	if err := rw.cw.Error(); err != nil {
		return err
	}
	return rw.bw.Flush()
}

// ImportStore reads a CSV edge list from r — the format and every guard of
// [ReadIntoCtx]: the opts.MaxBytes cap (its default is no limit here), the
// opts.MaxRecordBytes cap, the BOM strip, the
// per-record field guard and the ctx check every 4096 rows — and imports it into the open
// paged store g: each row creates its missing endpoints and one relationship
// of type paged.DefaultRelType with the row's weight.
//
// A node of the input whose key the store has is merged with it: the labels are added, and
// a property replaces the one of its name. A key that Cypher generated (`__cx_...`) is not
// merged, because it names another node in every graph: the import fails with
// [ErrGeneratedKey]. Import such a file into an empty store.
//
// The import runs in one write transaction and is atomic: on success every
// row is committed at once; on any error — a reader guard, a write
// conflict with a concurrent writer (*mvcc.Conflict; the input is not
// replayed, so the import fails instead of waiting), or the store's undo
// limits being reached (an error wrapping undo.ErrTxUndoLimit for the
// per-transaction bound, paged.Options.MaxTxUndoBytes, or undo.ErrUndoSpace
// for the live undo space; the transaction's size is bounded by disk, not
// RAM) — nothing is committed and
// the returned count is 0. RAM is independent of the input's size. It
// returns the number of rows imported.
//
// A file that lost its end is often imported without an error. When the cut is inside
// the last row, its last key or its weight is wrong and the number of rows is right,
// so compare the size or a checksum of the file with those of the export.
//
// Concurrency: ImportStore is safe to call concurrently with any reader or
// writer of g; the import is serialisable against them.
func ImportStore(ctx context.Context, r io.Reader, g *paged.Graph[string, int64], opts Options) (int, error) {
	defer metrics.Time("graph.io.csv.ImportStore").Stop()
	if opts.MaxBytes == DefaultMaxBytes {
		opts.MaxBytes = 0 // it bounds memory, which does not grow with the input here
	}
	im, err := storeio.NewImporter(g)
	if err != nil {
		return 0, err
	}
	rows, err := readEdges(ctx, r, opts, im)
	if err == nil {
		err = im.Commit(ctx)
	} else {
		err = errors.Join(err, im.Rollback(ctx))
	}
	if err != nil {
		metrics.IncCounter("graph.io.csv.ImportStore.errors", 1)
		return 0, err
	}
	return rows, nil
}

// BuildStore reads a CSV edge list from r — the format and every guard of
// [ReadIntoCtx] — and writes it as a new paged store at dir through the bulk
// builder (store/bulk.Build). dir must be absent or an empty directory whose
// parent exists. The store is published atomically: on any error nothing
// remains at dir. It returns the number of rows read. For a file that lost its end
// see [ImportStore].
//
// Node keys are encoded with txn.NewStringCodec and weights with
// txn.NewInt64WeightCodec; open the store with those codecs. The key → id
// map is held in RAM, bounded by opts.MaxBytes; the relationships are
// spooled to a temporary file (mode 0600) in dir's parent.
//
// Concurrency: BuildStore is safe to call concurrently with other calls that
// use a different dir.
func BuildStore(ctx context.Context, r io.Reader, dir string, opts Options) (int, error) {
	defer metrics.Time("graph.io.csv.BuildStore").Stop()
	b, err := storeio.NewBuilder(dir)
	if err != nil {
		return 0, err
	}
	rows, err := readEdges(ctx, r, opts, b)
	if err == nil {
		_, err = b.Finish(ctx)
	}
	err = errors.Join(err, b.Close())
	if err != nil {
		metrics.IncCounter("graph.io.csv.BuildStore.errors", 1)
	}
	return rows, err
}

// readEdges is the row loop of [ReadIntoCtx] feeding sink.
func readEdges(ctx context.Context, r io.Reader, opts Options, sink storeio.Sink) (int, error) {
	if opts.Delimiter == 0 {
		opts.Delimiter = ','
	}
	if opts.Comment == 0 {
		opts.Comment = '#'
	}
	if opts.MaxBytes > 0 {
		r = newLimitReader(r, opts.MaxBytes)
	}
	br := bufio.NewReader(r)
	if bom, _ := br.Peek(3); len(bom) == 3 && bom[0] == 0xEF && bom[1] == 0xBB && bom[2] == 0xBF {
		_, _ = br.Discard(3) // cannot fail: the three bytes are buffered
	}
	// Line ends of CR alone would make one record of the whole file.
	var src io.Reader = csvguard.New(br, opts.Delimiter, opts.Comment, opts.limits())
	if opts.Delimiter < utf8.RuneSelf {
		src = newFieldGuardReader(src, byte(opts.Delimiter))
	}
	c := csv.NewReader(src)
	c.Comma = opts.Delimiter
	c.Comment = opts.Comment
	c.FieldsPerRecord = -1
	c.ReuseRecord = true

	rows := 0
	first := opts.HasHeader
	for {
		if rows&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				return rows, err
			}
		}
		rec, err := c.Read()
		if errors.Is(err, io.EOF) {
			return rows, nil
		}
		if err != nil {
			return rows, fmt.Errorf("csv row %d: %w", rows+1, err)
		}
		if first {
			first = false
			continue
		}
		if len(rec) < 2 {
			return rows, fmt.Errorf("csv row %d: need at least 2 fields, got %d", rows+1, len(rec))
		}
		var w int64
		if len(rec) >= 3 && rec[2] != "" {
			pw, perr := strconv.ParseInt(rec[2], 10, 64)
			if perr != nil {
				return rows, fmt.Errorf("csv row %d weight %q: %w", rows+1, rec[2], perr)
			}
			w = pw
		}
		// ReuseRecord reuses the slice only: each record's fields are fresh
		// strings, so the sink may retain them.
		if err := sink.AddEdge(ctx, rec[0], rec[1], paged.DefaultRelType, w); err != nil {
			return rows, fmt.Errorf("csv row %d: %w", rows+1, err)
		}
		rows++
	}
}
