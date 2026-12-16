package migrate

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/internal/snapstream"
)

// mirror.go — the mirror handles of a legacy undirected csr.bin without a
// handle column (user decision 543: rebuilt by disk-based external sort under
// the memory budget, never by the previous engine's in-RAM loader).
//
// The previous engine's loader (store/snapshot legacy_undirected.go,
// assignLegacyMirrorHandles) walks the CSR in order and numbers handles from
// 1: an arc s→d with s ≠ d whose reverse direction d→s still has an arc
// waiting takes the handle of the earliest waiting one (its mirror); every
// other arc, and every self-loop, takes the next number and, if s ≠ d, waits.
// Sources are visited in ascending order, so for a pair lo < hi every lo→hi
// arc is visited before every hi→lo arc: the k-th hi→lo arc (CSR order) is the
// mirror of the k-th lo→hi arc, a hi→lo arc beyond the lo→hi count takes its
// own number, and the numbers follow the CSR order (the edge-column position)
// of the arcs that take one.
//
// The same result by three sorts, none holding more than its chunk:
//
//  1. by (lo, hi, dir, pos): numbers each direction's arcs of a pair k = 0, 1, …;
//  2. by (lo, hi, k, dir, pos): the k-th lo→hi arc is followed by its mirror,
//     which records the lo→hi arc's position as its owner;
//  3. by (owner, mirror flag, pos): owners in CSR order take 1, 2, …; a mirror
//     takes its owner's number.
//
// The arcs then reach the slot sort with their handles.

// mirror-sort payload after the key: src ‖ dst ‖ weight.

// rebuildMirrorHandles streams r through the three sorts into the slot sort.
func (p *pipeline[N, W]) rebuildMirrorHandles(ctx context.Context, r snapstream.CSRReader, info *snapstream.CSRInfo) error {
	byDir, err := newSorter(p.runDir, "mirror-dir", p.chunk, compareRecords)
	if err != nil {
		return err
	}
	err = readAll(ctx, r.Read, func(edges []snapstream.CSREdge) error {
		for i := range edges {
			e := &edges[i]
			w, err := p.weight(info, e.Weight)
			if err != nil {
				return err
			}
			src, dst := uint64(e.Src), uint64(e.Dst)
			lo, hi, dir := min(src, dst), max(src, dst), dirFwd
			if src > dst {
				dir = dirRev
			}
			b := appendU64(p.rec[:0], lo)
			b = appendU64(b, hi)
			b = append(b, dir)
			b = appendU64(b, e.Slot)
			b = appendU64(b, src)
			b = appendU64(b, dst)
			if err := p.add(byDir, append(b, w...)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		byDir.release()
		return err
	}
	byRank, err := p.mirrorRanks(ctx, byDir)
	if err != nil {
		return err
	}
	byOwner, err := p.mirrorOwners(ctx, byRank)
	if err != nil {
		return err
	}
	return p.mirrorNumbers(ctx, byOwner)
}

// mirrorRanks runs pass 1: lo ‖ hi ‖ dir ‖ pos ‖ … in, lo ‖ hi ‖ k ‖ dir ‖ pos ‖
// … out.
func (p *pipeline[N, W]) mirrorRanks(ctx context.Context, in *sorter) (out *sorter, err error) {
	c, err := in.finish(ctx)
	if err != nil {
		in.release()
		return nil, err
	}
	defer func() { err = errors.Join(err, c.close()) }()
	if out, err = newSorter(p.runDir, "mirror-rank", p.chunk, compareRecords); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			out.release()
		}
	}()
	const keyLen = pairKeyLen + 1
	var (
		group [keyLen]byte
		have  bool
		k     uint64
		n     uint64
	)
	for c.valid {
		rec := c.rec
		if len(rec) < keyLen+8+16 {
			return nil, fmt.Errorf("%w: mirror record of %d bytes", ErrScratchCorrupt, len(rec))
		}
		if !have || !bytes.Equal(rec[:keyLen], group[:]) {
			copy(group[:], rec[:keyLen])
			have, k = true, 0
		}
		b := p.rec[:0]
		b = append(b, rec[:pairKeyLen]...)
		b = appendU64(b, k)
		b = append(b, rec[pairKeyLen]) // dir
		b = append(b, rec[keyLen:]...) // pos ‖ src ‖ dst ‖ weight
		if err := p.add(out, b); err != nil {
			return nil, err
		}
		k++
		n++
		if n%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		c.advance()
	}
	return out, c.err
}

// mirrorOwners runs pass 2: lo ‖ hi ‖ k ‖ dir ‖ pos ‖ … in, owner ‖ flag ‖ pos
// ‖ src ‖ dst ‖ weight out (flag 0: the arc takes a number; 1: a mirror).
func (p *pipeline[N, W]) mirrorOwners(ctx context.Context, in *sorter) (out *sorter, err error) {
	c, err := in.finish(ctx)
	if err != nil {
		in.release()
		return nil, err
	}
	defer func() { err = errors.Join(err, c.close()) }()
	if out, err = newSorter(p.runDir, "mirror-owner", p.chunk, compareRecords); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			out.release()
		}
	}()
	const keyLen = pairKeyLen + 8 // lo ‖ hi ‖ k
	var (
		group    [keyLen]byte
		have     bool
		fwdPos   uint64
		fwdFound bool
		n        uint64
	)
	for c.valid {
		rec := c.rec
		if len(rec) < keyLen+1+8+16 {
			return nil, fmt.Errorf("%w: mirror record of %d bytes", ErrScratchCorrupt, len(rec))
		}
		if !have || !bytes.Equal(rec[:keyLen], group[:]) {
			copy(group[:], rec[:keyLen])
			have, fwdFound = true, false
		}
		dir := rec[keyLen]
		pos := binary.BigEndian.Uint64(rec[keyLen+1:])
		lo, hi := binary.BigEndian.Uint64(rec[:8]), binary.BigEndian.Uint64(rec[8:16])
		owner, flag := pos, byte(0)
		switch {
		case dir == dirFwd && lo != hi:
			fwdPos, fwdFound = pos, true
		case dir == dirRev && fwdFound:
			owner, flag = fwdPos, 1
		}
		b := appendU64(p.rec[:0], owner)
		b = append(b, flag)
		b = append(b, rec[keyLen+1:]...) // pos ‖ src ‖ dst ‖ weight
		if err := p.add(out, b); err != nil {
			return nil, err
		}
		n++
		if n%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		c.advance()
	}
	return out, c.err
}

// mirrorNumbers runs pass 3: owners in edge-column order take 1, 2, …, each
// mirror its owner's number; every arc then joins the slot sort.
func (p *pipeline[N, W]) mirrorNumbers(ctx context.Context, in *sorter) (err error) {
	c, err := in.finish(ctx)
	if err != nil {
		in.release()
		return err
	}
	defer func() { err = errors.Join(err, c.close()) }()
	var handle, n uint64
	for c.valid {
		r := recReader{b: c.rec}
		_ = r.u64() // owner: order only
		flag := r.u8()
		pos := r.u64()
		src := r.u64()
		dst := r.u64()
		w := r.rest()
		if r.err != nil {
			return r.err
		}
		if flag == 0 {
			handle++
		}
		if handle == 0 {
			return fmt.Errorf("%w: mirror arc without an owner", ErrScratchCorrupt)
		}
		if err := p.addSlot(src, dst, handle, pos, w); err != nil {
			return err
		}
		n++
		if n%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		c.advance()
	}
	return c.err
}
