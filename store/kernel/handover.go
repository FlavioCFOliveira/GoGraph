package kernel

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// These functions let the module take the version of a node that a scan or a seek has read to
// check its index entry, and give it to a property cursor (nodeseam).

func init() {
	nodeseam.RegisterKernel(nodeVersion, scanVersion, seekVersion, adoptVersion, labelCandidates)
	readseam.Register(readseam.PropFound, propFound)
	readseam.Register(readseam.PropBlock, propBlock)
}

// nodeVersion gives the version of the current node of a node cursor.
func nodeVersion(c *NodeCursor, v *nodeseam.Version) bool {
	if c.nodeCursor == nil || !c.positioned {
		return false
	}
	c.inv.live("NodeCursor.PropBlock")
	return nodeseam.VersionOf(&c.body, v)
}

// scanVersion gives the version of the current node of a label scan after ReadWhole.
func scanVersion(c *LabelScanCursor, v *nodeseam.Version) bool {
	if c.labelScan == nil || !c.open {
		return false
	}
	c.inv.live("LabelScanCursor.PropBlock")
	return nodeseam.TokenVersion(&c.tc, v)
}

// seekVersion gives the version of the current node of an index seek.
func seekVersion(c *IndexSeekCursor, v *nodeseam.Version) bool {
	if c.indexSeek == nil || !c.open {
		return false
	}
	c.inv.access("IndexSeekCursor.ID")
	return nodeseam.PropVersion(&c.pc, v)
}

// adoptVersion positions c on a version that another cursor has read.
func adoptVersion(ctx context.Context, c *PropertyCursor, s mvcc.Snapshot, id uint64, v *nodeseam.Version, labels []uint32) error {
	return c.adopt(ctx, s, id, v, labels)
}

// labelCandidates lists the nodes that may carry label.
func labelCandidates(ctx context.Context, k *Kernel, label uint32, to uint64, fn func(base, bits uint64) error) error {
	return nodeseam.TokenCandidates(ctx, k.idx.Labels(), label, to, fn)
}

// propFound is [PropertyCursor.Find] that returns the entry in the memory of c, nil for a property
// that the version does not hold.
func propFound(c *PropertyCursor, key uint32) (*record.PropEntry, error) {
	if found, err := c.Find(key); err != nil || !found {
		return nil, err
	}
	return &c.ent, nil
}

// propBlock returns the property block of the node that c was positioned on by InitNode or by a
// hand-over, in the memory of c.
func propBlock(c *PropertyCursor) ([]byte, bool) {
	if c.propertyCursor == nil || !c.ready || !c.hasLabels || c.err != nil {
		return nil, false
	}
	c.inv.live("PropertyCursor.Entry")
	return c.block, true
}
