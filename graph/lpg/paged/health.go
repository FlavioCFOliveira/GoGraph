package paged

import (
	"errors"
	"fmt"
)

// ErrDegraded is wrapped by the error of [Graph.Health] while the store serves reads
// and writes but a background service keeps failing and repeats its work. If the cause
// lasts, disk space is not given back, and writes fail in the end.
var ErrDegraded = errors.New("paged: a background service of the store keeps failing")

// Health returns nil while the store and its background services work. It returns the
// error every operation is refused with once the store has stopped (it wraps
// pagefile.ErrStoreUnavailable) or is closed ([ErrClosed]), and otherwise an error that
// wraps [ErrDegraded] and names each failing service with its cause.
//
// It reads state in memory only: no page, no log, no lock. Safe for concurrent use, at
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
	add("page reclaimer", c.Reclaimer.Err())
	add("page reclaimer", c.Reclaimer.Retrying())
	add("checkpoint", c.Checkpoint.Failing())
	if errs == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrDegraded, errors.Join(errs...))
}

// publishUndoGauges is the publisher's source of the undo gauges. The purger is built
// after the publisher.
func (c *Components) publishUndoGauges() {
	if c.Purger != nil {
		c.Purger.PublishMetrics()
	}
}
