package paged

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// ErrDegraded is wrapped by the error of [Graph.Health] while the store serves reads
// and writes but a background service keeps failing and repeats its work, or purge has been
// behind for more than a minute with history that no snapshot holds. If the cause
// lasts, disk space is not given back, and writes fail in the end.
var ErrDegraded = errors.New("paged: a background service of the store keeps failing or is behind")

// ErrWritesRefused is wrapped by the error of [Graph.Health] while the store serves
// reads and refuses new write transactions, because one of its bounds is used up. The
// store works: the state ends by itself once the transactions or snapshots that hold the
// bound end. The error names the bound, and for how long the oldest snapshot has held
// purge back.
var ErrWritesRefused = errors.New("paged: the store refuses new write transactions")

// Health returns nil while the store and its background services work and it takes write
// transactions. It returns the
// error every operation is refused with once the store has stopped (it wraps
// pagefile.ErrStoreUnavailable) or is closed ([ErrClosed]), and otherwise an error that
// wraps [ErrDegraded] and names each failing service with its cause, or
// [ErrWritesRefused] and names each bound that is used up, or both.
//
// It reads state in memory only: no page, no log, no lock held by a wait or a write. Safe for concurrent use, at
// any time, also after Close.
func (g *Graph[N, W]) Health() error {
	if err := g.usable(); err != nil {
		return err
	}
	c := g.c
	for _, err := range [...]error{c.Undo.Err(), c.WAL.Poisoned(), c.Rollback.Err(), c.Purger.Err()} {
		if err != nil {
			return g.failStop(err)
		}
	}
	var errs []error
	add := func(service string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", service, err))
		}
	}
	add("purge", c.Purger.Retrying())
	add("purge", c.Purger.Behind())
	add("page reclaimer", c.Reclaimer.Err())
	add("page reclaimer", c.Reclaimer.Retrying())
	add("checkpoint", c.Checkpoint.Failing())
	var state error
	if errs != nil {
		state = fmt.Errorf("%w: %w", ErrDegraded, errors.Join(errs...))
	}
	if full := c.usedUp(); full != "" {
		refused := fmt.Errorf("%w: %s", ErrWritesRefused, full)
		if state == nil {
			return refused
		}
		return errors.Join(state, refused)
	}
	return state
}

// usedUp names each bound that refuses new write transactions now, with what holds it;
// empty when none does.
func (c *Components) usedUp() string {
	var full []string
	if s := c.Undo.SpaceStats(); s.LiveBytes >= s.Limit {
		full = append(full, fmt.Sprintf("undo space: %d live bytes, limit %d", s.LiveBytes, s.Limit))
	}
	// A stream that a transaction holds is no matter of the rings: the write admission
	// has a slot for each.
	if s := c.Status.Stats(); s.Ready == 0 && s.StreamsHeld < s.Serving {
		full = append(full, fmt.Sprintf("commit-status rings: %d entries of %d, none free for a new transaction", s.Entries, s.Serving*mvcc.CommitRingSlots))
	}
	if c.admit != nil && c.admit.refusing() {
		full = append(full, fmt.Sprintf("write admission: %d slots, all held by write transactions that stay open", c.admit.limit))
	}
	if full == nil {
		return ""
	}
	return strings.Join(full, "; ") + c.heldText()
}

// heldText says, for the text of an error, for how long the oldest snapshot has held
// purge back; empty when none does.
func (c *Components) heldText() string {
	if c.Purger == nil {
		return ""
	}
	s := c.Purger.Stats()
	if s.HeldCommits == 0 {
		return ""
	}
	return fmt.Sprintf("; the oldest snapshot has held purge back for %v (%d commits)", s.HeldFor.Round(time.Millisecond), s.HeldCommits)
}

// publishUndoGauges is the publisher's source of the gauges of undo, rings and snapshots. The purger is built
// after the publisher.
func (c *Components) publishUndoGauges() {
	if c.Purger != nil {
		c.Purger.PublishMetrics()
	}
}
