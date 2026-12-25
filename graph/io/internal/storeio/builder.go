package storeio

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"path/filepath"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// spoolRecordBytes is the size of one spooled relationship: source id,
// target id and weight, three little-endian 64-bit words.
const spoolRecordBytes = 24

// spoolBufferBytes is the buffer of the relationship spool's writer and
// reader.
const spoolBufferBytes = 64 << 10

// builderNode is one node of a [Builder]: its key, labels and properties.
type builderNode struct {
	key    string
	labels []string
	props  []bulk.Property
}

// Builder imports elements into a new paged store through the bulk builder
// (store/bulk.Build): [Builder.Finish] writes the store and publishes it
// atomically, so a failed import leaves no store behind.
//
// Node ids are assigned pagefile.FirstID, FirstID+1, … in the order keys
// first appear — the ids bulk.Build assigns in stream order (id 0 is
// reserved and names no node). The
// key → id map and every node's labels and properties stay in RAM until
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
	rec   [spoolRecordBytes]byte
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
	if IsGeneratedKey(key) {
		if _, repeated := b.ids[key]; repeated {
			return RepeatedKeyError(key)
		}
	}
	b.node(key)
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

// AddEdge implements [Sink]: it spools the relationship.
func (b *Builder) AddEdge(_ context.Context, src, dst string, w int64) error {
	if b.spool == nil {
		return os.ErrClosed
	}
	s, d := b.node(src), b.node(dst)
	binary.LittleEndian.PutUint64(b.rec[0:8], s)
	binary.LittleEndian.PutUint64(b.rec[8:16], d)
	binary.LittleEndian.PutUint64(b.rec[16:24], uint64(w))
	if _, err := b.bw.Write(b.rec[:]); err != nil {
		return fmt.Errorf("graph/io: relationship spool: %w", err)
	}
	b.rels++
	return nil
}

// Finish builds the store from the elements received and removes the spool.
// It returns bulk.Build's statistics; on error nothing remains at dir.
func (b *Builder) Finish(ctx context.Context) (*bulk.BuildStats, error) {
	if b.spool == nil {
		return nil, os.ErrClosed
	}
	defer func() { _ = b.Close() }() // best effort: a spool removal failure leaves only a temporary file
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

// nodeSeq yields the nodes in id order — b.nodes[i] is node
// pagefile.FirstID+i, the id bulk.Build assigns to the i-th node — their keys encoded with the string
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
		var (
			rec    [spoolRecordBytes]byte
			r      bulk.Rel
			weight []byte
		)
		for range b.rels {
			if _, err := io.ReadFull(br, rec[:]); err != nil {
				yield(nil, fmt.Errorf("graph/io: relationship spool: %w", err))
				return
			}
			var err error
			weight, err = weights.Encode(weight[:0], int64(binary.LittleEndian.Uint64(rec[16:24])))
			if err != nil {
				yield(nil, err)
				return
			}
			r = bulk.Rel{
				Type:   paged.DefaultRelType,
				Weight: weight,
				Src:    binary.LittleEndian.Uint64(rec[0:8]),
				Dst:    binary.LittleEndian.Uint64(rec[8:16]),
			}
			if !yield(&r, nil) {
				return
			}
		}
	}
}
