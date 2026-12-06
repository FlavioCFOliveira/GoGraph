// linearizability.go — a linearizability checker for concurrent histories
// (rmp #3034).
//
// The golden scenarios in this package enumerate every interleaving of a
// SCRIPTED scenario and pin what each step returned, so they certify the
// anomalies someone thought to script. This checker answers the complementary
// question for an UNSCRIPTED concurrent history: is there any sequential order of
// the operations, consistent with their real-time order and with a sequential
// model of the object, that explains every result the clients observed? If not,
// the history contains an anomaly — whether or not anyone listed it.
//
// # Provenance and licence
//
// Adapted from Porcupine (github.com/anishathalye/porcupine), read at commit
// 97cd067defd99df172053ba7f4ca5bbae57fe446: checker.go (checkSingle — the
// Wing-Gong search with Lowe's (linearized-set, state) cache, the doubly linked
// list of call and return entries, lift/unlift, and the time ordering that puts
// a call before a return on a tie) and bitset.go (the bitset and its
// MurmurHash3-finalizer hash). The structure is kept; the code was adapted for
// GoGraph:
//
//   - The model is generic ([Model]) instead of interface{}-typed, and its
//     state must be comparable, so the cache compares states with == and needs no
//     user-supplied Equal or Hash.
//   - An operation is one value ([Operation.Value]) rather than an input/output
//     pair: a transaction's footprint (what it read and what it wrote) is
//     observed as a whole, and splitting it would only re-join it in Step.
//   - Partitions are checked SEQUENTIALLY under one shared deadline. Porcupine
//     spawns a goroutine per partition; the histories checked here are small
//     enough that introducing concurrency into a test instrument buys nothing.
//   - The visualisation and the full partial-linearisation report are not
//     carried. A failure reports the partition and the longest linearisable
//     prefix found, which is what a test failure message needs.
//
// Porcupine's licence notice is kept here as its MIT licence requires:
//
//	The MIT License (MIT)
//
//	Copyright (c) Anish Athalye (me@anishathalye.com)
//
//	Permission is hereby granted, free of charge, to any person obtaining a copy of
//	this software and associated documentation files (the "Software"), to deal in
//	the Software without restriction, including without limitation the rights to
//	use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies
//	of the Software, and to permit persons to whom the Software is furnished to do
//	so, subject to the following conditions:
//
//	The above copyright notice and this permission notice shall be included in all
//	copies or substantial portions of the Software.
//
//	THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
//	IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
//	FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
//	AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
//	LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
//	OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
//	SOFTWARE.

package isolationtest

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"time"
)

// Operation is one completed (or ambiguous) client operation in a concurrent
// history.
//
// Call and Return are timestamps on any clock that orders events in real time;
// only their relative order matters. A logical clock — one shared counter read
// before the first request and after the last response — is sufficient. An
// operation whose outcome is unknown (the connection died before the response)
// takes [OpenReturn], so it may be linearised at any point after its call.
type Operation[O any] struct {
	// Client identifies the issuing client. It is diagnostic only: the checker
	// orders operations by time, not by client.
	Client int
	// Value is what the operation did and observed, as the model reads it.
	Value O
	// Call is the time the request was issued; Return the time the response was
	// received. Call must not exceed Return.
	Call, Return int64
}

// OpenReturn is the Return of an operation whose response was never received.
const OpenReturn int64 = math.MaxInt64

// Model is the sequential specification a history is checked against.
//
// Model is plain data and is safe for concurrent use when its functions are.
type Model[S comparable, O any] struct {
	// Partition splits a history into independent sub-histories that are checked
	// separately (P-compositionality: a history is linearizable iff each
	// per-object projection is). Nil means one partition.
	Partition func(ops []Operation[O]) [][]Operation[O]
	// Init returns the initial state of one partition.
	Init func(part []Operation[O]) S
	// Step applies op to state. It reports whether op is legal in state and, if
	// so, the state after it.
	Step func(state S, op O) (ok bool, next S)
}

// Outcome is a checker verdict.
type Outcome int

const (
	// Linearizable means a legal linearisation exists for every partition.
	Linearizable Outcome = iota
	// NotLinearizable means some partition has no legal linearisation.
	NotLinearizable
	// Unknown means the deadline expired before a verdict. It is NOT a pass:
	// callers must treat it as a failure, or the time bound becomes a way for a
	// pathological history to go unchecked.
	Unknown
)

// String names the outcome.
func (o Outcome) String() string {
	switch o {
	case Linearizable:
		return "linearizable"
	case NotLinearizable:
		return "NOT linearizable"
	case Unknown:
		return "unknown (deadline expired)"
	default:
		return fmt.Sprintf("Outcome(%d)", int(o))
	}
}

// CheckResult is the checker's verdict with the evidence a failure message
// needs.
type CheckResult struct {
	Outcome Outcome
	// Partitions is how many independent sub-histories were checked.
	Partitions int
	// Ops is the number of operations checked.
	Ops int
	// FailedPartition is the index of the first partition that was not
	// linearizable (or was cut off by the deadline); -1 otherwise.
	FailedPartition int
	// FailedOps is that partition's operation count, and Longest the length of
	// the longest linearisable prefix the search reached in it: the operations
	// beyond it are where the anomaly lives.
	FailedOps, Longest int
	// Elapsed is the wall time the check took.
	Elapsed time.Duration
}

// String renders the verdict for a test failure message.
func (r CheckResult) String() string {
	if r.FailedPartition < 0 {
		return fmt.Sprintf("%s: %d ops in %d partition(s), checked in %s",
			r.Outcome, r.Ops, r.Partitions, r.Elapsed)
	}
	return fmt.Sprintf("%s: partition %d of %d (%d ops) linearises at most %d ops; %d ops in total, checked in %s",
		r.Outcome, r.FailedPartition, r.Partitions, r.FailedOps, r.Longest, r.Ops, r.Elapsed)
}

// deadlineStride is how many search steps run between deadline checks. Reading
// the clock on every step would dominate a search whose step is a few
// nanoseconds; 1024 steps bound the overshoot to microseconds.
const deadlineStride = 1024

// CheckLinearizable reports whether history is linearizable with respect to model, giving
// up with [Unknown] once timeout has elapsed.
//
// The search is exponential in the worst case (linearizability checking is
// NP-complete), which is why the bound is mandatory: a positive timeout is
// required. The per-key partitioning and the (linearized-set, state) cache keep
// the histories the harnesses here produce far inside it — see the tests for the
// measured cost.
//
// CheckLinearizable is safe for concurrent use; it shares nothing between calls.
func CheckLinearizable[S comparable, O any](model Model[S, O], history []Operation[O], timeout time.Duration) CheckResult {
	start := time.Now()
	res := CheckResult{Ops: len(history), FailedPartition: -1}
	if timeout <= 0 {
		res.Outcome = Unknown
		return res
	}
	deadline := start.Add(timeout)
	parts := [][]Operation[O]{history}
	if model.Partition != nil {
		parts = model.Partition(history)
	}
	res.Partitions = len(parts)
	for i, part := range parts {
		out, longest := checkPartition(model, part, deadline)
		if out != Linearizable {
			res.Outcome = out
			res.FailedPartition = i
			res.FailedOps = len(part)
			res.Longest = longest
			break
		}
	}
	res.Elapsed = time.Since(start)
	return res
}

// lnode is one entry of the time-ordered call/return list. A call entry has a
// non-nil match (its return entry); a return entry has a nil match.
type lnode struct {
	id         int
	match      *lnode
	prev, next *lnode
}

// buildEntries orders the 2n call and return events by time (a call before a
// return on a tie, so operations that merely touch are treated as concurrent)
// and links them into a list headed by a sentinel.
func buildEntries[O any](ops []Operation[O]) *lnode {
	type event struct {
		t    int64
		ret  bool
		id   int
		node *lnode
	}
	events := make([]event, 0, 2*len(ops))
	for id := range ops {
		events = append(events,
			event{t: ops[id].Call, id: id},
			event{t: ops[id].Return, ret: true, id: id})
	}
	slices.SortStableFunc(events, func(a, b event) int {
		if c := cmp.Compare(a.t, b.t); c != 0 {
			return c
		}
		switch {
		case !a.ret && b.ret:
			return -1
		case a.ret && !b.ret:
			return 1
		default:
			return 0
		}
	})
	returns := make([]*lnode, len(ops))
	head := &lnode{id: -1}
	tail := head
	// Every node is allocated in one slice, linked in time order, and each call
	// is then pointed at its return in a second pass.
	nodes := make([]lnode, len(events))
	for i := range events {
		n := &nodes[i]
		n.id = events[i].id
		n.prev = tail
		tail.next = n
		tail = n
		events[i].node = n
		if events[i].ret {
			returns[n.id] = n
		}
	}
	for i := range events {
		if !events[i].ret {
			events[i].node.match = returns[events[i].id]
		}
	}
	return head
}

// lift removes a call entry and its return entry from the list.
func lift(e *lnode) {
	e.prev.next = e.next
	e.next.prev = e.prev
	m := e.match
	m.prev.next = m.next
	if m.next != nil {
		m.next.prev = m.prev
	}
}

// unlift reinserts what lift removed.
func unlift(e *lnode) {
	m := e.match
	m.prev.next = m
	if m.next != nil {
		m.next.prev = m
	}
	e.prev.next = e
	e.next.prev = e
}

// cacheEntry is one (linearized set, state) configuration already explored.
type cacheEntry[S comparable] struct {
	linearized bitset
	state      S
}

// frame is one linearisation decision on the backtracking stack.
type frame[S comparable] struct {
	entry *lnode
	state S
}

// checkPartition is Porcupine's checkSingle: a depth-first search over the
// operations that may be linearised next, backtracking at the first return
// entry it cannot move past, and pruning every (linearized set, state) pair
// already explored. It returns the verdict and the longest linearisable prefix
// reached.
func checkPartition[S comparable, O any](model Model[S, O], ops []Operation[O], deadline time.Time) (Outcome, int) {
	if len(ops) == 0 {
		return Linearizable, 0
	}
	head := buildEntries(ops)
	linearized := newBitset(len(ops))
	cache := make(map[uint64][]cacheEntry[S], len(ops))
	calls := make([]frame[S], 0, len(ops))
	state := model.Init(ops)
	longest := 0
	entry := head.next
	for steps := 0; head.next != nil; steps++ {
		if steps%deadlineStride == 0 && time.Now().After(deadline) {
			return Unknown, longest
		}
		if entry.match != nil {
			ok, next := model.Step(state, ops[entry.id].Value)
			if !ok {
				entry = entry.next
				continue
			}
			linearized.set(entry.id)
			if cacheContains(cache, linearized, next) {
				linearized.clear(entry.id)
				entry = entry.next
				continue
			}
			key := linearized.hash()
			cache[key] = append(cache[key], cacheEntry[S]{linearized: linearized.clone(), state: next})
			calls = append(calls, frame[S]{entry: entry, state: state})
			longest = max(longest, len(calls))
			state = next
			lift(entry)
			entry = head.next
			continue
		}
		// A return entry: its operation must already have been linearised, so
		// the last decision was wrong. Undo it and try the next candidate.
		if len(calls) == 0 {
			return NotLinearizable, longest
		}
		top := calls[len(calls)-1]
		calls = calls[:len(calls)-1]
		entry, state = top.entry, top.state
		linearized.clear(entry.id)
		unlift(entry)
		entry = entry.next
	}
	return Linearizable, longest
}

func cacheContains[S comparable](cache map[uint64][]cacheEntry[S], linearized bitset, state S) bool {
	for _, e := range cache[linearized.hash()] {
		if e.state == state && linearized.equal(e.linearized) {
			return true
		}
	}
	return false
}

// bitset is the set of operations already linearised, one bit per operation.
type bitset []uint64

// murmurPrime is the MurmurHash3 64-bit finalizer multiplier Porcupine hashes
// with.
const murmurPrime uint64 = 0xff51afd7ed558ccd

func newBitset(bits int) bitset { return make(bitset, (bits+63)/64) }

func (b bitset) clone() bitset { return slices.Clone(b) }

func (b bitset) set(pos int) { b[pos/64] |= 1 << (uint(pos) % 64) }

func (b bitset) clear(pos int) { b[pos/64] &^= 1 << (uint(pos) % 64) }

func (b bitset) equal(o bitset) bool { return slices.Equal(b, o) }

func (b bitset) hash() uint64 {
	var h uint64
	for _, v := range b {
		h ^= v
		h *= murmurPrime
	}
	return h
}

// ─── the register-transaction model ──────────────────────────────────────────

// RegisterTxn is one transaction's footprint on ONE integer register (a node
// property used as a counter, say): whether it read the register and what it
// saw, whether it wrote it and what it wrote.
//
// # Why whole transactions, and why one key
//
// GoGraph's concurrency control is MVCC snapshot isolation with
// first-committer-wins write-write conflict detection. Snapshot isolation is not
// serialisable ACROSS keys — write skew is permitted and pinned by
// testdata/write-skew.golden — so a multi-key model would report SI's documented
// behaviour as an anomaly. On a SINGLE key it is linearizable at transaction
// granularity: a committed read-modify-write takes effect at its commit, and
// first-committer-wins guarantees no other commit to that key fell between its
// snapshot and its commit, so the value it read is the value current at that
// point. A lost update — two committed transactions that both read v — has no
// legal order, which is exactly what this model refuses.
//
// Only COMMITTED transactions belong in a history: a refused one claims no
// effect, and if it had one, a later read the model cannot explain reports it.
type RegisterTxn struct {
	// Key names the register; the model partitions by it.
	Key string
	// Reads reports whether the transaction read the register; Read is the
	// value it observed.
	Reads bool
	Read  int64
	// Writes reports whether the transaction wrote the register; Write is the
	// value it wrote.
	Writes bool
	Write  int64
	// Ambiguous marks a transaction whose commit outcome is unknown (the
	// connection died after the read). It is applied with compare-and-set
	// semantics: it takes effect only where the register holds Read, and is a
	// no-op elsewhere. Paired with [OpenReturn] that admits both outcomes — the
	// checker may place it where it took effect, or at the end where nothing
	// observes it.
	Ambiguous bool
}

// String renders the footprint for diagnostics.
func (t RegisterTxn) String() string {
	s := t.Key + ":"
	if t.Reads {
		s += fmt.Sprintf(" r=%d", t.Read)
	}
	if t.Writes {
		s += fmt.Sprintf(" w=%d", t.Write)
	}
	if t.Ambiguous {
		s += " (ambiguous)"
	}
	return s
}

// RegisterModel is the sequential specification of a set of integer registers
// accessed by whole transactions. initial gives each register's value before
// the history; a key it does not list starts at 0.
func RegisterModel(initial map[string]int64) Model[int64, RegisterTxn] {
	return Model[int64, RegisterTxn]{
		Partition: partitionByKey,
		Init: func(part []Operation[RegisterTxn]) int64 {
			if len(part) == 0 {
				return 0
			}
			return initial[part[0].Value.Key]
		},
		Step: func(state int64, t RegisterTxn) (bool, int64) {
			if t.Ambiguous {
				if t.Reads && state != t.Read {
					return true, state // did not take effect
				}
				if t.Writes {
					return true, t.Write
				}
				return true, state
			}
			if t.Reads && state != t.Read {
				return false, state
			}
			if t.Writes {
				return true, t.Write
			}
			return true, state
		},
	}
}

// partitionByKey splits a register history into one sub-history per key, in
// first-appearance order so the partition indices in a failure are stable.
func partitionByKey(ops []Operation[RegisterTxn]) [][]Operation[RegisterTxn] {
	index := make(map[string]int, 4)
	var parts [][]Operation[RegisterTxn]
	for _, op := range ops {
		i, ok := index[op.Value.Key]
		if !ok {
			i = len(parts)
			index[op.Value.Key] = i
			parts = append(parts, nil)
		}
		parts[i] = append(parts[i], op)
	}
	return parts
}
