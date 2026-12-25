package check

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// A store that was not closed is judged as the next open will find it (rmp #4049): the real
// recovery runs on an overlay in memory, and the checks that hold for a closed store run on its
// result.

// recoverInMemory opens the store in dir on o as an open does, waits until the transactions that
// the crash cut are rolled back, and closes it. pending reports that there was something to
// recover besides the log: such transactions, or index builds that never finished. damage says
// why the open refuses the store. The error reports that the recovery could not run.
func recoverInMemory(ctx context.Context, o *overlay, dir string) (pending bool, damage, err error) {
	ctx = metrics.Quiet(ctx)
	c, err := paged.Assemble(ctx, dir, &paged.Options{
		FS: o, WALFS: overlayWAL{o}, AssertNotCopied: true, Label: "verify",
		// Only the open and the close write checkpoints.
		CheckpointInterval: 1 << 62, CheckpointWALBytes: 1 << 62,
	})
	if err == nil {
		// The gauges of the process describe the stores it has open.
		if c.Publisher, err = metrics.NewPublisher(&metrics.PublisherConfig{Sources: []func(){func() {}}}); err == nil {
			pending, err = settle(ctx, c)
		}
		err = errors.Join(err, c.Close(context.WithoutCancel(ctx)))
	}
	switch {
	case err == nil:
		return pending, nil, nil
	case o.full.Load():
		return pending, nil, fmt.Errorf("%w: the recovery changes more than %d bytes", ErrMemory, o.limit)
	case ctx.Err() != nil:
		return pending, nil, ctx.Err()
	case !storecheck.IsDamage(err):
		// A file could not be opened or read, or memory ran out: that says nothing about
		// the store.
		return pending, nil, fmt.Errorf("recover the store in memory: %w", err)
	}
	return pending, err, nil
}

// settle starts the components and does what an open does before it returns, and what it leaves
// to the background.
func settle(ctx context.Context, c *paged.Components) (pending bool, err error) {
	if err := c.Start(ctx); err != nil {
		return false, err
	}
	for def, err := range c.Schema.All(ctx) {
		if err != nil {
			return false, err
		}
		pending = pending || def.State == record.SchemaPopulating
	}
	pending = pending || c.Rollback.Stats().Losers > 0
	// A log that ends in a CHECKPOINT is that of a closed store, or of one where a commit came after
	// that checkpoint had folded the counters: only the recovery has its counts (rmp #4126).
	pending = pending || c.Recovery != nil && c.Recovery.Stats.CountReplays > 0
	cfg := paged.Config[string, []byte]{Codec: rawKey{}, Weightless: true}
	if c.Files.Weight().Kind != pagefile.WeightNone {
		cfg.WeightCodec, cfg.Weightless = rawWeight{}, false
	}
	g, err := paged.New(c, cfg)
	if err != nil {
		return pending, err
	}
	if err := g.DropUnacknowledgedSchema(ctx); err != nil {
		return pending, err
	}
	for {
		st := c.Rollback.Stats()
		if st.Failed > 0 {
			return pending, fmt.Errorf("roll back a transaction: %w", c.Rollback.Err())
		}
		if st.Queued == 0 && st.Completed+st.Abandoned >= st.Losers+st.HandedOff {
			return pending, nil
		}
		select {
		case <-ctx.Done():
			return pending, ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

// rawKey and rawWeight pass the bytes of the store through: the recovery looks no key up.
type rawKey struct{}

func (rawKey) Encode(b []byte, v string) ([]byte, error)     { return append(b, v...), nil }
func (rawKey) Decode(b []byte) (v string, _ []byte, _ error) { return string(b), nil, nil }

type rawWeight struct{}

func (rawWeight) Encode(b, w []byte) ([]byte, error)          { return append(b, w...), nil }
func (rawWeight) Decode(b []byte) (w, rest []byte, err error) { return b, nil, nil }

// verifyStore checks the store in dir, read through fsys and walFS. recovered reports that it was
// not closed and that its recovery went through. memory is VerifyOptions.MemoryBytes.
func verifyStore(ctx context.Context, fsys pagefile.FS, walFS storecheck.WALFS, dir string, level storecheck.Level, memory int64) (rep *storecheck.Report, recovered bool, err error) {
	if memory <= 0 {
		memory = DefaultMemoryBytes
	}
	rep, err = storecheck.Check(ctx, storecheck.Input{FS: fsys, WALFS: walFS, Dir: dir, OnlyClosed: true, MemoryBytes: memory}, level)
	if err != nil {
		return nil, false, err
	}
	// Damage of the files as they are, of a checksum, a header or the log, stands, whatever a
	// recovery makes of it.
	files := slices.ContainsFunc(rep.Findings, func(f storecheck.Finding) bool {
		return f.Level == storecheck.LevelChecksum && !f.Kind.Benign()
	})
	if files || !rep.Unclosed && !rep.Damaged() {
		return rep, false, nil
	}
	o, err := newOverlay(fsys, memory)
	if err != nil {
		return nil, false, err
	}
	defer o.close()
	pending, damage, err := recoverInMemory(ctx, o, dir)
	if err != nil {
		return nil, false, err
	}
	if !rep.Unclosed && !pending && damage == nil {
		return rep, false, nil // closed, and nothing was left to do: the findings stand
	}
	if damage != nil {
		rep.Findings = append(rep.Findings, storecheck.Finding{
			Level: storecheck.LevelChecksum, Page: storecheck.NoPage, Offset: -1, Kind: storecheck.KindRecovery,
			Detail: fmt.Sprintf("an open cannot recover the store: %v", damage),
		})
		return rep, false, nil
	}
	after, err := storecheck.Check(ctx, storecheck.Input{FS: o, WALFS: overlayWAL{o}, Dir: dir}, level)
	if err != nil {
		return nil, false, err
	}
	// What was read is what is on disk; what is wrong is what recovery leaves.
	after.Stats.Pages, after.Stats.Frames = rep.Stats.Pages, rep.Stats.Frames
	after.Findings = append(slices.DeleteFunc(rep.Findings, func(f storecheck.Finding) bool { return !f.Kind.Benign() }), after.Findings...)
	return after, true, nil
}
