package sim

// concurrent_linearizability_test.go — the linearizability check of the
// contended-counter history recorded over the real Bolt wire (rmp #3034).
//
// The run records; this file checks. The checker lives in
// internal/isolationtest, which imports `testing`, so it is reached only from
// test code and never enters cmd/sim's build.

import (
	"strconv"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/isolationtest"
)

// counterCheckBound is the per-history time bound. A recorded history here is a
// few hundred operations over two counters and checks in well under a
// millisecond (measured); an Unknown verdict fails the test, so the bound can
// only stop a pathological history from hanging the package, never pass one.
const counterCheckBound = 10 * time.Second

// counterHistoryOps converts a recorded counter history into the checker's
// register operations, one register per counter, and the initial values the
// history starts from.
func counterHistoryOps(res *ConcurrentResult) ([]isolationtest.Operation[isolationtest.RegisterTxn], map[string]int64) {
	ops := make([]isolationtest.Operation[isolationtest.RegisterTxn], 0, len(res.CounterHistory))
	for _, h := range res.CounterHistory {
		ops = append(ops, isolationtest.Operation[isolationtest.RegisterTxn]{
			Client: h.Conn,
			Value: isolationtest.RegisterTxn{
				Key:       strconv.Itoa(h.Counter),
				Reads:     true,
				Read:      h.Read,
				Writes:    h.RMW,
				Write:     h.Write,
				Ambiguous: h.Ambiguous,
			},
			Call:   h.Call,
			Return: h.Return,
		})
	}
	initial := make(map[string]int64, len(res.CounterInitial))
	for k, v := range res.CounterInitial {
		initial[strconv.Itoa(k)] = v
	}
	return ops, initial
}

// checkCounterHistory requires the recorded history to be linearizable and
// non-vacuous, then seeds a lost update into a copy of it and requires the
// check to reject that copy — so a green verdict on HEAD is shown to come from
// a checker that can see a lost update in THIS history, not from one that
// accepts everything.
func checkCounterHistory(t *testing.T, seed uint64, res *ConcurrentResult) {
	t.Helper()
	ops, initial := counterHistoryOps(res)
	committedRMW, reads := 0, 0
	lastRMW := -1
	for i, op := range ops {
		switch {
		case op.Value.Writes && !op.Value.Ambiguous:
			committedRMW++
			lastRMW = i
		case !op.Value.Writes:
			reads++
		}
	}
	if committedRMW == 0 || reads == 0 {
		t.Fatalf("seed %#x: history has %d committed read-modify-writes and %d reads — the check would be vacuous",
			seed, committedRMW, reads)
	}
	model := isolationtest.RegisterModel(initial)
	got := isolationtest.CheckLinearizable(model, ops, counterCheckBound)
	if got.Outcome != isolationtest.Linearizable {
		t.Fatalf("seed %#x: recorded counter history: %s", seed, got)
	}
	t.Logf("seed %#x: %s (%d committed read-modify-writes, %d reads)", seed, got, committedRMW, reads)

	// The seeded lost update: a second committed increment that read the same
	// value as a real one and ran over the same interval — what the history
	// would hold had the engine let two connections both commit read+1.
	mutant := make([]isolationtest.Operation[isolationtest.RegisterTxn], len(ops), len(ops)+1)
	copy(mutant, ops)
	dup := ops[lastRMW]
	dup.Client = -2
	mutant = append(mutant, dup)
	if got := isolationtest.CheckLinearizable(model, mutant, counterCheckBound); got.Outcome != isolationtest.NotLinearizable {
		t.Fatalf("seed %#x: a lost update seeded into the recorded history was not detected: %s", seed, got)
	}
}
