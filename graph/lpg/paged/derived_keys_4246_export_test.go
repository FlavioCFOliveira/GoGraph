package paged

import "context"

// AllocateUnkeyedForTest runs the first step of [Tx.CreateNode], the choice of the id. Test-only seam (rmp #4246): a test
// lets another transaction store a key before the node is written.
func AllocateUnkeyedForTest[N comparable, W any](ctx context.Context, t *Tx[N, W]) (uint64, error) {
	if err := t.ensureWriter(ctx); err != nil {
		return 0, err
	}
	return t.g.keys.AllocateUnkeyed(ctx, &t.ukw)
}

// WriteUnkeyedForTest runs the other steps of [Tx.CreateNode] for the id that [AllocateUnkeyedForTest] gave.
func WriteUnkeyedForTest[N comparable, W any](ctx context.Context, t *Tx[N, W], id uint64) (err error) {
	defer t.endWrite(&err)
	if err := t.createNode(ctx, id, opCreate, nil, nil); err != nil {
		return err
	}
	return t.g.keys.CheckUnkeyed(ctx, &t.ukw, id)
}
