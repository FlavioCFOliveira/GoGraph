package record

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Relationship purge target (sprint 382 task 3436, 3436 NOTE 4597): the
// relationship store as [SlotPurger] sees it, passed as
// SlotPurgerConfig.Rels.

// relTarget is the [PurgeTarget] of a [RelStore].
type relTarget struct {
	s   *RelStore
	cs  *ChainStore
	buf *RelBuffer
}

// PurgeTarget returns the relationship store's [PurgeTarget], which purge
// uses to clear delete-stamped relationship slots, free the runs and chains
// versions left and release relationship ids (pass it as
// SlotPurgerConfig.Rels). chains is the props.bin chain store the property
// chains (PROPS_CHAIN) and out-of-line values live in. The target owns a
// [RelBuffer]; it is used by purge's one goroutine only.
func (s *RelStore) PurgeTarget(chains *ChainStore) (PurgeTarget, error) {
	if chains == nil {
		return nil, fmt.Errorf("%w: relationship purge target needs the chain store", ErrInvalidConfig)
	}
	return &relTarget{s: s, cs: chains, buf: new(RelBuffer)}, nil
}

// PurgeKinds implements [PurgeTarget].
func (*relTarget) PurgeKinds() (pagefile.FileKind, pagefile.IDKind, OwnerKind) {
	return pagefile.FileKindRels, pagefile.IDRel, OwnerRel
}

// PurgeSlot implements [PurgeTarget].
func (*relTarget) PurgeSlot(id uint64) (uint64, int, int, bool) {
	page, slot, ok := RelLocation(id)
	return page, relSlotWord(slot), RelSlotWords, ok
}

// PurgeHead implements [PurgeTarget].
func (t *relTarget) PurgeHead(ctx context.Context, id uint64, v *PurgeVersion) error {
	rec, err := t.s.Read(ctx, id, t.buf)
	if err != nil {
		return err
	}
	copy(v.Slot[:RelSlotWords], rec.words[:])
	clear(v.Slot[RelSlotWords:])
	v.Words, v.Header = RelSlotWords, rec.Slot.Header
	if !rec.InUse() {
		return nil
	}
	if rec.Slot.Header.Flags&FlagHasDyn != 0 {
		v.Run = rec.Slot.DynRef
	}
	return t.chains(ctx, id, rec, v)
}

// PurgeImage implements [PurgeTarget].
func (t *relTarget) PurgeImage(ctx context.Context, id uint64, prev Header, image []byte, v *PurgeVersion) error {
	rec, err := t.s.ReadVersion(ctx, id, prev, image, t.buf)
	if err != nil {
		return err
	}
	v.Header, v.Words = prev, RelSlotWords
	if !prev.InUse() {
		return nil
	}
	if prev.Flags&FlagHasDyn != 0 {
		v.Run = rec.Slot.DynRef
	}
	return t.chains(ctx, id, rec, v)
}

// chains appends the chains a relationship version references: its chained
// property block and the values that block spills, or the out-of-line values
// of its inline block.
func (t *relTarget) chains(ctx context.Context, id uint64, rec *RelRecord, v *PurgeVersion) error {
	var err error
	if !rec.PropsChain.Ptr.IsNull() {
		if v.Chains, err = appendPurgeChain(v.Chains, rec.PropsChain); err != nil {
			return err
		}
		v.Chains, err = t.cs.AppendChainedBlockChains(ctx, rec.PropsChain, id, v.Chains)
		return err
	}
	v.Chains, err = AppendBlockChains(rec.Props, v.Chains)
	return err
}

var _ PurgeTarget = (*relTarget)(nil)
