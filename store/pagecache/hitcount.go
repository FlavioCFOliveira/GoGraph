package pagecache

import "unsafe"

// hitcount.go — the count of page hits (rmp #4238).
//
// Each access to a page in the cache is counted, and the total is read only when somebody asks for
// the metrics. The count is an atomic addition on one of many lines, chosen by the address of the
// stack of the goroutine. On 32 lines two of 8 goroutines often took one line from each other at
// each page. On hitLines lines that is seldom, and the addition is three times as fast as taking
// a cell that nobody else has from a sync.Pool and giving it back.

const (
	hitLineBits = 9
	hitLines    = 1 << hitLineBits
)

// hitCounter counts page hits, in 64 KiB. It is safe for concurrent use.
type hitCounter struct {
	lines [hitLines]hitShard
}

// inc adds one to the count.
func (c *hitCounter) inc() {
	// As in [stripedCounter.add], the address is a hint only.
	var x byte
	base := uint64(uintptr(unsafe.Pointer(&x)) >> hitStackShift) //nolint:gosec // G103: address sampled as an integer hint; never dereferenced.
	c.lines[(base*hitFibMul)>>(64-hitLineBits)].n.Add(1)
}

// load returns the count. It never goes down.
func (c *hitCounter) load() uint64 {
	var n uint64
	for i := range c.lines {
		n += c.lines[i].n.Load()
	}
	return n
}
