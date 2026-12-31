package record

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
)

func init() { readseam.Register(readseam.NodeLabelsVia, nodeLabelsVia) }

// nodeLabelsVia is [Visibility.NodeLabels] for a scan: the pages of the newest version are
// faulted through ring r when r is not nil, as [Visibility.NodePropsVia] faults them.
func nodeLabelsVia(ctx context.Context, v *Visibility, r *pagecache.Ring, id uint64, s mvcc.Snapshot, b *VisBuffer) (NodeLabels, bool, error) {
	body, ok, err := v.nodePart(ctx, r, id, s, b, partLabels, nil)
	if err != nil || !ok {
		return NodeLabels{}, false, err
	}
	return body.Labels(), true, nil
}
