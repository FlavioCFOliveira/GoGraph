package paged

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// InternKeyForTest runs the first half of [Tx.CreateKeyedNode]: the user-key
// intern of key, without the node record write that follows it. Test-only
// seam (task 3708): a test runs purge between the two halves.
func InternKeyForTest[N comparable, W any](ctx context.Context, t *Tx[N, W], key N) (uint64, record.InternOutcome, error) {
	if err := t.ensureWriter(ctx); err != nil {
		return 0, 0, err
	}
	return t.g.keys.Intern(ctx, &t.ukw, key)
}

// ReviveNodeForTest runs the second half of [Tx.CreateKeyedNode] after an
// [record.InternRevived] outcome: the node record revival of id, which ends the
// write that [InternKeyForTest] began.
func ReviveNodeForTest[N comparable, W any](ctx context.Context, t *Tx[N, W], id uint64) (err error) {
	defer t.endWrite(&err)
	return t.createNode(ctx, id, opRevive, nil, nil)
}
