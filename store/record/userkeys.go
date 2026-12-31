package record

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// User-key store (sprint 382 task 3424, catalogue need N41;
// docs/storage-format-v1.md §7.1, §12.1 trees 4 and 5, §12.4, §12.6 D21 form,
// §13.3; decisions D5b, D21, D23 and the user decisions of 2026-12-11). It is
// the paged engine's successor of graph.Mapper for stored graphs: a user key
// of generic type N, encoded with its codec.Codec[N], maps to a dense node id
// from the node id allocator, and the node id maps back to the key. A node need
// not have a stored key; see derivedkeys.go for what names it then.
//
//   - ID_BY_KEY (tree 5): key = 0x00 ‖ the encoded user key when its entry
//     fits (len ≤ [MaxUserKeyShortBytes]), else the D21 form
//     0x80 ‖ enc[0:256] ‖ SHA-256(enc)[0:16] ‖ nodeID u64 BE with entry flag
//     OVERSIZE; the first byte makes the two forms disjoint. Value = record
//     header (§7.1) ‖ nodeID u64. Entries are versioned records (D23): their
//     stamps are resolved by [Visibility], an entry written by an uncommitted
//     creator is unborn to every other transaction (graph/lpg/lpg.go:565-575,
//     rmp #2947), and rollback undoes a version through its UPDATE undo record
//     (target kind user key, before-image nodeID). Every version of one entry
//     maps the same node id.
//   - KEY_BY_ID (tree 4): key = nodeID u64 BE; value = the encoded user key,
//     or a props.bin chain reference (VAL_CHAIN, 16 B) when it exceeds
//     [keyByIDInlineMaxBytes], or — only while purge frees that chain over
//     several records — a purge cursor (VAL_CHAIN, 24 B, userkeypurge.go). It
//     is unversioned: inserted by the creating transaction with an IDXINS undo
//     record (rollback deletes it) and removed by purge of the key's committed
//     delete, before node purge releases the id.
//
// # Versions of one key
//
// A key's ID_BY_KEY entry is created INSERTED by [UserKeyStore.Intern] and
// delete-stamped by [UserKeyStore.Delete] when its node is deleted. While that
// entry exists (its delete not yet purged), Intern by a writer that sees the
// delete revives the key: a new version of the same entry maps it to the same
// node id ([InternRevived]), as graph/lpg revives a removed node under its
// stable id. Once purge has removed the entry, Intern maps the key to a new
// node id.
//
// # Concurrency
//
// Readers ([UserKeyStore.Resolve], [UserKeyStore.KeyOf]) take no lock: they
// read with the B+tree's optimistic lock coupling and resolve stamps through
// the commit-status table. Every write of one key's ID_BY_KEY entry —
// creation, revival, delete, rollback restore and purge — holds that key's
// stripe, one of a bounded set of ctx-aware semaphores selected by a seeded
// hash of the first [userKeyStripeBytes] bytes of the tree key (identical for
// every entry of one key). Under the stripe a key's entries cannot change, so
// an absence read is stable and every head the writer rules on is the head it
// replaces. Writers of different stripes share no lock. Conflicts with other
// transactions are write claims ([mvcc.Claimant.Check], attributed to
// [mvcc.StoreNodeExistence]): an in-flight or later-committed head dooms the
// caller with a [*mvcc.Conflict], which the engine waits out or returns.

// User-key layout constants (§12.1, §12.4, §12.6).
const (
	// MaxUserKeyShortBytes is the longest encoded user key stored in the short
	// ID_BY_KEY form: the largest key whose entry (8-byte entry header, marker
	// byte, key, 32-byte value) fits btree.MaxEntryBytes. Longer keys take the
	// D21 form.
	MaxUserKeyShortBytes = btree.MaxEntryBytes - 8 - userKeyValueBytes - 1
	// MaxUserKeyBytes bounds an encoded user key: the longest value a props.bin
	// chain holds (MaxValueBytes, 4 GiB − 1), the bound of the current engine's
	// codecs (user decision 2026-12-11: no new key-size limit).
	MaxUserKeyBytes = MaxValueBytes
	// DefaultUserKeyStripes is the default number of key stripes.
	DefaultUserKeyStripes = 1024
	// MaxUserKeyStripes bounds UserKeyStoreConfig.Stripes.
	MaxUserKeyStripes = 1 << 16

	// userKeyShort and userKeyLong are the first byte of a short and of a D21
	// ID_BY_KEY key (§12.1, as TOKEN_NAMES' kind and kind | 0x80).
	userKeyShort byte = 0x00
	userKeyLong  byte = 0x80
	// userKeyValueBytes is the ID_BY_KEY value: record header and nodeID.
	userKeyValueBytes = RecordHeaderBytes + 8
	// userKeyImageBytes is the before-image of a user-key UPDATE record: the
	// replaced version's nodeID (§13.3).
	userKeyImageBytes = 8
	// maxUserTreeKeyBytes is the longest ID_BY_KEY key: marker and the longest
	// short key.
	maxUserTreeKeyBytes = 1 + MaxUserKeyShortBytes
	// userKeyStripeBytes is the prefix of the tree key that selects a key's
	// stripe: the marker, D21 prefix and hash, shared by every entry of a long
	// key.
	userKeyStripeBytes = 1 + pagefile.IndexPrefixBytes + pagefile.IndexHashBytes
	// userKeyLongBytes is the D21 tree key: marker, prefix, hash and nodeID
	// u64 BE.
	userKeyLongBytes = userKeyStripeBytes + 8
	// keyByIDKeyBytes is the KEY_BY_ID key: nodeID u64 BE.
	keyByIDKeyBytes = 8
	// keyByIDInlineMaxBytes is the longest key a KEY_BY_ID value holds inline:
	// the largest SLOTTED entry less its header and the padded 8-byte key.
	keyByIDInlineMaxBytes = btree.MaxEntryBytes - 8 - keyByIDKeyBytes
	// keyByIDCursorBytes is a KEY_BY_ID purge cursor: chainRef u64 of the
	// first unfreed chain page, remainingBytes u64, purgeTxID u64.
	keyByIDCursorBytes = ChainRefBytes + 8
	// userKeyChainOwnerBit separates the owner ids of user-key chains from
	// node and relationship ids (below 2^56), schema (1<<40 | id) and token
	// chains.
	userKeyChainOwnerBit = uint64(1) << 62
	// maxUserKeyCandidates bounds the ID_BY_KEY entries one long-key lookup
	// examines (§1.4 rule 4): the keys sharing its D21 prefix and hash.
	maxUserKeyCandidates = 1 << 16
)

// Errors of the user-key store.
var (
	// ErrInvalidUserKey reports an encoded user key that is empty or longer
	// than MaxUserKeyBytes, or an undo record that is not a user-key UPDATE.
	ErrInvalidUserKey = errors.New("record: invalid user key")
	// ErrUserKeyCollision reports an ID_BY_KEY entry whose form contradicts
	// its key: an OVERSIZE entry under a short key, a short entry inside a D21
	// range, or an existing entry under a newly built D21 key. The marker byte
	// (§12.1) makes the two key forms disjoint, so this is corruption: it
	// wraps [ErrCorrupt].
	ErrUserKeyCollision = fmt.Errorf("record: user-key entry contradicts its key form: %w", ErrCorrupt)
	// ErrIncompleteIntern reports a key entry of the calling transaction
	// whose KEY_BY_ID entry is missing: an earlier Intern of the transaction
	// failed between its two inserts. The transaction must roll back.
	ErrIncompleteIntern = errors.New("record: the transaction holds an incomplete user-key entry")
)

// InternOutcome reports what [UserKeyStore.Intern] did. It is a plain value.
type InternOutcome uint8

// Outcomes of [UserKeyStore.Intern].
const (
	// InternExisting: the key already maps to a node the writer sees; nothing
	// was written.
	InternExisting InternOutcome = iota + 1
	// InternCreated: the key was mapped to a newly allocated node id. The
	// caller writes that node record as an INSERTED version in the same
	// transaction.
	InternCreated
	// InternRevived: the key's node was deleted by a transaction the writer
	// sees and is not yet purged; the key maps again to the same node id. The
	// caller writes that node record as a new version over its delete stamp
	// in the same transaction, so node purge of the delete finds a newer head
	// and does not release the id.
	InternRevived
	// InternDeferred: the key must be written, and the transaction has no undo handle yet
	// and could not get one without waiting ([UserKeyStarter]). Nothing was written. The
	// caller gets the handle, holding nothing, and calls Intern again.
	InternDeferred
)

// UserKeyStarter gives a transaction its undo handle when [UserKeyStore.Intern] finds that it
// must write, so that a transaction that only finds its keys takes none (rmp #4223).
type UserKeyStarter interface {
	// StartWrite sets Tx, Chain and Hint of the transaction's [UserKeyWrite], or returns
	// false, with nothing set, when it would have to wait for another transaction or for
	// purge: the caller holds the stripe of the key, which those may wait for.
	StartWrite(ctx context.Context) (bool, error)
}

// UserKeyStoreConfig configures [NewUserKeyStore]. Every field but Nodes, Stripes
// and Next is required.
//
// A UserKeyStoreConfig is a plain value; NewUserKeyStore keeps the pointers,
// not the struct.
type UserKeyStoreConfig struct {
	// Dir is the B+tree directory of index.bin (trees KEY_BY_ID and ID_BY_KEY;
	// created on first open).
	Dir *btree.Directory
	// Chains writes and reads the KEY_BY_ID chains of long keys (props.bin).
	Chains *ChainStore
	// Visibility resolves entry versions at a reader's snapshot.
	Visibility *Visibility
	// IDs allocates node ids (kind pagefile.IDNode).
	IDs *pagefile.IDAllocator
	// Nodes are the node records, from which [UserKeys] derives the string key of a
	// node without a stored one (derivedkeys.go). Without them such a node has no key.
	Nodes *NodeStore
	// PropsAlloc is the props.bin page allocator Chains allocates from; purge
	// frees KEY_BY_ID chain pages through it.
	PropsAlloc *pagefile.Allocator
	// Pager, Frames, Arena and Logger are the page cache serving index.bin
	// and props.bin.
	Pager  *pagecache.Pager
	Frames *pagecache.FrameTable
	Arena  *pagecache.Arena
	Logger *pagecache.PageLogger
	// WAL is the paged write-ahead log Logger appends to.
	WAL *wal.Writer
	// Next purges the undo records of other target kinds (see
	// [UserKeyStore.PurgeRecord]); nil refuses them with ErrPurgeUnsupported.
	Next undo.RecordPurger
	// Stripes is the number of key stripes, a power of two of at most
	// MaxUserKeyStripes; 0 selects DefaultUserKeyStripes.
	Stripes int
}

// UserKeyWrite names the transaction a user-key write belongs to.
//
// A UserKeyWrite is owned by the transaction's goroutine; it is not safe for
// concurrent use.
type UserKeyWrite struct {
	// Tx is the transaction's undo handle; the write's undo records are
	// appended to its stream and its stream allocates new node ids. It may be nil for
	// [UserKeyStore.Intern] alone, with a Starter.
	Tx *undo.Tx
	// Starter sets Tx once Intern has to write. It is not used while Tx is set.
	Starter UserKeyStarter
	// Claims is the transaction's write-claim state; it rules on the heads
	// the write replaces or builds on.
	Claims *mvcc.Claimant
	// Chain records the CHAINALLOC undo of a KEY_BY_ID chain; it is required
	// only for a key longer than keyByIDInlineMaxBytes.
	Chain ChainUndo
	// Hint selects the props.bin space-map group of a chain, normally the
	// transaction's undo stream id (3390 C16).
	Hint uint32
	// CID is the write's sequence inside its transaction (§7.1), from 1.
	CID uint32
}

// UserKeyStats is a point-in-time view of a [UserKeyStore]. It is a plain
// value.
type UserKeyStats struct {
	// Created counts keys mapped to a new node id; Revived keys mapped again
	// to their deleted, unpurged node id; Deleted delete stamps written;
	// Restored rollback restores.
	Created, Revived, Deleted, Restored uint64
	// Purged counts PURGE REMOVE records; PurgeSkipped purges that changed
	// nothing, node deletes withheld under a revived key included (task
	// 3708); ChainPages chain pages freed.
	Purged, PurgeSkipped, ChainPages uint64
	// Stripes is the number of key stripes.
	Stripes int
}

// UserKeyStore maps encoded user keys to node ids and back on disk (see
// userkeys.go).
//
// UserKeyStore is safe for concurrent use by any number of goroutines. Reads
// take no lock; writes of one key serialise on that key's stripe, writes of
// different stripes share no lock. [UserKeyStore.PurgeRecord] may run
// concurrently with every other method. The store assumes it is the only
// writer of the KEY_BY_ID and ID_BY_KEY trees, apart from the rollback of its
// IDXINS records.
type UserKeyStore struct {
	env     sysEnv
	byID    *btree.Tree
	byKey   *btree.Tree
	chains  *ChainStore
	vis     *Visibility
	ids     *pagefile.IDAllocator
	nodes   *NodeStore // nil: no derived keys
	props   *pagefile.Allocator
	next    undo.RecordPurger
	stripes []chan struct{}
	mask    uint64
	seed    maphash.Seed
	bufs    sync.Pool
	failed  atomic.Pointer[userKeyFailure]

	created, revived, deleted, restored, purged, purgeSkipped, chainFreed atomic.Uint64
}

// userKeyFailure is the fail-stop cause of a UserKeyStore.
type userKeyFailure struct{ err error }

// userKeyEntry is one ID_BY_KEY entry as a lookup found it.
type userKeyEntry struct {
	hdr   Header
	id    uint64
	long  bool
	unver bool // long key whose KEY_BY_ID entry is missing (in-flight creator)
}

// ukScratch is the per-call working memory of a UserKeyStore.
type ukScratch struct {
	val     []byte // ID_BY_KEY value
	kv      []byte // KEY_BY_ID value
	tkey    []byte // tree key
	ref     []byte // encoded chain reference or purge cursor
	cands   []userKeyEntry
	pages   []uint64
	maps    []ukMap
	ops     []wal.OpBuffer
	changes []pagecache.PageChange
	frames  []uint32
	pg      *ukPage
	log     pagecache.LogBuffer
	main    []byte
	credits wal.Credits
	intern  internEdit
}

// NewUserKeyStore returns the user-key store over cfg. It opens (creating them
// on first use) the KEY_BY_ID and ID_BY_KEY trees; it reads no entry.
func NewUserKeyStore(ctx context.Context, cfg *UserKeyStoreConfig) (*UserKeyStore, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: nil user-key store configuration", ErrInvalidConfig)
	}
	env := sysEnv{pager: cfg.Pager, frames: cfg.Frames, arena: cfg.Arena, logger: cfg.Logger, wal: cfg.WAL}
	if err := env.validate("user-key store"); err != nil {
		return nil, err
	}
	switch {
	case cfg.Dir == nil || cfg.Chains == nil || cfg.Visibility == nil || cfg.IDs == nil || cfg.PropsAlloc == nil:
		return nil, fmt.Errorf("%w: user-key store needs a B+tree directory, chain store, visibility, node id allocator and props.bin allocator", ErrInvalidConfig)
	case cfg.IDs.Kind() != pagefile.IDNode:
		return nil, fmt.Errorf("%w: user-key store needs the node id allocator, not %s", ErrInvalidConfig, cfg.IDs.Kind())
	case cfg.PropsAlloc.Kind() != pagefile.FileKindProps:
		return nil, fmt.Errorf("%w: user-key store needs the props.bin allocator", ErrInvalidConfig)
	case cfg.Stripes < 0 || cfg.Stripes > MaxUserKeyStripes || cfg.Stripes&(cfg.Stripes-1) != 0:
		return nil, fmt.Errorf("%w: user-key stripes %d is not a power of two up to %d", ErrInvalidConfig, cfg.Stripes, MaxUserKeyStripes)
	}
	byID, err := sysOpenTree(ctx, cfg.Dir, btree.TreeKeyByID)
	if err != nil {
		return nil, err
	}
	byKey, err := sysOpenTree(ctx, cfg.Dir, btree.TreeIDByKey)
	if err != nil {
		return nil, err
	}
	n := cfg.Stripes
	if n == 0 {
		n = DefaultUserKeyStripes
	}
	s := &UserKeyStore{
		env:     env,
		byID:    byID,
		byKey:   byKey,
		chains:  cfg.Chains,
		vis:     cfg.Visibility,
		ids:     cfg.IDs,
		nodes:   cfg.Nodes,
		props:   cfg.PropsAlloc,
		next:    cfg.Next,
		stripes: make([]chan struct{}, n),
		mask:    uint64(n - 1), //nolint:gosec // G115: 1 <= n <= MaxUserKeyStripes, checked above
		seed:    maphash.MakeSeed(),
	}
	for i := range s.stripes {
		s.stripes[i] = make(chan struct{}, 1)
	}
	s.bufs.New = func() any { return new(ukScratch) }
	return s, nil
}

// Err returns the fail-stop error of the store, or nil. After a change was
// applied to a page and could not be logged, every write returns it.
func (s *UserKeyStore) Err() error {
	if f := s.failed.Load(); f != nil {
		return f.err
	}
	return nil
}

// fail records cause as the store's fail-stop error and returns it.
func (s *UserKeyStore) fail(cause error) error {
	s.failed.CompareAndSwap(nil, &userKeyFailure{err: fmt.Errorf("record: user-key store failed: %w", cause)})
	return s.Err()
}

// Stats returns the counters of s. It takes no lock.
func (s *UserKeyStore) Stats() UserKeyStats {
	return UserKeyStats{
		Created: s.created.Load(), Revived: s.revived.Load(), Deleted: s.deleted.Load(), Restored: s.restored.Load(),
		Purged: s.purged.Load(), PurgeSkipped: s.purgeSkipped.Load(), ChainPages: s.chainFreed.Load(),
		Stripes: len(s.stripes),
	}
}

// scratch takes a scratch buffer from the pool.
func (s *UserKeyStore) scratch() *ukScratch {
	sc, ok := s.bufs.Get().(*ukScratch)
	if !ok {
		sc = new(ukScratch)
	}
	return sc
}

// stripe returns the stripe of the tree key (or D21 key prefix) k.
func (s *UserKeyStore) stripe(k []byte) chan struct{} {
	if len(k) > userKeyStripeBytes {
		k = k[:userKeyStripeBytes]
	}
	return s.stripes[maphash.Bytes(s.seed, k)&s.mask]
}

// ukLock takes stripe st, honouring ctx.
func ukLock(ctx context.Context, st chan struct{}) error {
	select {
	case st <- struct{}{}:
		return nil
	default:
	}
	select {
	case st <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// checkUserKey validates an encoded user key.
func checkUserKey(enc []byte) error {
	if len(enc) == 0 || uint64(len(enc)) > MaxUserKeyBytes {
		return fmt.Errorf("%w: encoded key of %d bytes (1 to %d)", ErrInvalidUserKey, len(enc), uint64(MaxUserKeyBytes))
	}
	return nil
}

// checkWrite validates w.
func checkWrite(w *UserKeyWrite) error {
	if w == nil || w.Tx == nil || w.Claims == nil {
		return fmt.Errorf("%w: a user-key write needs the transaction's undo handle and claim state", ErrInvalidConfig)
	}
	return nil
}

// checkUserTreeKey checks the form of an ID_BY_KEY key read from an undo
// record and reports whether it is the D21 form.
func checkUserTreeKey(k []byte) (long bool, err error) {
	switch {
	case len(k) >= 2 && len(k) <= maxUserTreeKeyBytes && k[0] == userKeyShort:
		return false, nil
	case len(k) == userKeyLongBytes && k[0] == userKeyLong:
		return true, nil
	}
	return false, fmt.Errorf("%w: malformed ID_BY_KEY key in a user-key undo record", ErrInvalidUserKey)
}

// userKeyTreePrefix appends to dst the ID_BY_KEY key of enc without its node
// id: 0x00 ‖ enc for a short key, 0x80 ‖ enc[0:256] ‖ SHA-256(enc)[0:16] for
// a long one (whose entries append nodeID u64 BE).
func userKeyTreePrefix(dst, enc []byte) []byte {
	if len(enc) <= MaxUserKeyShortBytes {
		dst = append(dst, userKeyShort)
		return append(dst, enc...)
	}
	dst = append(dst, userKeyLong)
	dst = append(dst, enc[:pagefile.IndexPrefixBytes]...)
	sum := sha256.Sum256(enc)
	return append(dst, sum[:pagefile.IndexHashBytes]...)
}

// userTreeKey appends the ID_BY_KEY key of enc mapped to id to dst and
// reports whether it is the D21 long form.
func userTreeKey(dst, enc []byte, id uint64) ([]byte, bool) {
	dst = userKeyTreePrefix(dst, enc)
	if len(enc) <= MaxUserKeyShortBytes {
		return dst, false
	}
	return binary.BigEndian.AppendUint64(dst, id), true
}

// keyByIDKey returns the KEY_BY_ID key of id.
func keyByIDKey(id uint64) [keyByIDKeyBytes]byte {
	var k [keyByIDKeyBytes]byte
	binary.BigEndian.PutUint64(k[:], id)
	return k
}

// userKeyChainOwner returns the owner id of the KEY_BY_ID chain of id.
func userKeyChainOwner(id uint64) uint64 { return userKeyChainOwnerBit | id }

// putUserKeyValue writes the ID_BY_KEY value of version h mapping to id
// into v (userKeyValueBytes long).
func putUserKeyValue(v []byte, h Header, id uint64) {
	for i, w := range h.Words() {
		binary.LittleEndian.PutUint64(v[8*i:], w)
	}
	binary.LittleEndian.PutUint64(v[RecordHeaderBytes:], id)
}

// decodeUserKeyValue decodes and checks an ID_BY_KEY value (§1.4).
func decodeUserKeyValue(v []byte) (Header, uint64, error) {
	if len(v) != userKeyValueBytes {
		return Header{}, 0, corrupt("ID_BY_KEY value has the wrong length")
	}
	h := HeaderFromWords([RecordHeaderWords]uint64{
		binary.LittleEndian.Uint64(v[0:]),
		binary.LittleEndian.Uint64(v[8:]),
		binary.LittleEndian.Uint64(v[16:]),
	})
	if err := h.Validate(); err != nil {
		return Header{}, 0, err
	}
	if !h.InUse() || h.Epoch != 0 || h.Flags&(FlagHasDyn|FlagHasDense) != 0 {
		return Header{}, 0, corrupt("ID_BY_KEY record header not in use, with an epoch or with record flags")
	}
	id := binary.LittleEndian.Uint64(v[RecordHeaderBytes:])
	if id > MaxNodeID {
		return Header{}, 0, corrupt("ID_BY_KEY node id out of range")
	}
	return h, id, nil
}

// decodeUserKeyImage decodes the before-image of a user-key UPDATE record.
func decodeUserKeyImage(img []byte) (uint64, error) {
	if len(img) != userKeyImageBytes {
		return 0, corrupt("user-key before-image has the wrong length")
	}
	id := binary.LittleEndian.Uint64(img)
	if id > MaxNodeID {
		return 0, corrupt("user-key before-image node id out of range")
	}
	return id, nil
}

// checkEntryForm checks the entry flags of the ID_BY_KEY entry found under
// key k of the given form.
func checkEntryForm(flags btree.EntryFlags, long bool) error {
	switch {
	case long && flags == btree.FlagOversize, !long && flags == 0:
		return nil
	case flags&^(btree.FlagOversize) == 0:
		return ErrUserKeyCollision
	}
	return corrupt("ID_BY_KEY entry carries unknown entry flags")
}

// prefixSuccessor returns the smallest key greater than every key that starts
// with p, or nil when there is none (p is all 0xFF).
func prefixSuccessor(p []byte) []byte {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] != 0xFF {
			s := make([]byte, i+1)
			copy(s, p[:i+1])
			s[i]++
			return s
		}
	}
	return nil
}

// keyByIDForm is the form of a KEY_BY_ID entry.
type keyByIDForm uint8

const (
	keyByIDAbsent keyByIDForm = iota
	keyByIDInline             // value = the encoded key
	keyByIDChain              // value = chain reference (16 B)
	keyByIDCursor             // value = purge cursor (24 B)
)

// keyByIDEntry is a decoded KEY_BY_ID entry.
type keyByIDEntry struct {
	form   keyByIDForm
	inline []byte   // keyByIDInline: aliases the scratch's kv buffer
	ref    ChainRef // keyByIDChain: the chain; keyByIDCursor: first unfreed page and remaining bytes
	txid   uint64   // keyByIDCursor: the purging transaction
}

// readKeyByID reads and checks the KEY_BY_ID entry of id (§1.4). It leaves the
// raw value of a chain reference or cursor in sc.ref.
func (s *UserKeyStore) readKeyByID(ctx context.Context, id uint64, sc *ukScratch) (keyByIDEntry, error) {
	k := keyByIDKey(id)
	v, flags, found, err := s.byID.Get(ctx, k[:], sc.kv[:0])
	sc.kv = v[:0]
	sc.ref = sc.ref[:0]
	if err != nil || !found {
		return keyByIDEntry{}, err
	}
	e, err := decodeKeyByIDValue(v, flags)
	if err == nil && e.form != keyByIDInline {
		sc.ref = append(sc.ref, v...)
	}
	return e, err
}

// decodeKeyByIDValue decodes and checks a KEY_BY_ID value with entry flags
// flags (§12.4, §1.4): an inline key, a chain reference, or a purge cursor
// whose purgeTxID is a transaction id (bit 63 set, [mvcc.TxIDBase]). The
// inline key aliases v.
func decodeKeyByIDValue(v []byte, flags btree.EntryFlags) (keyByIDEntry, error) {
	switch flags {
	case 0:
		if len(v) == 0 || len(v) > keyByIDInlineMaxBytes {
			return keyByIDEntry{}, corrupt("KEY_BY_ID inline key has the wrong length")
		}
		return keyByIDEntry{form: keyByIDInline, inline: v}, nil
	case btree.FlagValueChain:
		ref, err := DecodeChainRef(v)
		if err != nil {
			return keyByIDEntry{}, err
		}
		switch len(v) {
		case ChainRefBytes:
			if ref.Total <= keyByIDInlineMaxBytes {
				return keyByIDEntry{}, corrupt("KEY_BY_ID chain reference to a key that fits inline")
			}
			return keyByIDEntry{form: keyByIDChain, ref: ref}, nil
		case keyByIDCursorBytes:
			txid := binary.LittleEndian.Uint64(v[ChainRefBytes:])
			if txid < mvcc.TxIDBase || txid == mvcc.AbortedTS {
				return keyByIDEntry{}, corrupt("KEY_BY_ID purge cursor without a transaction id")
			}
			return keyByIDEntry{form: keyByIDCursor, ref: ref, txid: txid}, nil
		}
		return keyByIDEntry{}, corrupt("KEY_BY_ID chain value has the wrong length")
	}
	return keyByIDEntry{}, corrupt("KEY_BY_ID entry carries unknown entry flags")
}

// KeyOf appends the encoded stored key of node id to dst and returns it with
// true, or dst unchanged and false when id has none (a node purge is
// removing counts as none). The caller asks only for ids its snapshot sees:
// KEY_BY_ID is unversioned and holds the key of every node record not yet
// purged. It takes no lock.
func (s *UserKeyStore) KeyOf(ctx context.Context, id uint64, dst []byte) ([]byte, bool, error) {
	if id > MaxNodeID {
		return dst, false, nil
	}
	sc := s.scratch()
	defer s.bufs.Put(sc)
	e, err := s.readKeyByID(ctx, id, sc)
	if err != nil {
		return dst, false, err
	}
	return s.entryKey(ctx, &e, id, dst)
}

// entryKey appends the key that e, the KEY_BY_ID entry of id, holds to dst, as
// [UserKeyStore.KeyOf] does.
func (s *UserKeyStore) entryKey(ctx context.Context, e *keyByIDEntry, id uint64, dst []byte) ([]byte, bool, error) {
	switch e.form {
	case keyByIDInline:
		return append(dst, e.inline...), true, nil
	case keyByIDChain:
		start := len(dst)
		out, err := s.chains.ReadChain(ctx, e.ref, userKeyChainOwner(id), dst)
		if err != nil {
			return dst, false, err
		}
		if uint64(len(out)-start) != e.ref.Total { //nolint:gosec // G115: len(out) >= start, a non-negative int
			return dst, false, corrupt("KEY_BY_ID chain length differs from its reference")
		}
		return out, true, nil
	}
	return dst, false, nil
}

// keyIs reports whether the KEY_BY_ID entry of id holds enc; present is false
// when id has no entry. A chained key is compared page by page, never copied
// whole.
//
// The rollback of the transaction that created id removes its KEY_BY_ID entry
// and then frees the key's chain, taking no key stripe for either, so a chain
// read may meet a page that another record has taken since. A failed read is
// corruption only when the entry still names the chain; otherwise the entry is
// ruled on again (rmp #3947). An id is not used again before every reader of
// its rolled-back creation has ended, so the entry changes at most until it is
// absent.
func (s *UserKeyStore) keyIs(ctx context.Context, id uint64, enc []byte, sc *ukScratch) (same, present bool, err error) {
	e, err := s.readKeyByID(ctx, id, sc)
	for err == nil && e.form == keyByIDChain {
		same, cerr := s.chainEquals(ctx, e.ref, id, enc, sc)
		if cerr == nil {
			return same, true, nil
		}
		read := e.ref
		if e, err = s.readKeyByID(ctx, id, sc); err == nil && e.form == keyByIDChain && e.ref == read {
			return false, true, cerr
		}
	}
	switch {
	case err != nil:
		return false, false, err
	case e.form == keyByIDAbsent:
		return false, false, nil
	case e.form == keyByIDInline:
		return bytes.Equal(e.inline, enc), true, nil
	}
	return false, false, corrupt("ID_BY_KEY entry whose KEY_BY_ID entry is a purge cursor")
}

// entries collects in sc.cands the ID_BY_KEY entries of key enc, whose tree
// key prefix (userKeyTreePrefix) is in sc.tkey: the entry of a short key, or
// every D21 entry whose KEY_BY_ID entry holds enc (and, marked unverified,
// those whose KEY_BY_ID entry is missing while their head is uncommitted: a
// creator between its two inserts, which may be enc's).
func (s *UserKeyStore) entries(ctx context.Context, enc []byte, sc *ukScratch) error {
	sc.cands = sc.cands[:0]
	if len(enc) <= MaxUserKeyShortBytes {
		v, flags, found, err := s.byKey.Get(ctx, sc.tkey, sc.val[:0])
		sc.val = v[:0]
		if err != nil || !found {
			return err
		}
		if err := checkEntryForm(flags, false); err != nil {
			return err
		}
		h, id, err := decodeUserKeyValue(v)
		if err != nil {
			return err
		}
		sc.cands = append(sc.cands, userKeyEntry{hdr: h, id: id})
		return nil
	}
	c := s.byKey.Seek(ctx, sc.tkey, prefixSuccessor(sc.tkey))
	n := 0
	for c.Next() {
		n++
		if n > maxUserKeyCandidates {
			c.Close()
			return corrupt("more ID_BY_KEY entries share a D21 prefix than the lookup bound")
		}
		e, err := longCandidate(c.Key(), c.Value(), c.Flags())
		if err != nil {
			c.Close()
			return err
		}
		sc.cands = append(sc.cands, e)
	}
	err := c.Err()
	c.Close()
	if err != nil {
		return err
	}
	keep := sc.cands[:0]
	for _, e := range sc.cands {
		same, present, err := s.keyIs(ctx, e.id, enc, sc)
		if err != nil {
			return err
		}
		switch {
		case !present && e.hdr.Uncommitted():
			e.unver = true
			keep = append(keep, e)
		case !present:
			return corrupt("committed ID_BY_KEY entry without its KEY_BY_ID entry")
		case same:
			keep = append(keep, e)
		}
	}
	sc.cands = keep
	return nil
}

// longCandidate decodes an entry found in a D21 prefix range, which holds
// only D21 entries (the marker byte excludes short keys).
func longCandidate(k, v []byte, flags btree.EntryFlags) (userKeyEntry, error) {
	if err := checkEntryForm(flags, true); err != nil {
		return userKeyEntry{}, err
	}
	if len(k) != userKeyLongBytes {
		return userKeyEntry{}, corrupt("D21 ID_BY_KEY key has the wrong length")
	}
	h, id, err := decodeUserKeyValue(v)
	if err != nil {
		return userKeyEntry{}, err
	}
	if binary.BigEndian.Uint64(k[userKeyStripeBytes:]) != id {
		return userKeyEntry{}, corrupt("D21 ID_BY_KEY key and value name different node ids")
	}
	return userKeyEntry{hdr: h, id: id, long: true}, nil
}

// Resolve returns the node id key enc maps to at snapshot snap and true, or
// false when the key has no node at snap: never interned, interned by a
// transaction snap cannot see (unborn), or deleted at snap. It reads undo
// records into b; it takes no lock. A long key's candidates are rechecked
// through KEY_BY_ID (D21).
func (s *UserKeyStore) Resolve(ctx context.Context, enc []byte, snap mvcc.Snapshot, b *VisBuffer) (uint64, bool, error) {
	if err := checkUserKey(enc); err != nil {
		return 0, false, err
	}
	sc := s.scratch()
	defer s.bufs.Put(sc)
	sc.tkey = userKeyTreePrefix(sc.tkey[:0], enc)
	if len(enc) <= MaxUserKeyShortBytes {
		v, flags, found, err := s.byKey.Get(ctx, sc.tkey, sc.val[:0])
		sc.val = v[:0]
		if err != nil || !found {
			return 0, false, err
		}
		if err := checkEntryForm(flags, false); err != nil {
			return 0, false, err
		}
		h, id, err := decodeUserKeyValue(v)
		if err != nil {
			return 0, false, err
		}
		return s.visibleID(ctx, h, id, sc.tkey, snap, b)
	}
	c := s.byKey.Seek(ctx, sc.tkey, prefixSuccessor(sc.tkey))
	defer c.Close()
	for n := 1; c.Next(); n++ {
		if n > maxUserKeyCandidates {
			return 0, false, corrupt("more ID_BY_KEY entries share a D21 prefix than the lookup bound")
		}
		e, err := longCandidate(c.Key(), c.Value(), c.Flags())
		if err != nil {
			return 0, false, err
		}
		id, vis, err := s.visibleID(ctx, e.hdr, e.id, c.Key(), snap, b)
		if err != nil {
			return 0, false, err
		}
		if !vis {
			continue
		}
		same, present, err := s.keyIs(ctx, id, enc, sc)
		switch {
		case err != nil:
			return 0, false, err
		case !present && e.hdr.Stamp == snap.TxID && snap.TxID != 0:
			return 0, false, ErrIncompleteIntern
		case !present:
			return 0, false, corrupt("visible ID_BY_KEY entry without its KEY_BY_ID entry")
		case same:
			return id, true, nil
		}
	}
	return 0, false, c.Err()
}

// visibleID resolves the version of the entry with tree key tkey whose head is
// h (mapping to id) visible at snap, and returns its node id.
func (s *UserKeyStore) visibleID(ctx context.Context, h Header, id uint64, tkey []byte, snap mvcc.Snapshot, b *VisBuffer) (uint64, bool, error) {
	ver, err := s.vis.Resolve(ctx, h, Target{Kind: undo.TargetUserKey, Key: tkey}, snap, b)
	if err != nil || !ver.Exists {
		return 0, false, err
	}
	if !ver.Older {
		return id, true, nil
	}
	old, err := decodeUserKeyImage(ver.Image)
	if err != nil {
		return 0, false, err
	}
	if old != id {
		return 0, false, corrupt("ID_BY_KEY version names another node id")
	}
	return id, true, nil
}

// Intern returns the node id key enc maps to for w's transaction and what it
// did ([InternOutcome]):
//
//   - [InternExisting]: the key maps to a node the writer sees;
//   - [InternRevived]: the key's node was deleted by a transaction the writer
//     sees (or by the writer) and the delete is not purged; a new version of
//     the key's entry maps it again to the same id (user decision
//     2026-12-11; graph/lpg revives a removed node under its stable id);
//   - [InternCreated]: the key has no entry — never interned, its only
//     creation rolled back (unborn), or its delete purged — and maps to a
//     newly allocated id. An id allocated by an Intern that fails is leaked,
//     never handed out twice;
//   - [InternDeferred]: the key must be written, and w has no undo handle and could
//     not get one at once.
//
// A key that maps to a node the writer sees needs no undo handle: the claim on its entry is
// ruled on all the same, against the transaction's snapshot.
//
// The caller then writes the node record as the outcome requires (see the
// outcome constants), in the same transaction.
//
// A head written by another transaction in flight, rolling back, or committed
// after the transaction's snapshot is a conflict: the transaction is doomed
// through w.Claims and the [*mvcc.Conflict] is returned (the engine waits it
// out per [mvcc.CommitStatus.MayWait] and retries).
//
// A short key is looked up and, when it is new, inserted in one descent of
// ID_BY_KEY ([btree.Tree.Edit], rmp #4224). A long key takes one more: every entry
// that shares its prefix has to be compared first.
//
// A creation is two WRITE records: the ID_BY_KEY entry with its UPDATE undo
// record, then the KEY_BY_ID entry with its IDXINS undo record (a long key's
// chain first, with CHAINALLOC undo). A revival is one WRITE record (the
// KEY_BY_ID entry still holds the key). Any error after the first record
// leaves the transaction needing rollback.
//
// Errors: ErrInvalidUserKey, ErrIncompleteIntern, ErrInvalidConfig, the
// conflict, the allocator's, undo store's, page cache's and WAL's errors,
// corruption (ErrUserKeyCollision included), the store's fail-stop error and
// ctx's error.
func (s *UserKeyStore) Intern(ctx context.Context, w *UserKeyWrite, enc []byte) (uint64, InternOutcome, error) {
	if err := checkIntern(w); err != nil {
		return 0, 0, err
	}
	if err := checkUserKey(enc); err != nil {
		return 0, 0, err
	}
	if err := s.Err(); err != nil {
		return 0, 0, err
	}
	sc := s.scratch()
	defer s.bufs.Put(sc)
	sc.tkey = userKeyTreePrefix(sc.tkey[:0], enc)
	long := len(enc) > MaxUserKeyShortBytes
	st := s.stripe(sc.tkey)
	if err := ukLock(ctx, st); err != nil {
		return 0, 0, err
	}
	defer func() { <-st }()

	var cur *userKeyEntry
	var eflags btree.EntryFlags
	if long {
		eflags = btree.FlagOversize
		var err error
		if cur, err = s.longEntry(ctx, w, enc, sc); err != nil {
			return 0, 0, err
		}
	} else {
		ed := &sc.intern
		*ed = internEdit{s: s, w: w, sc: sc}
		defer ed.end()
		created, err := s.byKey.Edit(ctx, sc.tkey, sc.val[:0], ed)
		ed.end()
		if err != nil {
			return 0, 0, err
		}
		if created {
			if err := s.insertKeyByID(ctx, w, ed.cur.id, enc, sc); err != nil {
				return 0, 0, err
			}
			s.created.Add(1)
			return ed.cur.id, InternCreated, nil
		}
		if ed.deferred {
			return 0, InternDeferred, nil
		}
		cur = &ed.cur
	}
	if cur != nil && !cur.hdr.Has(FlagDeleted) {
		return cur.id, InternExisting, nil
	}
	if started, err := w.start(ctx); err != nil || !started {
		return 0, InternDeferred, err
	}
	txid := w.Tx.TxID()
	if cur != nil {
		// Revival: a new version of the same entry maps the key to the same
		// id; KEY_BY_ID(id) still holds the key (purge has not started while
		// the entry exists). entries verified it for a long key.
		if !long {
			kbi, err := s.readKeyByID(ctx, cur.id, sc)
			if err != nil {
				return 0, 0, err
			}
			if kbi.form != keyByIDInline || !bytes.Equal(kbi.inline, enc) {
				return 0, 0, corrupt("deleted ID_BY_KEY entry whose KEY_BY_ID entry does not hold its key")
			}
		}
		if long {
			sc.tkey = binary.BigEndian.AppendUint64(sc.tkey, cur.id)
		}
		var img [userKeyImageBytes]byte
		binary.LittleEndian.PutUint64(img[:], cur.id)
		u := undo.Update{Key: sc.tkey, Image: img[:], PrevHeader: cur.hdr.Words(), TargetKind: undo.TargetUserKey, CID: w.CID}
		hdr := Header{Stamp: txid, CID: w.CID, Flags: FlagInUse}
		if err := s.writeEntry(ctx, w, &u, hdr, cur.id, eflags, false); err != nil {
			return 0, 0, err
		}
		s.revived.Add(1)
		return cur.id, InternRevived, nil
	}

	// A new long key: its tree key holds the id.
	id, err := s.ids.Allocate(ctx, w.Tx.Stream())
	if err != nil {
		return 0, 0, err
	}
	sc.tkey = binary.BigEndian.AppendUint64(sc.tkey, id)
	u := undo.Update{Key: sc.tkey, TargetKind: undo.TargetUserKey, CID: w.CID, Flags: undo.FlagInserted}
	hdr := Header{Stamp: txid, CID: w.CID, Flags: FlagInUse | FlagInserted}
	if err := s.writeEntry(ctx, w, &u, hdr, id, eflags, true); err != nil {
		return 0, 0, err
	}
	if err := s.insertKeyByID(ctx, w, id, enc, sc); err != nil {
		return 0, 0, err
	}
	s.created.Add(1)
	return id, InternCreated, nil
}

// checkIntern is [checkWrite] for [UserKeyStore.Intern], which takes a w without an undo handle when
// it has a Starter.
func checkIntern(w *UserKeyWrite) error {
	if w != nil && w.Tx == nil && w.Starter != nil && w.Claims != nil {
		return nil
	}
	return checkWrite(w)
}

// start gives w its undo handle through w.Starter, unless it has one. It reports false when that
// would have to wait. The caller may hold the stripe of a key, but no latch.
func (w *UserKeyWrite) start(ctx context.Context) (bool, error) {
	if w.Tx != nil {
		return true, nil
	}
	return w.Starter.StartWrite(ctx)
}

// longEntry returns the entry of the long key enc, whose tree key prefix is in sc.tkey, after the
// claim of w has ruled on it, or nil when the key has none.
func (s *UserKeyStore) longEntry(ctx context.Context, w *UserKeyWrite, enc []byte, sc *ukScratch) (*userKeyEntry, error) {
	if err := s.entries(ctx, enc, sc); err != nil {
		return nil, err
	}
	txid := uint64(0) // no entry carries it: a stamp of 0 is no writer's
	if w.Tx != nil {
		txid = w.Tx.TxID()
	}
	var cur *userKeyEntry
	for i := range sc.cands {
		e := &sc.cands[i]
		if e.unver && e.hdr.Stamp == txid {
			return nil, ErrIncompleteIntern
		}
		if err := w.Claims.Check(mvcc.StoreNodeExistence, e.hdr.Stamp); err != nil {
			return nil, err
		}
		switch {
		case e.unver:
			return nil, corrupt("unverified ID_BY_KEY entry passed a write claim")
		case cur != nil:
			return nil, corrupt("two ID_BY_KEY entries for one key")
		}
		cur = e
	}
	return cur, nil
}

// internEdit is the [btree.EntryEditor] of [UserKeyStore.Intern] for a short key. It rules on the
// entry the key has, or makes the entry of a new one: it allocates the id, and takes the undo
// reservation and the WAL credits of the record, only when there is none. It lives in the scratch of
// the call, whose goroutine holds the stripe of the key.
type internEdit struct {
	ukWriteLog
	s  *UserKeyStore
	w  *UserKeyWrite
	sc *ukScratch
	// cur is the entry found, or, when created is set, the one made.
	cur     userKeyEntry
	created bool
	// deferred says that the key is new and the transaction could not become a writer at once.
	deferred bool
	undo     undo.Update
	taken    wal.Credits
	value    [userKeyValueBytes]byte
}

// EditEntry implements [btree.EntryEditor].
func (e *internEdit) EditEntry(ctx context.Context, value []byte, flags btree.EntryFlags, found bool) ([]byte, btree.EntryFlags, bool, error) {
	e.sc.val = value[:0]
	if !found {
		if !e.created {
			started, err := e.w.start(ctx)
			if err != nil || !started {
				e.deferred = err == nil
				return nil, 0, false, err
			}
			if err := e.create(ctx); err != nil {
				return nil, 0, false, err
			}
		}
		return e.value[:], 0, true, nil
	}
	if e.created { // an earlier run saw that the key had no entry
		return nil, 0, false, corrupt("ID_BY_KEY entry changed under its key stripe")
	}
	if err := checkEntryForm(flags, false); err != nil {
		return nil, 0, false, err
	}
	h, id, err := decodeUserKeyValue(value)
	if err != nil {
		return nil, 0, false, err
	}
	e.cur = userKeyEntry{hdr: h, id: id}
	return nil, 0, false, e.w.Claims.Check(mvcc.StoreNodeExistence, h.Stamp)
}

// create makes the entry of a new key. The credits come last: the allocator takes some of its own.
func (e *internEdit) create(ctx context.Context) error {
	tx := e.w.Tx
	id, err := e.s.ids.Allocate(ctx, tx.Stream())
	if err != nil {
		return err
	}
	if err := tx.Reserve(ctx, undo.UpdateBytes(len(e.sc.tkey), 0)); err != nil {
		return err
	}
	if err := e.s.env.wal.AcquireCredits(ctx, &e.taken, sysRecordCredits); err != nil {
		return err
	}
	e.undo = undo.Update{Key: e.sc.tkey, TargetKind: undo.TargetUserKey, CID: e.w.CID, Flags: undo.FlagInserted}
	hdr := Header{Stamp: tx.TxID(), CID: e.w.CID, Flags: FlagInUse | FlagInserted}
	e.ukWriteLog = ukWriteLog{tx: tx, credits: &e.taken, cid: e.w.CID, hdr: hdr, update: &e.undo}
	putUserKeyValue(e.value[:], hdr, id)
	e.cur, e.created = userKeyEntry{hdr: hdr, id: id}, true
	return nil
}

// end cancels an undo record that was prepared and not logged, returns the credits left, and drops
// the references of the edit, which lives on in a pool. It keeps cur and deferred. It is idempotent.
func (e *internEdit) end() {
	e.AbandonFill()
	if e.s != nil {
		e.s.env.wal.ReleaseCredits(&e.taken)
	}
	*e = internEdit{cur: e.cur, deferred: e.deferred}
}

// Delete writes the delete stamp of the key of node id for w's transaction
// (a DELETED version keeping the id, UPDATE undo with FlagDelete and
// FlagPurgeAction) and reports whether it did; false when id has no key or
// its key's entry no longer maps to id or is already deleted. The node-delete
// path calls it BEFORE it writes the node's delete stamp, so purge — which
// walks a transaction's undo records forward — removes the KEY_BY_ID entry
// before node purge releases the id. Rollback restores the entry; purge of
// the committed delete removes it (userkeypurge.go). A chained key's tree key
// is rebuilt by streaming its chain, never by copying it whole.
//
// Errors are those of [UserKeyStore.Intern].
func (s *UserKeyStore) Delete(ctx context.Context, w *UserKeyWrite, id uint64) (bool, error) {
	if err := checkWrite(w); err != nil {
		return false, err
	}
	if id > MaxNodeID {
		return false, nil
	}
	if err := s.Err(); err != nil {
		return false, err
	}
	sc := s.scratch()
	defer s.bufs.Put(sc)
	e, err := s.readKeyByID(ctx, id, sc)
	if err != nil {
		return false, err
	}
	var long bool
	switch e.form {
	case keyByIDInline:
		sc.tkey, long = userTreeKey(sc.tkey[:0], e.inline, id)
	case keyByIDChain:
		if sc.tkey, err = s.chainTreeKey(ctx, e.ref, id, sc.tkey[:0], sc); err != nil {
			return false, err
		}
		long = true
	default:
		return false, nil
	}
	key := sc.tkey
	st := s.stripe(key)
	if err := ukLock(ctx, st); err != nil {
		return false, err
	}
	defer func() { <-st }()

	v, flags, found, err := s.byKey.Get(ctx, key, sc.val[:0])
	sc.val = v[:0]
	if err != nil {
		return false, err
	}
	if !found {
		return false, corrupt("KEY_BY_ID entry without its ID_BY_KEY entry")
	}
	if err := checkEntryForm(flags, long); err != nil {
		return false, err
	}
	h, eid, err := decodeUserKeyValue(v)
	if err != nil {
		return false, err
	}
	if eid != id {
		return false, nil
	}
	// The claim is ruled on before the delete flag is read: a delete stamp
	// of another transaction still in flight, or committed after this
	// snapshot, is a write-write conflict, never "already deleted". Treating it
	// as deleted let this transaction delete the node while its key survived
	// the peer's rollback, so purge released the id with its KEY_BY_ID entry
	// still present (example 37 L15, task 3488).
	if err := w.Claims.Check(mvcc.StoreNodeExistence, h.Stamp); err != nil {
		return false, err
	}
	if h.Has(FlagDeleted) {
		return false, nil
	}
	var img [userKeyImageBytes]byte
	binary.LittleEndian.PutUint64(img[:], id)
	u := undo.Update{
		Key:        key,
		Image:      img[:],
		PrevHeader: h.Words(),
		TargetKind: undo.TargetUserKey,
		CID:        w.CID,
		Flags:      undo.FlagDelete | undo.FlagPurgeAction,
	}
	hdr := Header{Stamp: w.Tx.TxID(), CID: w.CID, Flags: FlagInUse | FlagDeleted}
	if err := s.writeEntry(ctx, w, &u, hdr, id, flags, false); err != nil {
		return false, err
	}
	s.deleted.Add(1)
	return true, nil
}

// ukWriteLog is the [btree.Logger] and [btree.ValueFiller] of a user-key
// write: under the leaf's exclusive latch it prepares the undo record
// (latching the undo tail after the leaf, §15.1) — an UPDATE whose pointer it
// stores in the new version's header, or an IDXINS — then logs the leaf change
// and the undo record as one WRITE record.
type ukWriteLog struct {
	tx       *undo.Tx
	credits  *wal.Credits
	update   *undo.Update
	idxKey   []byte
	hdr      Header
	data     [1]pagecache.PageChange
	cid      uint32
	called   bool
	prepared bool
}

// FillValue implements [btree.ValueFiller].
func (l *ukWriteLog) FillValue(ctx context.Context, value []byte) error {
	if l.update == nil {
		if _, err := l.tx.PrepareIndexInsert(ctx, btree.TreeKeyByID, l.idxKey); err != nil {
			return err
		}
		l.prepared = true
		return nil
	}
	if len(value) != userKeyValueBytes {
		return corrupt("ID_BY_KEY value has the wrong length")
	}
	ptr, err := l.tx.PrepareUpdate(ctx, l.update)
	if err != nil {
		return err
	}
	l.prepared = true
	h := l.hdr
	h.UndoPtr = ptr
	for i, w := range h.Words() {
		binary.LittleEndian.PutUint64(value[8*i:], w)
	}
	return nil
}

// AbandonFill implements [btree.ValueFiller].
func (l *ukWriteLog) AbandonFill() {
	if l.prepared && !l.called {
		l.tx.Cancel()
		l.prepared = false
	}
}

// LogLeaf implements [btree.Logger].
func (l *ukWriteLog) LogLeaf(c pagecache.PageChange) error {
	l.called = true
	l.data[0] = c
	_, err := l.tx.LogWrite(l.credits, l.data[:], l.cid)
	l.data[0] = pagecache.PageChange{}
	return err
}

// HeldCredits implements [btree.CreditHolder]: a split of ID_BY_KEY or
// KEY_BY_ID before the leaf write returns the record credits the caller took
// to the WAL while the split takes its own, and takes them back after (sprint
// 382 task 3436, FINDING 4652). The write and purge paths take their credits
// after the key stripe, so none of them waits for the stripe holding credits.
// A user-key write is never nested inside another tree's LogLeaf.
func (l *ukWriteLog) HeldCredits() *wal.Credits { return l.credits }

// writeEntry inserts (insert) or replaces the ID_BY_KEY entry u.Key with the
// version hdr mapping to id, its undo record u prepared under the leaf latch.
// The caller holds the key's stripe.
func (s *UserKeyStore) writeEntry(ctx context.Context, w *UserKeyWrite, u *undo.Update, hdr Header, id uint64, eflags btree.EntryFlags, insert bool) error {
	if err := w.Tx.Reserve(ctx, undo.UpdateBytes(len(u.Key), len(u.Image))); err != nil {
		return err
	}
	var cr wal.Credits
	if err := s.env.wal.AcquireCredits(ctx, &cr, sysRecordCredits); err != nil {
		return err
	}
	defer s.env.wal.ReleaseCredits(&cr)
	var value [userKeyValueBytes]byte
	putUserKeyValue(value[:], hdr, id)
	lg := &ukWriteLog{tx: w.Tx, credits: &cr, cid: w.CID, hdr: hdr, update: u}
	e := btree.Entry{Key: u.Key, Value: value[:], Flags: eflags}
	var err error
	if insert {
		err = s.byKey.Insert(ctx, e, lg)
	} else {
		err = s.byKey.Update(ctx, e, lg)
	}
	lg.AbandonFill()
	switch {
	case errors.Is(err, btree.ErrKeyExists) && eflags&btree.FlagOversize != 0:
		// The D21 key embeds the newly allocated id: no entry can hold it.
		return fmt.Errorf("%w: D21 key of node %d already present", ErrUserKeyCollision, id)
	case errors.Is(err, btree.ErrKeyExists), errors.Is(err, btree.ErrKeyNotFound):
		return corrupt("ID_BY_KEY entry changed under its key stripe")
	}
	return err
}

// insertKeyByID inserts the KEY_BY_ID entry id → enc with its IDXINS undo
// record, writing enc to a chain first when it exceeds the inline bound.
func (s *UserKeyStore) insertKeyByID(ctx context.Context, w *UserKeyWrite, id uint64, enc []byte, sc *ukScratch) error {
	k := keyByIDKey(id)
	value := enc
	var flags btree.EntryFlags
	if len(enc) > keyByIDInlineMaxBytes {
		if w.Chain == nil {
			return fmt.Errorf("%w: a long user key needs the transaction's chain undo", ErrInvalidConfig)
		}
		ref, err := s.chains.WriteChain(ctx, ChainWrite{Undo: w.Chain, TxID: w.Tx.TxID(), Owner: userKeyChainOwner(id), Hint: w.Hint}, enc)
		if err != nil {
			return err
		}
		sc.ref = AppendChainRef(sc.ref[:0], ref)
		value = sc.ref
		flags = btree.FlagValueChain
	}
	if err := w.Tx.Reserve(ctx, undo.IndexInsertBytes(keyByIDKeyBytes)); err != nil {
		return err
	}
	var cr wal.Credits
	if err := s.env.wal.AcquireCredits(ctx, &cr, sysRecordCredits); err != nil {
		return err
	}
	defer s.env.wal.ReleaseCredits(&cr)
	lg := &ukWriteLog{tx: w.Tx, credits: &cr, cid: w.CID, idxKey: k[:]}
	err := s.byID.Insert(ctx, btree.Entry{Key: k[:], Value: value, Flags: flags}, lg)
	lg.AbandonFill()
	if errors.Is(err, btree.ErrKeyExists) {
		return corrupt("KEY_BY_ID entry exists for a newly allocated node id")
	}
	return err
}

// Restore undoes the user-key write recorded by rec, an UPDATE undo record of
// target kind user key read by rollback or recovery (§15.5): an entry created
// by the write (FlagInserted) is removed, any other version — a delete stamp
// or a revival — is replaced by the one rec holds (prevHeader and the nodeID
// before-image). The leaf change is logged through lg, which the caller
// builds to log the CLR record. The entry's head must be the version rec's
// write produced; anything else is corruption. The KEY_BY_ID entry and chain
// of a rolled-back creation are removed by their own IDXINS and CHAINALLOC
// records. Restore holds the key's stripe, never allocates and never writes
// undo.
func (s *UserKeyStore) Restore(ctx context.Context, rec *undo.Record, lg btree.Logger) error {
	if rec == nil || rec.Kind != undo.KindUpdate || rec.TargetKind != undo.TargetUserKey || rec.TargetID != 0 {
		return fmt.Errorf("%w: not a user-key UPDATE undo record", ErrInvalidUserKey)
	}
	long, err := checkUserTreeKey(rec.Key)
	if err != nil {
		return err
	}
	if err := s.Err(); err != nil {
		return err
	}
	st := s.stripe(rec.Key)
	if err := ukLock(ctx, st); err != nil {
		return err
	}
	defer func() { <-st }()
	// The CLR's WAL credits after the key stripe, never before it (task
	// 3427; NOTE 4708 on task 3436).
	if err := takeCLRCredits(ctx, lg); err != nil {
		return err
	}
	sc := s.scratch()
	defer s.bufs.Put(sc)
	v, flags, found, err := s.byKey.Get(ctx, rec.Key, sc.val[:0])
	sc.val = v[:0]
	if err != nil {
		return err
	}
	if !found {
		return corrupt("user-key entry to restore is absent")
	}
	if err := checkEntryForm(flags, long); err != nil {
		return err
	}
	h, id, err := decodeUserKeyValue(v)
	if err != nil {
		return err
	}
	if h.Stamp != rec.TxID || h.UndoPtr != rec.Ptr {
		return corrupt("user-key version to restore is not the one its undo record produced")
	}
	if rec.Flags&undo.FlagInserted != 0 {
		found, err := s.byKey.Delete(ctx, rec.Key, lg)
		if err == nil && !found {
			return corrupt("user-key entry vanished under its key stripe")
		}
		if err == nil {
			s.restored.Add(1)
		}
		return err
	}
	prev := HeaderFromWords(rec.PrevHeader)
	if err := prev.Validate(); err != nil {
		return err
	}
	if !prev.InUse() || prev.Epoch != 0 {
		return corrupt("user-key before-image header not in use or with an epoch")
	}
	prevID, err := decodeUserKeyImage(rec.Image)
	if err != nil {
		return err
	}
	if prevID != id {
		return corrupt("user-key before-image names another node id")
	}
	var value [userKeyValueBytes]byte
	putUserKeyValue(value[:], prev, prevID)
	err = s.byKey.Update(ctx, btree.Entry{Key: rec.Key, Value: value[:], Flags: flags}, lg)
	if errors.Is(err, btree.ErrKeyNotFound) {
		return corrupt("user-key entry vanished under its key stripe")
	}
	if err == nil {
		s.restored.Add(1)
	}
	return err
}

// UserKeys is the typed view of a [UserKeyStore] for user keys of type N,
// encoded with a [codec.Codec] (§12.1 tree 5: ID_BY_KEY keys are codec.Codec[N]
// bytes behind the form marker). When N is string it also gives the nodes without a
// stored key the key derived from their record (derivedkeys.go). A store has one
// UserKeys: all writers of its keys use the same.
//
// UserKeys is safe for concurrent use by any number of goroutines when its
// codec is (the codecs of store/txn are stateless).
type UserKeys[N comparable] struct {
	s     *UserKeyStore
	codec codec.Codec[N]
	bufs  sync.Pool
	held  atomic.Uint32 // heldUnknown, heldNo or heldYes (derivedkeys.go)
}

// userKeyBuf is a pooled encoding buffer of a UserKeys.
type userKeyBuf struct{ b []byte }

// NewUserKeys returns the typed view of s for keys encoded with codec.
func NewUserKeys[N comparable](s *UserKeyStore, c codec.Codec[N]) (*UserKeys[N], error) {
	if s == nil || c == nil {
		return nil, fmt.Errorf("%w: typed user keys need a store and a codec", ErrInvalidConfig)
	}
	u := &UserKeys[N]{s: s, codec: c}
	u.bufs.New = func() any { return new(userKeyBuf) }
	return u, nil
}

// Store returns the underlying byte-level store.
func (u *UserKeys[N]) Store() *UserKeyStore { return u.s }

// encode encodes key into a pooled buffer; the caller returns it with put.
func (u *UserKeys[N]) encode(key N) (*userKeyBuf, error) {
	b, ok := u.bufs.Get().(*userKeyBuf)
	if !ok {
		b = new(userKeyBuf)
	}
	enc, err := u.codec.Encode(b.b[:0], key)
	if err != nil {
		u.bufs.Put(b)
		return nil, fmt.Errorf("%w: %w", ErrInvalidUserKey, err)
	}
	b.b = enc
	return b, nil
}

// put returns b to the pool unless it grew past the largest short key: a
// chained key's buffer is not kept alive by the pool.
func (u *UserKeys[N]) put(b *userKeyBuf) {
	if cap(b.b) > keyByIDInlineMaxBytes {
		return
	}
	u.bufs.Put(b)
}

// Intern is [UserKeyStore.Intern] for key. The derived key of a node that the writer sees
// gives that node, as [InternExisting].
func (u *UserKeys[N]) Intern(ctx context.Context, w *UserKeyWrite, key N) (uint64, InternOutcome, error) {
	b, err := u.encode(key)
	if err != nil {
		return 0, 0, err
	}
	defer u.put(b)
	if d, ok := u.parseDerived(key); ok {
		return u.internDerived(ctx, w, d, b.b)
	}
	return u.s.Intern(ctx, w, b.b)
}

// Resolve is [UserKeyStore.Resolve] for key. The derived key of a node gives that node as long as
// it exists at snap; the node that has the id afterwards has another key.
func (u *UserKeys[N]) Resolve(ctx context.Context, key N, snap mvcc.Snapshot, vb *VisBuffer) (uint64, bool, error) {
	b, err := u.encode(key)
	if err != nil {
		return 0, false, err
	}
	defer u.put(b)
	id, ok, err := u.s.Resolve(ctx, b.b, snap, vb)
	if ok || err != nil {
		return id, ok, err
	}
	if d, own := u.parseDerived(key); own {
		if ok, err = u.s.resolveDerived(ctx, d, snap, vb); ok {
			return d.ID, true, nil
		}
	}
	return 0, false, err
}

// KeyOf returns the key of node id and true, or false when id has none: the stored key
// (see [UserKeyStore.KeyOf]), else, when N is string, the derived one. The caller asks only
// for ids its snapshot sees. Bytes the codec does not consume are corruption.
func (u *UserKeys[N]) KeyOf(ctx context.Context, id uint64) (N, bool, error) {
	var zero N
	if id > MaxNodeID {
		return zero, false, nil
	}
	sc := u.s.scratch()
	defer u.s.bufs.Put(sc)
	e, err := u.s.readKeyByID(ctx, id, sc)
	if err != nil {
		return zero, false, err
	}
	return u.keyFrom(ctx, &e, id)
}

// keyFrom returns the key of node id, whose KEY_BY_ID entry is e.
func (u *UserKeys[N]) keyFrom(ctx context.Context, e *keyByIDEntry, id uint64) (N, bool, error) {
	var zero N
	switch e.form {
	case keyByIDAbsent:
		return u.derive(ctx, id)
	case keyByIDInline:
		key, err := u.decode(e.inline)
		return key, err == nil, err
	}
	b, ok := u.bufs.Get().(*userKeyBuf)
	if !ok {
		b = new(userKeyBuf)
	}
	defer u.put(b)
	enc, found, err := u.s.entryKey(ctx, e, id, b.b[:0])
	b.b = enc[:0]
	if err != nil || !found {
		return zero, false, err
	}
	key, err := u.decode(enc)
	return key, err == nil, err
}
