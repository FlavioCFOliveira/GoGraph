package record

import (
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// Record header layout (docs/storage-format-v1.md §7.1): three little-endian
// 8-byte words leading every versioned record.
//
//	word 0  stamp    commit ts, FrozenTS (0), or the writer's txid (bit 63 set)
//	word 1  undoPtr  undo.bin PagePtr of the previous version; 0 = none
//	word 2  bits 0–31 cid, 32–39 flags, 40–63 epoch
const (
	// RecordHeaderBytes is the size of the record header.
	RecordHeaderBytes = 24
	// RecordHeaderWords is the size of the record header in 8-byte words.
	RecordHeaderWords = RecordHeaderBytes / 8
	// MaxEpoch is the largest id epoch (24 bits, §7.5).
	MaxEpoch = 1<<24 - 1

	hdrFlagsShift = 32
	hdrEpochShift = 40
)

// The undo store keeps a replaced version's header verbatim as its
// prevHeader; both sides must agree on its size.
var _ = [1]struct{}{}[undo.RecordHeaderWords-RecordHeaderWords]

// Flags is the flags byte of a record header (§7.1).
//
// Flags is a plain value and safe for concurrent use.
type Flags uint8

// Record header flags (§7.1). Bits 5–7 are reserved and zero.
const (
	// FlagInUse marks a slot that holds a record; a slot without it is free
	// and all zero except its epoch.
	FlagInUse Flags = 1 << 0
	// FlagDeleted marks a delete stamp: the version is a tombstone until
	// purge.
	FlagDeleted Flags = 1 << 1
	// FlagInserted marks the version that created the record (its
	// predecessor is absent).
	FlagInserted Flags = 1 << 2
	// FlagHasDyn marks a record whose body lives in a dynamic run (§8.2).
	FlagHasDyn Flags = 1 << 3
	// FlagHasDense marks a node with a dense adjacency sub-tree (§12.10).
	FlagHasDense Flags = 1 << 4

	flagsKnown = FlagInUse | FlagDeleted | FlagInserted | FlagHasDyn | FlagHasDense
)

// Header is a decoded record header (§7.1).
//
// Header is a plain value and safe for concurrent use.
type Header struct {
	// Stamp is the commit timestamp, [mvcc.FrozenTS], or the writing
	// transaction's txid (bit 63 set) while uncommitted.
	Stamp uint64
	// UndoPtr locates the undo record holding the previous version; 0 = none.
	UndoPtr undo.Ptr
	// CID is the write sequence of the version inside its transaction.
	CID uint32
	// Epoch is the id epoch of an id-addressed record (§7.5).
	Epoch uint32
	// Flags are the header flags.
	Flags Flags
}

// Words returns h as its three little-endian words, the form a writer stores
// with sync/atomic and an UPDATE undo record keeps as prevHeader. Epoch is
// truncated to 24 bits; [Header.Validate] rejects a larger one.
func (h Header) Words() [RecordHeaderWords]uint64 {
	return [RecordHeaderWords]uint64{
		h.Stamp,
		uint64(h.UndoPtr),
		uint64(h.CID) | uint64(h.Flags)<<hdrFlagsShift | uint64(h.Epoch&MaxEpoch)<<hdrEpochShift,
	}
}

// HeaderFromWords decodes a record header from its three words. It does not
// validate; see [Header.Validate].
func HeaderFromWords(w [RecordHeaderWords]uint64) Header {
	return Header{
		Stamp:   w[0],
		UndoPtr: undo.Ptr(w[1]),
		CID:     uint32(w[2]),                 //nolint:gosec // G115: low 32 bits by definition (§7.1)
		Flags:   Flags(w[2] >> hdrFlagsShift), //nolint:gosec // G115: bits 32–39 by definition (§7.1)
		Epoch:   uint32(w[2]>>hdrEpochShift) & MaxEpoch,
	}
}

// Has reports whether every flag of f is set in h.
func (h Header) Has(f Flags) bool { return h.Flags&f == f }

// InUse reports whether the slot holds a record.
func (h Header) InUse() bool { return h.Flags&FlagInUse != 0 }

// Uncommitted reports whether the stamp is a transaction id, not a commit
// timestamp (§7.1, [mvcc.TxIDBase]).
func (h Header) Uncommitted() bool { return h.Stamp >= mvcc.TxIDBase }

// Validate checks the header form of §7.1: reserved flag bits zero, an epoch
// within 24 bits, a stamp that is never [mvcc.AbortedTS], an undo pointer of
// the undo-page record shape (8-byte aligned, past the undo page header), and
// a free slot (no FlagInUse) that is all zero except its epoch. A failed check
// returns an error wrapping [ErrCorrupt].
func (h Header) Validate() error {
	switch {
	case h.Flags&^flagsKnown != 0:
		return corrupt("record header reserved flag bits set")
	case h.Epoch > MaxEpoch:
		return corrupt("record header epoch exceeds 24 bits")
	case h.Stamp == mvcc.AbortedTS:
		return corrupt("record header stamp is the aborted marker")
	}
	if !h.InUse() {
		if h.Stamp != 0 || h.UndoPtr != 0 || h.CID != 0 || h.Flags != 0 {
			return corrupt("free record slot is not zero")
		}
		return nil
	}
	if !h.UndoPtr.IsNull() {
		off := h.UndoPtr.Offset()
		if off%8 != 0 || off < undo.PageHeaderBytes || h.UndoPtr.Page() == 0 {
			return corrupt("record header undo pointer malformed")
		}
	}
	return nil
}

// NextEpoch returns the epoch a slot takes when its id is reused (§7.5): e + 1,
// wrapping to 0 after [MaxEpoch].
func NextEpoch(e uint32) uint32 { return (e + 1) & MaxEpoch }
