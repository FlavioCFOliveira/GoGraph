package storecheck

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Overflow chain page layout (§10.3).
const (
	chainNextOff  = 32
	chainTotalOff = 40
)

// errChain marks a chain that does not read back.
var errChain = errors.New("storecheck: chain invalid")

// chainReader reads overflow chains and packed chains of props.bin (§10.3,
// §10.5) from the files, validating every page. It implements
// record.ChainLoader. Every reader records the pages and head runs it
// validated as referenced (outofline.go); a claiming reader also records
// which owner each belongs to, so a page referenced by two owners is
// reported.
type chainReader struct {
	c     *checker
	claim bool
	// retiredOK accepts RETIRED chain pages (statistics chains, §12.8).
	retiredOK bool
}

// ReadChain implements record.ChainLoader.
func (r chainReader) ReadChain(_ context.Context, ref record.ChainRef, owner uint64, dst []byte) ([]byte, error) {
	c := r.c
	if ref.Total == 0 || ref.Ptr.IsNull() {
		return dst, fmt.Errorf("%w: null reference (page %d, %d bytes)", errChain, ref.Page(), ref.Total)
	}
	if !ref.Packed() {
		return r.walk(ref.Page(), ref.Total, owner, dst)
	}
	if !c.hdr.PacksChains() {
		return dst, fmt.Errorf("%w: packed chain %d:%d in a format 1.0 store", errChain, ref.Page(), ref.Ptr.Offset())
	}
	n, ok := record.PackedHeadBytes(ref.Total)
	if !ok {
		return dst, fmt.Errorf("%w: packed chain of %d bytes cannot be packed", errChain, ref.Total)
	}
	payload, reason := c.readRun(ref.Ptr, owner, record.OwnerChain, 8+n)
	if reason != "" {
		return dst, fmt.Errorf("%w: packed chain head: %s", errChain, reason)
	}
	c.s3.refRuns[ref.Ptr] = struct{}{}
	if r.claim {
		c.claimRun(ref.Ptr, owner)
	}
	next := binary.LittleEndian.Uint64(payload)
	rest := ref.Total - uint64(n) //nolint:gosec // G115: n is positive and below the chain payload
	if (rest == 0) != (next == 0) {
		return dst, fmt.Errorf("%w: packed chain head link %d does not match the %d bytes left", errChain, next, rest)
	}
	dst = append(dst, payload[8:]...)
	if rest == 0 {
		return dst, nil
	}
	return r.walk(next, rest, owner, dst)
}

// walk reads the whole-page chain of total bytes starting at first.
func (r chainReader) walk(first, total, owner uint64, dst []byte) ([]byte, error) {
	c := r.c
	const k = pagefile.FileKindProps
	n := record.ChainPages(total)
	if n > c.pages[k] {
		return dst, fmt.Errorf("%w: chain of %d bytes longer than props.bin (%d pages)", errChain, total, c.pages[k])
	}
	var p page
	pg, remaining := first, total
	for i := range n {
		if pg == 0 || pg >= c.pages[k] || pagefile.IsReservedPage(k, pg) {
			return dst, fmt.Errorf("%w: chain page %d (link %d of %d) outside the chain pages of props.bin", errChain, pg, i, n)
		}
		if c.typeOf(k, pg) != pagefile.PageTypeOverflow {
			return dst, fmt.Errorf("%w: chain page %d has type %d", errChain, pg, c.typeOf(k, pg))
		}
		switch code := c.code(k, pg); {
		case code == pagefile.SpaceAllocated, code == codeUnknown, code == pagefile.SpaceRetired && r.retiredOK:
		default:
			return dst, fmt.Errorf("%w: chain page %d has space-map code %d", errChain, pg, code)
		}
		if err := c.readPage(k, pg, &p); err != nil {
			return dst, err
		}
		le := binary.LittleEndian
		used := min(remaining, record.ChainPayloadBytes)
		next, pageTotal := le.Uint64(p[chainNextOff:]), le.Uint64(p[chainTotalOff:])
		lower, upper, items := int(le.Uint16(p[24:])), int(le.Uint16(p[26:])), le.Uint16(p[28:])
		switch {
		case le.Uint64(p[16:]) != owner:
			return dst, fmt.Errorf("%w: chain page %d owned by %d, want %d", errChain, pg, le.Uint64(p[16:]), owner)
		case lower != pad8(record.ChainHeaderBytes+int(used)) || upper != pageSize || items != 0:
			return dst, fmt.Errorf("%w: chain page %d hole [%d, %d) does not match %d payload bytes", errChain, pg, lower, upper, used)
		case (i == 0 && pageTotal != total) || (i > 0 && pageTotal != 0):
			return dst, fmt.Errorf("%w: chain page %d totalBytes %d (link %d, chain of %d)", errChain, pg, pageTotal, i, total)
		case (i == n-1) != (next == 0):
			return dst, fmt.Errorf("%w: chain page %d next %d at link %d of %d", errChain, pg, next, i, n)
		}
		c.s3.refPages[pg] = struct{}{}
		if r.claim {
			c.claimChainPage(pg, owner)
		}
		dst = append(dst, p[record.ChainHeaderBytes:record.ChainHeaderBytes+int(used)]...)
		remaining -= used
		pg = next
	}
	return dst, nil
}

// claimChainPage records that owner's chain holds page pg; a page already
// held by another reference is a finding.
func (c *checker) claimChainPage(pg, owner uint64) {
	m := c.s3.chainPages
	if prev, dup := m[pg]; dup {
		c.addPage(KindPageShared, pagefile.FileKindProps, pg, -1, "chain page referenced by owners %#x and %#x", prev, owner)
		return
	}
	m[pg] = owner
}

// claimRun records that owner references run ref; a run already referenced
// is a finding.
func (c *checker) claimRun(ref record.PagePtr, owner uint64) {
	m := c.s3.runOwners
	if prev, dup := m[ref]; dup {
		c.addPage(KindPageShared, pagefile.FileKindProps, ref.Page(), int64(ref.Offset()), "run referenced by owners %#x and %#x", prev, owner)
		return
	}
	m[ref] = owner
}
