package index

import (
	"github.com/FlavioCFOliveira/GoGraph/internal/readahead"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
)

// A scan of a label knows its next candidates from the bitsets before it reads their nodes
// (rmp #4227). Once the page cache is full, it reads them through a scan ring, unless the label
// is small, and reads the pages of neighbours together when it has found one absent. It decides so at its second
// bitset: a scan that ends in the first one, of a few nodes or under a LIMIT, does nothing for it.

func init() {
	readseam.Register(readseam.TokenScan, func(c *TokenCursor, src *readahead.Source) { c.src = src })
}

// tokenAhead is the read-ahead of one scan. While it is active, the candidates go through its
// queue. A nil tokenAhead is empty.
type tokenAhead struct {
	nodes readahead.Nodes
	err   error // that ended the bitsets; it follows the candidates in the queue
}

// startAhead makes the read-ahead of a scan of nodes over a full cache.
func (c *tokenScan) startAhead() {
	toks := c.toks
	if len(c.legs) == 0 {
		toks = []uint32{c.token}
	}
	c.lk.ring = c.src.ScanRing(c.ctx, c.s, toks)
	c.ahead = &tokenAhead{nodes: c.src.Nodes(c.lk.ring)}
}

// queued reports whether candidates, or an error behind them, wait in the queue.
func (a *tokenAhead) queued() bool { return a != nil && (a.nodes.Len() > 0 || a.err != nil) }

// takes reports whether the next candidate comes from the queue.
func (a *tokenAhead) takes() bool { return a != nil && (a.nodes.Active() || a.queued()) }

// fill puts the candidates of the next bitsets into the queue while it is active and has room
// for a whole one, and reports whether it holds a candidate. When it does not, the scan is at its
// end, or has failed.
func (a *tokenAhead) fill(c *tokenScan) bool {
	for a.nodes.Active() && !c.done && a.nodes.Free() >= 64 {
		for c.bits != 0 {
			if id, in := c.candidate(); in {
				a.nodes.Push(id, 0)
			}
		}
		if !c.advance() && c.err != nil {
			a.err, c.err = c.err, nil
		}
	}
	if a.nodes.Len() > 0 {
		return true
	}
	if a.err != nil {
		return c.fail(a.err)
	}
	return false
}

// close ends the read-ahead and its ring.
func (a *tokenAhead) close() {
	if a != nil {
		a.nodes.Close()
	}
}
