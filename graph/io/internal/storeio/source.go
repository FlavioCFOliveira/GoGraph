package storeio

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/storeerr"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// Graph is the store-backed graph the interchange formats read and write:
// string node keys and int64 weights, the instantiation of the in-memory
// readers and writers. As an alias of [paged.Graph] it has that type's
// contract: safe for concurrent use by any number of goroutines.
type Graph = paged.Graph[string, int64]

// keyScan starts a scan of the user keys beside a scan of the nodes.
var keyScan = readseam.Func[func(context.Context, *record.UserKeys[string]) readseam.KeyScan](readseam.UserKeyScan)

// CheckEvery is the number of records between two checks of the export's
// context, the cadence of the in-memory writers.
const CheckEvery = 4096

var (
	// ErrUnkeyedNode reports a node without a key, stored or derived, at the export's
	// snapshot: none of the interchange formats can name it, so the export
	// fails closed instead of dropping it and its relationships.
	ErrUnkeyedNode = errors.New("graph/io: node has no user key and cannot be exported")
	// ErrUnsupportedWeight reports a store whose weights cannot be decoded:
	// it has a weight encoding but the graph carries no weight codec, or a
	// fixed-width adjacency copy wider than one 64-bit word.
	ErrUnsupportedWeight = errors.New("graph/io: store weights cannot be decoded")
	// ErrNilGraph reports a nil store.
	ErrNilGraph = errors.New("graph/io: nil store")
)

// Prop is one property of a node: its key name and value. It is a plain
// value, safe for concurrent reads when no goroutine modifies it.
type Prop struct {
	Key   string
	Value lpg.PropertyValue
}

// Source is one export of a paged store: a read snapshot pinned in the
// horizon from [Open] to [Source.Close], and the cursors the export reads it
// with. Every read sees exactly that snapshot, so the export is a
// transactionally consistent image of the store whatever writers run
// concurrently.
//
// A Source is owned by one goroutine and is not safe for concurrent use. Its
// memory is a fixed set of cursors and scratch buffers, independent of the
// graph's size.
type Source struct {
	view   *paged.ReadView[string, int64]
	snap   mvcc.Snapshot
	k      *kernel.Kernel
	tokens *record.TokenStore
	keys   *record.UserKeys[string]
	codec  txn.WeightCodec[int64]
	weight pagefile.WeightEncoding

	trav *kernel.RelTraversalCursor
	rel  *kernel.RelCursor
	prop *kernel.PropertyCursor

	labelIDs []uint32

	relType    string // the name of relTypeTok, when relTypeOK
	relTypeTok uint32
	relTypeOK  bool

	reads int

	lookups Lookups
}

// Lookups counts the look-ups of an export: what its passes ask of the store beside the nodes and
// relationships. It is a plain value: a copy is safe for concurrent reads.
type Lookups struct {
	Descents int // of the tree KEY_BY_ID, those of a scan once the scan is closed
	KeyTests int // nodes asked only whether they have a key
	Keys     int // keys read
	Weights  int // weights read
}

// Lookups returns the look-ups made so far.
func (s *Source) Lookups() Lookups { return s.lookups }

// Open pins a read snapshot of g at its newest committed state and returns
// the Source reading it. The caller must call [Source.Close].
func Open(ctx context.Context, g *Graph) (*Source, error) {
	if g == nil {
		return nil, ErrNilGraph
	}
	weight := g.WeightEncoding()
	codec := g.WeightCodec()
	switch {
	case weight.Kind == pagefile.WeightNone:
		codec = nil
	case codec == nil:
		return nil, fmt.Errorf("%w: weight kind %d without a codec", ErrUnsupportedWeight, weight.Kind)
	case weight.Kind == pagefile.WeightFixed && weight.Copy && weight.Width > pagefile.MaxCopiedWeightWidth:
		return nil, fmt.Errorf("%w: copied fixed width %d", ErrUnsupportedWeight, weight.Width)
	}
	v, err := g.View(ctx)
	if err != nil {
		return nil, err
	}
	rv, ok := v.(*paged.ReadView[string, int64])
	if !ok {
		v.Close()
		return nil, fmt.Errorf("graph/io: unexpected view type %T", v)
	}
	k := g.Kernel()
	return &Source{
		view:   rv,
		snap:   rv.Snapshot(),
		k:      k,
		tokens: g.Tokens(),
		keys:   g.UserKeys(),
		codec:  codec,
		weight: weight,
		trav:   k.RelTraversalCursor(),
		prop:   k.PropertyCursor(),
	}, nil
}

// Close releases the cursors and the snapshot. It is idempotent.
func (s *Source) Close() {
	if s.view == nil {
		return
	}
	s.trav.Close()
	s.prop.Close()
	if s.rel != nil {
		s.rel.Close()
	}
	s.view.Close()
	s.view = nil
}

// tick counts one record read and returns ctx's error every [CheckEvery]
// records.
func (s *Source) tick(ctx context.Context) error {
	s.reads++
	if s.reads%CheckEvery == 0 {
		return ctx.Err()
	}
	return nil
}

// Nodes starts a scan of every node at the snapshot, in ascending node-id
// order. The caller must call [NodeScan.Close].
func (s *Source) Nodes(ctx context.Context) *NodeScan {
	cur := s.k.NodeCursor()
	cur.Scan(ctx, s.snap, pagefile.FirstID, 0)
	return &NodeScan{s: s, cur: cur, keys: keyScan(ctx, s.keys)}
}

// NodesWithoutKeys is [Source.Nodes] for a pass that does not need the keys: [NodeScan.Key] is
// empty. The scan still fails with [ErrUnkeyedNode] at a node without a key.
func (s *Source) NodesWithoutKeys(ctx context.Context) *NodeScan {
	n := s.Nodes(ctx)
	n.testOnly = true
	return n
}

// HasRels reports whether node has any relationship, in either direction, at
// the snapshot.
func (s *Source) HasRels(ctx context.Context, node uint64) (_ bool, err error) {
	defer func() { err = storeerr.Map(err) }()
	s.trav.Init(ctx, s.snap, node, record.Both, nil)
	if s.trav.Next() {
		return true, nil
	}
	return false, s.trav.Err()
}

// Rel is one relationship that [Source.OutRels] visits. It is valid during the call only. It is NOT
// safe for concurrent use.
type Rel struct {
	s *Source
	// Dst is the key of the target node.
	Dst string
	// Type is the name of the relationship type, empty for a relationship without one.
	Type string
	// Weight is the weight, 0 in a store without weights.
	Weight int64
}

// Props appends the properties of the relationship to dst[:0] in ascending byte order of
// their names and returns the slice.
func (r *Rel) Props(ctx context.Context, dst []Prop) (_ []Prop, err error) {
	defer func() { err = storeerr.Map(err) }()
	if err := r.s.trav.Properties(r.s.prop); err != nil {
		return dst[:0], err
	}
	return r.s.readProps(ctx, dst)
}

// OutRels calls fn with every out-relationship of node
// at the snapshot (self-loops once), in the kernel traversal order: type,
// then the OUT segment before the LOOP segment (self-loops last), then
// neighbour id, then relationship id. It stops at fn's first error and
// returns it; a neighbour without a user key fails with [ErrUnkeyedNode].
func (s *Source) OutRels(ctx context.Context, node uint64, fn func(r *Rel) error) error {
	return s.outRels(ctx, node, true, fn)
}

// OutRelTypes is [Source.OutRels] for a pass that does not need the target and the weight: Dst
// and Weight are zero, and a target without a user key is not reported. The target is a node of
// the snapshot, so a scan of all the nodes comes to it.
func (s *Source) OutRelTypes(ctx context.Context, node uint64, fn func(r *Rel) error) error {
	return s.outRels(ctx, node, false, fn)
}

func (s *Source) outRels(ctx context.Context, node uint64, whole bool, fn func(r *Rel) error) (err error) {
	defer func() { err = storeerr.Map(err) }()
	s.trav.Init(ctx, s.snap, node, record.Outgoing, nil)
	r := Rel{s: s}
	for s.trav.Next() {
		if err := s.tick(ctx); err != nil {
			return err
		}
		if whole {
			var keyed bool
			s.lookups.Keys++
			s.lookups.Descents++
			if r.Dst, keyed, err = s.keys.KeyOf(ctx, s.trav.Target()); err != nil {
				return err
			}
			if !keyed {
				return fmt.Errorf("%w: node id %d", ErrUnkeyedNode, s.trav.Target())
			}
		}
		if r.Type, err = s.typeName(ctx, s.trav.Type()); err != nil {
			return err
		}
		if whole {
			if r.Weight, err = s.weightOf(ctx); err != nil {
				return err
			}
		}
		if err := fn(&r); err != nil {
			return err
		}
	}
	return s.trav.Err()
}

// typeName returns the name of the relationship type tok. The relationships of a node
// come by type, so one name is kept.
func (s *Source) typeName(ctx context.Context, tok uint32) (string, error) {
	if s.relTypeOK && s.relTypeTok == tok {
		return s.relType, nil
	}
	name, ok, err := s.tokens.Resolve(ctx, record.TokenRelType, tok)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("graph/io: relationship-type token %d has no name", tok)
	}
	s.relTypeTok, s.relType, s.relTypeOK = tok, name, true
	return name, nil
}

// readProps appends the properties under the property cursor to dst[:0], by name.
func (s *Source) readProps(ctx context.Context, dst []Prop) ([]Prop, error) {
	dst = dst[:0]
	pc := s.prop
	for pc.Next() {
		name, ok, err := s.tokens.Resolve(ctx, record.TokenPropKey, pc.Key())
		if err != nil {
			return dst, err
		}
		if !ok {
			return dst, fmt.Errorf("graph/io: property-key token %d has no name", pc.Key())
		}
		v, err := pc.Value()
		if err != nil {
			return dst, err
		}
		dst = append(dst, Prop{Key: name, Value: v})
	}
	if err := pc.Err(); err != nil {
		return dst, err
	}
	slices.SortFunc(dst, func(a, b Prop) int { return cmp.Compare(a.Key, b.Key) })
	return dst, nil
}

// weightOf decodes the weight of the traversal cursor's relationship with the
// store's weight codec: 0 in a weightless store, else the D18 copy in the
// adjacency entry when a fixed encoding keeps one (Width ≤ 8, checked by
// Open), else the weight bytes of the relationship record.
func (s *Source) weightOf(ctx context.Context) (int64, error) {
	s.lookups.Weights++
	if s.codec == nil {
		return 0, nil
	}
	if word, ok := s.trav.Weight(); ok {
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], word)
		w, _, err := s.codec.Decode(b[:s.weight.Width])
		return w, err
	}
	if s.rel == nil {
		s.rel = s.k.RelCursor()
	}
	found, err := s.rel.Single(ctx, s.snap, s.trav.RelID())
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, fmt.Errorf("%w: relationship %d of an adjacency entry", paged.ErrRelNotFound, s.trav.RelID())
	}
	w, _, err := s.codec.Decode(s.rel.Weight())
	return w, err
}

// NodeScan iterates the nodes of a [Source] in ascending node-id order. It is
// owned by the Source's goroutine and is not safe for concurrent use.
type NodeScan struct {
	s    *Source
	cur  *kernel.NodeCursor
	keys readseam.KeyScan
	key  string
	err  error
	// testOnly leaves the keys unread ([Source.NodesWithoutKeys]).
	testOnly bool
}

// Next advances to the next node and reports whether there is one. It returns
// false at the end and on an error (see [NodeScan.Err]); a node without a user
// key fails with [ErrUnkeyedNode].
func (n *NodeScan) Next(ctx context.Context) bool {
	if n.err != nil {
		return false
	}
	if !n.cur.Next() {
		n.err = n.cur.Err()
		return false
	}
	if err := n.s.tick(ctx); err != nil {
		n.err = err
		return false
	}
	var keyed bool
	var err error
	if n.testOnly {
		n.s.lookups.KeyTests++
		keyed, err = n.keys.Has(n.cur.ID())
	} else {
		n.s.lookups.Keys++
		n.key, keyed, err = n.keys.KeyOf(n.cur.ID())
	}
	if err != nil {
		n.err = err
		return false
	}
	if !keyed {
		n.err = fmt.Errorf("%w: node id %d", ErrUnkeyedNode, n.cur.ID())
		return false
	}
	return true
}

// Err returns the error that ended the scan, or nil.
func (n *NodeScan) Err() error { return storeerr.Map(n.err) }

// ID returns the current node's id.
func (n *NodeScan) ID() uint64 { return n.cur.ID() }

// Key returns the current node's user key, empty in a scan without keys.
func (n *NodeScan) Key() string { return n.key }

// Close returns the scan's cursor to its pool. It is idempotent.
func (n *NodeScan) Close() {
	if n.cur != nil {
		n.cur.Close()
		n.cur = nil
		n.s.lookups.Descents += n.keys.Close()
	}
}

// Labels appends the current node's label names to dst[:0] in ascending
// byte order and returns the slice.
func (n *NodeScan) Labels(ctx context.Context, dst []string) (_ []string, err error) {
	defer func() { err = storeerr.Map(err) }()
	dst = dst[:0]
	ids, err := n.cur.Labels(n.s.labelIDs[:0])
	n.s.labelIDs = ids
	if err != nil {
		return dst, err
	}
	for _, id := range ids {
		name, ok, err := n.s.tokens.Resolve(ctx, record.TokenLabel, id)
		if err != nil {
			return dst, err
		}
		if !ok {
			return dst, fmt.Errorf("graph/io: label token %d has no name", id)
		}
		dst = append(dst, name)
	}
	slices.Sort(dst)
	return dst, nil
}

// Props appends the current node's properties to dst[:0] in ascending byte
// order of their key names and returns the slice.
func (n *NodeScan) Props(ctx context.Context, dst []Prop) (_ []Prop, err error) {
	defer func() { err = storeerr.Map(err) }()
	if err := n.cur.Properties(n.s.prop); err != nil {
		return dst[:0], err
	}
	return n.s.readProps(ctx, dst)
}
