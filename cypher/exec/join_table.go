package exec

// join_table.go — the table of the hash joins: from a key to the build rows that have it (rmp #4216).

import (
	"math"
	"math/bits"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// joinTable finds the build rows with a key. A build adds the key of each row it keeps, in their order,
// and links the table once it knows how many there are; then first and next walk the rows whose key can equal
// a probe key, in the order of the build. The rows themselves are not here: row i is the i-th one added.
//
// It holds no Go object for a row. A row costs the eight bytes of an integer key, or the value and the hash of
// any other, four bytes of a chain and at most eight of the table of chains, where a map of slices took a map
// slot and a slice of its own for each key.
//
// The zero value is empty. A joinTable is NOT safe for concurrent use.
type joinTable struct {
	ints   []int64      // the keys, as long as all are integers; then nil
	vals   []expr.Value // the keys, once one of them is no integer
	hashes []uint64     // of vals
	chain  []int32      // for each row the one after it in its chain, plus one; 0 ends a chain
	heads  []int32      // for each chain its first row, plus one
	pooled *joinArrays  // that ints, chain and heads came from, nil for none
	rows   int          // that the table was started for
	shift  uint8        // of a mixed hash, to an index of heads
}

// maxJoinRows is the number of rows a joinTable can hold.
const maxJoinRows = math.MaxInt32 - 1

// joinArrays are the arrays of a joinTable that hold no pointer. A pool keeps them for the next join, since a table
// for a batch takes hundreds of kilobytes.
type joinArrays struct {
	ints         []int64
	chain, heads []int32
}

// maxPooledRows bounds the arrays that the pool keeps: 1.3 MiB.
const maxPooledRows = 1 << 16

var joinArraysPool = sync.Pool{New: func() any { return new(joinArrays) }}

// start empties the table and gives it room for rows integer keys.
func (t *joinTable) start(rows int) {
	t.release()
	t.pooled = joinArraysPool.Get().(*joinArrays) //nolint:forcetypeassert // the pool holds nothing else
	t.rows, t.ints = rows, t.pooled.ints[:0]
	if cap(t.ints) < rows {
		t.ints = make([]int64, 0, rows)
	}
}

// release empties the table and gives its arrays back.
func (t *joinTable) release() {
	if a := t.pooled; a != nil {
		if t.ints != nil && cap(t.ints) <= maxPooledRows { // nil when the keys went to vals
			a.ints = t.ints
		}
		if t.chain != nil && cap(t.chain) <= maxPooledRows {
			a.chain, a.heads = t.chain, t.heads
		}
		joinArraysPool.Put(a)
	}
	*t = joinTable{}
}

func (t *joinTable) len() int { return len(t.ints) + len(t.vals) }

// add adds the key of the next row, which is neither NULL nor NaN ([isUnjoinableKey]).
func (t *joinTable) add(key expr.Value) {
	if t.vals == nil {
		if i, ok := key.(expr.IntegerValue); ok {
			t.addInt(int64(i))
			return
		}
		t.vals = make([]expr.Value, len(t.ints), max(t.rows, len(t.ints)+1, dynamicCommitFloor))
		t.hashes = make([]uint64, len(t.ints), cap(t.vals))
		for i, k := range t.ints {
			t.vals[i], t.hashes[i] = expr.IntegerValue(k), intKeyHash(k)
		}
		t.ints = nil
	}
	t.vals, t.hashes = append(t.vals, key), append(t.hashes, canonicalKeyHash(key))
}

// addInt is [joinTable.add] for an integer.
func (t *joinTable) addInt(key int64) {
	if t.vals != nil {
		t.add(expr.IntegerValue(key))
		return
	}
	t.ints = append(t.ints, key)
}

// link makes the chains of the rows that were added. Nothing may be added after it.
func (t *joinTable) link() {
	n := t.len()
	if n == 0 {
		return
	}
	size := bits.Len(uint(n)) // of a table with one to two chains for each row
	t.shift = uint8(64 - size)
	if a := t.pooled; a != nil && cap(a.heads) >= 1<<size && cap(a.chain) >= n {
		t.heads, t.chain = a.heads[:1<<size], a.chain[:n]
		clear(t.heads)
	} else {
		t.heads, t.chain = make([]int32, 1<<size), make([]int32, n)
	}
	for i := n - 1; i >= 0; i-- { // from the end, so that each chain is in the order of the build
		var h uint64
		if t.vals == nil {
			h = intKeyHash(t.ints[i])
		} else {
			h = t.hashes[i]
		}
		head := &t.heads[t.slot(h)]
		t.chain[i], *head = *head, int32(i+1)
	}
}

// slot returns the chain of a hash. The low bits of the hash of a small integer are all zero, so the hash
// is mixed first (Fibonacci hashing: Knuth, The Art of Computer Programming 3, §6.4).
func (t *joinTable) slot(h uint64) uint64 { return h * 0x9E3779B97F4A7C15 >> t.shift }

// joinProbe is a walk over the rows whose key equals one probe key.
type joinProbe struct {
	key   expr.Value
	hash  uint64
	int   int64
	at    int32 // the next row to look at, plus one
	isInt bool
}

// probe starts the walk for key, which is neither NULL nor NaN.
func (t *joinTable) probe(key expr.Value) joinProbe {
	p := joinProbe{key: key}
	if len(t.heads) == 0 {
		return p
	}
	if i, ok := key.(expr.IntegerValue); ok {
		p.int, p.isInt, p.hash = int64(i), true, intKeyHash(int64(i))
	} else {
		p.hash = canonicalKeyHash(key)
	}
	p.at = t.heads[t.slot(p.hash)]
	return p
}

// next returns the next row of p whose key equals its key under openCypher `=`, or false.
func (t *joinTable) next(p *joinProbe) (row int, ok bool) {
	for p.at != 0 {
		row = int(p.at - 1)
		p.at = t.chain[row]
		var equal bool
		switch {
		case t.vals != nil:
			equal = t.hashes[row] == p.hash && expr.IsTruthy(t.vals[row].Equal(p.key))
		case p.isInt:
			equal = t.ints[row] == p.int
		default:
			equal = expr.IsTruthy(expr.IntegerValue(t.ints[row]).Equal(p.key))
		}
		if equal {
			return row, true
		}
	}
	return 0, false
}

// intKeyHash is [canonicalKeyHash] of an integer, without a value for it.
func intKeyHash(i int64) uint64 { return expr.FloatValue(float64(i)).Hash() }
