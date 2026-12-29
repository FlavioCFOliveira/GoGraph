package storefile

import (
	"context"
	"io"
)

// maxContextRead bounds one read between two looks at the context.
const maxContextRead = 1 << 20

// ContextReader returns a reader of r that fails with the error of ctx once ctx has ended, also in
// the middle of a long read.
//
// Concurrency: as r.
func ContextReader(ctx context.Context, r io.Reader) io.Reader {
	if ctx.Done() == nil {
		return r
	}
	return &contextReader{ctx: ctx, r: r}
}

type contextReader struct {
	ctx context.Context //nolint:containedctx // it is the context of the one operation that reads r
	r   io.Reader
}

func (c *contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p[:min(len(p), maxContextRead)])
}
