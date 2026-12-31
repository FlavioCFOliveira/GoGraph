package index

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeseam"
)

// The recheck reads the version of each node that a cursor returns. These functions let the
// module take that version from the cursor instead of reading the node again (nodeseam).

func init() {
	nodeseam.RegisterIndex(tokenVersion, propVersion, tokenCandidates)
}

// tokenVersion returns the version of the current node of a scan after ReadWhole.
func tokenVersion(c *TokenCursor) (nodeseam.Version, bool) {
	if c.tokenScan == nil || !c.read {
		return nodeseam.Version{}, false
	}
	return nodeseam.VersionOf(&c.body)
}

// propVersion returns the version of the current node of a seek.
func propVersion(c *PropCursor) (nodeseam.Version, bool) {
	if c.propScan == nil || c.lk == nil || !c.lk.hasNode {
		return nodeseam.Version{}, false
	}
	return nodeseam.VersionOf(&c.lk.node)
}

// tokenCandidates lists the bitsets of token and reads no record. A writer sets the bit of an
// entity before its transaction can commit, and a bit is cleared only by the rollback of its
// own set and by purge, which waits for every registered snapshot. So the bits hold every
// entity that carries the token at such a snapshot, and more.
func tokenCandidates(ctx context.Context, t *TokenIndex, token uint32, to uint64, fn func(base, bits uint64) error) error {
	c := t.Scan(ctx, token, 0, to, mvcc.Snapshot{})
	defer c.Close()
	for !c.done && c.advance() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(c.base, c.bits); err != nil {
			return err
		}
	}
	return c.err
}
