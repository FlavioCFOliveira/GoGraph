package bulk

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"log/slog"
	"math"
	"path/filepath"
	"slices"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/claimdir"
	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Paged bulk builder (sprint 382 task 3462, catalogue need N79;
// docs/storage-format-v1.md; decisions D5b, D6b, D12a, D11a/D14a, D16a).
//
// [Build] writes a new paged store directly, without transactions: the
// alternative to committing every record through the transactional stack when
// a whole graph is loaded at once (cmd/gograph-import, the store migration of
// internal/migrate). It lives beside the csrfile loader of this package
// ([Loader]), which it neither calls nor changes (D16a).
//
// # Responsibility and boundaries
//
// Build owns the build order, the external sorts, the memory budget of the
// build and its atomic publication. It does not own any byte layout: every
// record, page, key and value is encoded by store/record, store/index,
// store/btree and graph/index/count, the encoders the transactional path uses,
// so a bulk-built store is byte-for-byte the store the engine writes. It does
// not open the result: the paged store open (task 3448) does.
//
// # Steps
//
//  1. Nodes: ids assigned (the nodes of a frequent first label together,
//     build_place.go) or preserved; labels, property keys and relationship
//     types interned; property blocks encoded (big values, long blocks and
//     long label lists in overflow chains, a page of packed chains for each
//     group of nodes); user keys, property-index entries, constraint checks
//     and node counts fed to the sorts; the node bodies spooled, one stream
//     for each group.
//  2. Relationships: endpoints translated from stream positions to ids; records written in id order through the page cache's
//     BulkWrite ring; one adjacency entry per endpoint (one per self-loop)
//     fed to the adjacency sort, keyed in the shared emission order
//     (owner, type, dir, nbr, relID) of §8.5 and §12.10.
//  3. Adjacency: node records and bodies written in id order, so the bodies
//     follow the grouping, and label-index words, each node with its inline
//     groups; a (node, type) group above T(t) (D12a), and the largest groups
//     of a body over the page-fit guard (§8.6), become the node's dense
//     sub-tree, bulk loaded bottom-up; degree-sum and dense-degree counts.
//  4. Indexes and counts: token, schema, user-key, token-index, count,
//     free-id and property-index trees bulk loaded bottom-up
//     ([btree.Tree.BulkLoad]); UNIQUE, NOT NULL and PROPERTY TYPE constraints
//     validated (a violation aborts the build); statistics generation 1 by
//     generation swap ([record.StatsStore.Replace]); meta high-waters.
//  5. Durability and publication: a checkpoint (every dirty page written,
//     the six data files fsynced, a CHECKPOINT record with redo LSN P0 made
//     durable and marked) leaves an empty redo tail; the WAL, built in a
//     staging directory, is moved into place, the control file last.
//
// A crashpoint follows each step ([CrashpointNodes] … [CrashpointPublished]).
//
// # Atomicity
//
// The store is published by the creation commit point of §3.2: the rename of
// wal.control into the store directory. Until it is durable the directory
// holds data files without a control file — an uncommitted creation that the
// open gate (§3.3) refuses — so a crash at any step leaves an unopenable
// directory, never a half-built store. The staging directory tells the gate that
// a creation has not committed, so it is durable before the first data file is
// named and is the last thing removed. A failed build removes everything it
// created.
//
// # Resources
//
// Memory is bounded by [BuildOptions.MemoryBytes]: the page cache (fixed at
// the start) plus the sort buffers, the token dictionary, the grouping of the
// nodes and the count aggregation, all charged to one memtrack.Budget. A build that cannot fit
// fails with an error wrapping [ErrBuildBudget] (D11a/D14a): the page cache's
// bookkeeping and the fixed reservations of the sorts, the count aggregation
// and the node adjacency buffer are checked together before step 1 reads any
// input; only the token dictionary and the page table, which grow with the
// input, can exhaust the budget later. The grouping takes at most a quarter of
// what the fixed reservations leave, about 1.3 bytes for each node; the nodes
// for which it does not suffice keep the order of the stream. Scratch files
// (sort runs, the node spool) live under the target directory and are removed
// on success and on failure. ctx is honoured between records, rounds and
// steps.
//
// # Filesystem
//
// Every file and directory operation goes through [BuildOptions.FS] and
// [BuildOptions.WALFS] (the operating system when nil); see build_fs.go.
//
// # Concurrency
//
// Build runs on the caller's goroutine. The page cache's evictor and
// write-back goroutines and the page reclaimer's goroutine are owned by the
// build and stopped before it returns. Build must not run concurrently with
// any other use of the target directory.

// Crashpoints of the build steps (internal/crashpoint), for the crash-injection
// battery: each fires after its step completed.
const (
	// CrashpointNodes follows step 1 (nodes spooled, chains written).
	CrashpointNodes = "bulk.build.nodes"
	// CrashpointRelationships follows step 2 (relationship records written).
	CrashpointRelationships = "bulk.build.relationships"
	// CrashpointAdjacency follows step 3 (node records and dense sub-trees).
	CrashpointAdjacency = "bulk.build.adjacency"
	// CrashpointIndexes follows step 4 (trees, counts, statistics).
	CrashpointIndexes = "bulk.build.indexes"
	// CrashpointPublished follows step 5 (checkpoint and commit rename).
	CrashpointPublished = "bulk.build.published"
)

// Defaults of [BuildOptions].
const (
	// DefaultBuildMemoryBytes is the memory budget of a build when
	// BuildOptions.MemoryBytes is 0.
	DefaultBuildMemoryBytes int64 = 512 << 20
	// MinBuildPageCacheBytes is the smallest page cache a build accepts.
	MinBuildPageCacheBytes int64 = 8 << 20
	// DefaultStatsSampleNodes is the number of nodes the statistics sample
	// draws when BuildOptions.StatsSampleNodes is 0: 1 024 node pages' worth,
	// the default of the paged statistics refresh (cypher).
	DefaultStatsSampleNodes = 1024 * record.NodeSlotsPerPage
	// maxSortChunkBytes caps one sorter's buffer so record offsets fit u32.
	maxSortChunkBytes = 1 << 31
)

// Errors of the bulk builder.
var (
	// ErrTargetNotEmpty reports a target that exists and is not an empty
	// directory, or a symbolic link to one. Nothing was written.
	ErrTargetNotEmpty = errors.New("bulk: build target is not an empty directory")
	// ErrDataBeside is store.ErrDataBeside: the target holds no store, but the data of one
	// stands beside it, left by a migration or a restore that was interrupted. Nothing was written.
	ErrDataBeside = claimdir.ErrDataBeside
	// ErrBuildBudget reports a memory budget too small for the build: the
	// page cache, a sort buffer, the token dictionary or a single record does
	// not fit (D11a/D14a). It wraps memtrack.ErrPoolExhausted.
	ErrBuildBudget = fmt.Errorf("bulk: build memory budget exhausted: %w", memtrack.ErrPoolExhausted)
	// ErrInvalidInput reports input the format refuses: unordered or
	// out-of-range preserved ids, a relationship whose endpoint is not a
	// node, a duplicate property key, an invalid token, value or weight, or
	// an invalid index or constraint definition.
	ErrInvalidInput = errors.New("bulk: invalid build input")
	// ErrUnnamedCodec reports a build without the name of a codec: a store that the
	// codec, which has a name, could not open afterwards. Pass the names in
	// BuildOptions.Codecs, or set BuildOptions.UnnamedCodecs. It is reported before
	// anything is read or written.
	ErrUnnamedCodec = errors.New("bulk: codec without a name")
	// ErrDuplicateKey reports two nodes with the same user key. It wraps
	// ErrInvalidInput.
	ErrDuplicateKey = fmt.Errorf("%w: duplicate user key", ErrInvalidInput)
)

// Property is one property of a bulk-loaded node or relationship.
//
// A Property is a plain value; it is safe for concurrent reads under the
// lpg.PropertyValue rules.
type Property struct {
	// Value is the property value; it must be a valid, non-null value. A
	// Date, LocalDateTime or DateTime, also inside a list, must lie in the
	// openCypher year range -999999999..+999999999 ([lpg.Temporal.YearInRange]):
	// Build refuses one outside it with an error wrapping both ErrInvalidInput
	// and lpg.ErrInvalidTemporal, as the transactional write boundary does,
	// except when it copies an existing store for a migration (rmp #3767).
	Value lpg.PropertyValue
	// Key is the property key name.
	Key string
}

// Node is one node of the build input. Build reads it during the yield that
// delivers it and keeps nothing; the producer may reuse it afterwards.
//
// A Node is a plain value; it is not safe for concurrent mutation.
type Node struct {
	// Key is the node's encoded user key (the store codec's bytes, 1 to
	// record.MaxUserKeyBytes); nil when the node has none.
	Key []byte
	// Labels are the label names (duplicates are ignored). The first one
	// decides which nodes Build stores together.
	Labels []string
	// Props are the properties; keys must be distinct.
	Props []Property
	// ID is the node id when BuildOptions.PreserveIDs is set: strictly
	// ascending across the stream, from pagefile.FirstID (id 0 is reserved,
	// format §5.4) to record.MaxNodeID. Ignored otherwise: Build then chooses
	// the ids, neighbouring ones for the nodes of a frequent first label. Look a
	// node up by its key to learn its id.
	ID uint64
}

// Rel is one relationship of the build input. Build reads it during the yield
// that delivers it and keeps nothing.
//
// A Rel is a plain value; it is not safe for concurrent mutation.
type Rel struct {
	// Type is the relationship type name.
	Type string
	// Weight is the encoded weight of the store's weight encoding
	// (BuildOptions.Weight): empty for none, exactly the width for fixed,
	// the codec's bytes for codec.
	Weight []byte
	// Props are the properties; keys must be distinct.
	Props []Property
	// ID is the relationship id when BuildOptions.PreserveIDs is set:
	// strictly ascending, from pagefile.FirstID (id 0 is reserved) to
	// record.MaxRelID. Ignored otherwise (ids are assigned 1, 2, 3, … in
	// stream order).
	ID uint64
	// Src and Dst name the endpoints: the position of the node in the node
	// stream, from 1, or its preserved id when BuildOptions.PreserveIDs is set;
	// equal for a self-loop. 0 names no node and is refused.
	Src, Dst uint64
}

// IndexKind is the kind of an index definition, numbered as cypher.IndexKind
// (§12.3 subKind). It is a plain value and safe for concurrent use.
type IndexKind uint8

// Index kinds.
const (
	// IndexHash is a node hash index.
	IndexHash IndexKind = 1
	// IndexRange is a node range (btree) index.
	IndexRange IndexKind = 2
	// IndexRelHash is a relationship hash index.
	IndexRelHash IndexKind = 3
	// IndexRelRange is a relationship range index.
	IndexRelRange IndexKind = 4
	// IndexRelLookup is the relationship-type lookup index (served by the
	// RELTYPE_INDEX tree; no backing tree, no token, no property key).
	IndexRelLookup IndexKind = 5
	// IndexBSI is a node integer-aggregate (BSI) index.
	IndexBSI IndexKind = 6
)

// entity returns the entity kind of k and false for an unknown kind.
func (k IndexKind) entity() (index.Entity, bool) {
	switch k {
	case IndexHash, IndexRange, IndexBSI:
		return index.EntityNode, true
	case IndexRelHash, IndexRelRange, IndexRelLookup:
		return index.EntityRel, true
	}
	return 0, false
}

// IndexDef is one index the build creates and populates.
//
// An IndexDef is a plain value and safe for concurrent use.
type IndexDef struct {
	// Name is the index name; names are unique across indexes and
	// constraints.
	Name string
	// Token is the label (node kinds) or relationship type (relationship
	// kinds); empty for IndexRelLookup.
	Token string
	// PropKey is the indexed property key; empty for IndexRelLookup.
	PropKey string
	// Kind is the index kind.
	Kind IndexKind
}

// ConstraintDef is one constraint the build creates and validates. A UNIQUE
// constraint gets its own backing property index.
//
// A ConstraintDef is a plain value and safe for concurrent use.
type ConstraintDef struct {
	// Name is the constraint name.
	Name string
	// Token is the label or relationship type.
	Token string
	// PropKey is the constrained property key.
	PropKey string
	// TypeText is the declared type of a PROPERTY TYPE constraint (the type
	// language of internal/proptype); empty otherwise.
	TypeText string
	// Entity is the entity kind.
	Entity index.Entity
	// Kind is the constraint kind.
	Kind index.ConstraintKind
}

// Input is the content of a build. Nodes and Rels are streams read once, in
// that order; Rels may be nil for a store without relationships.
//
// An Input is a plain value; Build does not retain it. Its Nodes and Rels
// streams are consumed by one build and are not safe for concurrent use.
type Input struct {
	// Nodes yields the nodes (required).
	Nodes iter.Seq2[*Node, error]
	// Rels yields the relationships.
	Rels iter.Seq2[*Rel, error]
	// Indexes are the indexes to create and populate.
	Indexes []IndexDef
	// Constraints are the constraints to create and validate.
	Constraints []ConstraintDef
}

// StatsBuilder builds the planner statistics of a bulk-built store from a
// sample of its nodes; Build persists what it yields as statistics generation
// 1 ([record.StatsStore.Replace]). The value-equivalence rules of the
// statistics (hashing, MCV, histogram domains) belong to the query layer that
// implements it.
//
// Build calls Observe and Bundles from its own goroutine, sequentially; an
// implementation need not be safe for concurrent use.
type StatsBuilder interface {
	// Observe folds one sampled node: its label ids and its inline property
	// values (out-of-line values are not read). The slices are valid only
	// during the call.
	Observe(labels []uint32, props []record.Prop) error
	// Bundles returns the bundles of the sample, given the exact node count
	// of every label and whether the sample is a strict subset of the nodes
	// (counts are then estimates scaled to the label counts).
	Bundles(labelCounts map[uint32]int64, sampled bool) iter.Seq2[record.StatsBundle, error]
}

// BuildOptions configures [Build].
//
// A BuildOptions is a plain value; Build does not retain it. It is safe for
// concurrent reads when no goroutine modifies it.
type BuildOptions struct {
	// Logger receives one line per completed step; nil discards.
	Logger *slog.Logger
	// Statistics builds the statistics bundles; nil persists an empty
	// generation 1 (the planner then reads exact counts until a refresh).
	Statistics StatsBuilder
	// Weight is the store's weight encoding (§9.2), fixed at creation.
	Weight pagefile.WeightEncoding
	// Codecs are the names of the codecs that encoded the node keys and the weights of
	// the input (codec.Name), fixed at creation: the store opens only with codecs of
	// these names, and the built-in codecs have one. Build fails with ErrUnnamedCodec
	// when Key is empty, or Weight in a store with weights, unless UnnamedCodecs is set.
	Codecs pagefile.CodecNames
	// UnnamedCodecs states that a codec whose name is empty in Codecs has none. The
	// store then opens only with a codec without a name, which nothing can tell from
	// another one: the wrong codec reads the keys as other values, without an error.
	UnnamedCodecs bool
	// MemoryBytes bounds the build's memory: page cache, sort buffers and
	// dictionaries; 0 selects DefaultBuildMemoryBytes.
	MemoryBytes int64
	// PageCacheBytes is the page cache inside MemoryBytes, a multiple of
	// pagefile.PageSize of at least MinBuildPageCacheBytes; 0 selects half
	// of MemoryBytes.
	PageCacheBytes int64
	// WALBufferBytes is the buffer of the build's WAL, outside MemoryBytes, in
	// [wal.MinBufferBytes, wal.MaxBufferBytes]; 0 selects wal.DefaultBufferBytes.
	WALBufferBytes int64
	// StatsSampleNodes is the size of the statistics sample; 0 selects
	// DefaultStatsSampleNodes.
	StatsSampleNodes int
	// PreserveIDs keeps Node.ID and Rel.ID (D5b, D6b) instead of assigning ids,
	// and with them the order of the nodes on the pages. A gap in the ids costs disk space: one page of 16 KiB
	// for every 127 node ids or 255 relationship ids, used or not.
	PreserveIDs bool
	// FS is the filesystem of the target directory, the data files and the
	// build's staging and scratch files; nil selects the operating system
	// (pagefile.NewOSFS). A non-nil FS must implement pagefile.DirFS:
	// Build refuses one that does not, with ErrInvalidInput, before any
	// operation reaches it.
	FS pagefile.FS
	// WALFS is the filesystem of the build's WAL (control file and segments)
	// and of its publication renames and directory fsync; nil selects the
	// operating system, with the WAL's OS lock. A WAL opened through a WALFS
	// takes no lock (wal.OpenFSWithOptions): the caller guarantees a single
	// build per directory.
	WALFS paged.WALFS
}

// BuildStats describes a completed build. It is a plain value, safe for
// concurrent reads when no goroutine modifies it.
type BuildStats struct {
	// Nodes and Rels are the records written.
	Nodes, Rels uint64
	// NodeHighWater and RelHighWater are the id high-waters (§5.2). NodeHighWater
	// can exceed Nodes+1: the ids between are free.
	NodeHighWater, RelHighWater uint64
	// DenseNodes is the number of nodes with a dense sub-tree.
	DenseNodes uint64
	// Labels, RelTypes and PropKeys are the tokens created.
	Labels, RelTypes, PropKeys int
	// TreeEntries is the number of entries bulk loaded into index.bin trees.
	TreeEntries uint64
	// Duration is the wall time of the build.
	Duration time.Duration
}

// Build creates a paged store in dir from in. dir must be absent (it is
// created, mode 0700, its parent must exist), an empty directory, or a
// symbolic link to one. The root of a file system that holds lost+found is
// not empty. On
// success dir holds a committed paged store with an empty redo tail; on error
// nothing Build created remains, unless the clean-up fails too: the error then
// says so, and an open refuses dir as an uncommitted creation. See the file
// comment for the steps, atomicity and resource rules.
//
// Build holds the lock of the store directory while it runs: a build into a
// directory where another build runs, or whose store is open, fails with
// wal.ErrWALLocked and changes nothing.
//
// Errors: wal.ErrWALLocked, ErrTargetNotEmpty, ErrDataBeside, ErrUnnamedCodec, ErrInvalidInput (and ErrDuplicateKey), a
// *ConstraintViolationError, ErrBuildBudget, the input streams' errors, ctx's
// error, and the data-file, page-cache, B+tree and WAL errors of the store
// packages.
func Build(ctx context.Context, dir string, in *Input, opts BuildOptions) (*BuildStats, error) { //nolint:gocritic // hugeParam: published signature, called once per build
	start := time.Now()
	if in == nil || in.Nodes == nil {
		return nil, fmt.Errorf("%w: no node stream", ErrInvalidInput)
	}
	cfg, err := resolveOptions(&opts)
	if err != nil {
		return nil, err
	}
	tgt, err := cfg.fs.prepareTarget(dir)
	if err != nil {
		return nil, err
	}
	defer tgt.lock.Unlock()
	b := &builder{dir: tgt.dir, in: in, cfg: cfg, fs: cfg.fs, log: cfg.logger}
	stats, err := b.run(ctx)
	if err != nil {
		if cerr := b.discard(&tgt); cerr != nil {
			err = errors.Join(err, cerr)
		}
		return nil, err
	}
	stats.Duration = time.Since(start)
	return stats, nil
}

// buildConfig is the resolved configuration of a build.
type buildConfig struct {
	fs          *buildFS
	logger      *slog.Logger
	statistics  StatsBuilder
	weight      pagefile.WeightEncoding
	codecs      pagefile.CodecNames
	memory      int64
	cache       int64
	walBuffer   int64
	sortChunk   int
	aggEntries  int
	adjEntries  int
	sample      int
	preserveIDs bool
}

// resolveOptions validates opts and applies the defaults.
func resolveOptions(opts *BuildOptions) (*buildConfig, error) {
	c := &buildConfig{
		logger: opts.Logger, statistics: opts.Statistics, weight: opts.Weight, codecs: opts.Codecs,
		memory: opts.MemoryBytes, cache: opts.PageCacheBytes, sample: opts.StatsSampleNodes,
		preserveIDs: opts.PreserveIDs, walBuffer: opts.WALBufferBytes,
	}
	if c.logger == nil {
		c.logger = slog.New(slog.DiscardHandler)
	}
	fsys, err := newBuildFS(opts)
	if err != nil {
		return nil, err
	}
	c.fs = fsys
	if !c.weight.Valid() {
		return nil, fmt.Errorf("%w: invalid weight encoding", ErrInvalidInput)
	}
	if err := c.codecs.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	if !opts.UnnamedCodecs {
		switch {
		case c.codecs.Key == "":
			return nil, fmt.Errorf("%w: BuildOptions.Codecs.Key is empty (codec.Name gives it)", ErrUnnamedCodec)
		case c.codecs.Weight == "" && c.weight.Kind != pagefile.WeightNone:
			return nil, fmt.Errorf("%w: BuildOptions.Codecs.Weight is empty, and the store has weights (codec.Name gives it)", ErrUnnamedCodec)
		}
	}
	if c.memory == 0 {
		c.memory = DefaultBuildMemoryBytes
	}
	if c.cache == 0 {
		c.cache = c.memory / 2 / pagefile.PageSize * pagefile.PageSize
	}
	switch {
	case c.memory < 0 || c.cache < 0 || c.sample < 0:
		return nil, fmt.Errorf("%w: negative memory or sample size", ErrInvalidInput)
	case c.cache%pagefile.PageSize != 0:
		return nil, fmt.Errorf("%w: page cache of %d bytes is not a multiple of the page size", ErrInvalidInput, c.cache)
	case c.cache < MinBuildPageCacheBytes:
		return nil, fmt.Errorf("%w: page cache of %d bytes is below %d", ErrBuildBudget, c.cache, MinBuildPageCacheBytes)
	case c.cache >= c.memory:
		return nil, fmt.Errorf("%w: page cache of %d bytes leaves nothing of %d for the sorts", ErrBuildBudget, c.cache, c.memory)
	}
	if c.sample == 0 {
		c.sample = DefaultStatsSampleNodes
	}
	// Two sorts hold their buffers at once (adjacency, index streams). Of the shared memory without the frame table, whose size is
	// known, a quarter stays for the dictionaries, the count aggregation and the rest
	// of the page-cache metadata.
	frames := uint32(min(c.cache/pagefile.PageSize, math.MaxUint32))
	chunk := (c.memory - c.cache - pagecache.FrameTableBytes(frames)) * 3 / 4 / 2
	if chunk < minFanIn*readerBufBytes {
		return nil, fmt.Errorf("%w: %d bytes outside the page cache leave sort buffers of %d bytes", ErrBuildBudget, c.memory-c.cache, chunk)
	}
	c.sortChunk = int(min(chunk, maxSortChunkBytes))
	// The count aggregation takes 1/16 and one node's adjacency buffer 1/64
	// of the shared memory, within fixed bounds; the rest of the last
	// quarter holds the token dictionary and the page-cache metadata.
	shared := c.memory - c.cache
	c.aggEntries = int(min(max(shared/16/aggEntryCharge, 1024), 1<<16))
	c.adjEntries = int(min(max(shared/64/adjEntryCharge, 1024), 1<<16))
	return c, nil
}

// StagingDirName is the directory inside a build target that holds the
// build's WAL until the commit rename and its scratch files. A target that
// holds it without a WAL control file is a creation that never committed: the
// store open refuses it (store.ErrUncommittedStore, sprint decision D572).
const StagingDirName = pagefile.StagingDir

// Names inside the target directory.
const (
	// stagingDirName is [StagingDirName].
	stagingDirName = StagingDirName
	// scratchDirName is the scratch directory inside the staging directory.
	scratchDirName = "scratch"
	// walBaseName is the WAL base path name (wal.control, wal.d, wal.lock).
	walBaseName = "wal"
)

// run executes the five steps and publishes the store.
func (b *builder) run(ctx context.Context) (*BuildStats, error) {
	if err := b.open(ctx); err != nil {
		return nil, errors.Join(err, b.closeAll(ctx))
	}
	stepErr := b.steps(ctx)
	if stepErr != nil {
		return nil, errors.Join(stepErr, b.closeAll(ctx))
	}
	// Step 5: checkpoint, close, publish.
	if err := b.env.checkpoint(ctx); err != nil {
		return nil, errors.Join(err, b.closeAll(ctx))
	}
	if err := b.closeAll(ctx); err != nil {
		return nil, err
	}
	if err := b.publish(); err != nil {
		return nil, err
	}
	crashpoint.Breakpoint(CrashpointPublished)
	b.log.InfoContext(ctx, "bulk build published", slog.String("dir", b.dir),
		slog.Uint64("nodes", b.stats.Nodes), slog.Uint64("relationships", b.stats.Rels))
	return &b.stats, nil
}

// steps runs steps 1 to 4.
func (b *builder) steps(ctx context.Context) error {
	if err := b.prepareSchema(); err != nil {
		return err
	}
	if err := b.buildNodes(ctx); err != nil {
		return err
	}
	crashpoint.Breakpoint(CrashpointNodes)
	b.log.InfoContext(ctx, "bulk build: nodes", slog.Uint64("nodes", b.stats.Nodes))
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.buildRels(ctx); err != nil {
		return err
	}
	crashpoint.Breakpoint(CrashpointRelationships)
	b.log.InfoContext(ctx, "bulk build: relationships", slog.Uint64("relationships", b.stats.Rels))
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.buildAdjacency(ctx); err != nil {
		return err
	}
	crashpoint.Breakpoint(CrashpointAdjacency)
	b.log.InfoContext(ctx, "bulk build: adjacency", slog.Uint64("dense_nodes", b.stats.DenseNodes))
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.buildIndexes(ctx); err != nil {
		return err
	}
	crashpoint.Breakpoint(CrashpointIndexes)
	b.log.InfoContext(ctx, "bulk build: indexes", slog.Uint64("tree_entries", b.stats.TreeEntries))
	return ctx.Err()
}

// publish moves the WAL out of the staging directory into the store, the
// control file last (§3.2 step 3: its durable rename is the commit point),
// then removes the staging directory.
func (b *builder) publish() error {
	walPath := filepath.Join(b.staging, walBaseName)
	finalWAL := filepath.Join(b.dir, walBaseName)
	if err := b.fs.renameWAL(wal.SegmentDir(walPath), wal.SegmentDir(finalWAL)); err != nil {
		return fmt.Errorf("bulk: publish WAL segments: %w", err)
	}
	if err := b.fs.syncWALDir(b.dir); err != nil {
		return fmt.Errorf("bulk: publish: sync store directory: %w", err)
	}
	b.published = true // also when the rename fails: it may have been made all the same
	if err := b.fs.renameWAL(wal.ControlPath(walPath), wal.ControlPath(finalWAL)); err != nil {
		return fmt.Errorf("bulk: publish WAL control file: %w", err)
	}
	if err := b.fs.syncWALDir(b.dir); err != nil {
		return fmt.Errorf("bulk: publish: sync store directory: %w", err)
	}
	// Committed. The staging directory holds only the lock file and empty
	// scratch space now. When it stays, the next open removes it.
	if err := b.fs.dirs.RemoveAll(b.staging); err != nil {
		b.log.Warn("bulk build: staging directory not removed", slog.String("dir", b.staging), slog.Any("error", err))
	}
	return nil
}

// discardLost ends [builder.discard] when the name of the directory may be lost: the name must
// be made anew before a store is acknowledged under it. A directory that the build has made
// goes away with its mark, and the next creation makes another. Any other one is not the
// build's to remove, so its mark stays, and the opens refuse it as an uncommitted creation.
func (b *builder) discardLost(tgt *target, errs []error) error {
	names, err := b.fs.dirs.ReadDir(b.dir)
	others := slices.ContainsFunc(names, func(n string) bool {
		return n != stagingDirName && n != filepath.Base(wal.LockPath(walBaseName))
	})
	if err == nil && tgt.created && len(errs) == 0 && !others {
		err = claimdir.RemoveAside(b.fs.data, b.fs.dirs, b.dir)
	}
	return errors.Join(append(errs, err)...)
}

// discard removes everything the failed build created in b.dir, and b.dir
// itself when the build created it and nobody else has put anything there. When something
// cannot be removed, the staging directory stays too, and the store opens refuse the
// directory as an uncommitted creation. When the control file cannot be taken back, or that not be
// made durable, all files stay: the store is whole. The build
// still holds the lock, and the directory was empty when it took it.
func (b *builder) discard(tgt *target) error {
	walPath := filepath.Join(b.dir, walBaseName)
	var errs []error
	keep := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	// A crash may cut this short, and an open must then still see a creation that never
	// committed (§3.3). So the staging directory, which says so, goes last, when the rest is
	// durably gone; and a control file that was already moved out goes back into it first
	// (rmp #4044).
	if b.published {
		err := b.fs.renameWAL(wal.ControlPath(walPath), wal.ControlPath(filepath.Join(b.staging, walBaseName)))
		if err != nil {
			err = b.fs.dirs.RemoveAll(wal.ControlPath(walPath)) // the build has failed: the store must not open
		}
		if err == nil {
			err = b.fs.syncWALDir(b.dir)
		}
		// While the control file is there, or a power failure could bring it back, nothing else
		// goes, or an open would report a damaged store (rmp #4150).
		if err != nil {
			return fmt.Errorf("bulk: remove the failed build: its files stay in %s: %w", b.dir, err)
		}
	}
	for _, path := range []string{wal.SegmentDir(walPath), filepath.Join(b.dir, pagefile.PagesDir), filepath.Join(b.dir, pagefile.PagesTmpDir)} {
		keep(b.fs.dirs.RemoveAll(path))
	}
	keep(b.fs.data.SyncDir(b.dir))
	if b.nameLost {
		return b.discardLost(tgt, errs)
	}
	if len(errs) == 0 {
		keep(b.fs.dirs.RemoveAll(b.staging))
	}
	if tgt.madeLock {
		if err := b.fs.data.Remove(wal.LockPath(walPath)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if tgt.created && len(errs) == 0 {
		if names, err := b.fs.dirs.ReadDir(b.dir); err != nil || len(names) != 0 {
			return err
		}
		return b.fs.data.Remove(b.dir)
	}
	return errors.Join(errs...)
}
