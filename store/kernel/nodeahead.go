package kernel

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/readahead"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
)

func init() {
	readseam.Register(readseam.KernelSource, kernelSource)
}

// kernelSource returns the read-ahead of k, nil when it has none.
func kernelSource(k *Kernel) *readahead.Source {
	if k == nil {
		return nil
	}
	return k.ahead
}

// scanAhead gives a scan of the label index the read-ahead of the store.
var scanAhead = readseam.Func[func(*index.TokenCursor, *readahead.Source)](readseam.TokenScan)

// labelCount is the [readahead.LabelCounter] of k: the count store, when it knows the answer
// for s. An error is left to the reads of the scan.
func (k *Kernel) labelCount(ctx context.Context, s mvcc.Snapshot, label uint32) (int64, bool) {
	n, exact, err := k.Counts(s, nil).Nodes(ctx, label)
	return n, exact && err == nil
}
