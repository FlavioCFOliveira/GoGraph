// Package readseam connects the parts of two read paths that lie in packages a user of the module
// can import, without a new name in their public API, as internal/nodeseam does for the version of
// a node: the read-ahead of nodes (internal/readahead), and the scan of the user keys of an export
// (graph/io/internal/storeio).
//
// Each package registers its functions once, when it is initialised, and those that use them
// fetch them when they are initialised in turn, which is later because they import the first
// ones. No lock is needed, and a function that is missing or has another type panics at the
// start of the program and not at a call.
package readseam

// Slot names a registered function.
type Slot uint8

// The slots, with the package that registers each function.
const (
	// PagePeek (store/pagecache) tells whether a page is resident and copies words of it,
	// without recording an access.
	PagePeek Slot = iota
	// CacheFull (store/pagecache) tells whether the cache has evicted a page and how many
	// frames it has.
	CacheFull
	// NodeLabelsVia (store/record) reads the labels of a node through a scan ring.
	NodeLabelsVia
	// TokenScan (store/index) gives a scan of a token index the read-ahead of its store.
	TokenScan
	// KernelSource (store/kernel) returns the read-ahead of a kernel.
	KernelSource
	// UserKeyScan (store/record) starts a scan of string user keys, a [KeyScan].
	UserKeyScan
	// PropWalk (store/record) finds the entries of some properties in a block ([PropCells]).
	PropWalk
	// PropBlock (store/kernel) returns the property block that a cursor holds, valid until the
	// cursor moves, and false when it holds none.
	PropBlock
	// PropEntryValue (store/kernel) builds the value of an entry of that block.
	PropEntryValue
	slots
)

// KeyScan answers for ids asked in ascending order what record.UserKeys.KeyOf answers for any.
// It is NOT safe for concurrent use.
type KeyScan interface {
	// Has reports whether node id has a user key.
	Has(id uint64) (bool, error)
	// KeyOf returns the user key of node id, and false when it has none.
	KeyOf(id uint64) (string, bool, error)
	// Close ends the scan and returns the number of tree descents it asked for.
	Close() int
}

var funcs [slots]any

// Register sets the function of s.
func Register[F any](s Slot, f F) {
	if funcs[s] != nil {
		panic("readseam: a function is registered twice")
	}
	funcs[s] = f
}

// Func returns the function of s.
func Func[F any](s Slot) F {
	f, ok := funcs[s].(F)
	if !ok {
		panic("readseam: no function is registered with this type")
	}
	return f
}
