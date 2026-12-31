package pagecache

import (
	"runtime"
	"sync"
	"sync/atomic"
)

// hitcount.go — the count of page hits (rmp #4238).
//
// Each access to a page in the cache is counted, and the total is read only when somebody asks for
// the metrics. An atomic addition on one of 32 lines, chosen by the address of the stack, let two of
// 8 goroutines often take one line from each other at each page.
//
// So a goroutine counts in a cell that is its own for the moment: a sync.Pool, whose part for each
// processor hands the same cell back to the work that runs there, lends it for one count. Nobody
// else has the cell meanwhile, so the count is a load and a store, and no read-modify-write that has to win
// the line. Two uses of a cell are in order because the pool hands it on.
//
// The cells are in a list, and the total is the sum over the list: each count is in it as soon as
// it is made, whoever has the cell, so a read that fails or is cancelled counts too. A
// garbage collection can take a lender from the pool; its cell then goes back to the
// list of free ones with its count, and the next lender gets it. So there are no more cells than goroutines
// counted at once, plus those that wait for their cleanup.
//
// The pager counts by itself, and not its callers in their working memory, because some sixty places
// in four packages ask it for pages, and a step of a B+tree descent has no such memory.

// hitCell is one part of the total, alone on its cache lines.
type hitCell struct {
	n atomic.Uint64
	_ [128 - 8]byte
}

// hitLender is what the pool keeps: a cell and nothing else. It is an object of its own so that its
// end can be noticed while the list still holds the cell.
type hitLender struct{ cell *hitCell }

// hitCounter counts page hits. It is safe for concurrent use. Make it with [newHitCounter]; it is an
// object of its own, because a cleanup that has not run yet keeps it alive.
type hitCounter struct {
	pool sync.Pool // *hitLender

	mu    sync.Mutex
	cells []*hitCell // guarded by mu: every cell
	free  []*hitCell // guarded by mu: those without a lender

	// plain is the count of a race build, where a sync.Pool drops one of four lenders.
	plain atomic.Uint64
}

// newHitCounter returns a counter at 0.
func newHitCounter() *hitCounter { return new(hitCounter) }

// inc adds one to the count. It allocates only when the pool has no lender.
func (c *hitCounter) inc() {
	if raceBuild {
		c.plain.Add(1)
		return
	}
	l, ok := c.pool.Get().(*hitLender)
	if !ok {
		l = c.lender()
	}
	n := &l.cell.n
	n.Store(n.Load() + 1) // no other goroutine has l
	c.pool.Put(l)
}

// lender returns a lender with a cell that no other has.
func (c *hitCounter) lender() *hitLender {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := new(hitLender)
	if n := len(c.free); n > 0 {
		l.cell, c.free = c.free[n-1], c.free[:n-1]
	} else {
		l.cell = new(hitCell)
		c.cells = append(c.cells, l.cell)
	}
	runtime.AddCleanup(l, c.giveBack, l.cell)
	return l
}

// giveBack takes the cell of a lender that is gone.
func (c *hitCounter) giveBack(cell *hitCell) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.free = append(c.free, cell)
}

// load returns the count. It is exact, and never goes down.
func (c *hitCounter) load() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.plain.Load()
	for _, cell := range c.cells {
		n += cell.n.Load()
	}
	return n
}
