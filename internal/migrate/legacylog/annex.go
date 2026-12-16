package legacylog

// annex.go — replay of the commit marker's id annex (WAL v2 step 3, rmp #3021 A,
// docs/design-wal-v2.md §1.3).

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// ErrUnboundNodeKey is returned by the deleted recovery.Open (and is [Result.TailErr]) when an op of
// a transaction whose commit marker carries an id annex names, in a slot that
// creates nodes, a key that is neither bound by an earlier transaction nor placed
// by the annex. The producer annexes every node it creates, so the record is
// corrupt; replaying it by interning the key afresh would give the node an id no
// process ever assigned. Fail-stop (WAL v2 step 3).
var ErrUnboundNodeKey = errors.New("recovery: op names a node key the commit annex does not bind")

// ErrCommitAnnexCorrupt is returned by the deleted recovery.Open (and is [Result.TailErr]) when a
// commit marker's id annex cannot be decoded: a truncated entry, a reference to
// an op the transaction does not have or to a key slot that cannot hold a node,
// or a key the codec refuses. Fail-stop (WAL v2 step 3).
var ErrCommitAnnexCorrupt = errors.New("recovery: commit marker id annex is corrupt")

// commitAnnex returns the annex bytes of a commit marker body, and whether the
// marker carries one. A marker written before WAL v2 step 3 ends after its 8-byte
// commit timestamp (or is empty), and replays exactly as it always did.
func commitAnnex(body []byte) ([]byte, bool) {
	if len(body) <= 8 {
		return nil, false
	}
	return body[8:], true
}

// opKey decodes the key in slot endpoint (0 src, 1 dst) of op.
func opKey[N comparable](op *Op, endpoint uint64, codec txn.Codec[N]) (N, error) {
	k, rest, err := codec.Decode(op.Body)
	if err != nil || endpoint == 0 {
		return k, err
	}
	k, _, err = codec.Decode(rest)
	return k, err
}

// annexPlacement is one annex entry: a key and the id it is bound to.
type annexPlacement[N comparable] struct {
	key N
	id  graph.NodeID
}

// decodeAnnex decodes a commit marker's id annex against the transaction's ops
// without placing anything: the decode half of [placeAnnex], shared with the
// migration tail scan ([ScanTail]). skip reports an entry that refers to an op
// whose own body does not decode; the annex is then skipped, as placeAnnex
// documents. Every count and length is bounded by the annex bytes.
func decodeAnnex[N comparable](committed []Op, annex []byte, codec txn.Codec[N]) (entries []annexPlacement[N], skip bool, err error) {
	n, read := binary.Uvarint(annex)
	if read <= 0 || n > uint64(len(annex)) {
		return nil, false, fmt.Errorf("%w: entry count", ErrCommitAnnexCorrupt)
	}
	annex = annex[read:]
	entries = make([]annexPlacement[N], 0, n)
	for i := uint64(0); i < n; i++ {
		ref, r := binary.Uvarint(annex)
		if r <= 0 {
			return nil, false, fmt.Errorf("%w: entry %d ref", ErrCommitAnnexCorrupt, i)
		}
		annex = annex[r:]
		var key N
		if ref == 0 {
			k, rest, err := codec.Decode(annex)
			if err != nil {
				return nil, false, fmt.Errorf("%w: entry %d inline key: %w", ErrCommitAnnexCorrupt, i, err)
			}
			key, annex = k, rest
		} else {
			opIdx, endpoint := (ref-1)/2, (ref-1)%2
			if opIdx >= uint64(len(committed)) {
				return nil, false, fmt.Errorf("%w: entry %d names op %d of %d", ErrCommitAnnexCorrupt, i, opIdx, len(committed))
			}
			src, dst := committed[opIdx].Kind.NodeKeySlots()
			if (endpoint == 0 && !src) || (endpoint == 1 && !dst) {
				return nil, false, fmt.Errorf("%w: entry %d names a slot of op kind %d that holds no node", ErrCommitAnnexCorrupt, i, committed[opIdx].Kind)
			}
			k, err := opKey(&committed[opIdx], endpoint, codec)
			if err != nil {
				// The referenced op is itself undecodable; its own apply reports it.
				return nil, true, nil //nolint:nilerr // deliberate: the op's replay classifies this corruption
			}
			key = k
		}
		raw, r2 := binary.Uvarint(annex)
		if r2 <= 0 {
			return nil, false, fmt.Errorf("%w: entry %d id", ErrCommitAnnexCorrupt, i)
		}
		annex = annex[r2:]
		entries = append(entries, annexPlacement[N]{key: key, id: graph.NodeID(raw)})
	}
	if len(annex) != 0 {
		return nil, false, fmt.Errorf("%w: %d trailing bytes", ErrCommitAnnexCorrupt, len(annex))
	}
	return entries, false, nil
}
