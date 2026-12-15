package record

import (
	"encoding/binary"
	"fmt"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// bulkenc.go — the record encoders of the paged bulk builder (store/bulk,
// sprint 382 task 3462). The builder writes a new store's pages directly,
// without transactions, undo records or per-record WAL records, so it needs
// the byte-exact encoders that the transactional stores of this package keep
// private. Every helper here wraps the encoder the transactional path uses,
// so a bulk-built record and a transactionally written one are the same
// bytes (docs/storage-format-v1.md §8–§12). Nothing here latches, logs or
// reads a page.

// EncodeNodeSlot builds the 16 words of an in-use node slot (§8.2): header h,
// descriptor d and either the inline body (h without [FlagHasDyn], body of at
// most [NodeInlineBodyBytes] bytes) or the run reference dynRef (h with
// [FlagHasDyn]). It fails with [ErrInvalidNode] when h is not in use, when an
// inline body exceeds the slot or does not match d, or when dynRef is not a
// run reference.
func EncodeNodeSlot(w *[NodeSlotWords]uint64, h Header, d NodeDescriptor, body []byte, dynRef PagePtr) error {
	switch {
	case !h.InUse():
		return fmt.Errorf("%w: node slot header not in use", ErrInvalidNode)
	case int(d.BodyBytes) < NodeBodyHeaderBytes:
		return fmt.Errorf("%w: node body of %d bytes", ErrInvalidNode, d.BodyBytes)
	}
	if h.Flags&FlagHasDyn != 0 {
		if _, _, ok := runLocation(dynRef); !ok {
			return fmt.Errorf("%w: node dynRef is not a run reference", ErrInvalidNode)
		}
	} else if len(body) > NodeInlineBodyBytes || len(body) != int(d.BodyBytes) {
		return fmt.Errorf("%w: inline node body of %d bytes", ErrInvalidNode, len(body))
	}
	encodeNodeSlot(w, h, d, body, dynRef)
	return nil
}

// RelSlotSpec describes one relationship version for [EncodeRelSlot]. Its
// slices are borrowed for the call.
//
// A RelSlotSpec is a plain value; it is not safe for concurrent mutation.
type RelSlotSpec struct {
	// Header is the version's record header; [EncodeRelSlot] adds
	// [FlagHasDyn] when the body goes to a run.
	Header Header
	// Src and Dst are the endpoints (equal for a loop).
	Src, Dst uint64
	// Type is the relationship type id.
	Type uint32
	// Weight is the encoded weight of the store's encoding (§9.2).
	Weight []byte
	// Props is the property block ([EncodeProps]); empty when PropsChain is
	// set.
	Props []byte
	// PropsChain references a property block stored whole in a chain
	// (PROPS_CHAIN); its Ptr is 0 when the block is in Props.
	PropsChain ChainRef
}

// RelSlotImage is the slot form of a relationship built by [EncodeRelSlot]:
// the 8 slot words and, when the body does not fit the slot tail, the run
// body to store in a dynamic run (InRun), whose reference [RelSlotImage.SetRun]
// completes.
//
// A RelSlotImage is a plain value; it is not safe for concurrent mutation.
type RelSlotImage struct {
	// Body is the run body when InRun; it aliases the caller's body buffer.
	Body []byte
	// Words are the slot words (§9.1).
	Words [RelSlotWords]uint64
	// InRun reports that the body goes to a dynamic run.
	InRun bool
}

// SetRun stores the run reference of an InRun image (slot tail word 6).
func (img *RelSlotImage) SetRun(ref PagePtr) { img.Words[relTailWord] = uint64(ref) }

// EncodeRelSlot builds the slot form of s for a store of weight encoding we
// (§9.1, §9.2), exactly as the transactional relationship store encodes a new
// version: inline when the weight and the property area fit the 16-byte tail,
// else a run body appended to bodyBuf[:0] (img.Body) and [FlagHasDyn] set. It
// fails with [ErrInvalidRel] for endpoints above [MaxNodeID], a header not in
// use, a weight that does not match we, an unchained block above
// [PropBlockMaxBytes] or a chain below it, and with [ErrRelBodyTooLarge] for a
// codec weight above [MaxRelWeightBytes].
func EncodeRelSlot(we pagefile.WeightEncoding, s *RelSlotSpec, bodyBuf []byte, img *RelSlotImage) error {
	switch {
	case !s.Header.InUse():
		return fmt.Errorf("%w: relationship slot header not in use", ErrInvalidRel)
	case s.Src > MaxNodeID || s.Dst > MaxNodeID:
		return fmt.Errorf("%w: endpoint above %d", ErrInvalidRel, uint64(MaxNodeID))
	}
	if err := checkWeight(we, s.Weight); err != nil {
		return err
	}
	var e relEncoded
	if err := encodeRel(we, s.Type, s.Weight, s.Props, s.PropsChain, bodyBuf, &e); err != nil {
		return err
	}
	h := s.Header
	if e.inRun {
		h.Flags |= FlagHasDyn
	}
	*img = RelSlotImage{Body: e.body, InRun: e.inRun}
	hw := h.Words()
	copy(img.Words[:RecordHeaderWords], hw[:])
	img.Words[relSrcWord], img.Words[relDstWord] = s.Src, s.Dst
	img.Words[relInfoWord] = e.info
	img.Words[relTailWord], img.Words[relTailWord+1] = e.tail[0], e.tail[1]
	return nil
}

// DynPageImage builds the image of one dynamic page (§10.1) run by run, in a
// goroutine-local buffer: the common header with itemCount, the unit bitmap
// and the runs, packed from unit 0. The bulk builder fills one image at a time
// and writes it whole.
//
// A DynPageImage is owned by one goroutine; it is not safe for concurrent use.
type DynPageImage struct {
	words [pageWords]uint64
	page  uint64
	next  int
	runs  int
}

// Reset empties the image for page page of props.bin.
func (p *DynPageImage) Reset(page uint64) {
	p.words = [pageWords]uint64{}
	hw := dynHeaderWords()
	copy(p.words[:4], hw[:])
	p.page, p.next, p.runs = page, 0, 0
}

// Page returns the props.bin page the image is built for.
func (p *DynPageImage) Page() uint64 { return p.page }

// Runs returns the number of runs in the image.
func (p *DynPageImage) Runs() int { return p.runs }

// FreeUnits returns the number of units not yet used.
func (p *DynPageImage) FreeUnits() int { return DynUnitsPerPage - p.next }

// Words returns the page image; it is valid until the next Reset or AddRun.
func (p *DynPageImage) Words() *[pagefile.PageSize / 8]uint64 { return &p.words }

// AddRun appends a run of owner (an owner of kind kind) holding payload and
// returns its dynRef. ok is false, leaving the image unchanged, when the run
// does not fit the free units or payload exceeds [MaxRunPayloadBytes].
func (p *DynPageImage) AddRun(owner uint64, kind OwnerKind, payload []byte) (ref PagePtr, ok bool) {
	if len(payload) > MaxRunPayloadBytes || (kind != OwnerNode && kind != OwnerRel && kind != OwnerChain) {
		return 0, false
	}
	units := RunUnits(len(payload))
	if units > p.FreeUnits() {
		return 0, false
	}
	u := p.next
	hw := runHeader{owner: owner, units: units, payload: len(payload), kind: kind}.words()
	w := runWord(u)
	p.words[w], p.words[w+1] = hw[0], hw[1]
	bytesToWords(p.words[w+2:], payload)
	for i := u; i < u+units; i++ {
		p.words[dynBitmapWord+i/64] |= uint64(1) << (uint(i) % 64)
	}
	p.next += units
	p.runs++
	p.words[3] = withItemCount(p.words[3], p.runs)
	return makeRunRef(p.page, u), true
}

// ChainPageEncoder builds overflow-chain page images (§10.3) with the encoder
// of [ChainStore]. Its scratch is about two pages; reuse one encoder.
//
// A ChainPageEncoder is owned by one goroutine; it is not safe for concurrent
// use.
type ChainPageEncoder struct {
	sc chainScratch
}

// Encode builds the image of one chain page of owner: next is the following
// page (0 for the last), total the chain's length (first page only, else 0),
// payload at most [ChainPayloadBytes] bytes. The image is valid until the next
// call.
func (e *ChainPageEncoder) Encode(owner, next, total uint64, payload []byte) (*[pagefile.PageSize / 8]uint64, error) {
	if len(payload) == 0 || len(payload) > ChainPayloadBytes {
		return nil, invalid("chain page payload length out of range")
	}
	encodeChainPage(&e.sc, owner, next, total, payload)
	return &e.sc.words, nil
}

// TokenChainOwner returns the owner id of the name chain of token kind/id
// (§10.3: kind<<32 | id).
func TokenChainOwner(kind TokenKind, id uint32) uint64 { return tokenChainOwner(kind, id) }

// SchemaChainOwner returns the owner id of the text chain of schema id.
func SchemaChainOwner(id uint32) uint64 { return schemaChainOwner(id) }

// UserKeyChainOwner returns the owner id of the KEY_BY_ID chain of node id.
func UserKeyChainOwner(id uint64) uint64 { return userKeyChainOwner(id) }

// CheckTokenName validates a token name as [TokenStore.Create] does: a known
// kind, at most value.MaxTokenLen bytes, valid UTF-8. It returns an error
// wrapping [ErrInvalidToken].
func CheckTokenName(kind TokenKind, name string) error {
	if !kind.Valid() {
		return fmt.Errorf("%w: kind %d", ErrInvalidToken, kind)
	}
	if err := value.CheckToken(kind.String(), name); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	if !utf8.ValidString(name) {
		return fmt.Errorf("%w: %s name is not valid UTF-8", ErrInvalidToken, kind)
	}
	return nil
}

// TokenNameChained reports whether a TOKENS value keeps name in an overflow
// chain (NAME_CHAIN, §12.2).
func TokenNameChained(name string) bool { return len(name) > TokenNameInlineMaxBytes }

// AppendTokenKey appends the TOKENS key of kind/id (kind u8 ‖ id u32 BE).
func AppendTokenKey(dst []byte, kind TokenKind, id uint32) []byte {
	k := tokenKey(kind, id)
	return append(dst, k[:]...)
}

// AppendTokenValue appends the TOKENS value of tok (§12.2): the header, then
// the name, or chain when the name is chained ([TokenNameChained]).
func AppendTokenValue(dst []byte, tok Token, chain ChainRef) []byte {
	return appendTokenValue(dst, tok, chain, TokenNameChained(tok.Name))
}

// AppendTokenNameKey appends the TOKEN_NAMES key of kind/name for token id
// and returns it with its entry flags ([btree.FlagOversize] for the long
// form of §12.2).
func AppendTokenNameKey(dst []byte, kind TokenKind, name string, id uint32) ([]byte, btree.EntryFlags) {
	key, oversize := tokenNameKey(dst, kind, name, id)
	if oversize {
		return key, btree.FlagOversize
	}
	return key, 0
}

// AppendTokenNamesValue appends the TOKEN_NAMES value of token id: id u32,
// reserved u32 zero.
func AppendTokenNamesValue(dst []byte, id uint32) []byte {
	var v [tokenNamesValueBytes]byte
	binary.LittleEndian.PutUint32(v[:], id)
	return append(dst, v[:]...)
}

// SchemaKey returns the SCHEMA key of schema id (schemaID u32 BE).
func SchemaKey(id uint32) [4]byte { return schemaKey(id) }

// SchemaTextChained reports whether d's name and type text are kept in an
// overflow chain (TEXT_CHAIN, §12.3).
func SchemaTextChained(d *SchemaDef) bool {
	return len(d.Name)+len(d.TypeText) > SchemaTextInlineMaxBytes
}

// AppendSchemaText appends the payload of d's text chain: the name, then the
// type text.
func AppendSchemaText(dst []byte, d *SchemaDef) []byte {
	return append(append(dst, d.Name...), d.TypeText...)
}

// AppendSchemaValue appends the SCHEMA value of version h of d (§12.3): the
// record header, then the body with the texts inline, or the reference chain
// when [SchemaTextChained]. It validates d ([SchemaDef.Validate]) and h, and
// fails with [ErrInvalidSchema] for a chained definition without a chain.
func AppendSchemaValue(dst []byte, h Header, d *SchemaDef, chain ChainRef) ([]byte, error) {
	if err := d.Validate(); err != nil {
		return dst, err
	}
	if err := h.Validate(); err != nil || !h.InUse() || h.Epoch != 0 {
		return dst, fmt.Errorf("%w: SCHEMA record header", ErrInvalidSchema)
	}
	chained := SchemaTextChained(d)
	if chained && chain.Ptr.IsNull() {
		return dst, fmt.Errorf("%w: chained schema text without a chain", ErrInvalidSchema)
	}
	dst = schemaAppendHeader(dst, h)
	return appendSchemaBody(dst, d, chain, chained), nil
}

// KeyByIDInlineMaxBytes is the longest encoded user key a KEY_BY_ID value
// holds inline (§12.4); a longer key is kept in a chain ([UserKeyChainOwner])
// and the value is its 16-byte reference with [btree.FlagValueChain].
const KeyByIDInlineMaxBytes = keyByIDInlineMaxBytes

// UserKeyValueBytes is the length of an ID_BY_KEY value: the record header
// and the node id (§12.4).
const UserKeyValueBytes = userKeyValueBytes

// CheckUserKey validates an encoded user key: 1 to [MaxUserKeyBytes] bytes.
// It returns an error wrapping [ErrInvalidUserKey].
func CheckUserKey(enc []byte) error { return checkUserKey(enc) }

// AppendUserKeyTreeKey appends the ID_BY_KEY key of enc mapped to node id
// (§12.4: 0x00 ‖ enc, or the D21 long form) and returns it with its entry
// flags ([btree.FlagOversize] for the long form).
func AppendUserKeyTreeKey(dst, enc []byte, id uint64) ([]byte, btree.EntryFlags) {
	key, long := userTreeKey(dst, enc, id)
	if long {
		return key, btree.FlagOversize
	}
	return key, 0
}

// UserKeyTreePrefixBytes returns the length of the part of an ID_BY_KEY key
// shared by every entry of one encoded key: the whole key in the short form,
// the key without its node id in the long form. Two entries whose keys share
// it name the same user key.
func UserKeyTreePrefixBytes(key []byte, flags btree.EntryFlags) int {
	if flags&btree.FlagOversize != 0 && len(key) == userKeyLongBytes {
		return userKeyStripeBytes
	}
	return len(key)
}

// AppendUserKeyValue appends the ID_BY_KEY value of version h mapping to node
// id: the record header, then id u64 LE.
func AppendUserKeyValue(dst []byte, h Header, id uint64) []byte {
	var v [userKeyValueBytes]byte
	putUserKeyValue(v[:], h, id)
	return append(dst, v[:]...)
}

// KeyByIDKey returns the KEY_BY_ID key of node id (nodeID u64 BE).
func KeyByIDKey(id uint64) [8]byte { return keyByIDKey(id) }
