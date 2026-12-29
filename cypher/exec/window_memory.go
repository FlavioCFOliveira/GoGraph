package exec

import (
	"context"
	"errors"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// MemoryOpener returns the memory account that the window of a parallel scan charges, and what
// ends its use. The account is nil when nothing bounds the memory.
type MemoryOpener func(ctx context.Context) (st *memtrack.Stmt, done func(), err error)

const (
	// windowMemoryFree is what the window of a parallel scan holds without telling the
	// account, so that a short scan opens none.
	windowMemoryFree = 256 << 10
	// windowMemoryStep is how much a worker collects before it tells the window.
	windowMemoryStep = 64 << 10
)

// windowMemory counts the rows that a parallel scan has made and its consumer has not taken
// yet (rmp #4123, #4136). The workers and the consumer share it. The zero value counts nothing.
//
// A worker whose rows would take the window over its share waits until the consumer has taken
// others. The worker of the morsel that the consumer asks for never waits, so one of them can
// always go on: morsels are handed out in order, thus that morsel has a worker once any later
// one has. The account refuses what goes beyond, and the scan then ends its workers and goes on
// without them ([ParallelScanProject.WithSerialFallback]).
type windowMemory struct {
	estimate func(Row) int64
	open     MemoryOpener
	share    int64

	mu    sync.Mutex
	held  int64
	head  int           // the morsel the consumer asks for, or takes next
	wake  chan struct{} // closed when held or head changes; nil while no worker waits
	local memtrack.Local
	done  func() // nil until the account is there
}

// on reports whether rows are counted at all.
func (m *windowMemory) on() bool { return m.estimate != nil && m.open != nil }

// grow counts n bytes of the rows of morsel k. It waits for room, and returns the error of ctx
// or the refusal of the account.
func (m *windowMemory) grow(ctx context.Context, k int, n int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k != m.head && m.held+n > m.share {
		if m.wake == nil {
			m.wake = make(chan struct{})
		}
		wake := m.wake
		m.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
		}
		m.mu.Lock()
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	m.held += n
	if m.done == nil {
		if m.held <= windowMemoryFree {
			return nil
		}
		st, done, err := m.open(ctx)
		if err != nil {
			return err
		}
		m.done = done
		m.local.Bind(st)
	}
	return m.local.Grow(m.held - m.local.Used())
}

// next records that the consumer has taken n bytes and now asks for morsel head.
func (m *windowMemory) next(head int, n int64) {
	if !m.on() {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if n == 0 && head == m.head {
		return
	}
	m.head = head
	m.held -= n
	if m.done != nil && n > 0 {
		m.local.Shrink(m.local.Used() - m.held)
		m.local.Trim()
	}
	if m.wake != nil {
		close(m.wake)
		m.wake = nil
	}
}

// close returns everything, for a new run. No worker runs any more.
func (m *windowMemory) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.done != nil {
		m.local.Close()
		m.done()
		m.done = nil
	}
	m.local, m.held, m.head, m.wake = memtrack.Local{}, 0, 0, nil
}

// refusedMemory reports whether err is the refusal of a memory account.
func refusedMemory(err error) bool {
	return errors.Is(err, memtrack.ErrStatementExceeded) || errors.Is(err, memtrack.ErrPoolExhausted)
}

// morselCharge is what the rows of one morsel take, counted by the worker that makes them.
type morselCharge struct {
	mem            *windowMemory // nil: nothing is counted
	k              int           // the morsel
	pending, total int64
}

// row counts one more row.
func (c *morselCharge) row(ctx context.Context, row Row) error {
	if c.mem == nil {
		return nil
	}
	c.pending += c.mem.estimate(row)
	if c.pending < windowMemoryStep {
		return nil
	}
	return c.flush(ctx)
}

// flush tells the window what is counted and not yet told.
func (c *morselCharge) flush(ctx context.Context) error {
	n := c.pending
	if c.mem == nil || n == 0 {
		return nil
	}
	c.pending = 0
	if err := c.mem.grow(ctx, c.k, n); err != nil {
		return err
	}
	c.total += n
	return nil
}
