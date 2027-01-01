package pagedcommit

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// CommitOpsSingle is [Backend.CommitOps] that writes each op by itself: the oracle of the folds of
// noderun.go.
func CommitOpsSingle[N comparable, W any](ctx context.Context, b *Backend[N, W], ops []txn.Op[N, W]) error {
	a := b.newApplier()
	a.single = true
	return b.update(ctx, a, ops)
}
