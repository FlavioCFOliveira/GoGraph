package record

// synthkeys.go — the durable high-water of the synthetic node keys a layer
// above the store mints (sprint 382, task 3488, decision D585;
// docs/storage-format-v1.md §5.2, index.bin meta slot 6).
//
// # Responsibility and boundaries
//
// The Cypher engine uses it no more: the nodes it creates have no stored key
// (derivedkeys.go, rmp #4246). It is kept for the stores that have a value in the
// slot and for other callers of the sequence. The engine gave every node a CREATE
// or MERGE made a hidden key "__cx_<infix><hex>" whose value it drew from a per-graph sequence
// (graph/value.KeySequence). A sequence that restarts from the live keys after a
// reopen hands a deleted node's key out again. This counter makes the
// sequence's bound durable: no value above [SynthKeyCounter.HighWater] has been
// handed out, and a value is handed out only after a record raising the
// high-water past it is durable in the WAL. After any restart, crash recovery
// included, the sequence restarts at the high-water, so a key is never handed
// out twice; a reopen skips values (the unused rest of each writer's block of
// the sequence, graph/lpg/paged synthblocks.go, D599, and of the last reserved
// block), never reuses one.
//
// It owns index.bin's meta slot 6. It does not own the key format, the
// sequence, or the uniqueness probe against keys written outside the sequence
// (cypher/exec mintNodeKey).
//
// # Cost
//
// The high-water advances in blocks of [SynthKeyBlock] values: one redo-only
// SYS META_SET record and one WAL group sync per block, none on the values
// inside it.

import (
	"context"
	"fmt"
	"math"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// SynthKeyBlock is the number of synthetic-key values one high-water advance
// reserves.
const SynthKeyBlock = 1024

// SynthKeyCounterConfig configures [NewSynthKeyCounter]. Every field is
// required.
type SynthKeyCounterConfig struct {
	Pager  *pagecache.Pager
	Frames *pagecache.FrameTable
	Arena  *pagecache.Arena
	Logger *pagecache.PageLogger
	WAL    *wal.Writer
}

// SynthKeyCounter is the durable high-water of a store's synthetic node keys.
//
// SynthKeyCounter is safe for concurrent use by any number of goroutines:
// [SynthKeyCounter.HighWater] is one atomic load; concurrent
// [SynthKeyCounter.Reserve] calls that must advance the high-water serialise
// on one semaphore, and the others return after one atomic load.
type SynthKeyCounter struct {
	env sysEnv
	sem chan struct{}
	// hw is the durable high-water.
	hw atomic.Uint64
	// logged is the value the meta slot holds in the page cache: above hw
	// only after a record was logged whose sync failed. Guarded by sem.
	logged uint64
}

// NewSynthKeyCounter returns the counter over cfg, reading its high-water from
// index.bin's meta page as recovery left it.
func NewSynthKeyCounter(ctx context.Context, cfg SynthKeyCounterConfig) (*SynthKeyCounter, error) {
	env := sysEnv{pager: cfg.Pager, frames: cfg.Frames, arena: cfg.Arena, logger: cfg.Logger, wal: cfg.WAL}
	if err := env.validate("synthetic-key counter"); err != nil {
		return nil, err
	}
	var hw [1]uint64
	if err := env.readMetaSlots(ctx, []int{pagefile.MetaSlotSynthKeyHighWater}, hw[:]); err != nil {
		return nil, err
	}
	c := &SynthKeyCounter{env: env, sem: make(chan struct{}, 1), logged: hw[0]}
	c.hw.Store(hw[0])
	return c, nil
}

// HighWater returns the largest value that may have been handed out; 0 when
// none has. A sequence that restarts over the store starts above it.
func (c *SynthKeyCounter) HighWater() uint64 { return c.hw.Load() }

// Reserve makes v safe to hand out: on return with a nil error the high-water
// is at least v and the record that raised it is durable in the WAL. A v at or
// below the high-water returns at once. Otherwise one SYS META_SET record
// raises the high-water to v rounded up to a multiple of [SynthKeyBlock], and
// the WAL is synced up to it.
//
// Errors: page-cache and WAL errors, corruption of the meta page, and ctx's
// error. On error v must not be handed out.
func (c *SynthKeyCounter) Reserve(ctx context.Context, v uint64) error {
	if v <= c.hw.Load() {
		return nil
	}
	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-c.sem }()
	cur := c.hw.Load()
	if v <= cur {
		return nil
	}
	next := uint64(math.MaxUint64)
	if v <= math.MaxUint64-(SynthKeyBlock-1) {
		next = (v + SynthKeyBlock - 1) / SynthKeyBlock * SynthKeyBlock
	}
	next = max(next, c.logged)
	lsn, err := c.env.logMetaSetAt(ctx, pagefile.FileKindIndex, pagefile.MetaSlotSynthKeyHighWater, c.logged, next)
	if err != nil {
		return fmt.Errorf("record: synthetic-key high-water: %w", err)
	}
	c.logged = next
	if err := c.env.wal.SyncGroup(lsn); err != nil {
		return fmt.Errorf("record: synthetic-key high-water sync: %w", err)
	}
	c.hw.Store(next)
	return nil
}
