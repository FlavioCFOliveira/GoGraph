package paged

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// OpenInMemoryDir opens the committed paged store at dir — typically one
// store/bulk.Build just wrote — in the in-memory mode of [OpenInMemory]: no
// fsync (opts.NoSync is forced, the data-file and WAL filesystems are the
// operating system's with every sync elided; a nil opts selects every
// default), started, and owned by the graph. The graph takes ownership of
// dir: Close deletes it, and a failed open deletes it before returning, so
// the caller never removes dir itself. dir must be a private directory that
// nothing else uses; an empty dir is refused with [ErrInvalidConfig] and
// nothing is deleted. The store's weight encoding must be the one cfg's
// weight codec and opts.WeightCopy select (record.DetectWeightEncoding).
//
// It exists for test fixtures built in bulk: building a graph with
// store/bulk.Build and opening it here costs one build instead of one
// transaction per node and edge. Nothing in the store survives a crash or
// Close.
func OpenInMemoryDir[N comparable, W any](ctx context.Context, dir string, cfg Config[N, W], opts *Options) (g *Graph[N, W], err error) {
	if dir == "" {
		return nil, fmt.Errorf("%w: OpenInMemoryDir: empty directory", ErrInvalidConfig)
	}
	var c *Components
	defer func() {
		if err != nil && c == nil {
			// Components own dir only once assembled; before that the
			// directory is deleted here.
			err = errors.Join(err, removeTempDir(dir))
		}
	}()
	var o Options
	if opts != nil {
		if err := opts.Validate(); err != nil {
			return nil, err
		}
		o = *opts
	}
	var enc record.WeightEncoder[W]
	if cfg.WeightCodec != nil {
		enc = cfg.WeightCodec
	}
	weight, err := record.DetectWeightEncoding[W](enc, o.WeightCopy)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	names := codecNames(cfg.Codec, cfg.WeightCodec)
	o.NoSync, o.FS, o.Weight, o.Codecs = true, noSyncDataFS{inner: pagefile.NewOSFS(nil)}, &weight, &names
	o.inMemory = true
	asm, err := Assemble(ctx, dir, &o)
	if err != nil {
		return nil, err
	}
	c = asm
	c.tempDir = dir
	closeCtx := context.WithoutCancel(ctx)
	if err := c.Start(ctx); err != nil {
		return nil, errors.Join(err, c.Close(closeCtx))
	}
	pg, err := New[N, W](c, cfg)
	if err != nil {
		return nil, errors.Join(err, c.Close(closeCtx))
	}
	if err := pg.DropUnacknowledgedSchema(ctx); err != nil {
		return nil, errors.Join(err, pg.Close(closeCtx))
	}
	return pg, nil
}
