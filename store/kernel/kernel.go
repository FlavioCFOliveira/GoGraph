package kernel

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/readahead"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Errors of the kernel API.
var (
	// ErrInvalidConfig reports a missing or inconsistent [Config] field.
	ErrInvalidConfig = errors.New("kernel: invalid configuration")
	// ErrInvalidArgument reports a cursor argument outside its domain: an
	// unknown traversal direction or a nil index.
	ErrInvalidArgument = errors.New("kernel: invalid argument")
	// errCursorClosed is the error of a closed cursor.
	errCursorClosed = fmt.Errorf("%w: cursor is closed", ErrInvalidArgument)
)

// maxRetainedBytes bounds the scratch memory a pooled cursor keeps: a buffer
// grown past it by one large value or label list is dropped when the cursor
// returns to its pool.
const maxRetainedBytes = 64 << 10

// typeScratch is the initial capacity of a traversal cursor's type and group
// scratch slices: enough for the common case without growing.
const typeScratch = 16

// Config configures [New]. Every field is required except the scan-ring
// trio (Pager, Evictor, Prefetcher) and FreeIDs.
//
// A Config is a plain value; New reads it once and keeps the pointers it
// holds, not the Config.
type Config struct {
	// Vis resolves record versions; it must be built over Nodes, Rels,
	// Dense and Chains.
	Vis *record.Visibility
	// Nodes is the node store.
	Nodes *record.NodeStore
	// Rels is the relationship store.
	Rels *record.RelStore
	// Dense is the dense adjacency store.
	Dense *record.DenseStore
	// Chains reads chained label lists, property blocks and out-of-line
	// values.
	Chains *record.ChainStore
	// NodeIDs is the node id allocator; its high-water bounds node scans.
	NodeIDs *pagefile.IDAllocator
	// RelIDs is the relationship id allocator; its high-water bounds
	// relationship scans.
	RelIDs *pagefile.IDAllocator
	// FreeIDs, optional, lets scans pass over the record pages whose ids are all
	// free; nil scans read every page below the high-water.
	FreeIDs *record.FreeIDs
	// Indexes is the token index and the property-index registry.
	Indexes *index.Indexes
	// Counts is the durable count store.
	Counts *count.Counts

	// Pager and Evictor, when both set, give every scan its own
	// pagecache.BulkRead ring; nil scans fault through the shared pool.
	// Pager must be the pager Nodes and Rels were built over: scans read
	// their records through rings over it (record.NodeStore.ReadVia).
	Pager *pagecache.Pager
	// Evictor is Pager's frame source.
	Evictor *pagecache.Evictor
	// Prefetcher, optional, serves the read-ahead hints of the scans and of the expansions
	// above the kernel.
	Prefetcher *pagecache.Prefetcher
}

// Kernel is the read side of one paged store: it opens the cursors of this
// package over the store's record, index and count components.
//
// Kernel is immutable after [New] and safe for concurrent use by any number
// of goroutines; the pools of its cursors' state are sync.Pools. Each cursor it hands out is
// owned by one goroutine until closed. A Kernel must not be copied.
type Kernel struct {
	vis     *record.Visibility
	rels    *record.RelStore
	dense   *record.DenseStore
	chains  *record.ChainStore
	nodeIDs *pagefile.IDAllocator
	relIDs  *pagefile.IDAllocator
	freeIDs *record.FreeIDs // nil: none
	idx     *index.Indexes
	counts  *count.Counts

	pager *pagecache.Pager
	ev    *pagecache.Evictor
	pf    *pagecache.Prefetcher
	ahead *readahead.Source // of nodes whose ids are known; nil without a prefetcher

	entryBytes int
	weightCopy bool

	nodePool sync.Pool // *nodeCursor
	relPool  sync.Pool // *relCursor
	travPool sync.Pool // *relTraversal
	propPool sync.Pool // *propertyCursor
	scanPool sync.Pool // *labelScan
	seekPool sync.Pool // *indexSeek
}

// New returns the kernel over cfg. It fails with an error wrapping
// [ErrInvalidConfig] for a nil cfg, a missing required field, an id allocator
// of the wrong id space, or only one of Pager and Evictor set.
func New(cfg *Config) (*Kernel, error) {
	switch {
	case cfg == nil:
		return nil, fmt.Errorf("%w: nil configuration", ErrInvalidConfig)
	case cfg.Vis == nil || cfg.Nodes == nil || cfg.Rels == nil || cfg.Dense == nil || cfg.Chains == nil:
		return nil, fmt.Errorf("%w: kernel needs the visibility resolver and the node, relationship, dense and chain stores", ErrInvalidConfig)
	case cfg.NodeIDs == nil || cfg.RelIDs == nil:
		return nil, fmt.Errorf("%w: kernel needs the node and relationship id allocators", ErrInvalidConfig)
	case cfg.NodeIDs.Kind() != pagefile.IDNode || cfg.RelIDs.Kind() != pagefile.IDRel:
		return nil, fmt.Errorf("%w: id allocators serve %s and %s, want %s and %s",
			ErrInvalidConfig, cfg.NodeIDs.Kind(), cfg.RelIDs.Kind(), pagefile.IDNode, pagefile.IDRel)
	case cfg.Indexes == nil || cfg.Counts == nil:
		return nil, fmt.Errorf("%w: kernel needs the indexes and the count store", ErrInvalidConfig)
	case (cfg.Pager == nil) != (cfg.Evictor == nil):
		return nil, fmt.Errorf("%w: scan rings need both the pager and its evictor", ErrInvalidConfig)
	case cfg.Prefetcher != nil && cfg.Pager == nil:
		return nil, fmt.Errorf("%w: a prefetcher needs the scan rings' pager", ErrInvalidConfig)
	}
	k := &Kernel{
		vis:        cfg.Vis,
		rels:       cfg.Rels,
		dense:      cfg.Dense,
		chains:     cfg.Chains,
		nodeIDs:    cfg.NodeIDs,
		relIDs:     cfg.RelIDs,
		freeIDs:    cfg.FreeIDs,
		idx:        cfg.Indexes,
		counts:     cfg.Counts,
		pager:      cfg.Pager,
		ev:         cfg.Evictor,
		pf:         cfg.Prefetcher,
		entryBytes: cfg.Nodes.EntryBytes(),
		weightCopy: cfg.Dense.WeightCopy(),
	}
	k.ahead = readahead.NewSource(k.pager, k.ev, k.pf, k.labelCount)
	k.nodePool.New = func() any { return &nodeCursor{k: k} }
	k.relPool.New = func() any { return &relCursor{k: k} }
	k.travPool.New = func() any { return newRelTraversal(k) }
	k.propPool.New = func() any { return &propertyCursor{k: k} }
	k.scanPool.New = func() any { return &labelScan{k: k} }
	k.seekPool.New = func() any { return &indexSeek{k: k} }
	return k, nil
}

// WeightCopy reports whether adjacency entries carry the D18 weight copy, so
// that [RelTraversalCursor.Weight] answers without reading the relationship
// record.
func (k *Kernel) WeightCopy() bool { return k.weightCopy }

// NodeIDHighWater returns the node id allocator's high-water: no node id at or
// above it was ever handed out, so no snapshot sees a node there.
//
// It is an upper bound for scans, never a count. Read after a reader's
// snapshot is established (start timestamp taken, statement cid fixed), it is
// greater than every node id that snapshot can see, so the ids [0, hw) cover
// every node the snapshot holds and disjoint sub-ranges of it can be scanned
// by distinct cursors ([NodeCursor.Scan]). The value is monotone and moves with
// concurrent allocations, so two reads at one snapshot may differ; a caller
// that needs one bound for several passes reads it once.
//
// It is a single atomic load: safe for concurrent use, allocation-free.
func (k *Kernel) NodeIDHighWater() uint64 { return k.nodeIDs.HighWater() }

// RelIDHighWater is [Kernel.NodeIDHighWater] of the relationship ids: the store never held as
// many relationships at one time.
func (k *Kernel) RelIDHighWater() uint64 { return k.relIDs.HighWater() }

// The functions that return a cursor are small enough to be inlined, so that a cursor that
// stays local is not allocated. For that, the functions that take the state from a pool must
// not be inlined into them.

// RelTypeInSlot returns the type that the relationship id has at every snapshot that sees it, or 0 when none
// can ([record.RelStore.TypeInSlot]). It reads no version, so a sampler passes over relationships of other
// types at a small part of the price of [RelCursor.Single].
func (k *Kernel) RelTypeInSlot(ctx context.Context, id uint64) (uint32, error) {
	return k.rels.TypeInSlot(ctx, id)
}

// NodeCursor returns an unpositioned node cursor from the kernel's pool.
// The caller owns it until [NodeCursor.Close].
func (k *Kernel) NodeCursor() *NodeCursor {
	return &NodeCursor{k.nodeCursor()}
}

//go:noinline
func (k *Kernel) nodeCursor() *nodeCursor {
	c, ok := k.nodePool.Get().(*nodeCursor)
	if !ok {
		c = &nodeCursor{k: k}
	}
	return c
}

// RelCursor returns an unpositioned relationship cursor from the kernel's
// pool. The caller owns it until [RelCursor.Close].
func (k *Kernel) RelCursor() *RelCursor {
	return &RelCursor{k.relCursor()}
}

//go:noinline
func (k *Kernel) relCursor() *relCursor {
	c, ok := k.relPool.Get().(*relCursor)
	if !ok {
		c = &relCursor{k: k}
	}
	return c
}

// RelTraversalCursor returns an unpositioned traversal cursor from the
// kernel's pool. The caller owns it until [RelTraversalCursor.Close].
func (k *Kernel) RelTraversalCursor() *RelTraversalCursor {
	return &RelTraversalCursor{k.relTraversal()}
}

//go:noinline
func (k *Kernel) relTraversal() *relTraversal {
	c, ok := k.travPool.Get().(*relTraversal)
	if !ok {
		c = newRelTraversal(k)
	}
	return c
}

// PropertyCursor returns an unpositioned property cursor from the kernel's
// pool. The caller owns it until [PropertyCursor.Close].
func (k *Kernel) PropertyCursor() *PropertyCursor {
	return &PropertyCursor{k.propertyCursor()}
}

//go:noinline
func (k *Kernel) propertyCursor() *propertyCursor {
	c, ok := k.propPool.Get().(*propertyCursor)
	if !ok {
		c = &propertyCursor{k: k}
	}
	return c
}

// LabelScanCursor returns an unpositioned token-index scan cursor from the
// kernel's pool. The caller owns it until [LabelScanCursor.Close].
func (k *Kernel) LabelScanCursor() *LabelScanCursor {
	return &LabelScanCursor{k.labelScan()}
}

//go:noinline
func (k *Kernel) labelScan() *labelScan {
	c, ok := k.scanPool.Get().(*labelScan)
	if !ok {
		c = &labelScan{k: k}
	}
	return c
}

// IndexSeekCursor returns an unpositioned property-index seek cursor from the
// kernel's pool. The caller owns it until [IndexSeekCursor.Close].
func (k *Kernel) IndexSeekCursor() *IndexSeekCursor {
	return &IndexSeekCursor{k.indexSeek()}
}

//go:noinline
func (k *Kernel) indexSeek() *indexSeek {
	c, ok := k.seekPool.Get().(*indexSeek)
	if !ok {
		c = &indexSeek{k: k}
	}
	return c
}

// FindIndex returns the registered property index of entity kind e scoped to
// token (a label for nodes, a relationship type for relationships) on
// property key propKey that a reader at snapshot snap may seek, and true;
// false when none is registered, when the one registered is still populating
// (index.PropIndex.Populating), or when its ONLINE commit is newer than
// snap.StartTS (index.PropIndex.UsableAt). It reads the registry's immutable
// snapshot and allocates nothing.
func (k *Kernel) FindIndex(snap mvcc.Snapshot, e index.Entity, token, propKey uint32) (*index.PropIndex, bool) {
	for _, p := range k.idx.Indexed(e, token) {
		// A populating index (being built, store/index populate.go) may lack
		// entries of versions a snapshot sees; so may an ONLINE index for a
		// snapshot older than its ONLINE commit, because the build's
		// catch-up inserts only the newest committed value of each entity
		// (task 3444, sprint DECISION 554). Neither is sought.
		if p.Def().PropKey == propKey && p.UsableAt(snap.StartTS) {
			return p, true
		}
	}
	return nil, false
}

// trimBuf returns b emptied, or nil when it grew past maxRetainedBytes.
func trimBuf[T any](b []T, elemBytes int) []T {
	if cap(b)*elemBytes > maxRetainedBytes {
		return nil
	}
	return b[:0]
}
