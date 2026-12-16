package record

import (
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// ErrCorrupt reports record bytes that fail a decoder check (§1.4): a length
// or offset out of range, an unknown kind, keys out of order, a malformed
// chain reference. It wraps [pagefile.ErrCorrupt], the corruption class of
// docs/storage-format-v1.md §17, so a caller fails the store on it.
var ErrCorrupt = fmt.Errorf("record: %w", pagefile.ErrCorrupt)

// ErrInvalidValue reports a property value the store refuses to encode: an
// unknown kind, a nested list (§10.4), an invalid temporal or point, a time
// outside the int64-nanosecond range, or a length above [MaxValueBytes].
var ErrInvalidValue = errors.New("record: invalid property value")

// ErrInvalidProps reports a property list given to [EncodeProps] whose keys
// are not strictly ascending.
var ErrInvalidProps = errors.New("record: property keys not strictly ascending")

// ErrNoChainStore reports an out-of-line value or a value larger than
// [BigValueBytes] met while no chain reader or writer was supplied.
var ErrNoChainStore = errors.New("record: value needs an overflow chain but none was supplied")

// ErrInvalidNode reports a node record, body or adjacency change the format
// refuses: an id above [MaxNodeID], labels or dense types out of order or above
// their caps, a chained section below its threshold, a type both dense and
// inline, a bad direction or entry width, or an update a [NodePlan] may not
// make.
var ErrInvalidNode = errors.New("record: invalid node record")

// ErrBodyTooLarge reports a node body above [MaxNodeBodyBytes]. The page-fit
// guard of docs/storage-format-v1.md §8.6 answers it by moving the largest
// inline adjacency group to the dense tree ([AdjBlock.LargestGroup]).
var ErrBodyTooLarge = errors.New("record: node body exceeds the record image cap")

// ErrGroupFull reports an inline adjacency group that already holds T(t)
// entries ([Threshold]): the insert moves the group to the dense tree (§8.6).
var ErrGroupFull = errors.New("record: inline adjacency group full")

// ErrDuplicateEntry reports an inline adjacency entry that is already
// present.
var ErrDuplicateEntry = errors.New("record: duplicate adjacency entry")

// ErrInvalidConfig reports a [ChainStoreConfig] or [ChainWrite] that cannot be
// used.
var ErrInvalidConfig = errors.New("record: invalid configuration")

// corrupt returns an error wrapping [ErrCorrupt] with a constant reason.
func corrupt(reason string) error {
	return fmt.Errorf("%w: %s", ErrCorrupt, reason)
}

// invalid returns an error wrapping [ErrInvalidValue] with a constant reason.
func invalid(reason string) error {
	return fmt.Errorf("%w: %s", ErrInvalidValue, reason)
}

// chainCorrupt returns the *pagefile.CorruptError of chain page page.
func chainCorrupt(page uint64, reason string) error {
	return &pagefile.CorruptError{File: pagefile.FileKindProps, Page: page, Reason: reason}
}
