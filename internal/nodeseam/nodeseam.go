// Package nodeseam hands the version of a node that one part of the module has read to
// another part, so that it is not read a second time, without a new name in the public API.
//
// A scan of a label and a seek of a property index read each node to check the index entry
// (store/index). The Cypher engine needs the labels and the properties of the same version a
// moment later. The packages between them (store/index, store/kernel, cypher/exec) can be
// imported by a user of the module, so the calls that pass the version on live here, where
// only the module can reach them.
//
// Each of those packages registers its functions once, when it is initialised; nothing is
// registered later. That happens before any other use, so no lock is needed. A call for which
// nothing is registered is a mistake in the program and panics.
package nodeseam

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Version is what a reader found of one version of a node: its labels and its property
// block. It aliases the memory of the reader and is valid until that reader moves or closes.
type Version struct {
	Labels record.NodeLabels
	Props  []byte
	// Cells, when not nil, says where Props holds the properties that a [Test] has looked for.
	// It is the test's, and valid until the test sees another version.
	Cells *readseam.PropCells
}

// VersionOf returns the version whose parts body holds, or false when a part of it is stored
// in a chain, which its reader has not read.
func VersionOf(body *record.NodeBody) (Version, bool) {
	v := Version{Labels: body.Labels(), Props: body.PropBlock()}
	_, labels := v.Labels.Chain()
	_, props := body.PropsChain()
	return v, !labels && !props
}

// Taker takes the versions that a scan or a seek has confirmed. An implementation is safe for
// concurrent use, copies what it keeps, and may keep nothing.
type Taker interface {
	// TakeScanned is told of the node that a scan is about to give to its consumer.
	TakeScanned(id uint64, s mvcc.Snapshot, v Version)
	// BeginSeek is told that a seek starts, and TakeSought of each node it finds, all of
	// them before the first one goes to the consumer.
	BeginSeek()
	TakeSought(id uint64, s mvcc.Snapshot, v Version)
	// ReleaseReads gives back what the taker holds. A later call takes it again.
	ReleaseReads()
}

// Test decides on a node by the version that a scan has just read, before the scan copies it,
// hands it on or emits a row for it. It is owned by the scan it is given to.
type Test interface {
	// Keys returns the names of the properties that the test reads. The scan resolves them once
	// for each initialisation, not for each node.
	Keys() []string
	// Rejects reports whether the statement is certain not to want the node of v. toks holds the
	// tokens of Keys, in order, 0 for a name that is no property key yet: no node of the
	// snapshot has such a property. v is valid during the call only. For a node that it does not
	// reject, the test may set v.Cells, which goes on to the [Taker] with v.
	Rejects(v *Version, toks []uint32) bool
}

// The registered functions, each behind any: this package cannot name their cursor types.
var (
	tokenVersion, propVersion, tokenCandidates any // store/index
	nodeVersion, scanVersion, seekVersion      any // store/kernel
	adopt, labelCandidates                     any
	setTaker, setTest                          any // cypher/exec
)

func register(slot *any, f any) {
	if *slot != nil {
		panic("nodeseam: a function is registered twice")
	}
	*slot = f
}

func registered[F any](slot any) F {
	f, ok := slot.(F)
	if !ok {
		panic("nodeseam: no function is registered for this type")
	}
	return f
}

// Candidates calls fn with the bits of the ids base to base+63, for each group of 64 ids below
// to that may carry token in the index x. An id without its bit carries the token at no
// snapshot that a registered reader holds; one with it must be read.
type Candidates[X any] func(ctx context.Context, x *X, token uint32, to uint64, fn func(base, bits uint64) error) error

// RegisterIndex registers how the cursors of store/index give the version of their node, and
// how a token index lists its candidates.
func RegisterIndex[T, P, X any](token func(*T) (Version, bool), prop func(*P) (Version, bool), list Candidates[X]) {
	register(&tokenVersion, token)
	register(&propVersion, prop)
	register(&tokenCandidates, list)
}

// TokenVersion returns the version that the token cursor c has read of its current node, or
// false when it has read less than the whole node.
func TokenVersion[T any](c *T) (Version, bool) {
	return registered[func(*T) (Version, bool)](tokenVersion)(c)
}

// PropVersion is [TokenVersion] for a cursor of a property index.
func PropVersion[P any](c *P) (Version, bool) {
	return registered[func(*P) (Version, bool)](propVersion)(c)
}

// TokenCandidates lists the candidates of token below the id to in the token index x.
func TokenCandidates[X any](ctx context.Context, x *X, token uint32, to uint64, fn func(base, bits uint64) error) error {
	return registered[Candidates[X]](tokenCandidates)(ctx, x, token, to, fn)
}

// RegisterKernel registers how the cursors of store/kernel give the version of their node, how
// a property cursor takes one, and how the candidates of a label are listed.
func RegisterKernel[N, S, K, C, X any](
	node func(*N) (Version, bool), scan func(*S) (Version, bool), seek func(*K) (Version, bool),
	take func(ctx context.Context, c *C, s mvcc.Snapshot, id uint64, v Version, labels []uint32) error,
	list Candidates[X],
) {
	register(&nodeVersion, node)
	register(&scanVersion, scan)
	register(&seekVersion, seek)
	register(&adopt, take)
	register(&labelCandidates, list)
}

// NodeVersion is [TokenVersion] for a node cursor of store/kernel.
func NodeVersion[N any](c *N) (Version, bool) {
	return registered[func(*N) (Version, bool)](nodeVersion)(c)
}

// ScanVersion is [TokenVersion] for a label scan of store/kernel.
func ScanVersion[S any](c *S) (Version, bool) {
	return registered[func(*S) (Version, bool)](scanVersion)(c)
}

// SeekVersion is [TokenVersion] for an index seek of store/kernel.
func SeekVersion[K any](c *K) (Version, bool) {
	return registered[func(*K) (Version, bool)](seekVersion)(c)
}

// Adopt positions the property cursor c on node id at s, from a copy of its version v, as if c
// had read it itself. labels, when not nil, stand for those of v.
func Adopt[C any](ctx context.Context, c *C, s mvcc.Snapshot, id uint64, v Version, labels []uint32) error { //nolint:gocritic // hugeParam: a pointer through the registered function would move the version to the heap
	return registered[func(context.Context, *C, mvcc.Snapshot, uint64, Version, []uint32) error](adopt)(ctx, c, s, id, v, labels)
}

// LabelCandidates is [TokenCandidates] for a label in the kernel k.
func LabelCandidates[X any](ctx context.Context, k *X, label uint32, to uint64, fn func(base, bits uint64) error) error {
	return registered[Candidates[X]](labelCandidates)(ctx, k, label, to, fn)
}

// RegisterOperators registers how the operators and lookups of cypher/exec get their taker, and
// how its node scans get their test.
func RegisterOperators(taker func(op any, t Taker), test func(op any, t Test)) {
	register(&setTaker, taker)
	register(&setTest, test)
}

// SetTaker makes op, a node scan, a seek or an index lookup of cypher/exec, hand the nodes that
// it reads to t, and a sort evaluate the keys of each row while t still has the nodes of the
// row. It does nothing for anything else. Call it before op is used.
func SetTaker(op any, t Taker) { registered[func(any, Taker)](setTaker)(op, t) }

// SetTest makes op, a node scan of cypher/exec, leave out the nodes that t rejects when it is
// read row by row. It does nothing for anything else, and a scan that is read by chunks or whose
// snapshot is no longer that of the statement gives every node, so what t rejects must be
// rejected above the scan too. Call it before op is used.
func SetTest(op any, t Test) { registered[func(any, Test)](setTest)(op, t) }
