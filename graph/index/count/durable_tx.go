package count

import (
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// txLinearMax is the number of distinct counters a TxDeltas keeps in its slice
// alone; beyond it an index map is built. Most transactions touch a handful of
// counters (one node count, one label count, a few E/D/T cells), for which a
// linear scan of 32-byte entries beats hashing.
const txLinearMax = 16

const (
	// MaxTxDeltas is the largest number of distinct counters one transaction can
	// change. It bounds the COMMIT record at 16 MiB (32 B per counter), and with it
	// the time that one commit can hold up the others: one whose record is above
	// half of the WAL buffer is written while they wait, and what they
	// commit becomes visible after it.
	MaxTxDeltas = 1 << 19

	// txFreeEntries is the capacity a TxDeltas holds without a charge and keeps
	// after [TxDeltas.Reset].
	txFreeEntries = 1024
	// txEntryBytes is the charge of one entry of capacity: 32 B in the slice and
	// about 40 B in the index map.
	txEntryBytes = 72
)

// advice is what every refusal of a TxDeltas tells the caller to do.
const advice = "split the work into transactions that change less, for example delete relationships before their nodes and in parts (MATCH ()-[r]->() WITH r LIMIT 10000 DELETE r)"

// ErrTooManyDeltas reports a transaction that changes more than [MaxTxDeltas]
// distinct counters.
var ErrTooManyDeltas = fmt.Errorf("count: a transaction changes more than %d distinct counters (one for each label, relationship type and combination of them that it adds to or removes from the graph): %s", MaxTxDeltas, advice)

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
// Its size is bounded: [MaxTxDeltas] counters, and the memory of the store and
// the statement it is bound to ([Counts.Bind], [TxDeltas.BindStatement]). The
// delta that would cross a bound is dropped before memory is taken for it, and
// from then on [TxDeltas.Err] returns the reason: the transaction must not
// commit, and [Counts.Prepare] refuses it.
//
// The zero value is ready to use. A TxDeltas is owned by one transaction and is
// not safe for concurrent use.
type TxDeltas struct {
	entries []txEntry
	index   map[Key]int32
	acct    *memtrack.Account
	stmt    *memtrack.Stmt
	local   memtrack.Local
	refused error
	// charged is what entries and index take from acct.
	charged int64
	// reserved is the memory reservation [Counts.Prepare] took for this
	// transaction's publication.
	reserved int64
	// wide reports that a WIDE counter was touched.
	wide bool
}

// BindStatement charges the growth of t to st as well, the statement that runs in
// the transaction (nil for none), until another is bound.
func (t *TxDeltas) BindStatement(st *memtrack.Stmt) {
	if st != t.stmt {
		t.stmt = st
		t.local.Bind(st)
	}
}

// Err returns why t refused a delta, or nil: [ErrTooManyDeltas], or an error
// that wraps memtrack.ErrStatementExceeded or memtrack.ErrPoolExhausted.
func (t *TxDeltas) Err() error { return t.refused }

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
// until t needs its place, or [TxDeltas.AppendWAL] or [Counts.Apply], which skip
// it. After a refusal ([TxDeltas.Err]) Add does nothing.
func (t *TxDeltas) Add(k Key, delta int64) {
	if delta == 0 || t.refused != nil {
		return
	}
	if k.Kind() == CounterWide {
		t.wide = true
	}
	if i := t.find(k); i >= 0 {
		t.entries[i].delta += delta
		return
	}
	if len(t.entries) == cap(t.entries) && !t.grow() {
		return
	}
	t.entries = append(t.entries, txEntry{key: k, delta: delta})
	switch {
	case t.index != nil:
		t.index[k] = int32(len(t.entries) - 1)
	case len(t.entries) > txLinearMax:
		t.buildIndex(2 * len(t.entries))
	}
}

// buildIndex indexes the entries in a map with room for n.
func (t *TxDeltas) buildIndex(n int) {
	t.index = make(map[Key]int32, n)
	for i := range t.entries {
		t.index[t.entries[i].key] = int32(i)
	}
}

// grow makes room for one more entry in a full slice: it drops the entries that
// sum to zero when they are a quarter of it, or doubles the slice after charging
// for it. It reports false, with t.refused set, when a bound refuses.
func (t *TxDeltas) grow() bool {
	n := len(t.entries)
	if n >= txFreeEntries {
		zero := 0
		for i := range t.entries {
			if t.entries[i].delta == 0 {
				zero++
			}
		}
		if zero >= n/4 {
			t.entries = slices.DeleteFunc(t.entries, func(e txEntry) bool { return e.delta == 0 })
			t.index = nil // its memory goes before the new one is taken
			t.buildIndex(n)
			return true
		}
	}
	if n >= MaxTxDeltas {
		t.refused = ErrTooManyDeltas
		return false
	}
	c := min(max(2*n, 4), MaxTxDeltas)
	if c > txFreeEntries {
		// Old and new slice live together while the entries move.
		if err := t.charge(int64(c)*txEntryBytes - t.charged); err != nil {
			t.refused = fmt.Errorf("count: the count changes of the transaction (%d counters) do not fit in memory: %w; %s", n, err, advice)
			return false
		}
	}
	grown := make([]txEntry, n, c)
	copy(grown, t.entries)
	t.entries = grown
	return true
}

// charge takes n more bytes from the statement and the account.
func (t *TxDeltas) charge(n int64) error {
	if err := t.local.Grow(n); err != nil {
		return err
	}
	if t.acct != nil {
		if err := t.acct.Reserve(n); err != nil {
			t.local.Shrink(n)
			return err
		}
	}
	t.charged += n
	return nil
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

// Empty reports that t was given no delta since its last Reset. Unlike Len it
// does not look at the entries.
func (t *TxDeltas) Empty() bool { return len(t.entries) == 0 }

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

// Reset empties t of its deltas for reuse. It keeps a small capacity, returns
// what a larger one was charged, and unbinds t from its account and statement.
// It keeps a reservation still outstanding, which [Counts.Apply] or
// [Counts.Abandon] alone return, so a reset never leaks budget.
func (t *TxDeltas) Reset() {
	if cap(t.entries) > txFreeEntries {
		t.entries = nil
	}
	if t.charged > 0 && t.acct != nil {
		t.acct.Release(t.charged)
	}
	t.local.Close()
	*t = TxDeltas{entries: t.entries[:0], reserved: t.reserved}
}
