package endurance_test

// The expected content of the store: every operation of a writer is a function
// of the seed, the writer, the number of the operation and the writer's content
// before it, so the content after n operations can be computed again at any time.

import (
	"math/rand/v2"
	"strconv"
	"strings"
)

const (
	accounts    = 32    // shared accounts, the source of write conflicts
	accountBase = 1_000 // the balance of a new account
	valueRange  = 500   // values of the indexed property; small, so that values repeat
)

// kind is the kind of one operation.
type kind uint8

const (
	opCreate kind = iota
	opValue       // a new value of the indexed property
	opBody        // a new body, which may be long
	opDelete      // the key is free for a later create
	opLink        // the only link of the item goes to another item
	opUnlink
)

// op is one operation of a writer.
type op struct {
	kind      kind
	slot, to  int
	v         int64
	bodyLen   int
	from, dst int // accounts of the transfer; equal for none
	amount    int64
}

// slot is one key of a writer. A dead slot is the zero value.
type slot struct {
	live    bool
	v       int64
	body    uint64 // the operation that wrote the body
	bodyLen int
	linked  bool
	to      int
	weight  uint64 // the operation that wrote the link
}

// writer is the content of one writer after seq operations.
type writer struct {
	seed  uint64
	id    int
	seq   uint64
	slots []slot
	acc   [accounts]int64 // what its transfers moved
	n     int64           // live slots
	sum   int64           // sum of their values
	max   int             // the longest body
}

func newWriter(cfg *config, id int) *writer {
	m := cfg.mix()
	return &writer{seed: cfg.Seed, id: id, slots: make([]slot, m.slots), max: m.bodyMax}
}

// cypherSlot reports whether slot s is written through Cypher; the others are
// written through the transactions of store/txn. Links join slots of the first
// kind only: store/txn names a relationship by the user keys of its nodes, and a
// node that Cypher created has a generated one.
func cypherSlot(s int) bool { return s%4 != 3 }

// next returns the operation that follows.
func (w *writer) next() op {
	var pcg rand.PCG
	pcg.Seed(w.seed^uint64(w.id+1)*0x9E3779B97F4A7C15, w.seq+1)
	r := rand.New(&pcg) //nolint:gosec // G404: a reproducible workload
	o := op{slot: r.IntN(len(w.slots)), v: r.Int64N(valueRange)}
	switch r.IntN(4) { // one body in four is long
	case 0:
		o.bodyLen = r.IntN(w.max + 1)
	default:
		o.bodyLen = r.IntN(200)
	}
	s := &w.slots[o.slot]
	switch p := r.IntN(100); {
	case !s.live:
		o.kind = opCreate
	case p < 35:
		o.kind = opValue
	case p < 60:
		o.kind = opBody
	case p < 80:
		o.kind = opDelete
	case p < 95:
		o.kind = opLink
	default:
		o.kind = opUnlink
	}
	o.to = r.IntN(len(w.slots))
	switch {
	case o.kind == opLink && (!cypherSlot(o.slot) || !cypherSlot(o.to) || !w.slots[o.to].live), o.kind == opUnlink && !s.linked:
		o.kind = opValue
	}
	if cypherSlot(o.slot) && r.IntN(3) == 0 {
		o.from, o.dst = r.IntN(accounts), r.IntN(accounts)
		o.amount = r.Int64N(20)
	}
	return o
}

// apply runs o on the content.
func (w *writer) apply(o *op) {
	w.seq++
	s := &w.slots[o.slot]
	switch o.kind {
	case opCreate:
		*s = slot{live: true, v: o.v, body: w.seq, bodyLen: o.bodyLen}
		w.n++
		w.sum += o.v
	case opValue:
		w.sum += o.v - s.v
		s.v = o.v
	case opBody:
		s.body, s.bodyLen = w.seq, o.bodyLen
	case opDelete:
		w.n--
		w.sum -= s.v
		*s = slot{}
		for i := range w.slots {
			if w.slots[i].linked && w.slots[i].to == o.slot {
				w.slots[i].linked, w.slots[i].to, w.slots[i].weight = false, 0, 0
			}
		}
	case opLink:
		s.linked, s.to, s.weight = true, o.to, w.seq
	case opUnlink:
		s.linked, s.to, s.weight = false, 0, 0
	}
	if o.from != o.dst {
		w.acc[o.from] -= o.amount
		w.acc[o.dst] += o.amount
	}
}

// replay runs operations until seq.
func (w *writer) replay(seq uint64) {
	for w.seq < seq {
		o := w.next()
		w.apply(&o)
	}
}

// key is the key of a slot, unique in the store.
func key(w, slot int) string { return "i-" + strconv.Itoa(w) + "-" + strconv.Itoa(slot) }

// body returns the body that operation seq of writer w wrote.
func body(w int, seq uint64, n int) string {
	unit := strconv.Itoa(w) + ":" + strconv.FormatUint(seq, 36) + ","
	return strings.Repeat(unit, n/len(unit)+1)[:n]
}
