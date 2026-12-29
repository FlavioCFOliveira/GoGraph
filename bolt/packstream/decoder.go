package packstream

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
)

// ErrLengthExceedsInput is returned by the decoder when a length or count
// prefix declares more elements than can possibly remain in the current
// message. Inspect with [errors.Is].
//
// PackStream sizes Bytes/String payloads and List/Map/Struct collections with
// a length prefix that is up to a uint32 (~4.29e9). The 16 MiB message cap in
// [github.com/FlavioCFOliveira/GoGraph/bolt/proto.ChunkedReader] bounds the bytes a client may send, but
// it does NOT bound the allocation those bytes can *request*: a 5-byte frame
// such as 0xCE 0xFF 0xFF 0xFF 0xFF claims a ~4.29 GB Bytes payload, and a
// 5-byte List32 header claims billions of 16-byte interface slots (~64 GB).
// The eager make() that follows would OOM the process before the inevitable
// short read failed.
//
// The decoder defends against this by carrying a per-message byte budget (see
// [Decoder.remaining]) and rejecting any prefix whose minimum on-wire cost
// exceeds the bytes still available, BEFORE allocating. Every byte/string of
// length n needs n payload bytes; every List of count n needs at least n
// bytes (each element is at least one wire byte); every Map of count n needs
// at least 2n bytes (each entry is a key plus a value). This is reachable
// pre-authentication during the first HELLO decode, so the bound is a hard
// security boundary, not a convenience.
//
// The byte budget bounds what a prefix may claim, but not how much memory a
// structurally valid message decodes into; that amplification is bounded
// separately by the decoded-memory budget. See [ErrDecodedMemoryExceeded].
//
// Independently of the budgets, any 32-bit length/count prefix above
// math.MaxInt32 is rejected with this error while the value is still
// unsigned: Go sizes allocations with int, and on a 32-bit platform such a
// prefix would otherwise wrap to a negative int, slip past the budget
// comparisons above, and panic the subsequent make() with "len out of
// range". See wire32MaxLen.
var ErrLengthExceedsInput = errors.New("packstream: declared length exceeds remaining input")

// ErrDecodedMemoryExceeded is returned by the decoder when the cumulative
// decoded size of the collections (List/Map/Struct) in a single message would
// exceed the decoder's decoded-memory budget. Inspect with [errors.Is].
//
// The byte budget behind [ErrLengthExceedsInput] bounds what a count prefix
// may *claim* relative to the bytes still on the wire, but it does not bound
// memory amplification: a List element can be a single wire byte (0xC0 NULL)
// while its decoded slot costs at least 16 bytes (one interface value), so a
// structurally valid 16 MiB message of ~16.7M NULLs would still coerce a
// make([]Value, ~16.7M) of roughly 256 MB — a ~16x amplification, multiplied
// again by every concurrent connection. Map entries are worse: two wire bytes
// (empty-string key plus NULL) decode into roughly 48 bytes of map storage, a
// ~24x amplification.
//
// The decoder therefore charges every collection header's declared element
// count against a per-message decoded-memory budget (see
// [maxDecodedCollectionBytes]) before allocating. The charge is cumulative
// across the whole message — nested and sibling collections all draw from the
// same budget — so nesting cannot multiply the bound away. A message whose
// collections would decode to more than the budget is rejected with this
// error. This is reachable pre-authentication during the first HELLO decode,
// so the bound is a hard security boundary, not a convenience.
var ErrDecodedMemoryExceeded = errors.New("packstream: decoded collection size exceeds memory budget")

// maxDecodedCollectionBytes is the per-message budget for the decoded size of
// collection containers, charged via [Decoder.chargeDecoded]. It is 8x the
// 16 MiB default message cap: legitimate dense traffic (large parameter lists,
// bulk UNWIND batches of small maps) decodes at up to ~6-7x its wire size, so
// 8x admits every realistic message, while the amplification attacks the
// budget exists to stop (lists of NULLs at ~16x, maps of minimal pairs at
// ~24x) are rejected at the collection header, before allocation.
//
// Together with the wire byte budget this gives the documented memory
// contract: decoding one message allocates at most its wire size in payload
// bytes (Bytes/String data, bounded 1:1 by [ErrLengthExceedsInput]) plus
// maxDecodedCollectionBytes in collection storage, plus a small constant
// factor for per-element boxing.
const maxDecodedCollectionBytes = 128 << 20

// Decoded slot costs charged against maxDecodedCollectionBytes. Each is an
// UPPER bound on the real Go allocation the decoded value occupies, so the
// budget can never UNDER-count: once it is exhausted, actual heap use is at
// most maxDecodedCollectionBytes. (A prior revision charged 48 bytes per map
// entry on the mistaken premise that map entries pack densely; Go allocates a
// whole hash bucket on the first insert, so a message that is a list of tiny
// 1-entry maps under-charged real allocation ~3.5x — a ~3.43 MiB pre-auth
// message forced ~403 MiB of live heap for a ~110 MiB charge. The map costs
// below now reflect Go's real bucket allocation.)
// The costs below are UPPER bounds on the real Go allocation, calibrated
// against measured runtime.MemStats deltas (Go 1.26, 64-bit; see
// TestDecoder_ChargeUpperBoundsGoAllocation) so the invariant holds for every
// decoded shape — including collections whose element/value is a boxed scalar
// or string header, which the earlier per-element-only accounting missed.
const (
	// listElemCost is the decoded cost of one List element or Struct field: a
	// 16-byte interface slot in the presized []Value PLUS the heap box the
	// element's content occupies once stored in that interface. The largest
	// element box is a []byte value (from ReadBytes): boxing a slice into an
	// interface allocates a 24-byte slice header, so a Bytes element costs
	// ~40 B (16 slot + 24 header); a string header boxes to ~16 B and an int64
	// to ~8 B (amortised via the tiny allocator), both smaller. 48
	// (= 16 slot + 24 header + 8 margin) upper-bounds every element type for
	// every n — including small n, where 40 is insufficient (a measured
	// 64-element list of empty Bytes costs 2712 B > 32 + 64*40). Nested
	// collections are charged recursively by their own chargeDecoded; elements
	// that box to a static (small ints, NULL, bool) cost less, so this
	// over-counts them (safe). The slice backing is presized exactly, so there
	// is no capacity slack.
	listElemCost = 48
	// collectionCost is the fixed decoded cost of a List or Struct container
	// itself (a slice header boxed into an interface, ~24 B), charged once per
	// collection so wide fan-outs of tiny or empty collections are accounted.
	collectionCost = 32
	// mapEntryCost and mapCollectionCost bound a Go map[string]Value. Unlike a
	// slice, a map does not pack entries densely: make(map[string]Value, n)
	// plus n inserts allocates an hmap header (~48 B) plus one 8-slot hash
	// bucket per ~6.5 entries, and each bucket for map[string]Value is
	// tophash[8] + 8 string keys (8x16) + 8 interface values (8x16) + an
	// overflow pointer = 272 B, rounded up to Go's size class. The bucket count
	// is a power of two, so it can reach ~2x the load-factor threshold; the
	// measured worst case is ~90 B/entry (n=1000) including the value box.
	// mapEntryCost (112) upper-bounds that; mapCollectionCost (512) covers the
	// hmap header plus the first full bucket for small n, where the per-entry
	// term alone would under-count the fixed first-bucket allocation (a
	// measured 1-entry map is ~352 B). Together they guarantee charge >= real
	// allocation for every n, proven empirically by
	// TestDecoder_ChargeUpperBoundsGoAllocation. This closes the pre-auth
	// amplification where a ~3.43 MiB list of tiny 1-entry maps forced ~403 MiB
	// of live heap for a ~110 MiB charge. Map keys' string data is charged
	// separately against the wire byte budget, not here.
	mapEntryCost      = 112
	mapCollectionCost = 512
)

// Type identifies the PackStream type of the next value in the stream.
type Type uint8

const (
	// TypeNull represents the PackStream NULL type.
	TypeNull Type = iota
	// TypeBool represents the PackStream Boolean type.
	TypeBool
	// TypeInt represents the PackStream Integer type.
	TypeInt
	// TypeFloat represents the PackStream Float type (Float64).
	TypeFloat
	// TypeBytes represents the PackStream Bytes type.
	TypeBytes
	// TypeString represents the PackStream String type.
	TypeString
	// TypeList represents the PackStream List type.
	TypeList
	// TypeMap represents the PackStream Map type.
	TypeMap
	// TypeStruct represents the PackStream Structure type.
	TypeStruct
)

// Decoder reads PackStream-encoded values from an underlying buffered reader.
// It is NOT safe for concurrent use.
//
// Memory contract: decoding the values of one message allocates at most the
// message's wire size in payload bytes (Bytes/String data, bounded 1:1 by the
// wire byte budget behind [ErrLengthExceedsInput]) plus 128 MiB of collection
// storage (List/Map/Struct containers and their element slots, bounded
// cumulatively — across nesting and sibling collections alike — by the
// decoded-memory budget behind [ErrDecodedMemoryExceeded]), plus a small
// constant factor for per-element boxing. Input that would exceed either
// budget is rejected with the corresponding typed error before the offending
// allocation is made. [Decoder.Reset] restores both budgets in full.
type Decoder struct {
	r *bufio.Reader
	// shared is the optional engine-wide inbound-decode ceiling (nil = no
	// aggregate bound). Set per decode via SetInboundBudget; the decoder draws
	// poolHeld bytes from it in steps of up to inboundReserveChunk and returns them via
	// ReleaseInboundBudget/Reset. It bounds total decode memory ACROSS
	// connections, complementing the per-message decodedRemaining. See
	// [InboundBudget] and ErrInboundBudgetExceeded.
	shared *InboundBudget
	// remaining is a conservative upper bound on the number of payload bytes
	// still consumable from the current message. It starts at the message
	// size when that size is known (a *bytes.Reader, *bytes.Buffer, or
	// *strings.Reader source, or an explicit limit), is decremented by
	// readFull/readByte as bytes are consumed, and gates every length-prefixed
	// allocation: a prefix n is rejected with ErrLengthExceedsInput when its
	// minimum on-wire cost exceeds remaining. A value of unknownRemaining means
	// the source length could not be determined; in that case the bound falls
	// back to the configured maxMessageBytes ceiling so allocations stay
	// capped rather than unbounded. See ErrLengthExceedsInput.
	remaining int
	// maxMessageBytes is the fallback allocation ceiling used when the source
	// length is unknown. It mirrors proto.DefaultMaxMessageBytes so a streaming
	// reader can never coerce an allocation larger than a single legal message.
	maxMessageBytes int
	// decodedRemaining is the per-message decoded-memory budget still
	// available for collection storage. It starts at
	// maxDecodedCollectionBytes (reset alongside the byte budget by Reset)
	// and every List/Map/Struct header charges its declared element count
	// against it before the collection is allocated; exhausting it returns
	// ErrDecodedMemoryExceeded. It bounds memory amplification — decoded
	// collection slots cost ~16-48 bytes while their wire form can be 1-2
	// bytes — cumulatively across the whole message, including every level of
	// nesting. See ErrDecodedMemoryExceeded.
	decodedRemaining int
	// poolHeld is the number of bytes currently reserved from shared (released
	// in full when the decode completes). poolAvail is the reserved-but-not-yet-
	// charged slack, so charges consume from a local counter and touch the
	// shared atomic only once per reserved chunk.
	poolHeld  int64
	poolAvail int64
	buf       [8]byte // scratch buffer; avoids per-call heap allocation
}

// defaultMaxMessageBytes mirrors proto.DefaultMaxMessageBytes (16 MiB). It is
// duplicated here rather than imported to avoid a packstream→proto dependency
// cycle: proto imports packstream for wire decoding. It is the allocation
// ceiling the decoder applies when the source length is unknown.
const defaultMaxMessageBytes = 16 << 20

// unknownRemaining marks a Decoder whose source length could not be
// determined (e.g. a raw streaming reader). In this state the byte budget is
// the maxMessageBytes ceiling rather than an exact remaining count.
const unknownRemaining = -1

// NewDecoder returns a new Decoder that reads from r.
//
// When r exposes its length (it is a *bytes.Reader, *bytes.Buffer, or
// *strings.Reader — as the Bolt server's per-message decode path is, reading
// a reassembled message from a bytes.Reader), the decoder uses that length as
// an exact byte budget and rejects any length/count prefix that exceeds the
// bytes actually remaining. For any other reader the length is unknown and the
// decoder falls back to capping allocations at the default 16 MiB message
// ceiling.
func NewDecoder(r io.Reader) *Decoder {
	d := &Decoder{
		r:                bufio.NewReader(r),
		maxMessageBytes:  defaultMaxMessageBytes,
		decodedRemaining: maxDecodedCollectionBytes,
	}
	d.remaining = sourceLen(r)
	return d
}

// newDecoderFromBufio creates a Decoder wrapping an existing bufio.Reader.
// The byte budget starts unknown; callers reuse the Decoder via Reset, which
// recomputes the budget from the new source.
func newDecoderFromBufio(r *bufio.Reader) *Decoder {
	return &Decoder{
		r:                r,
		maxMessageBytes:  defaultMaxMessageBytes,
		remaining:        unknownRemaining,
		decodedRemaining: maxDecodedCollectionBytes,
	}
}

// Reset points the decoder at a new underlying reader and recomputes the
// per-message byte budget from r (see [NewDecoder]). The decoded-memory
// budget (see ErrDecodedMemoryExceeded) is restored to its full
// per-message value. It is used by the decode pool to reuse Decoder objects
// across messages.
func (d *Decoder) Reset(r io.Reader) {
	// Self-heal: return any bytes still held from a shared budget (in case a
	// prior use was not explicitly released) and detach the budget. A pooled
	// decoder is reused across servers, so it must not carry a stale budget.
	d.releaseShared()
	d.shared = nil
	d.r.Reset(r)
	if d.maxMessageBytes == 0 {
		d.maxMessageBytes = defaultMaxMessageBytes
	}
	d.remaining = sourceLen(r)
	d.decodedRemaining = maxDecodedCollectionBytes
}

// SetInboundBudget attaches an engine-wide inbound-decode ceiling to this
// decode. A nil or disabled budget leaves the decoder unbounded (only the
// per-message decodedRemaining applies). Call it once, immediately after
// obtaining the decoder from the pool and before decoding; pair it with
// [Decoder.ReleaseInboundBudget] (typically via defer) so the reserved bytes
// are returned when the decode completes.
func (d *Decoder) SetInboundBudget(b *InboundBudget) {
	if b.enabled() {
		d.shared = b
	} else {
		d.shared = nil
	}
	d.poolHeld = 0
	d.poolAvail = 0
}

// ReleaseInboundBudget returns every byte this decode reserved from its shared
// budget and detaches it. It is idempotent (a second call is a no-op) and safe
// to call even when no budget was set. Callers defer it around the decode so
// the release runs on the normal, error, and panic paths alike.
func (d *Decoder) ReleaseInboundBudget() {
	d.releaseShared()
	d.shared = nil
}

// releaseShared returns poolHeld bytes to the shared budget and zeroes the
// local counters. It does not detach d.shared (Reset/ReleaseInboundBudget do).
func (d *Decoder) releaseShared() {
	held := d.poolHeld
	d.poolHeld, d.poolAvail = 0, 0 // first: the release can panic, and is not repeated
	if d.shared != nil {
		d.shared.release(held)
	}
}

// reserveShared charges cost bytes against the shared budget, drawing more from
// the shared pool in steps of up to inboundReserveChunk when the local slack runs out.
// It returns an [*InboundRefusal] when the pool cannot satisfy the charge
// (fail-fast backpressure) WITHOUT consuming any slack, so the caller can reject
// the message with the per-message budget left balanced. A nil budget is a
// no-op.
func (d *Decoder) reserveShared(cost int64) error {
	if d.shared == nil || cost <= 0 {
		return nil
	}
	if d.poolAvail >= cost {
		d.poolAvail -= cost
		return nil
	}
	need := cost - d.poolAvail
	chunk := max(need, min(max(d.poolHeld, minReserveChunk), inboundReserveChunk))
	if !d.shared.tryReserve(chunk) {
		// A full chunk will not fit; try the exact remainder before giving up.
		chunk = need
		if !d.shared.tryReserve(chunk) {
			return &InboundRefusal{Need: d.poolHeld + need}
		}
	}
	d.poolHeld += chunk
	d.poolAvail += chunk
	d.poolAvail -= cost
	return nil
}

// sourceLen reports the number of unread bytes in r when r is a length-bearing
// in-memory reader, or unknownRemaining otherwise. The supported types cover
// every in-memory source the codebase decodes from; a streaming reader (e.g. a
// net.Conn) reports unknownRemaining and is handled by the maxMessageBytes
// fallback.
func sourceLen(r io.Reader) int {
	switch s := r.(type) {
	case *bytes.Reader:
		return s.Len()
	case *bytes.Buffer:
		return s.Len()
	case *strings.Reader:
		return s.Len()
	default:
		return unknownRemaining
	}
}

// budget returns the current allocation budget in bytes: the exact remaining
// count when the source length is known, or the maxMessageBytes ceiling when
// it is not. It is the upper bound a single length/count prefix may claim.
func (d *Decoder) budget() int {
	if d.remaining == unknownRemaining {
		return d.maxMessageBytes
	}
	return d.remaining
}

// consume decrements the known-length budget by n bytes. It is a no-op when
// the source length is unknown. n is always the count just read via the
// bufio.Reader, so the budget tracks true bytes-remaining for known sources.
func (d *Decoder) consume(n int) {
	if d.remaining != unknownRemaining {
		d.remaining -= n
	}
}

// chargeDecoded charges one collection of n elements at perElem decoded bytes
// each (plus the fixed collectionCost for the container itself) against the
// per-message decoded-memory budget. It returns ErrDecodedMemoryExceeded —
// without consuming any budget — when the charge does not fit, so the caller
// must reject the collection before allocating it. The comparison uses the
// division form (n > rem/perElem) so the charge can never overflow, even for
// counts near the uint32 prefix maximum on 32-bit platforms. A failed charge
// leaves the budget untouched; n is already validated against the wire byte
// budget, so charging the declared count up front is conservative: a message
// that under-delivers its declared elements fails with a decode error anyway.
func (d *Decoder) chargeDecoded(kind string, n, perElem, baseCost int) error {
	rem := d.decodedRemaining - baseCost
	if rem < 0 || n > rem/perElem {
		return fmt.Errorf("%w: %s count %d at %d bytes per decoded element, %d budget bytes remaining",
			ErrDecodedMemoryExceeded, kind, n, perElem, d.decodedRemaining)
	}
	// Also charge the engine-wide inbound ceiling (when one is attached) before
	// committing the per-message budget, so an aggregate-memory rejection leaves
	// both budgets balanced. n has already been bounded above (n <= rem/perElem
	// <= maxDecodedCollectionBytes), so the int64 product cannot overflow.
	if d.shared != nil {
		cost := int64(baseCost) + int64(n)*int64(perElem)
		if err := d.reserveShared(cost); err != nil {
			return err
		}
	}
	d.decodedRemaining = rem - n*perElem
	return nil
}

// readByte reads one byte through the budget so remaining stays accurate.
func (d *Decoder) readByte() (byte, error) {
	b, err := d.r.ReadByte()
	if err == nil {
		d.consume(1)
	}
	return b, err
}

// readFull reads len(p) bytes through the budget so remaining stays accurate.
func (d *Decoder) readFull(p []byte) (int, error) {
	n, err := io.ReadFull(d.r, p)
	d.consume(n)
	return n, err
}

// wire32MaxLen is the absolute maximum the decoder accepts for any
// wire-declared 32-bit length/count prefix, enforced while the value is
// still unsigned. PackStream length prefixes are unsigned 32-bit, but Go
// slice lengths and map size hints are int: on a 32-bit platform a prefix
// in [2^31, 2^32) converts to a NEGATIVE int, which compares below every
// `n > budget` guard and panics the subsequent make() with "len out of
// range". Capping the prefix at MaxInt32 before the conversion makes decode
// behaviour identical on 32- and 64-bit builds, and rejects nothing
// legitimate: no legal Bolt message comes near 2 GiB (the chunked transport
// caps messages at 16 MiB). The 8- and 16-bit prefixes (at most 255 and
// 65535) always fit a Go int — int is at least 32 bits — so only the 32-bit
// prefix needs this pre-conversion validation.
const wire32MaxLen = math.MaxInt32

// readLen32 reads a 4-byte big-endian length/count prefix and validates it
// against wire32MaxLen while still unsigned, BEFORE any conversion to int.
// A prefix above the cap is rejected with ErrLengthExceedsInput, so the
// returned int is always in [0, MaxInt32] on every platform and safe for
// the signed budget comparisons, the decoded-memory charge, and the make()
// that follow. kind names the value class for the error message.
func (d *Decoder) readLen32(kind string) (int, error) {
	if _, err := d.readFull(d.buf[:4]); err != nil {
		return 0, err
	}
	v := binary.BigEndian.Uint32(d.buf[:4])
	if v > wire32MaxLen {
		return 0, fmt.Errorf("%w: %s length prefix %d exceeds maximum %d",
			ErrLengthExceedsInput, kind, v, wire32MaxLen)
	}
	return int(v), nil
}

// peekByte returns the next byte without consuming it.
func (d *Decoder) peekByte() (byte, error) {
	b, err := d.r.Peek(1)
	if err != nil {
		return 0, err
	}
	return b[0], nil
}

// PeekType returns the PackStream type of the next value without consuming it.
func (d *Decoder) PeekType() (Type, error) {
	b, err := d.peekByte()
	if err != nil {
		return TypeNull, err
	}
	return markerToType(b), nil
}

// markerTypeTable maps every possible marker byte to its PackStream Type.
// Built once at init time for O(1) PeekType lookup with zero branches.
var markerTypeTable = func() [256]Type {
	var t [256]Type
	// TinyInt range: 0x00..0x7F (positive) and 0xF0..0xFF (negative two's complement).
	for i := 0x00; i <= 0x7F; i++ {
		t[i] = TypeInt
	}
	for i := 0xF0; i <= 0xFF; i++ {
		t[i] = TypeInt
	}
	// Specific markers.
	t[markerNull] = TypeNull
	t[markerTrue] = TypeBool
	t[markerFalse] = TypeBool
	t[markerFloat64] = TypeFloat
	t[markerInt8] = TypeInt
	t[markerInt16] = TypeInt
	t[markerInt32] = TypeInt
	t[markerInt64] = TypeInt
	t[markerBytes8] = TypeBytes
	t[markerBytes16] = TypeBytes
	t[markerBytes32] = TypeBytes
	t[markerStr8] = TypeString
	t[markerStr16] = TypeString
	t[markerStr32] = TypeString
	t[markerList8] = TypeList
	t[markerList16] = TypeList
	t[markerList32] = TypeList
	t[markerMap8] = TypeMap
	t[markerMap16] = TypeMap
	t[markerMap32] = TypeMap
	// TinyString: 0x80..0x8F.
	for i := tinyStrBase; i <= tinyStrBase+tinyStrMax; i++ {
		t[i] = TypeString
	}
	// TinyList: 0x90..0x9F.
	for i := tinyListBase; i <= tinyListBase+tinyListMax; i++ {
		t[i] = TypeList
	}
	// TinyMap: 0xA0..0xAF.
	for i := tinyMapBase; i <= tinyMapBase+tinyMapMax; i++ {
		t[i] = TypeMap
	}
	// TinyStruct: 0xB0..0xBF.
	for i := tinyStructBase; i <= tinyStructBase+tinyStructMax; i++ {
		t[i] = TypeStruct
	}
	return t
}()

// markerToType classifies a marker byte into a Type constant using a
// pre-computed lookup table — O(1), branch-free.
func markerToType(b byte) Type {
	return markerTypeTable[b]
}

// ReadNull consumes the NULL marker. Returns an error if the next value is
// not NULL.
func (d *Decoder) ReadNull() error {
	b, err := d.readByte()
	if err != nil {
		return err
	}
	if b != markerNull {
		return fmt.Errorf("packstream: expected NULL marker 0x%02X, got 0x%02X", markerNull, b)
	}
	return nil
}

// ReadBool reads and returns a Boolean value.
func (d *Decoder) ReadBool() (bool, error) {
	b, err := d.readByte()
	if err != nil {
		return false, err
	}
	switch b {
	case markerTrue:
		return true, nil
	case markerFalse:
		return false, nil
	default:
		return false, fmt.Errorf("packstream: expected Bool marker, got 0x%02X", b)
	}
}

// ReadInt reads and returns an Integer value, regardless of width.
//
// PackStream defines INT_8/INT_16/INT_32/INT_64 as fixed-width signed
// two's-complement integers. The byte/uint→int reinterpretation casts
// below preserve the wire bit pattern: they are the canonical decode and
// not unchecked overflows; gosec G115 is a false positive at each site.
func (d *Decoder) ReadInt() (int64, error) {
	b, err := d.readByte()
	if err != nil {
		return 0, err
	}
	switch b {
	case markerInt8:
		raw, err := d.readByte()
		if err != nil {
			return 0, err
		}
		return int64(int8(raw)), nil //nolint:gosec // G115: two's-complement INT_8 per Bolt PackStream spec
	case markerInt16:
		if _, err := d.readFull(d.buf[:2]); err != nil {
			return 0, err
		}
		return int64(int16(binary.BigEndian.Uint16(d.buf[:2]))), nil //nolint:gosec // G115: two's-complement INT_16 per Bolt PackStream spec
	case markerInt32:
		if _, err := d.readFull(d.buf[:4]); err != nil {
			return 0, err
		}
		return int64(int32(binary.BigEndian.Uint32(d.buf[:4]))), nil //nolint:gosec // G115: two's-complement INT_32 per Bolt PackStream spec
	case markerInt64:
		if _, err := d.readFull(d.buf[:8]); err != nil {
			return 0, err
		}
		return int64(binary.BigEndian.Uint64(d.buf[:8])), nil //nolint:gosec // G115: two's-complement INT_64 per Bolt PackStream spec (lossless bit reinterpretation)
	default:
		// TinyInt: high nibble 0xF (i.e., 0xF0..0xFF) → negative; 0x00..0x7F → positive.
		if b <= 0x7F || b >= 0xF0 {
			return int64(int8(b)), nil //nolint:gosec // G115: two's-complement TinyInt per Bolt PackStream spec
		}
		return 0, fmt.Errorf("packstream: expected Int marker, got 0x%02X", b)
	}
}

// ReadFloat reads and returns a Float64 value.
func (d *Decoder) ReadFloat() (float64, error) {
	b, err := d.readByte()
	if err != nil {
		return 0, err
	}
	if b != markerFloat64 {
		return 0, fmt.Errorf("packstream: expected Float64 marker, got 0x%02X", b)
	}
	if _, err := d.readFull(d.buf[:8]); err != nil {
		return 0, err
	}
	return math.Float64frombits(binary.BigEndian.Uint64(d.buf[:8])), nil
}

// ReadBytes reads and returns a Bytes value.
func (d *Decoder) ReadBytes() ([]byte, error) {
	b, err := d.readByte()
	if err != nil {
		return nil, err
	}
	var n int
	switch b {
	case markerBytes8:
		raw, err := d.readByte()
		if err != nil {
			return nil, err
		}
		n = int(raw)
	case markerBytes16:
		if _, err := d.readFull(d.buf[:2]); err != nil {
			return nil, err
		}
		n = int(binary.BigEndian.Uint16(d.buf[:2]))
	case markerBytes32:
		if n, err = d.readLen32("Bytes"); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("packstream: expected Bytes marker, got 0x%02X", b)
	}
	// A Bytes payload of length n needs n payload bytes to follow; reject a
	// prefix that exceeds the bytes still available before the make(), so a
	// tiny frame cannot coerce a multi-gigabyte allocation. See
	// ErrLengthExceedsInput.
	if n > d.budget() {
		return nil, fmt.Errorf("%w: Bytes length %d > %d", ErrLengthExceedsInput, n, d.budget())
	}
	// Charge the raw payload against the engine-wide inbound ceiling (when
	// attached) so the aggregate pre-auth memory bound (#1845) covers Bytes/
	// String payloads, not only decoded collections. The per-message wire
	// budget already bounds a single payload (n > d.budget() above); this adds
	// the cross-connection accounting and is released with the message
	// (releaseShared/Reset). No-op when no shared budget is attached, so the
	// default (no GOMEMLIMIT) path is behaviour-preserving.
	if err := d.reserveShared(int64(n)); err != nil {
		return nil, err
	}
	out := make([]byte, n)
	_, err = d.readFull(out)
	return out, err
}

// ReadString reads and returns a String value.
func (d *Decoder) ReadString() (string, error) {
	b, err := d.readByte()
	if err != nil {
		return "", err
	}
	var n int
	switch {
	case b >= tinyStrBase && b <= tinyStrBase+tinyStrMax:
		n = int(b & 0x0F)
	case b == markerStr8:
		raw, err := d.readByte()
		if err != nil {
			return "", err
		}
		n = int(raw)
	case b == markerStr16:
		if _, err := d.readFull(d.buf[:2]); err != nil {
			return "", err
		}
		n = int(binary.BigEndian.Uint16(d.buf[:2]))
	case b == markerStr32:
		if n, err = d.readLen32("String"); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("packstream: expected String marker, got 0x%02X", b)
	}
	if n == 0 {
		return "", nil
	}
	// A String payload of length n needs n payload bytes to follow; reject a
	// prefix that exceeds the bytes still available before the make(). See
	// ErrLengthExceedsInput.
	if n > d.budget() {
		return "", fmt.Errorf("%w: String length %d > %d", ErrLengthExceedsInput, n, d.budget())
	}
	// Charge the raw payload against the engine-wide inbound ceiling too (see
	// ReadBytes); no-op without a shared budget, released with the message.
	if err := d.reserveShared(int64(n)); err != nil {
		return "", err
	}
	if n > d.r.Size() {
		return d.readLongString(n)
	}
	out := make([]byte, n)
	_, err = d.readFull(out)
	return string(out), err
}

// readLongString reads n bytes into a string without a second copy of them: the
// charge of a long string is what it occupies while it is read, too.
func (d *Decoder) readLongString(n int) (string, error) {
	var b strings.Builder
	b.Grow(n)
	for b.Len() < n {
		if _, err := d.r.Peek(1); err != nil { // fills the buffer when it is empty
			if err == io.EOF && b.Len() > 0 {
				err = io.ErrUnexpectedEOF // as io.ReadFull reports it
			}
			return b.String(), err
		}
		p, _ := d.r.Peek(min(n-b.Len(), d.r.Buffered())) // buffered: cannot fail
		b.Write(p)
		_, _ = d.r.Discard(len(p)) // buffered: cannot fail
		d.consume(len(p))
	}
	return b.String(), nil
}

// ReadListHeader reads the list marker and returns the number of elements.
// The caller is responsible for reading exactly that many values.
//
// The count is validated before it is returned: each element occupies at
// least one wire byte, so a count exceeding the bytes still available is
// rejected with ErrLengthExceedsInput, and the count's decoded slot cost
// (listElemCost per element) is charged against the per-message
// decoded-memory budget, rejecting with ErrDecodedMemoryExceeded when it does
// not fit. A returned count is therefore always safe to pre-size with.
func (d *Decoder) ReadListHeader() (int, error) {
	b, err := d.readByte()
	if err != nil {
		return 0, err
	}
	var n int
	switch {
	case b >= tinyListBase && b <= tinyListBase+tinyListMax:
		n = int(b & 0x0F)
	case b == markerList8:
		raw, err := d.readByte()
		if err != nil {
			return 0, err
		}
		n = int(raw)
	case b == markerList16:
		if _, err := d.readFull(d.buf[:2]); err != nil {
			return 0, err
		}
		n = int(binary.BigEndian.Uint16(d.buf[:2]))
	case b == markerList32:
		if n, err = d.readLen32("List"); err != nil {
			return 0, err
		}
	default:
		return 0, fmt.Errorf("packstream: expected List marker, got 0x%02X", b)
	}
	if n > d.budget() {
		return 0, fmt.Errorf("%w: List count %d > %d", ErrLengthExceedsInput, n, d.budget())
	}
	if err := d.chargeDecoded("List", n, listElemCost, collectionCost); err != nil {
		return 0, err
	}
	return n, nil
}

// ReadMapHeader reads the map marker and returns the number of key/value pairs.
// The caller is responsible for reading exactly 2*n items.
//
// The count is validated before it is returned: each entry is a key plus a
// value and so occupies at least two wire bytes, so a count exceeding half
// the bytes still available is rejected with ErrLengthExceedsInput, and the
// count's decoded entry cost (mapEntryCost per entry) is charged against the
// per-message decoded-memory budget, rejecting with
// ErrDecodedMemoryExceeded when it does not fit. A returned count is
// therefore always safe to pre-size with.
func (d *Decoder) ReadMapHeader() (int, error) {
	b, err := d.readByte()
	if err != nil {
		return 0, err
	}
	var n int
	switch {
	case b >= tinyMapBase && b <= tinyMapBase+tinyMapMax:
		n = int(b & 0x0F)
	case b == markerMap8:
		raw, err := d.readByte()
		if err != nil {
			return 0, err
		}
		n = int(raw)
	case b == markerMap16:
		if _, err := d.readFull(d.buf[:2]); err != nil {
			return 0, err
		}
		n = int(binary.BigEndian.Uint16(d.buf[:2]))
	case b == markerMap32:
		if n, err = d.readLen32("Map"); err != nil {
			return 0, err
		}
	default:
		return 0, fmt.Errorf("packstream: expected Map marker, got 0x%02X", b)
	}
	if half := d.budget() / 2; n > half {
		return 0, fmt.Errorf("%w: Map count %d > %d", ErrLengthExceedsInput, n, half)
	}
	if err := d.chargeDecoded("Map", n, mapEntryCost, mapCollectionCost); err != nil {
		return 0, err
	}
	return n, nil
}

// ReadStructHeader reads the struct marker and returns the tag byte and the
// number of fields. PackStream v2 supports only TinyStruct (0..15 fields).
//
// The field count is validated before it is returned: each field occupies at
// least one wire byte, so a count exceeding the bytes still available is
// rejected with ErrLengthExceedsInput, and the count's decoded slot cost
// (listElemCost per field) is charged against the per-message decoded-memory
// budget. With at most 15 fields a single struct cannot amplify, but charging
// it keeps the budget an honest cumulative account across deeply structured
// messages.
func (d *Decoder) ReadStructHeader() (tag byte, n int, err error) {
	b, err := d.readByte()
	if err != nil {
		return 0, 0, err
	}
	if b < tinyStructBase || b > tinyStructBase+tinyStructMax {
		return 0, 0, fmt.Errorf("packstream: expected Struct marker, got 0x%02X", b)
	}
	n = int(b & 0x0F)
	tag, err = d.readByte()
	if err != nil {
		return 0, 0, err
	}
	if n > d.budget() {
		return 0, 0, fmt.Errorf("%w: Struct field count %d > %d", ErrLengthExceedsInput, n, d.budget())
	}
	if err := d.chargeDecoded("Struct", n, listElemCost, collectionCost); err != nil {
		return 0, 0, err
	}
	return tag, n, nil
}
