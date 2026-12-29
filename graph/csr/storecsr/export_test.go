package storecsr

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// BuildCounted is [Build] with a given answer of the relationship counters: total arcs, or none
// when counted is false.
func BuildCounted[W any](ctx context.Context, src Source[W], filter Filter, budget *memtrack.Account, total uint64, counted bool) (*csr.CSR[W], error) {
	b, err := newBuilder(ctx, &src, &filter, budget)
	if err != nil {
		return nil, err
	}
	return b.run(total, counted)
}

// Counted returns what the relationship counters say of a build of src.
func Counted[W any](ctx context.Context, src Source[W], filter Filter, budget *memtrack.Account) (uint64, bool, error) {
	b, err := newBuilder(ctx, &src, &filter, budget)
	if err != nil {
		return 0, false, err
	}
	return b.counted()
}
