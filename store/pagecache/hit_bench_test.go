package pagecache

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

// wrapCtx has the shape of the statement context the Cypher executor passes
// down (internal/memtrack stmtCtx): Err is its own method that defers to the
// wrapped context, so a check costs two interface calls.
type wrapCtx struct {
	context.Context //nolint:containedctx // a context.Context implementation wraps its parent by definition
	background      bool
}

func (c *wrapCtx) Err() error {
	if c.background {
		return nil
	}
	return c.Context.Err()
}

// BenchmarkResidentHit measures a page-cache hit on resident pages (task
// 3607): Fault alone, and the optimistic read of a record slot the record
// stores make (Fault, OptimisticBegin, 16 atomic word loads, Validate). The
// pages are faulted once before the timer starts, so every timed access is a
// hit; the page order is a prime stride, so consecutive accesses touch
// different frames.
func BenchmarkResidentHit(b *testing.B) {
	// firstPage leaves the file's reserved pages (meta, space map) out.
	const frames, pages, stride, firstPage = 128, 64, 37, 16
	for _, op := range []string{"Fault", "OptimisticRead"} {
		for _, g := range []int{1, 8} {
			b.Run(fmt.Sprintf("op=%s/goroutines=%d", op, g), func(b *testing.B) {
				c := newCache(b, cacheOpts{frames: frames})
				parent, cancel := context.WithCancel(context.Background())
				defer cancel()
				ctx := &wrapCtx{Context: parent}
				for pg := range uint64(pages) {
					no := firstPage + pg
					c.file.putPage(no, nodePage(no, 1, no))
					if _, err := c.pager.Fault(ctx, kNodes, no); err != nil {
						b.Fatal(err)
					}
				}
				read := op == "OptimisticRead"
				b.ReportAllocs()
				b.ResetTimer()
				var wg sync.WaitGroup
				for w := range g {
					n := b.N / g
					if w < b.N%g {
						n++
					}
					wg.Go(func() {
						var slot [16]uint64
						pg := uint64(w)
						for range n {
							pg = (pg + stride) % pages
							no := firstPage + pg
							f, err := c.pager.Fault(ctx, kNodes, no)
							if err != nil {
								b.Error(err)
								return
							}
							if !read {
								continue
							}
							v, ok := c.frames.OptimisticBegin(f, MakeBinding(uint8(kNodes), no))
							if !ok {
								b.Error("optimistic begin failed on a resident page")
								return
							}
							c.arena.CopyWords(f, 0, slot[:])
							if !c.frames.Validate(f, v) || slot[tagWord] != no {
								b.Error("optimistic read did not validate")
								return
							}
						}
					})
				}
				wg.Wait()
				b.StopTimer()
				if f := c.pager.Stats().Faults; f != pages {
					b.Fatalf("faults = %d, want %d (every timed access must hit)", f, pages)
				}
			})
		}
	}
}
