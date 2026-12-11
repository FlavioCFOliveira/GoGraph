package record

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Id epochs (sprint 382 task 3436; docs/storage-format-v1.md §7.5; decision
// D5b).
//
// Node and relationship ids are dense and reused once purge has passed the
// horizon of the transaction that deleted them. The 24-bit epoch in word 2 of
// the record header (bits 40–63) tells two lives of one id apart: purge
// zeroes a freed slot except its epoch ([SlotPurger]), and a record created
// in a free slot takes [NextEpoch] of it ([NodeStore.Write] refuses any other
// value). A cache whose entries outlive one snapshot keys on (id, epoch), or
// is invalidated by a change that every delete makes; a cache scoped to one
// snapshot needs neither, because an id is reused only after every snapshot
// that saw its previous life has ended.

// EpochID is an id together with the epoch of the life it names. Two EpochIDs
// are equal only when they name the same life of the same id.
//
// EpochID is a plain comparable value and safe for concurrent use.
type EpochID struct {
	ID    uint64
	Epoch uint32
}

// Epoch returns the epoch of node id's slot and whether the slot holds a
// record (a live version or a delete stamp). It copies one word of the slot
// in an optimistic section (§1.3) and takes no latch on the hot path. It fails
// with [ErrInvalidNode] for an id above [MaxNodeID], ctx's error and the page
// cache's errors.
func (s *NodeStore) Epoch(ctx context.Context, id uint64) (EpochID, bool, error) {
	page, slot, ok := NodeLocation(id)
	if !ok {
		return EpochID{}, false, fmt.Errorf("%w: node id %d above %d", ErrInvalidNode, id, uint64(MaxNodeID))
	}
	var w [1]uint64
	if err := s.io.copyWords(ctx, pagefile.FileKindNodes, page, nil, slotWord(slot)+2, w[:]); err != nil {
		return EpochID{}, false, err
	}
	h := HeaderFromWords([RecordHeaderWords]uint64{0, 0, w[0]})
	return EpochID{ID: id, Epoch: h.Epoch}, h.InUse(), nil
}
