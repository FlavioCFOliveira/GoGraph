package storeio

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"os"
	"path/filepath"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// spoolFixedBytes is the length of the fixed part of a spooled relationship: source id,
// target id and weight, three little-endian 64-bit words. Its type and its properties
// follow, and the length of it all comes first.
const spoolFixedBytes = 24

// spoolBufferBytes is the buffer of the relationship spool's writer and
// reader.
const spoolBufferBytes = 64 << 10

// builderNode is one node of a [Builder]: its key, labels and properties.
type builderNode struct {
	key      string
	declared bool // a node record named it
	labels   []string
	props    []bulk.Property
}

// Builder imports elements into a new paged store through the bulk builder
// (store/bulk.Build): [Builder.Finish] writes the store and publishes it
// atomically, so a failed import leaves no store behind.
//
// Nodes are numbered pagefile.FirstID, FirstID+1, … in the order keys first
// appear — their positions in the stream, by which bulk.Build takes the ends of
// relationships. The ids in the store are those numbers too while no first
// label is frequent; bulk.Build stores the nodes of a frequent one together. The
// key → number map and every node's labels and properties stay in RAM until
// Finish — bounded by the calling reader's input byte cap — while the
// relationships, the bulk of an edge list, are spooled to a temporary file
// (mode 0600) created in the target directory's parent and removed by
// Finish or [Builder.Close].
//
// The store is created with the weight encoding of txn.NewInt64WeightCodec
// and string user keys (txn.NewStringCodec): open it with those codecs.
//
// A Builder is owned by one goroutine and is not safe for concurrent use.
type Builder struct {
	dir   string
	ids   map[string]uint64
	nodes []builderNode
	spool *os.File
	bw    *bufio.Writer
	rels  uint64
	rec   []byte

	// rel is the relationship of the last AddEdge, spooled when the next begins or
	// Finish runs, with its properties.
	rel      bulk.Rel
	weight   int64
	relOpen  bool
	relTypes map[string]string // one copy of each type name while the spool is read
}

// NewBuilder returns a Builder for a new store at dir, which must be absent
// or an empty directory whose parent exists (bulk.Build's precondition).
func NewBuilder(dir string) (*Builder, error) {
	parent := filepath.Dir(filepath.Clean(dir))
	f, err := os.CreateTemp(parent, ".gograph-import-spool-*")
	if err != nil {
		return nil, fmt.Errorf("graph/io: relationship spool: %w", err)
	}
	return &Builder{
		dir:   dir,
		ids:   make(map[string]uint64),
		spool: f,
		bw:    bufio.NewWriterSize(f, spoolBufferBytes),
	}, nil
}

// Close removes the relationship spool. It is idempotent and safe after
// Finish.
func (b *Builder) Close() error {
	if b.spool == nil {
		return nil
	}
	name := b.spool.Name()
	err := b.spool.Close()
	b.spool = nil
	return errors.Join(err, os.Remove(name))
}

// node returns the id of the node keyed key, appending it when new. The node
// is b.nodes[id-pagefile.FirstID].
func (b *Builder) node(key string) uint64 {
	if id, ok := b.ids[key]; ok {
		return id
	}
	id := pagefile.FirstID + uint64(len(b.nodes))
	b.ids[key] = id
	b.nodes = append(b.nodes, builderNode{key: key})
	return id
}

// AddNode implements [Sink].
func (b *Builder) AddNode(_ context.Context, key string) error {
	n := &b.nodes[b.node(key)-pagefile.FirstID]
	if n.declared && IsGeneratedKey(key) {
		return RepeatedKeyError(key)
	}
	n.declared = true
	return nil
}

// AddLabel implements [Sink]. A label the node already carries is ignored.
func (b *Builder) AddLabel(_ context.Context, key, label string) error {
	if err := lpg.CheckToken("node label", label); err != nil {
		return err
	}
	n := &b.nodes[b.node(key)-pagefile.FirstID]
	n.labels = append(n.labels, label)
	return nil
}

// SetProperty implements [Sink]. A later value of the same property replaces
// the earlier one.
func (b *Builder) SetProperty(_ context.Context, key, name string, v lpg.PropertyValue) error {
	if err := lpg.CheckToken("property key", name); err != nil {
		return err
	}
	n := &b.nodes[b.node(key)-pagefile.FirstID]
	n.props = append(n.props, bulk.Property{Key: name, Value: v})
	return nil
}

// AddEdge implements [Sink].
func (b *Builder) AddEdge(_ context.Context, src, dst, relType string, w int64) error {
	if b.spool == nil {
		return os.ErrClosed
	}
	if err := lpg.CheckToken("relationship type", relType); err != nil {
		return err
	}
	if err := b.spoolRel(); err != nil {
		return err
	}
	b.rel = bulk.Rel{Src: b.node(src), Dst: b.node(dst), Type: relType, Props: b.rel.Props[:0]}
	b.weight, b.relOpen = w, true
	return nil
}

// SetEdgeProperty implements [Sink].
func (b *Builder) SetEdgeProperty(_ context.Context, name string, v lpg.PropertyValue) error {
	if !b.relOpen {
		return errNoOpenRel
	}
	if err := lpg.CheckToken("property key", name); err != nil {
		return err
	}
	b.rel.Props = append(b.rel.Props, bulk.Property{Key: name, Value: v})
	return nil
}

// spoolRel writes the open relationship to the spool.
func (b *Builder) spoolRel() error {
	if !b.relOpen {
		return nil
	}
	b.relOpen = false
	p := binary.LittleEndian.AppendUint64(b.rec[:0], b.rel.Src)
	p = binary.LittleEndian.AppendUint64(p, b.rel.Dst)
	p = binary.LittleEndian.AppendUint64(p, uint64(b.weight))
	p = appendText(p, b.rel.Type)
	for _, pr := range lastProps(b.rel.Props) {
		var err error
		if p, err = record.AppendValue(appendText(p, pr.Key), pr.Value); err != nil {
			return fmt.Errorf("graph/io: property %s of a relationship: %w", Brief(pr.Key), err)
		}
	}
	clear(b.rel.Props)
	b.rec = p
	var head [binary.MaxVarintLen64]byte
	_, err := b.bw.Write(head[:binary.PutUvarint(head[:], uint64(len(p)))])
	if err == nil {
		_, err = b.bw.Write(p)
	}
	if err != nil {
		return fmt.Errorf("graph/io: relationship spool: %w", err)
	}
	b.rels++
	return nil
}

// appendText appends s after its length.
func appendText(b []byte, s string) []byte {
	return append(binary.AppendUvarint(b, uint64(len(s))), s...)
}

// cutText returns the text at the head of b, which it aliases, and the rest.
func cutText(b []byte) (text, rest []byte, err error) {
	n, k := binary.Uvarint(b)
	if k <= 0 || n > uint64(len(b)-k) {
		return nil, nil, errSpoolCorrupt
	}
	end := k + int(n)
	return b[k:end], b[end:], nil
}

// errSpoolCorrupt reports a spool that does not read back as it was written.
var errSpoolCorrupt = errors.New("graph/io: relationship spool is corrupt")

// Finish builds the store from the elements received and removes the spool.
// It returns bulk.Build's statistics; on error nothing remains at dir.
func (b *Builder) Finish(ctx context.Context) (*bulk.BuildStats, error) {
	if b.spool == nil {
		return nil, os.ErrClosed
	}
	defer func() { _ = b.Close() }() // best effort: a spool removal failure leaves only a temporary file
	if err := b.spoolRel(); err != nil {
		return nil, err
	}
	if err := b.bw.Flush(); err != nil {
		return nil, fmt.Errorf("graph/io: relationship spool: %w", err)
	}
	if _, err := b.spool.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("graph/io: relationship spool: %w", err)
	}
	// The key map is no longer needed: release it before the build's own
	// memory budget is spent.
	b.ids = nil
	weights := txn.NewInt64WeightCodec()
	weight, err := record.DetectWeightEncoding[int64](weights, record.WeightCopyDefault)
	if err != nil {
		return nil, err
	}
	in := &bulk.Input{Nodes: b.nodeSeq(), Rels: b.relSeq(weights)}
	return bulk.Build(ctx, b.dir, in, bulk.BuildOptions{Weight: weight, Codecs: pagefile.CodecNames{Key: codec.Name(txn.NewStringCodec()), Weight: codec.Name(weights)}})
}

// nodeSeq yields the nodes in the order of their numbers — b.nodes[i] is number
// pagefile.FirstID+i, the position of the node in the stream — their keys encoded with the string
// user-key codec.
func (b *Builder) nodeSeq() iter.Seq2[*bulk.Node, error] {
	return func(yield func(*bulk.Node, error) bool) {
		kc := txn.NewStringCodec()
		var (
			n   bulk.Node
			key []byte
		)
		for i := range b.nodes {
			src := &b.nodes[i]
			var err error
			key, err = kc.Encode(key[:0], src.key)
			if err != nil {
				yield(nil, err)
				return
			}
			n = bulk.Node{Key: key, Labels: distinctLabels(src.labels), Props: lastProps(src.props)}
			if !yield(&n, nil) {
				return
			}
			// The node was consumed by its yield: release its attributes.
			*src = builderNode{}
		}
	}
}

// distinctLabels removes the repeated labels of a node in place. It is done once for each
// node: a search at each addition would cost the square of their number.
func distinctLabels(labels []string) []string {
	if len(labels) < 2 {
		return labels
	}
	seen := make(map[string]struct{}, len(labels))
	return slices.DeleteFunc(labels, func(l string) bool {
		_, dup := seen[l]
		seen[l] = struct{}{}
		return dup
	})
}

// lastProps keeps the last value of each property of a node, at the place of the first, in
// place, as [distinctLabels] does.
func lastProps(props []bulk.Property) []bulk.Property {
	if len(props) < 2 {
		return props
	}
	at := make(map[string]int, len(props))
	kept := props[:0]
	for _, p := range props {
		if i, ok := at[p.Key]; ok {
			kept[i].Value = p.Value
			continue
		}
		at[p.Key] = len(kept)
		kept = append(kept, p)
	}
	return kept
}

// relSeq yields the spooled relationships in input order.
func (b *Builder) relSeq(weights txn.WeightCodec[int64]) iter.Seq2[*bulk.Rel, error] {
	return func(yield func(*bulk.Rel, error) bool) {
		br := bufio.NewReaderSize(b.spool, spoolBufferBytes)
		b.relTypes = make(map[string]string)
		var (
			r      bulk.Rel
			weight []byte
		)
		for range b.rels {
			w, err := b.readRel(br, &r)
			if err == nil {
				weight, err = weights.Encode(weight[:0], w)
			}
			if err != nil {
				yield(nil, err)
				return
			}
			r.Weight = weight
			if !yield(&r, nil) {
				return
			}
		}
	}
}

// readRel reads the next spooled relationship into r and returns its weight.
func (b *Builder) readRel(br *bufio.Reader, r *bulk.Rel) (weight int64, err error) {
	n, err := binary.ReadUvarint(br)
	if err != nil {
		return 0, fmt.Errorf("graph/io: relationship spool: %w", err)
	}
	if n < spoolFixedBytes || n > math.MaxInt {
		return 0, errSpoolCorrupt
	}
	b.rec = slices.Grow(b.rec[:0], int(n))[:n]
	if _, err := io.ReadFull(br, b.rec); err != nil {
		return 0, fmt.Errorf("graph/io: relationship spool: %w", err)
	}
	p := b.rec
	clear(r.Props)
	*r = bulk.Rel{Src: binary.LittleEndian.Uint64(p), Dst: binary.LittleEndian.Uint64(p[8:]), Props: r.Props[:0]}
	weight = int64(binary.LittleEndian.Uint64(p[16:]))
	name, p, err := cutText(p[spoolFixedBytes:])
	if err != nil {
		return 0, err
	}
	t, ok := b.relTypes[string(name)]
	if !ok {
		t = string(name)
		b.relTypes[t] = t
	}
	r.Type = t
	for len(p) > 0 {
		var key []byte
		if key, p, err = cutText(p); err != nil {
			return 0, err
		}
		v, used, err := record.DecodeValuePrefix(p)
		if err != nil {
			return 0, fmt.Errorf("%w: %w", errSpoolCorrupt, err)
		}
		p = p[used:]
		r.Props = append(r.Props, bulk.Property{Key: string(key), Value: v})
	}
	return weight, nil
}
