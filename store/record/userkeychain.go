package record

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Streaming access to KEY_BY_ID chains (sprint 382 task 3424, user decision
// 2026-12-11: user keys up to MaxUserKeyBytes, 4 GiB − 1). A chained key is
// compared, hashed and freed one validated page at a time, so no path but
// [UserKeyStore.KeyOf] — which returns the key — holds a whole chained key in
// memory. Every page is read as a consistent image
// ([pagecache.Pager.ReadPage]) and validated by checkChainPage, as
// [ChainStore.ReadChain] does, before its payload or link is used (§1.4).

// ukPage is the page buffer of a chain walk: one page image in word form and
// its payload in byte form.
type ukPage struct {
	words [pageWords]uint64
	bytes [ChainPayloadBytes]byte
}

// payload returns the first used payload bytes of the page in p.words
// (used ≤ ChainPayloadBytes, a multiple of 8, so whole words fit p.bytes).
func (p *ukPage) payload(used int) []byte {
	words := p.words[ChainHeaderBytes/8:]
	for i := range (used + 7) / 8 {
		binary.LittleEndian.PutUint64(p.bytes[8*i:], words[i])
	}
	return p.bytes[:used]
}

// page returns the scratch's chain page buffer, allocating it on first use.
func (sc *ukScratch) page() *ukPage {
	if sc.pg == nil {
		sc.pg = new(ukPage)
	}
	return sc.pg
}

// ukChainPos is a position in a KEY_BY_ID chain: the next page to read, the
// payload bytes that page and its successors hold, and whether it is the
// chain's first page, whose totalBytes field equals total (§10.3).
type ukChainPos struct {
	page      uint64
	remaining uint64
	total     uint64
	first     bool
}

// chainStart returns the position of the first page of chain ref.
func chainStart(ref ChainRef) ukChainPos {
	return ukChainPos{page: ref.Page(), remaining: ref.Total, total: ref.Total, first: true}
}

// checkChainBound checks that the pages pos still has to walk fit props.bin
// (§1.4 rules 4 and 5: every walk loop is bounded by this count).
func (s *UserKeyStore) checkChainBound(pos *ukChainPos) (uint64, error) {
	n := ChainPages(pos.remaining)
	if n > s.props.Extent() {
		return 0, corrupt("KEY_BY_ID chain longer than props.bin")
	}
	return n, nil
}

// checkChainLink checks that the next page of pos may be read: inside
// props.bin and not a reserved position (§1.4 rule 5).
func (s *UserKeyStore) checkChainLink(pos *ukChainPos) error {
	if pos.page >= s.props.Extent() || pagefile.IsReservedPage(pagefile.FileKindProps, pos.page) {
		return chainCorrupt(pos.page, "chain link outside the chain pages of props.bin")
	}
	return nil
}

// chainStep reads and validates the page at pos (owned by node id's chain)
// into pg, advances pos past it and returns the page number and its payload
// length. pos.remaining must be positive.
func (s *UserKeyStore) chainStep(ctx context.Context, pos *ukChainPos, id uint64, pg *ukPage) (uint64, int, error) {
	if err := s.checkChainLink(pos); err != nil {
		return 0, 0, err
	}
	page := pos.page
	if err := s.env.pager.ReadPage(ctx, pagefile.FileKindProps, page, &pg.words); err != nil {
		return 0, 0, err
	}
	used := min(pos.remaining, ChainPayloadBytes)
	next, err := checkChainPage(&pg.words, page, userKeyChainOwner(id), pos.first, pos.remaining == used, pos.total, int(used))
	if err != nil {
		return 0, 0, err
	}
	pos.page = next
	pos.remaining -= used
	pos.first = false
	return page, int(used), nil
}

// scanChain calls fn with the payload of each page of chain ref (node id's
// key), first to last, and stops early when fn returns false. The payload
// slice is valid only during the call.
func (s *UserKeyStore) scanChain(ctx context.Context, ref ChainRef, id uint64, sc *ukScratch, fn func(p []byte) bool) error {
	if s.chains.dyn != nil {
		s.chains.dyn.at(stepChain, userKeyChainOwner(id))
	}
	pos := chainStart(ref)
	n, err := s.checkChainBound(&pos)
	if err != nil {
		return err
	}
	pg := sc.page()
	for range n {
		_, used, err := s.chainStep(ctx, &pos, id, pg)
		if err != nil {
			return err
		}
		if !fn(pg.payload(used)) {
			return nil
		}
	}
	return nil
}

// chainEquals reports whether chain ref of node id holds exactly enc.
func (s *UserKeyStore) chainEquals(ctx context.Context, ref ChainRef, id uint64, enc []byte, sc *ukScratch) (bool, error) {
	if ref.Total != uint64(len(enc)) {
		return false, nil
	}
	off, same := 0, true
	err := s.scanChain(ctx, ref, id, sc, func(p []byte) bool {
		if len(p) > len(enc)-off || !bytes.Equal(p, enc[off:off+len(p)]) {
			same = false
			return false
		}
		off += len(p)
		return true
	})
	return same && off == len(enc), err
}

// chainTreeKey appends to dst the D21 ID_BY_KEY key of the key held by chain
// ref of node id: 0x80 ‖ key[0:256] ‖ SHA-256(key)[0:16] ‖ id u64 BE. A chain
// holds more than keyByIDInlineMaxBytes > MaxUserKeyShortBytes bytes, so its
// key is always in the D21 form.
func (s *UserKeyStore) chainTreeKey(ctx context.Context, ref ChainRef, id uint64, dst []byte, sc *ukScratch) ([]byte, error) {
	dst = append(dst, userKeyLong)
	start := len(dst)
	h := sha256.New()
	err := s.scanChain(ctx, ref, id, sc, func(p []byte) bool {
		if have := len(dst) - start; have < pagefile.IndexPrefixBytes {
			dst = append(dst, p[:min(len(p), pagefile.IndexPrefixBytes-have)]...)
		}
		_, _ = h.Write(p) // hash.Hash.Write never returns an error
		return true
	})
	if err != nil {
		return dst[:start-1], err
	}
	if len(dst)-start != pagefile.IndexPrefixBytes {
		return dst[:start-1], corrupt("KEY_BY_ID chain shorter than the D21 prefix")
	}
	var sum [sha256.Size]byte
	dst = append(dst, h.Sum(sum[:0])[:pagefile.IndexHashBytes]...)
	return binary.BigEndian.AppendUint64(dst, id), nil
}
