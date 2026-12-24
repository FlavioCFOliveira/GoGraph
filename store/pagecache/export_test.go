package pagecache

import (
	"context"
	"slices"
)

// SetVictimHookForTest returns a FrameSource over e whose victim choice is
// pick's: on every AcquireFree it lists the frames that are BOUND, clean,
// unpinned and not latched, asks pick for one of them, and evicts that frame
// in place, whatever its CLOCK usage counter. When no frame qualifies, pick
// returns a frame outside the list, or the chosen frame changed before it
// could be detached, it falls back to e.AcquireFree. Wire it as
// PagerConfig.Source; e still runs the background evictor and write-back.
//
// It is the test-only seam of the page-cache conformance suite
// (internal/testfw/conform/cacheconf, task 3652): correctness must not depend
// on which page is evicted (Lucene MockRandomMergePolicy principle). It adds
// no production API. pick is called on the faulting goroutine, possibly from
// several goroutines at once, and must be safe for that.
func SetVictimHookForTest(e *Evictor, pick func(candidates []uint32) uint32) FrameSource {
	return &victimSource{e: e, pick: pick}
}

// victimSource is the FrameSource SetVictimHookForTest returns.
type victimSource struct {
	e    *Evictor
	pick func(candidates []uint32) uint32
}

// AcquireFree evicts pick's victim, or falls back to the evictor.
func (v *victimSource) AcquireFree(ctx context.Context) (uint32, error) {
	if err := ctx.Err(); err != nil {
		return UnmappedFrame, err
	}
	if !v.e.closed.Load() {
		var cand []uint32
		for f := range v.e.frames.NumFrames() {
			s := v.e.frames.state[f].Load()
			if s&(bitX|sharedMask|pinMask|bitDirty) == 0 && s&frameStateMask == boundState {
				cand = append(cand, f)
			}
		}
		if len(cand) > 0 {
			f := v.pick(cand)
			if slices.Contains(cand, f) && v.e.detach(f, Unbound, UsageMax) {
				v.e.stats.cooperative.Add(1)
				return f, nil
			}
		}
	}
	return v.e.AcquireFree(ctx)
}

// ReleaseFree returns an unused frame to the evictor's free list.
func (v *victimSource) ReleaseFree(f uint32) { v.e.ReleaseFree(f) }
