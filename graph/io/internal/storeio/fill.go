package storeio

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// Fill imports what read gives its [Sink] into g, a new graph of the caller, and returns
// the count of read. It commits as it goes ([NewBatchImporter]): after an error g holds a
// part of the input, and the caller closes and drops it.
func Fill(ctx context.Context, g *lpg.Graph[string, int64], read func(Sink) (int, error)) (int, error) {
	pg, ok := g.Backend().(*Graph)
	if !ok {
		return 0, fmt.Errorf("graph/io: import into a %T backend: %w", g.Backend(), lpg.ErrBackendUnsupported)
	}
	im, err := NewBatchImporter(pg)
	if err != nil {
		return 0, err
	}
	n, err := read(im)
	if err != nil {
		return n, errors.Join(err, im.Rollback(ctx))
	}
	return n, im.Commit(ctx)
}
