package count

import "github.com/FlavioCFOliveira/GoGraph/store/wal"

// txLinearMax is the number of distinct counters a TxDeltas keeps in its slice
// alone; beyond it an index map is built. Most transactions touch a handful of
// counters (one node count, one label count, a few E/D/T cells), for which a
// linear scan of 32-byte entries beats hashing.
const txLinearMax = 16

type txEntry struct {
	key   Key
	delta int64
}

// TxDeltas is the aggregated count change of one transaction: one signed delta
// per counter it touched (3390 C16: counter changes are commutative deltas
// carried in the transaction, never a first-updater-wins record). The COMMIT
// record carries them (§14.5) and [Counts.Apply] publishes them; until then
// they are visible only to their own transaction, through the own argument of
// [Counts.Count].
//
// The zero value is ready to use. A TxDeltas is owned by one transaction and is
// not safe for concurrent use.
type TxDeltas struct {
	entries []txEntry
	index   map[Key]int32
	// reserved is the memory reservation [Counts.Prepare] took for this
	// transaction's publication.
	reserved int64
}

// find returns the position of k in entries, or -1.
func (t *TxDeltas) find(k Key) int {
	if t.index != nil {
		if i, ok := t.index[k]; ok {
			return int(i)
		}
		return -1
	}
	for i := range t.entries {
		if t.entries[i].key == k {
			return i
		}
	}
	return -1
}

// Add adds delta to counter k. A counter whose deltas sum to zero stays listed
// until [TxDeltas.AppendWAL] or [Counts.Apply], which skip it.
func (t *TxDeltas) Add(k Key, delta int64) {
	if delta == 0 {
		return
	}
	if i := t.find(k); i >= 0 {
		t.entries[i].delta += delta
		return
	}
	t.entries = append(t.entries, txEntry{key: k, delta: delta})
	switch {
	case t.index != nil:
		t.index[k] = int32(len(t.entries) - 1)
	case len(t.entries) > txLinearMax:
		t.index = make(map[Key]int32, 2*len(t.entries))
		for i := range t.entries {
			t.index[t.entries[i].key] = int32(i)
		}
	}
}

// Get returns the transaction's own delta of counter k (0 when untouched).
func (t *TxDeltas) Get(k Key) int64 {
	if t == nil {
		return 0
	}
	if i := t.find(k); i >= 0 {
		return t.entries[i].delta
	}
	return 0
}

// Len returns the number of counters with a non-zero delta.
func (t *TxDeltas) Len() int {
	n := 0
	for i := range t.entries {
		if t.entries[i].delta != 0 {
			n++
		}
	}
	return n
}

// AppendWAL appends the non-zero deltas to dst in the form a COMMIT record
// carries ([wal.CommitMain].Deltas) and returns the extended slice.
func (t *TxDeltas) AppendWAL(dst []wal.CountDelta) []wal.CountDelta {
	dst = growDeltas(dst, len(t.entries))
	for i := range t.entries {
		if e := &t.entries[i]; e.delta != 0 {
			dst = append(dst, wal.CountDelta{Key: e.key.Bytes(), Delta: e.delta})
		}
	}
	return dst
}

// growDeltas returns dst with room for n more elements.
func growDeltas(dst []wal.CountDelta, n int) []wal.CountDelta {
	if cap(dst)-len(dst) >= n {
		return dst
	}
	out := make([]wal.CountDelta, len(dst), len(dst)+n)
	copy(out, dst)
	return out
}

// Reset empties t of its deltas for reuse, keeping its capacity. It keeps a
// reservation still outstanding, which [Counts.Apply] or [Counts.Abandon] alone
// return, so a reset never leaks budget.
func (t *TxDeltas) Reset() {
	t.entries = t.entries[:0]
	t.index = nil
}
