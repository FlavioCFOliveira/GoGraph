package record

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"iter"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Token store (docs/storage-format-v1.md §12.1 trees 1 and 2, §12.2; decision
// D22). Labels, relationship types and property keys are kept as
// (kind, tokenID) → name in the TOKENS tree and kind ‖ name → tokenID in the
// TOKEN_NAMES tree of index.bin. Creation is one redo-only SYS TOKEN_CREATE
// record that is never undone: a token created by a transaction that aborts
// stays allocated, and creating an existing name returns its id. Nothing is
// loaded at open; a RAM cache is filled on first use.

// TokenKind is the kind byte of a token (§12.2). It is a plain value, safe for
// concurrent use.
type TokenKind uint8

// Token kinds.
const (
	// TokenLabel is a node label.
	TokenLabel TokenKind = 1
	// TokenRelType is a relationship type.
	TokenRelType TokenKind = 2
	// TokenPropKey is a property key.
	TokenPropKey TokenKind = 3
)

// tokenKinds is the number of token kinds.
const tokenKinds = 3

// Valid reports whether k is a token kind of §12.2.
func (k TokenKind) Valid() bool { return k >= TokenLabel && k <= TokenPropKey }

// String returns the kind's name as the token checks of graph/lpg spell it.
func (k TokenKind) String() string {
	switch k {
	case TokenLabel:
		return "label"
	case TokenRelType:
		return "relationship type"
	case TokenPropKey:
		return "property key"
	default:
		return fmt.Sprintf("token kind %d", uint8(k))
	}
}

// metaSlot returns the index.bin meta slot holding k's id high-water (§5.2).
func (k TokenKind) metaSlot() int {
	switch k {
	case TokenRelType:
		return pagefile.MetaSlotRelTypeTokenHighWater
	case TokenPropKey:
		return pagefile.MetaSlotPropKeyTokenHighWater
	default:
		return pagefile.MetaSlotLabelTokenHighWater
	}
}

// Token id range and TOKENS value layout (§12.2).
const (
	// FirstTokenID is the first token id of every kind: id 0 means "none"
	// (§12.3 tokenID of a lookup index, §12.7 unused key fields).
	FirstTokenID uint32 = 1
	// MaxTokenID is the largest token id: 0xFFFFFFFF means "any" (§12.7) or
	// "none" (§12.3 propKeyID).
	MaxTokenID uint32 = math.MaxUint32 - 1
	// TokenValueHeaderBytes is the fixed part of a TOKENS value, before the
	// name or its chain reference.
	TokenValueHeaderBytes = 16
	// TokenNameInlineMaxBytes is the longest name a TOKENS value holds
	// inline: the largest SLOTTED entry (btree.MaxEntryBytes) less its 8-byte
	// entry header, the 5-byte key padded to 8, and the value header. Longer
	// names live in an overflow chain (NAME_CHAIN).
	TokenNameInlineMaxBytes = btree.MaxEntryBytes - 8 - 8 - TokenValueHeaderBytes

	// tokenKeyBytes is the TOKENS key: kind u8 ‖ tokenID u32 BE.
	tokenKeyBytes = 5
	// tokenNamesValueBytes is the TOKEN_NAMES value: tokenID u32, reserved u32.
	tokenNamesValueBytes = 8
	// tokenFlagNameChain is tokenFlags bit 0 (NAME_CHAIN).
	tokenFlagNameChain = 1
	// tokenOversizeKeyBytes is the D21 key form of a long TOKEN_NAMES key:
	// 256-byte prefix (whose first byte is kind | tokenLongKeyBit), 16-byte
	// SHA-256 prefix, tokenID u64 BE (§12.1, §12.6).
	tokenOversizeKeyBytes = pagefile.IndexPrefixBytes + pagefile.IndexHashBytes + 8
	// tokenLongKeyBit marks the first byte of a long name's TOKEN_NAMES key
	// (storage format amendment, sprint 382 DECISION 543, task 3417): short
	// keys start with the kind (1–3), long keys with kind | 0x80, so the two
	// key forms never share a key and a short name can never block a long one.
	tokenLongKeyBit = 0x80
	// tokenGroupHeaderBytes is GroupHeaderBytes of §2.1 (inline adjacency
	// group header), used by the relationship-type threshold T(t) (§8.6).
	tokenGroupHeaderBytes = 8
	// tokenEntryBytes and tokenEntryBytesWeight are InlineEntryBytes of §2.1
	// without and with the D18 weight copy.
	tokenEntryBytes       = 16
	tokenEntryBytesWeight = 24
)

// Errors of the token store.
var (
	// ErrInvalidToken reports an invalid token kind, or a name the store
	// refuses: longer than value.MaxTokenLen bytes (the error also wraps
	// value.ErrTokenTooLong) or not valid UTF-8.
	ErrInvalidToken = errors.New("record: invalid token")
	// ErrTokenSpace reports a kind whose ids are exhausted (MaxTokenID).
	ErrTokenSpace = errors.New("record: token id space exhausted")
	// ErrTokenCollision reports a TOKEN_NAMES key that already exists for a
	// name the lookup under the kind's creation semaphore did not find. The
	// key forms are collision-proof (short keys start with the kind, long
	// keys with kind | 0x80 and end with the new token's id, §12.1), so this
	// is corruption of the name index; the error also wraps
	// pagefile.ErrCorrupt. Nothing is created.
	ErrTokenCollision = errors.New("record: token name key collides with another token")
	// ErrTokenStoreClosed reports a call on a closed TokenStore.
	ErrTokenStoreClosed = fmt.Errorf("record: token store closed: %w", pagefile.ErrStoreClosed)
)

// Token is one token as the store holds it.
//
// A Token is a plain value and safe for concurrent use.
type Token struct {
	// Name is the token's name (UTF-8).
	Name string
	// ID is the token id, from FirstTokenID.
	ID uint32
	// DenseThreshold is T(t) of a relationship type (§8.6): the largest
	// inline adjacency group of the type; 0 for other kinds.
	DenseThreshold uint16
	// EntryBytes is the inline adjacency entry size of a relationship type
	// (16, or 24 with the D18 weight copy); 0 for other kinds.
	EntryBytes uint8
	// Kind is the token's kind.
	Kind TokenKind
}

// TokenStoreConfig configures [NewTokenStore]. Every field but Acct is
// required.
//
// A TokenStoreConfig is a plain value; NewTokenStore keeps the pointers, not
// the struct.
type TokenStoreConfig struct {
	// Dir is the B+tree directory of index.bin (trees TOKENS and
	// TOKEN_NAMES; they are created on first open).
	Dir *btree.Directory
	// Chains writes and reads the overflow chains of long names (props.bin).
	Chains *ChainStore
	// Pager, Frames, Arena and Logger are the page cache serving index.bin.
	Pager  *pagecache.Pager
	Frames *pagecache.FrameTable
	Arena  *pagecache.Arena
	Logger *pagecache.PageLogger
	// WAL is the paged write-ahead log Logger appends to; the store takes
	// WAL credits from it before latching pages.
	WAL *wal.Writer
	// Acct, when non-nil, is charged for every cached token (shared budget,
	// D17a). A refused reservation leaves the token uncached.
	Acct *memtrack.Account
	// WeightCopy states that the store copies relationship weights into
	// adjacency entries (D18; file header weightCopy = 1): relationship types
	// are then created with 24-byte entries, else 16-byte entries.
	WeightCopy bool
}

// TokenStore persists the tokens of one paged store (§12.2, D22) and caches
// them in RAM.
//
// TokenStore is safe for concurrent use by any number of goroutines. Cache
// hits of [TokenStore.Lookup], [TokenStore.Resolve] and [TokenStore.Token]
// are lock-free (atomic pointer loads in a hash table or an id directory); misses read
// the B+trees, which never block writers. [TokenStore.Create] of a new name
// serialises with the other creations of the same kind only. The store
// assumes it is the only writer of the TOKENS and TOKEN_NAMES trees and of
// the token high-water slots of index.bin's meta page.
type TokenStore struct {
	env    sysEnv
	tokens *btree.Tree
	names  *btree.Tree
	chains *ChainStore
	acct   *memtrack.Account
	seed   maphash.Seed
	closed atomic.Bool
	relEB  uint8
	bufs   sync.Pool
	kinds  [tokenKinds]tokenKindState
}

// tokenKindState is the per-kind state of a TokenStore.
type tokenKindState struct {
	// sem serialises the creations of the kind (capacity 1); waits honour
	// ctx. Lookups never take it.
	sem chan struct{}
	// hw mirrors the kind's high-water meta slot: every id at or above
	// sysNextID(hw) was never allocated.
	hw    atomic.Uint64
	cache tokenCache
}

// tokenBuf is the per-call scratch of a lookup: a value copy.
type tokenBuf struct {
	val []byte
	key []byte
}

// NewTokenStore returns the token store over cfg. It opens (creating them on
// first use) the TOKENS and TOKEN_NAMES trees and reads the three high-water
// slots of index.bin's meta page; it reads no token.
func NewTokenStore(ctx context.Context, cfg TokenStoreConfig) (*TokenStore, error) {
	env := sysEnv{pager: cfg.Pager, frames: cfg.Frames, arena: cfg.Arena, logger: cfg.Logger, wal: cfg.WAL}
	if err := env.validate("token store"); err != nil {
		return nil, err
	}
	if cfg.Dir == nil || cfg.Chains == nil {
		return nil, fmt.Errorf("%w: token store needs a B+tree directory and a chain store", ErrInvalidConfig)
	}
	tokens, err := sysOpenTree(ctx, cfg.Dir, btree.TreeTokens)
	if err != nil {
		return nil, err
	}
	names, err := sysOpenTree(ctx, cfg.Dir, btree.TreeTokenNames)
	if err != nil {
		return nil, err
	}
	var hw [tokenKinds]uint64
	slots := []int{TokenLabel.metaSlot(), TokenRelType.metaSlot(), TokenPropKey.metaSlot()}
	if err := env.readMetaSlots(ctx, slots, hw[:]); err != nil {
		return nil, err
	}
	s := &TokenStore{
		env:    env,
		tokens: tokens,
		names:  names,
		chains: cfg.Chains,
		acct:   cfg.Acct,
		seed:   maphash.MakeSeed(),
		relEB:  tokenEntryBytes,
	}
	if cfg.WeightCopy {
		s.relEB = tokenEntryBytesWeight
	}
	s.bufs.New = func() any { return new(tokenBuf) }
	for i := range s.kinds {
		if hw[i] > uint64(MaxTokenID)+1 {
			return nil, sysMetaCorrupt("token high-water above the token id range")
		}
		s.kinds[i].sem = make(chan struct{}, 1)
		s.kinds[i].hw.Store(hw[i])
	}
	return s, nil
}

// buf takes a scratch buffer from the pool.
func (s *TokenStore) buf() *tokenBuf {
	b, ok := s.bufs.Get().(*tokenBuf)
	if !ok {
		b = new(tokenBuf)
	}
	return b
}

// check validates the kind and the store state.
func (s *TokenStore) check(kind TokenKind) (*tokenKindState, error) {
	if !kind.Valid() {
		return nil, fmt.Errorf("%w: kind %d", ErrInvalidToken, uint8(kind))
	}
	if s.closed.Load() {
		return nil, ErrTokenStoreClosed
	}
	return &s.kinds[kind-1], nil
}

// Lookup returns the id of the token kind/name and true, or false when no
// such token exists. A cache hit is lock-free and allocates nothing; a miss
// reads TOKEN_NAMES and TOKENS (and the name's chain when long) and fills the
// cache. Errors: ErrInvalidToken for an invalid kind, ErrTokenStoreClosed,
// corruption (pagefile.ErrCorrupt), page-cache errors and ctx's error.
func (s *TokenStore) Lookup(ctx context.Context, kind TokenKind, name string) (uint32, bool, error) {
	ks, err := s.check(kind)
	if err != nil {
		return 0, false, err
	}
	if id, ok := ks.cache.lookup(s.seed, name); ok {
		return id, true, nil
	}
	tok, ok, err := s.lookupTree(ctx, kind, name)
	if err != nil || !ok {
		return 0, false, err
	}
	ks.cache.fill(s.acct, s.seed, tok)
	return tok.ID, true, nil
}

// Resolve returns the name of token kind/id and true, or false when id was
// never allocated. Hits and errors are those of [TokenStore.Token].
func (s *TokenStore) Resolve(ctx context.Context, kind TokenKind, id uint32) (string, bool, error) {
	tok, ok, err := s.Token(ctx, kind, id)
	return tok.Name, ok, err
}

// Token returns token kind/id and true, or false when id was never allocated.
// A cache hit is lock-free and allocates nothing; a miss reads TOKENS (and the
// name's chain when long) and fills the cache. Errors are those of
// [TokenStore.Lookup].
func (s *TokenStore) Token(ctx context.Context, kind TokenKind, id uint32) (Token, bool, error) {
	ks, err := s.check(kind)
	if err != nil {
		return Token{}, false, err
	}
	if id < FirstTokenID || uint64(id) >= sysNextID(ks.hw.Load()) {
		return Token{}, false, nil
	}
	if tok, ok := ks.cache.token(kind, id); ok {
		return tok, true, nil
	}
	tok, ok, err := s.readToken(ctx, kind, id)
	if err != nil || !ok {
		return Token{}, false, err
	}
	ks.cache.fill(s.acct, s.seed, tok)
	return tok, true, nil
}

// Create returns the id of token kind/name, creating the token when it does
// not exist: one redo-only SYS TOKEN_CREATE record (§12.2, §14.5) inserts its
// TOKENS and TOKEN_NAMES entries and advances the kind's high-water meta slot.
// A created token is never removed, whatever happens to the transaction that
// asked for it (D22). The record is not forced: a commit that uses the token
// forces the WAL past it.
//
// A name longer than [TokenNameInlineMaxBytes] is first written to an
// overflow chain by system records; if Create then fails, or the process
// stops before the TOKEN_CREATE record is durable, those chain pages stay
// allocated and unreferenced.
//
// Errors: ErrInvalidToken (kind, length, UTF-8), ErrTokenSpace,
// ErrTokenCollision, ErrTokenStoreClosed, corruption, page-cache, allocator
// and WAL errors, and ctx's error. On error no token was created.
func (s *TokenStore) Create(ctx context.Context, kind TokenKind, name string) (uint32, error) {
	ks, err := s.check(kind)
	if err != nil {
		return 0, err
	}
	if err := value.CheckToken(kind.String(), name); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	if !utf8.ValidString(name) {
		return 0, fmt.Errorf("%w: %s name is not valid UTF-8", ErrInvalidToken, kind)
	}
	if id, ok, err := s.Lookup(ctx, kind, name); err != nil || ok {
		return id, err
	}
	select {
	case ks.sem <- struct{}{}:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	defer func() { <-ks.sem }()

	// The trees are authoritative: another creator may have finished between
	// the miss above and the semaphore.
	tok, ok, err := s.lookupTree(ctx, kind, name)
	if err != nil {
		return 0, err
	}
	if ok {
		ks.cache.fill(s.acct, s.seed, tok)
		return tok.ID, nil
	}
	hw := ks.hw.Load()
	next := sysNextID(hw)
	if next > uint64(MaxTokenID) {
		return 0, fmt.Errorf("%w: %s", ErrTokenSpace, kind)
	}
	tok = Token{Name: name, ID: uint32(next), Kind: kind}
	if kind == TokenRelType {
		tok.EntryBytes = s.relEB
		tok.DenseThreshold = uint16((pagefile.InlineAdjBudgetBytes - tokenGroupHeaderBytes) / int(s.relEB)) //nolint:gosec // G115: at most 255
	}
	if err := s.create(ctx, tok, hw, next+1); err != nil {
		return 0, err
	}
	ks.hw.Store(next + 1)
	ks.cache.fill(s.acct, s.seed, tok)
	return tok.ID, nil
}

// create writes the TOKEN_CREATE record of tok, advancing the kind's
// high-water slot from hw to newHW.
func (s *TokenStore) create(ctx context.Context, tok Token, hw, newHW uint64) error {
	var chain ChainRef
	long := len(tok.Name) > TokenNameInlineMaxBytes
	if long {
		var err error
		chain, err = s.chains.writeSystemChain(ctx, s.env.wal, tokenChainOwner(tok.Kind, tok.ID), []byte(tok.Name))
		if err != nil {
			return err
		}
	}
	tkey := tokenKey(tok.Kind, tok.ID)
	tval := appendTokenValue(make([]byte, 0, TokenValueHeaderBytes+min(len(tok.Name), TokenNameInlineMaxBytes)+ChainRefBytes), tok, chain, long)
	nkey, oversize := tokenNameKey(nil, tok.Kind, tok.Name, tok.ID)
	var nval [tokenNamesValueBytes]byte
	binary.LittleEndian.PutUint32(nval[:], tok.ID)
	nentry := btree.Entry{Key: nkey, Value: nval[:]}
	if oversize {
		nentry.Flags = btree.FlagOversize
	}

	var cr wal.Credits
	if err := s.env.wal.AcquireCredits(ctx, &cr, sysRecordCredits); err != nil {
		return err
	}
	defer s.env.wal.ReleaseCredits(&cr)
	// Make the meta page resident while holding nothing (§15.1); the latch
	// path faults it again if it is evicted meanwhile.
	if _, err := s.env.pager.Fault(ctx, pagefile.FileKindIndex, pagefile.MetaPageNo); err != nil {
		return err
	}
	var body [8]byte
	body[0] = byte(tok.Kind)
	binary.LittleEndian.PutUint32(body[4:], tok.ID)
	lg := &tokenCreateLog{
		ctx:     ctx,
		env:     &s.env,
		names:   s.names,
		entry:   nentry,
		credits: &cr,
		slot:    tok.Kind.metaSlot(),
		want:    hw,
		newHW:   newHW,
		main:    wal.AppendSysMain(nil, wal.SysTokenCreate, body[:]),
	}
	err := s.tokens.Insert(ctx, btree.Entry{Key: tkey[:], Value: tval}, lg)
	switch {
	case err == nil:
		return nil
	case lg.nameExists:
		return fmt.Errorf("%w: %s %d: %w", ErrTokenCollision, tok.Kind, tok.ID, pagefile.ErrCorrupt)
	case errors.Is(err, btree.ErrKeyExists):
		return &pagefile.CorruptError{File: pagefile.FileKindIndex, Reason: "TOKENS entry exists above the token high-water"}
	default:
		return err
	}
}

// tokenCreateLog is the [btree.Logger] of a TOKEN_CREATE record: the TOKENS
// leaf change (outer), then — from inside its LogLeaf — the TOKEN_NAMES
// insert (inner, the higher tree id, as btree's nesting rule requires), then
// the META_SET of the kind's high-water, all in one SYS record.
type tokenCreateLog struct {
	ctx        context.Context //nolint:containedctx // the btree.Logger callback carries the caller's ctx to the nested insert
	env        *sysEnv
	names      *btree.Tree
	credits    *wal.Credits
	main       []byte
	entry      btree.Entry
	outer      pagecache.PageChange
	buf        pagecache.LogBuffer
	ops        wal.OpBuffer
	changes    [3]pagecache.PageChange
	want       uint64
	newHW      uint64
	slot       int
	inner      bool
	nameExists bool
}

// HeldCredits implements [btree.CreditHolder]: a split of TOKENS before the
// outer leaf change yields the record's credits (FINDING 4652 on task 3436).
// The nested TOKEN_NAMES insert runs under the outer leaf's latch, where
// credits must not be re-acquired, so it reports none.
func (l *tokenCreateLog) HeldCredits() *wal.Credits {
	if l.inner {
		return nil
	}
	return l.credits
}

// LogLeaf implements [btree.Logger].
func (l *tokenCreateLog) LogLeaf(c pagecache.PageChange) error {
	if !l.inner {
		l.inner = true
		l.outer = c
		err := l.names.Insert(l.ctx, l.entry, l)
		l.inner = false
		l.outer = pagecache.PageChange{}
		if errors.Is(err, btree.ErrKeyExists) {
			l.nameExists = true
		}
		return err
	}
	me, mc, err := l.env.setMeta(l.ctx, l.slot, l.want, l.newHW, &l.ops)
	if err != nil {
		return err
	}
	logged := false
	defer me.done(&logged)
	l.changes = [3]pagecache.PageChange{l.outer, c, mc}
	rec := pagecache.PageRecord{Type: wal.RecSys, Main: l.main, Changes: l.changes[:]}
	_, err = l.env.logger.LogWith(l.credits, &l.buf, &rec)
	logged = err == nil
	l.changes = [3]pagecache.PageChange{}
	return err
}

// lookupTree resolves kind/name through TOKEN_NAMES, rechecking the name
// through TOKENS.
func (s *TokenStore) lookupTree(ctx context.Context, kind TokenKind, name string) (Token, bool, error) {
	if len(name) > value.MaxTokenLen {
		return Token{}, false, nil
	}
	if 1+len(name) > btree.MaxKeyBytes {
		return s.lookupOversize(ctx, kind, name)
	}
	b := s.buf()
	defer s.bufs.Put(b)
	key, _ := tokenNameKey(b.key[:0], kind, name, 0)
	b.key = key
	v, flags, found, err := s.names.Get(ctx, key, b.val[:0])
	b.val = v[:0]
	if err != nil || !found {
		return Token{}, false, err
	}
	if flags&btree.FlagOversize != 0 {
		// Long keys start with kind | 0x80: a short key never carries the
		// flag.
		return Token{}, false, &pagefile.CorruptError{File: pagefile.FileKindIndex, Reason: "short TOKEN_NAMES key carries the oversize flag"}
	}
	id, err := decodeTokenNamesValue(v, flags)
	if err != nil {
		return Token{}, false, err
	}
	tok, ok, err := s.readToken(ctx, kind, id)
	if err != nil {
		return Token{}, false, err
	}
	if !ok || tok.Name != name {
		return Token{}, false, &pagefile.CorruptError{File: pagefile.FileKindIndex, Reason: "TOKEN_NAMES entry does not match its TOKENS entry"}
	}
	return tok, true, nil
}

// lookupOversize resolves a long name: every TOKEN_NAMES entry in the D21
// form with the name's prefix and hash is a candidate, rechecked through
// TOKENS (§12.6).
func (s *TokenStore) lookupOversize(ctx context.Context, kind TokenKind, name string) (Token, bool, error) {
	lo := tokenOversizePrefix(make([]byte, 0, tokenOversizeKeyBytes), kind, name)
	hi := tokenPrefixSuccessor(lo)
	c := s.names.Seek(ctx, lo, hi)
	defer c.Close()
	for c.Next() {
		if c.Flags()&btree.FlagOversize == 0 || len(c.Key()) != tokenOversizeKeyBytes {
			return Token{}, false, &pagefile.CorruptError{File: pagefile.FileKindIndex, Reason: "long TOKEN_NAMES key without the oversize form"}
		}
		id, err := decodeTokenNamesValue(c.Value(), c.Flags())
		if err != nil {
			return Token{}, false, err
		}
		tok, ok, err := s.readToken(ctx, kind, id)
		if err != nil {
			return Token{}, false, err
		}
		if !ok {
			return Token{}, false, &pagefile.CorruptError{File: pagefile.FileKindIndex, Reason: "TOKEN_NAMES entry names a missing token"}
		}
		if tok.Name == name {
			return tok, true, nil
		}
	}
	return Token{}, false, c.Err()
}

// readToken reads token kind/id from TOKENS.
func (s *TokenStore) readToken(ctx context.Context, kind TokenKind, id uint32) (Token, bool, error) {
	b := s.buf()
	defer s.bufs.Put(b)
	key := tokenKey(kind, id)
	v, flags, found, err := s.tokens.Get(ctx, key[:], b.val[:0])
	b.val = v[:0]
	if err != nil || !found {
		return Token{}, false, err
	}
	if flags != 0 {
		return Token{}, false, corrupt("TOKENS entry carries entry flags")
	}
	tok, err := s.decodeToken(ctx, kind, id, v)
	if err != nil {
		return Token{}, false, err
	}
	return tok, true, nil
}

// decodeToken decodes the TOKENS value v of kind/id, reading the name's chain
// when it has one.
func (s *TokenStore) decodeToken(ctx context.Context, kind TokenKind, id uint32, v []byte) (Token, error) {
	tv, err := decodeTokenValue(kind, v)
	if err != nil {
		return Token{}, err
	}
	tok := Token{ID: id, Kind: kind, DenseThreshold: tv.threshold, EntryBytes: tv.entryBytes}
	if !tv.chained {
		tok.Name = string(tv.inline)
		return tok, nil
	}
	name, err := s.chains.ReadChain(ctx, tv.chain, tokenChainOwner(kind, id), make([]byte, 0, ChainPayloadBytes))
	if err != nil {
		return Token{}, err
	}
	if uint64(len(name)) != tv.chain.Total {
		return Token{}, corrupt("token name chain length differs from its reference")
	}
	tok.Name = string(name)
	return tok, nil
}

// All yields every token of kind in ascending id order, read from TOKENS (the
// cache is neither used nor filled). Iteration stops at the first error,
// which is yielded with a zero Token. The iterator holds no latch between
// tokens; tokens created during the iteration may or may not be seen.
func (s *TokenStore) All(ctx context.Context, kind TokenKind) iter.Seq2[Token, error] {
	return func(yield func(Token, error) bool) {
		if _, err := s.check(kind); err != nil {
			yield(Token{}, err)
			return
		}
		c := s.tokens.Seek(ctx, []byte{byte(kind)}, []byte{byte(kind) + 1})
		defer c.Close()
		var val []byte
		for c.Next() {
			k := c.Key()
			if len(k) != tokenKeyBytes || TokenKind(k[0]) != kind || c.Flags() != 0 {
				yield(Token{}, corrupt("TOKENS key malformed"))
				return
			}
			id := binary.BigEndian.Uint32(k[1:])
			val = append(val[:0], c.Value()...)
			tok, err := s.decodeToken(ctx, kind, id, val)
			if err != nil {
				yield(Token{}, err)
				return
			}
			if !yield(tok, nil) {
				return
			}
		}
		if err := c.Err(); err != nil {
			yield(Token{}, err)
		}
	}
}

// Close drops the cache and returns its reservation to the account. Every
// later call fails with ErrTokenStoreClosed. Close is idempotent; the trees,
// page cache and WAL stay open (their owner closes them).
func (s *TokenStore) Close() {
	if s.closed.Swap(true) {
		return
	}
	for i := range s.kinds {
		s.kinds[i].cache.reset(s.acct)
	}
}

// tokenKey returns the TOKENS key of kind/id: kind u8 ‖ tokenID u32 BE.
func tokenKey(kind TokenKind, id uint32) [tokenKeyBytes]byte {
	var k [tokenKeyBytes]byte
	k[0] = byte(kind)
	binary.BigEndian.PutUint32(k[1:], id)
	return k
}

// tokenChainOwner returns the owner id of the name chain of kind/id.
func tokenChainOwner(kind TokenKind, id uint32) uint64 {
	return uint64(kind)<<32 | uint64(id)
}

// tokenNameKey appends the TOKEN_NAMES key of kind/name to dst: kind ‖ name,
// or, when kind ‖ name exceeds btree.MaxKeyBytes (reported by oversize), the
// long form (kind | 0x80) ‖ name[0:255] ‖ SHA-256(kind ‖ name)[0:16] ‖ id u64
// BE (§12.1 as amended by sprint 382 DECISION 543).
func tokenNameKey(dst []byte, kind TokenKind, name string, id uint32) (key []byte, oversize bool) {
	if 1+len(name) <= btree.MaxKeyBytes {
		dst = append(dst, byte(kind))
		return append(dst, name...), false
	}
	dst = tokenOversizePrefix(dst, kind, name)
	return binary.BigEndian.AppendUint64(dst, uint64(id)), true
}

// tokenOversizePrefix appends (kind | 0x80) ‖ name[0:255] ‖
// SHA-256(kind ‖ name)[0:16] to dst; name is longer than 255 bytes.
func tokenOversizePrefix(dst []byte, kind TokenKind, name string) []byte {
	dst = append(dst, byte(kind)|tokenLongKeyBit)
	dst = append(dst, name[:pagefile.IndexPrefixBytes-1]...)
	h := sha256.New()
	_, _ = h.Write([]byte{byte(kind)}) // a hash.Hash Write never fails
	_, _ = h.Write([]byte(name))       // a hash.Hash Write never fails
	var sum [sha256.Size]byte
	return append(dst, h.Sum(sum[:0])[:pagefile.IndexHashBytes]...)
}

// tokenPrefixSuccessor returns the smallest key greater than every key that starts
// with p, or nil when there is none (p is all 0xFF).
func tokenPrefixSuccessor(p []byte) []byte {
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

// appendTokenValue appends the TOKENS value of tok to dst (§12.2): the
// 16-byte header, then the name, or its chain reference when chained.
func appendTokenValue(dst []byte, tok Token, chain ChainRef, chained bool) []byte {
	var h [TokenValueHeaderBytes]byte
	binary.LittleEndian.PutUint32(h[0:], uint32(len(tok.Name))) //nolint:gosec // G115: len <= value.MaxTokenLen
	if chained {
		binary.LittleEndian.PutUint16(h[4:], tokenFlagNameChain)
	}
	binary.LittleEndian.PutUint16(h[6:], tok.DenseThreshold)
	h[8] = tok.EntryBytes
	dst = append(dst, h[:]...)
	if chained {
		return AppendChainRef(dst, chain)
	}
	return append(dst, tok.Name...)
}

// tokenValue is a decoded TOKENS value.
type tokenValue struct {
	inline     []byte
	chain      ChainRef
	threshold  uint16
	entryBytes uint8
	chained    bool
}

// decodeTokenValue decodes and checks a TOKENS value of kind (§12.2, §1.4).
func decodeTokenValue(kind TokenKind, v []byte) (tokenValue, error) {
	if len(v) < TokenValueHeaderBytes {
		return tokenValue{}, corrupt("TOKENS value shorter than its header")
	}
	n := binary.LittleEndian.Uint32(v[0:])
	flags := binary.LittleEndian.Uint16(v[4:])
	tv := tokenValue{threshold: binary.LittleEndian.Uint16(v[6:]), entryBytes: v[8]}
	for _, b := range v[9:TokenValueHeaderBytes] {
		if b != 0 {
			return tokenValue{}, corrupt("TOKENS value reserved bytes not zero")
		}
	}
	if flags&^tokenFlagNameChain != 0 {
		return tokenValue{}, corrupt("TOKENS value unknown flags")
	}
	if kind == TokenRelType {
		if tv.entryBytes != tokenEntryBytes && tv.entryBytes != tokenEntryBytesWeight {
			return tokenValue{}, corrupt("relationship-type token entry size invalid")
		}
		if int(tv.threshold) != (pagefile.InlineAdjBudgetBytes-tokenGroupHeaderBytes)/int(tv.entryBytes) {
			return tokenValue{}, corrupt("relationship-type token threshold inconsistent with its entry size")
		}
	} else if tv.threshold != 0 || tv.entryBytes != 0 {
		return tokenValue{}, corrupt("non-relationship token carries adjacency fields")
	}
	rest := v[TokenValueHeaderBytes:]
	if n > value.MaxTokenLen {
		return tokenValue{}, corrupt("token name length above the token limit")
	}
	if flags&tokenFlagNameChain != 0 {
		if len(rest) != ChainRefBytes || n <= TokenNameInlineMaxBytes {
			return tokenValue{}, corrupt("chained TOKENS value malformed")
		}
		ref, err := DecodeChainRef(rest)
		if err != nil {
			return tokenValue{}, err
		}
		if ref.Total != uint64(n) {
			return tokenValue{}, corrupt("token name chain length differs from nameBytes")
		}
		tv.chain, tv.chained = ref, true
		return tv, nil
	}
	if uint64(len(rest)) != uint64(n) || n > TokenNameInlineMaxBytes {
		return tokenValue{}, corrupt("inline TOKENS value length differs from nameBytes")
	}
	tv.inline = rest
	return tv, nil
}

// decodeTokenNamesValue decodes a TOKEN_NAMES value: tokenID u32, reserved
// u32 zero; the id must be a valid token id.
func decodeTokenNamesValue(v []byte, flags btree.EntryFlags) (uint32, error) {
	if len(v) != tokenNamesValueBytes || flags&^btree.FlagOversize != 0 {
		return 0, corrupt("TOKEN_NAMES value malformed")
	}
	id := binary.LittleEndian.Uint32(v[0:])
	if binary.LittleEndian.Uint32(v[4:]) != 0 || id < FirstTokenID || id > MaxTokenID {
		return 0, corrupt("TOKEN_NAMES value names an invalid token id")
	}
	return id, nil
}

// Token cache (task 3417; growth, rmp #4066): per kind, two tables that grow in place.
//
//   - names is an open-addressed hash table of pointers to immutable entries, with
//     linear probing. It has no more than three entries for each four slots, so a
//     probe always meets an empty slot; nothing is ever removed from it.
//   - ids is a directory of chunks of tokenChunkIDs slots. A chunk is made when its
//     first id is cached, so a few ids of a store with many cost their chunks and 8
//     bytes of directory for each chunk below the largest one. A slot is written once,
//     before its flag is set.
//
// A fill writes one slot in each table. A table that is full is replaced by one at
// least twice as large, which copies pointers only: n fills copy O(n) of them together.
// Before, a fill copied the 64th part of the cached names.
const (
	tokenChunkBits = 6
	// tokenChunkIDs is the number of ids of a chunk.
	tokenChunkIDs  = 1 << tokenChunkBits
	tokenChunkMask = tokenChunkIDs - 1
	// tokenMinNames is the size of the first name table, a power of two.
	tokenMinNames = 16
	// tokenPtrBytes is the size of one slot of the name table and of the directory.
	tokenPtrBytes = 8
	// tokenEntryRAMBytes and tokenSlotBytes are the sizes of a tokenEntry and of a
	// tokenSlot without the bytes of the name, which they share.
	tokenEntryRAMBytes = 32
	tokenSlotBytes     = 24
)

// tokenEntry is one cached name. It is immutable once published.
type tokenEntry struct {
	name string
	hash uint64
	id   uint32
}

// tokenSlot is one cached id. The fields other than ok are written once, before ok is
// set, and read only after it was seen set.
type tokenSlot struct {
	name       string
	ok         atomic.Bool
	threshold  uint16
	entryBytes uint8
}

// tokenNames is a name table: its length is a power of two.
type tokenNames []atomic.Pointer[tokenEntry]

// tokenChunk holds the slots of tokenChunkIDs successive ids.
type tokenChunk [tokenChunkIDs]tokenSlot

// tokenDir is the directory of the chunks, indexed by id / tokenChunkIDs.
type tokenDir []atomic.Pointer[tokenChunk]

// tokenCache is the RAM cache of one token kind. Reads take no lock and allocate
// nothing: they load the table and probe it. A replaced table stays complete for
// the readers that hold it; what is cached later they miss, and read from the
// trees. Fills are serialised by mu.
type tokenCache struct {
	names atomic.Pointer[tokenNames]
	ids   atomic.Pointer[tokenDir]

	mu      sync.Mutex
	n       int   // entries in names
	charged int64 // bytes reserved in the account
	closed  bool
}

// lookup returns the cached id of name.
func (c *tokenCache) lookup(seed maphash.Seed, name string) (uint32, bool) {
	t := c.names.Load()
	if t == nil {
		return 0, false
	}
	h := maphash.String(seed, name)
	mask := uint64(len(*t) - 1) //nolint:gosec // G115: a length
	for i := h & mask; ; i = (i + 1) & mask {
		e := (*t)[i].Load()
		if e == nil {
			return 0, false
		}
		if e.hash == h && e.name == name {
			return e.id, true
		}
	}
}

// slot returns the slot of id when it is cached, or nil.
func (c *tokenCache) slot(id uint32) *tokenSlot {
	d := c.ids.Load()
	if d == nil {
		return nil
	}
	i := int(id >> tokenChunkBits)
	if i >= len(*d) {
		return nil
	}
	ch := (*d)[i].Load()
	if ch == nil {
		return nil
	}
	if s := &ch[id&tokenChunkMask]; s.ok.Load() {
		return s
	}
	return nil
}

// token returns the cached token kind/id.
func (c *tokenCache) token(kind TokenKind, id uint32) (Token, bool) {
	s := c.slot(id)
	if s == nil {
		return Token{}, false
	}
	return Token{Name: s.name, ID: id, Kind: kind, DenseThreshold: s.threshold, EntryBytes: s.entryBytes}, true
}

// fill caches tok, charging acct for the entry and for what the tables grow. A
// refused reservation leaves the cache unchanged (the token is served uncached). The
// id is published before the name, so an id found by lookup always resolves.
func (c *tokenCache) fill(acct *memtrack.Account, seed maphash.Seed, tok Token) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.slot(tok.ID) != nil {
		return
	}
	names := c.names.Load()
	size, grown := 0, tokenMinNames
	if names != nil {
		size, grown = len(*names), len(*names)
	}
	if c.n+1 > grown/4*3 {
		grown *= 2
	}
	dir, i := c.ids.Load(), int(tok.ID>>tokenChunkBits)
	chunks, dirGrown := 0, 0
	if dir != nil {
		chunks, dirGrown = len(*dir), len(*dir)
	}
	if i >= chunks {
		dirGrown = max(i+1, 2*chunks)
	}
	newChunk := i >= chunks || (*dir)[i].Load() == nil
	cost := int64(tokenEntryRAMBytes + len(tok.Name) + (grown-size+dirGrown-chunks)*tokenPtrBytes)
	if newChunk {
		cost += tokenChunkIDs * tokenSlotBytes
	}
	if acct != nil && acct.Reserve(cost) != nil {
		return
	}
	c.charged += cost

	if dirGrown != chunks {
		d := make(tokenDir, dirGrown)
		for j := range chunks {
			d[j].Store((*dir)[j].Load())
		}
		c.ids.Store(&d)
		dir = &d
	}
	if newChunk {
		(*dir)[i].Store(new(tokenChunk))
	}
	if grown != size {
		t := make(tokenNames, grown)
		for j := range size {
			if e := (*names)[j].Load(); e != nil {
				t.put(e)
			}
		}
		c.names.Store(&t)
		names = &t
	}
	name := strings.Clone(tok.Name)
	s := &(*dir)[i].Load()[tok.ID&tokenChunkMask]
	s.name, s.threshold, s.entryBytes = name, tok.DenseThreshold, tok.EntryBytes
	s.ok.Store(true)
	names.put(&tokenEntry{name: name, hash: maphash.String(seed, name), id: tok.ID})
	c.n++
}

// put stores e in the first empty slot of its probe sequence. The caller holds the
// mutex of the cache, and the table has an empty slot.
func (t tokenNames) put(e *tokenEntry) {
	mask := uint64(len(t) - 1) //nolint:gosec // G115: a length
	i := e.hash & mask
	for t[i].Load() != nil {
		i = (i + 1) & mask
	}
	t[i].Store(e)
}

// reset empties the cache for good and returns its reservation to acct.
func (c *tokenCache) reset(acct *memtrack.Account) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.names.Store(nil)
	c.ids.Store(nil)
	c.n = 0
	if acct != nil {
		acct.Release(c.charged)
	}
	c.charged = 0
}

// writeSystemChain writes data as a chain owned by owner with redo-only
// system records (one SYS OVF_WRITE per page, txid 0, §14.5): the chain page's
// INIT and the space-map MAP_SET in one record, without a CHAINALLOC undo
// record. It serves data that is never rolled back — the names of tokens,
// whose creation is never undone (D22). Pages are written last first, as
// [ChainStore.WriteChain] writes them. A failure leaves the pages written so
// far allocated and unreferenced.
func (s *ChainStore) writeSystemChain(ctx context.Context, w *wal.Writer, owner uint64, data []byte) (ChainRef, error) {
	total := uint64(len(data))
	if total == 0 || total > MaxValueBytes {
		return ChainRef{}, invalid("chain length out of range")
	}
	sc := s.scratch()
	defer s.pool.Put(sc)
	n := ChainPages(total)
	var next uint64
	for i := n; i > 0; i-- {
		start := (i - 1) * ChainPayloadBytes
		end := min(start+ChainPayloadBytes, total)
		var pageTotal uint64
		if i == 1 {
			pageTotal = total
		}
		payload := data[start:end]
		var cr wal.Credits
		if err := w.AcquireCredits(ctx, &cr, sysRecordCredits); err != nil {
			return ChainRef{}, err
		}
		page, err := s.alloc.Alloc(ctx, 0, func(a pagefile.Allocation) error {
			return s.writeSystemChainPage(ctx, sc, &cr, a, owner, next, pageTotal, payload)
		})
		w.ReleaseCredits(&cr)
		if err != nil {
			return ChainRef{}, err
		}
		next = page
	}
	ptr, ok := MakePagePtr(next, 0)
	if !ok {
		return ChainRef{}, chainCorrupt(next, "allocated page exceeds the PagePtr range")
	}
	return ChainRef{Ptr: ptr, Total: total}, nil
}

// writeSystemChainPage is the allocator's apply step for one system chain
// page: bind the new page, initialise it, mark it ALLOCATED in the space map
// and log both in one SYS OVF_WRITE record with the credits cr.
func (s *ChainStore) writeSystemChainPage(ctx context.Context, sc *chainScratch, cr *wal.Credits, a pagefile.Allocation, owner, next, total uint64, payload []byte) error {
	// Make the space-map page resident while holding nothing (§15.1).
	if _, err := s.pager.Fault(ctx, pagefile.FileKindProps, a.MapPage); err != nil {
		return err
	}
	f, err := s.pager.NewPage(ctx, pagefile.FileKindProps, a.Page)
	if err != nil {
		return err
	}
	defer s.frames.ExclusiveRelease(f)
	mf, err := s.latchExclusive(ctx, pagefile.FileKindProps, a.MapPage)
	if err != nil {
		return err
	}
	defer s.frames.ExclusiveRelease(mf)
	word, shift, ok := pagefile.SpaceMapField(a.PageInGroup)
	if !ok {
		return chainCorrupt(a.MapPage, "space-map field out of range")
	}
	mwords := s.arena.Words(mf)
	mw := atomic.LoadUint64(&mwords[word])
	if pagefile.SpaceCodeAt(mw, shift) != pagefile.SpaceFree {
		return chainCorrupt(a.MapPage, "allocated chain page is not FREE in the space map")
	}
	lower := encodeChainPage(sc, owner, next, total, payload)
	ops := &sc.ops
	s.logger.ResetOps(&ops[0])
	ops[0].Init(uint8(pagefile.PageTypeOverflow), owner, sc.page[pagefile.PageHeaderBytes:ChainHeaderBytes+len(payload)])
	ops[0].Hdr(lower, pagefile.PageSize, 0)
	chainOps, err := ops[0].Bytes()
	if err != nil {
		return err
	}
	s.logger.ResetOps(&ops[1])
	ops[1].MapSet(a.PageInGroup, uint8(pagefile.SpaceAllocated))
	mapOps, err := ops[1].Bytes()
	if err != nil {
		return err
	}

	// Apply: the chain page with atomic word stores (§1.3), then the
	// space-map field.
	s.logger.BeginChange(f)
	s.arena.StoreWords(f, 0, sc.words[:])
	s.logger.BeginChange(mf)
	atomic.StoreUint64(&mwords[word], pagefile.WithSpaceCode(mw, shift, pagefile.SpaceAllocated))

	sc.main = wal.AppendSysMain(sc.main[:0], wal.SysOvfWrite, nil)
	changes := sc.changes[:2]
	changes[0] = pagecache.PageChange{Frame: f, Ops: chainOps, WillInit: true}
	changes[1] = pagecache.PageChange{Frame: mf, Ops: mapOps}
	rec := pagecache.PageRecord{Type: wal.RecSys, Main: sc.main, Changes: changes}
	_, err = s.logger.LogWith(cr, &sc.log, &rec)
	return err
}
