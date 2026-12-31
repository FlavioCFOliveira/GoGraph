package kernel

import (
	"context"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// These functions let the module take the version of a node that a scan or a seek has read to
// check its index entry, and give it to a property cursor (nodeseam).

func init() {
	nodeseam.RegisterKernel(nodeVersion, scanVersion, seekVersion, adoptVersion, labelCandidates)
	readseam.Register(readseam.PropBlock, propBlockOf)
	readseam.Register(readseam.PropEntryValue, propEntryValue)
}

// nodeVersion returns the version of the current node of a node cursor.
func nodeVersion(c *NodeCursor) (nodeseam.Version, bool) {
	if c.nodeCursor == nil || !c.positioned {
		return nodeseam.Version{}, false
	}
	c.inv.live("NodeCursor.PropBlock")
	return nodeseam.VersionOf(&c.body)
}

// scanVersion returns the version of the current node of a label scan after ReadWhole.
func scanVersion(c *LabelScanCursor) (nodeseam.Version, bool) {
	if c.labelScan == nil || !c.open {
		return nodeseam.Version{}, false
	}
	c.inv.live("LabelScanCursor.PropBlock")
	return nodeseam.TokenVersion(&c.tc)
}

// seekVersion returns the version of the current node of an index seek.
func seekVersion(c *IndexSeekCursor) (nodeseam.Version, bool) {
	if c.indexSeek == nil || !c.open {
		return nodeseam.Version{}, false
	}
	c.inv.access("IndexSeekCursor.ID")
	return nodeseam.PropVersion(&c.pc)
}

// adoptVersion positions c on a version that another cursor has read.
func adoptVersion(ctx context.Context, c *PropertyCursor, s mvcc.Snapshot, id uint64, v nodeseam.Version, labels []uint32) error { //nolint:gocritic // hugeParam: see nodeseam.Adopt
	return c.adopt(ctx, s, id, &v, labels)
}

// labelCandidates lists the nodes that may carry label.
func labelCandidates(ctx context.Context, k *Kernel, label uint32, to uint64, fn func(base, bits uint64) error) error {
	return nodeseam.TokenCandidates(ctx, k.idx.Labels(), label, to, fn)
}

// propBlockOf returns the property block of the version that c holds. It gives none that is too
// long for the offsets of [readseam.PropCells].
func propBlockOf(c *PropertyCursor) ([]byte, bool) {
	c.inv.live("PropertyCursor.Find")
	return c.block, c.ready && uint64(len(c.block)) < math.MaxUint32
}

// propEntryValue is [PropertyCursor.Value] for e, an entry of the block that c holds, on which c
// need not be positioned.
func propEntryValue(c *PropertyCursor, e record.PropEntry) (value.PropertyValue, error) {
	c.inv.live("PropertyCursor.Value")
	if !c.ready {
		return value.PropertyValue{}, ErrNoPosition
	}
	if e.OutOfLine && c.snap.Ended() {
		return value.PropertyValue{}, graph.ErrViewClosed // nothing keeps the chain any more
	}
	return e.Value(c.ctx, c.owner, c.k.chains)
}
