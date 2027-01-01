package storeio

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
)

// importKeyCache is the bound of an [Importer]'s key → node-id cache. The
// cache is cleared when it reaches the bound; a miss costs one user-key
// lookup in the transaction.
const importKeyCache = 4096

// importKeyCacheBytes is the length of the longest key the cache keeps: 4096 keys of the
// longest line would take 512 GiB.
const importKeyCacheBytes = 1 << 10

const (
	// importBufferBytes bounds the labels and properties an [Importer] holds before it
	// writes them. Every write of a node copies its record, so a node written once for
	// each property costs the square of their number: 65,535 integers, a file of
	// 4.9 MB, took several GB (rmp #4062).
	importBufferBytes = 16 << 20
	// importEntryBytes is the charge of one buffered label or property beside its text.
	importEntryBytes = 64
	// importBatchOps is the number of operations after which a batch import commits.
	importBatchOps = 1 << 16
)

// Sink receives the elements a reader decodes, in input order. [Importer]
// and [Builder] implement it. A Sink is owned by the reader's goroutine: it
// is never called concurrently, and implementations are not safe for
// concurrent use.
type Sink interface {
	// AddNode creates the node keyed key when none exists. It stands for a node record of
	// the input: the second one of a key that Cypher generated is refused with
	// [ErrGeneratedKey]. The other methods may name the node before.
	AddNode(ctx context.Context, key string) error
	// AddLabel adds label to the node keyed key, creating the node when
	// none exists.
	AddLabel(ctx context.Context, key, label string) error
	// SetProperty sets property name of the node keyed key to v, creating
	// the node when none exists.
	SetProperty(ctx context.Context, key, name string, v lpg.PropertyValue) error
	// AddEdge creates both endpoints when missing and one relationship of
	// type relType, paged.DefaultRelType for none, from src to dst with weight w.
	AddEdge(ctx context.Context, src, dst, relType string, w int64) error
	// SetEdgeProperty sets property name of the relationship of the last AddEdge to v.
	// Nothing but another SetEdgeProperty may be between the two calls.
	SetEdgeProperty(ctx context.Context, name string, v lpg.PropertyValue) error
}

// Importer imports elements into an open paged store in one write
// transaction. Nodes are written as they arrive, and a relationship once its properties
// have come; labels and properties of nodes are held, up to importBufferBytes, and written together, each node
// once. So its RAM is independent of the input's size, and what it writes is in
// proportion to the input when the properties of a node follow one another, as in
// every export. The transaction's size is bounded by the store's undo limits on disk
// (D1a), and an import that exceeds them fails with an error wrapping
// undo.ErrTxUndoLimit (the per-transaction bound) or undo.ErrUndoSpace (the
// live undo space). [Importer.Commit] publishes every element at once;
// [Importer.Rollback] discards them all, so an import is all-or-nothing.
//
// The transaction is explicit (paged.Graph.Begin): a concurrent writer that
// holds a version the import must write refuses it at once with an
// *mvcc.Conflict instead of parking it, since the input cannot be replayed. A
// label or property that the store refuses is reported by a later call, or by
// Commit, with the key of its node.
//
// A key merges with the node of the store that has it. A key that Cypher generated does not:
// it is refused with [ErrGeneratedKey] when the store held it before the import, whether as
// a node of its own or as the end of a relationship. The refusal can come late in a large
// input; the transaction then rolls back, and nobody has seen any of it.
//
// An Importer is owned by one goroutine and is not safe for concurrent use.
// Its memory is the transaction's own state, the buffer above, a key → node-id
// cache of at most importKeyCache entries, and a bitmap of the generated keys declared.
type Importer struct {
	g   *Graph
	tx  *paged.Tx[string, int64]
	ids map[string]uint64
	ops int

	// held are the labels and properties not yet written, by node id; order has the
	// ids in the order they came, and heldBytes is the charge of both.
	held      map[uint64]*heldNode
	order     []uint64
	heldBytes int

	// before shows the store without the import's own writes, which are not committed. It
	// is nil in a batch import, whose graph is its own.
	before *paged.ReadView[string, int64]
	// declared has the ids of the nodes with a generated key that a node record named. Ids
	// are dense, so it takes a few bits for each, at most some bytes.
	declared roaring64.Bitmap

	// rel is the relationship of the last AddEdge, open until the next other element.
	rel openRel

	batch bool // commit every importBatchOps operations
	since int  // operations since the last commit of a batch import
}

// openRel is a relationship that can still get properties. It is created with those it has
// when it ends, or when they fill the buffer, and later ones are added then.
type openRel struct {
	open     bool
	created  bool
	id       uint64 // when created
	src, dst uint64
	from, to string // the keys, for an error
	relType  string
	weight   int64
	props    []paged.Property
	bytes    int
}

// heldNode is what an [Importer] has yet to write to one node.
type heldNode struct {
	key    string
	labels []string
	props  []paged.Property
}

// NewBatchImporter returns an Importer that commits as it goes, so the undo limits do not
// bound the input. A failed import leaves a part behind: g must be the caller's own, to be
// discarded then.
func NewBatchImporter(g *Graph) (*Importer, error) {
	im, err := NewImporter(g)
	if err == nil {
		im.batch = true
	}
	return im, err
}

// NewImporter returns an Importer writing into g. The transaction starts at
// the first element.
func NewImporter(g *Graph) (*Importer, error) {
	if g == nil {
		return nil, ErrNilGraph
	}
	return &Importer{g: g, ids: make(map[string]uint64, importKeyCache), held: make(map[uint64]*heldNode)}, nil
}

// Ops returns the number of element operations written so far in the
// import's transaction.
func (im *Importer) Ops() int { return im.ops }

// AddNode implements [Sink].
func (im *Importer) AddNode(ctx context.Context, key string) error {
	if err := im.endRel(ctx); err != nil {
		return err
	}
	id, err := im.node(ctx, key)
	if err == nil && IsGeneratedKey(key) && !im.declared.CheckedAdd(id) {
		err = RepeatedKeyError(key)
	}
	return im.count(ctx, err)
}

// AddLabel implements [Sink].
func (im *Importer) AddLabel(ctx context.Context, key, label string) error {
	if err := lpg.CheckToken("node label", label); err != nil {
		return err
	}
	if err := im.endRel(ctx); err != nil {
		return err
	}
	n, err := im.hold(ctx, key, len(label))
	if err == nil {
		n.labels = append(n.labels, label)
	}
	return im.count(ctx, err)
}

// SetProperty implements [Sink].
func (im *Importer) SetProperty(ctx context.Context, key, name string, v lpg.PropertyValue) error {
	if err := lpg.CheckToken("property key", name); err != nil {
		return err
	}
	if err := im.endRel(ctx); err != nil {
		return err
	}
	n, err := im.hold(ctx, key, len(name)+valueBytes(v))
	if err == nil {
		n.props = append(n.props, paged.Property{Key: name, Value: v})
	}
	return im.count(ctx, err)
}

// AddEdge implements [Sink].
func (im *Importer) AddEdge(ctx context.Context, src, dst, relType string, w int64) error {
	if err := lpg.CheckToken("relationship type", relType); err != nil {
		return err
	}
	if err := im.endRel(ctx); err != nil {
		return err
	}
	s, err := im.node(ctx, src)
	if err != nil {
		return err
	}
	d, err := im.node(ctx, dst)
	if err == nil {
		im.rel = openRel{open: true, src: s, dst: d, from: src, to: dst, relType: relType, weight: w, props: im.rel.props[:0]}
	}
	return im.count(ctx, err)
}

// SetEdgeProperty implements [Sink].
func (im *Importer) SetEdgeProperty(ctx context.Context, name string, v lpg.PropertyValue) error {
	if !im.rel.open {
		return errNoOpenRel
	}
	if err := lpg.CheckToken("property key", name); err != nil {
		return err
	}
	im.rel.props = append(im.rel.props, paged.Property{Key: name, Value: v})
	im.rel.bytes += importEntryBytes + len(name) + valueBytes(v)
	if im.rel.bytes >= importBufferBytes {
		if err := im.writeRel(ctx); err != nil {
			return err
		}
	}
	return im.count(ctx, nil)
}

// errNoOpenRel reports a reader that set a relationship property without a relationship.
var errNoOpenRel = errors.New("graph/io: a relationship property without its relationship")

// endRel writes the open relationship and closes it.
func (im *Importer) endRel(ctx context.Context) error {
	if !im.rel.open {
		return nil
	}
	err := im.writeRel(ctx)
	im.rel.open = false
	return err
}

// writeRel creates the open relationship with the properties it has, or adds them to it.
func (im *Importer) writeRel(ctx context.Context) error {
	r := &im.rel
	if r.created && len(r.props) == 0 {
		return nil
	}
	err := im.begin(ctx)
	switch {
	case err != nil:
	case r.created:
		err = im.tx.SetRelProperties(ctx, r.id, r.props)
	default:
		r.id, err = im.tx.CreateRel(ctx, r.src, r.dst, r.relType, r.weight, r.props)
		r.created = err == nil
	}
	clear(r.props)
	r.props, r.bytes = r.props[:0], 0
	if err != nil {
		return fmt.Errorf("relationship from %s to %s: %w", Brief(r.from), Brief(r.to), err)
	}
	return nil
}

// count records one operation when err is nil, writes the buffer once it is full and
// commits a full batch.
func (im *Importer) count(ctx context.Context, err error) error {
	if err != nil {
		return err
	}
	im.ops++
	im.since++
	full := im.batch && im.since >= importBatchOps
	if im.heldBytes >= importBufferBytes || full {
		if err := im.flush(ctx); err != nil {
			return err
		}
	}
	if !full || im.tx == nil {
		return nil
	}
	tx := im.tx
	im.tx, im.since = nil, 0
	return tx.Commit(ctx)
}

// hold returns the buffered writes of the node keyed key, creating the node when missing,
// and charges one entry with size bytes of text.
func (im *Importer) hold(ctx context.Context, key string, size int) (*heldNode, error) {
	id, err := im.node(ctx, key)
	if err != nil {
		return nil, err
	}
	n, ok := im.held[id]
	if !ok {
		n = &heldNode{key: key}
		im.held[id] = n
		im.order = append(im.order, id)
		im.heldBytes += importEntryBytes + len(key)
	}
	im.heldBytes += importEntryBytes + size
	return n, nil
}

// flush writes the buffered labels and properties: each node once for its labels and once
// for its properties.
func (im *Importer) flush(ctx context.Context) error {
	for _, id := range im.order {
		n := im.held[id]
		var err error
		if len(n.labels) > 0 {
			_, err = im.tx.AddLabels(ctx, id, n.labels)
		}
		if err == nil && len(n.props) > 0 {
			err = im.tx.SetNodeProperties(ctx, id, n.props)
		}
		if err != nil {
			return fmt.Errorf("node %s: %w", Brief(n.key), err)
		}
	}
	im.drop()
	return nil
}

// drop forgets the buffer.
func (im *Importer) drop() {
	clear(im.held)
	clear(im.order)
	im.order, im.heldBytes = im.order[:0], 0
}

// valueBytes estimates the memory of v.
func valueBytes(v lpg.PropertyValue) int {
	if s, ok := v.String(); ok {
		return len(s)
	}
	if b, ok := v.Bytes(); ok {
		return len(b)
	}
	n := 0
	if l, ok := v.List(); ok {
		for _, e := range l {
			n += 24 + valueBytes(e)
		}
	}
	return n
}

// Brief quotes s for an error, cut when it is long: a key or a value has no limit that a
// message could bear.
func Brief(s string) string {
	const most = 64
	if len(s) <= most {
		return strconv.Quote(s)
	}
	return fmt.Sprintf("%q... (%d bytes)", s[:most], len(s))
}

// Commit commits the import's transaction: every element becomes visible at
// once, durably. An import with no element commits nothing. The Importer is
// finished whatever Commit returns; on an error nothing is committed.
func (im *Importer) Commit(ctx context.Context) error {
	err := im.endRel(ctx)
	if im.tx == nil {
		return err
	}
	if err == nil {
		err = im.flush(ctx)
	}
	if err != nil {
		return errors.Join(err, im.Rollback(ctx))
	}
	return im.end().Commit(ctx)
}

// Rollback discards the import's transaction and every element written in
// it. It runs to completion even when ctx has ended, so the caller's
// cancellation cannot leave the rollback to the background pool. It is a
// no-op after Commit or a previous Rollback.
func (im *Importer) Rollback(ctx context.Context) error {
	if im.tx == nil {
		return nil
	}
	im.drop()
	im.rel = openRel{}
	im.ops = 0
	return im.end().Rollback(context.WithoutCancel(ctx))
}

// node returns the id of the node keyed key in the import's transaction, starting the
// transaction on first use and creating the node when missing. It refuses a generated key
// that the store held before.
func (im *Importer) node(ctx context.Context, key string) (uint64, error) {
	if err := im.begin(ctx); err != nil {
		return 0, err
	}
	if id, ok := im.ids[key]; ok {
		return id, nil
	}
	id, created, err := im.tx.MergeNode(ctx, key)
	if err != nil {
		return 0, err
	}
	if !created && im.before != nil && IsGeneratedKey(key) {
		_, held, err := im.before.NodeIDOf(ctx, key)
		if err != nil {
			return 0, err
		}
		if held {
			return 0, HeldKeyError(key)
		}
	}
	if len(key) > importKeyCacheBytes {
		return id, nil
	}
	if len(im.ids) >= importKeyCache {
		clear(im.ids)
	}
	im.ids[key] = id
	return id, nil
}

// begin starts the transaction when there is none.
func (im *Importer) begin(ctx context.Context) error {
	if im.tx != nil {
		return nil
	}
	tx, err := im.g.Begin(ctx)
	if err != nil {
		return err
	}
	im.tx = tx
	if im.batch {
		return nil
	}
	// After Begin, so that it shows every node that the transaction can see. Without it
	// the import could not tell the nodes of others, so it does not go on.
	v, err := im.g.View(ctx)
	if err == nil {
		view, ok := v.(*paged.ReadView[string, int64])
		if ok {
			im.before = view
			return nil
		}
		v.Close()
		err = fmt.Errorf("graph/io: unexpected view type %T", v)
	}
	return errors.Join(err, im.end().Rollback(context.WithoutCancel(ctx)))
}

// end forgets the transaction and closes the view.
func (im *Importer) end() *paged.Tx[string, int64] {
	tx := im.tx
	im.tx = nil
	if im.before != nil {
		im.before.Close()
		im.before = nil
	}
	clear(im.ids)
	return tx
}
