package isolationtest_test

// linearizability_test.go — the linearizability checker (rmp #3034): its own
// verdicts on hand-built histories, and a check of real concurrent histories
// recorded against the engine, with a seeded lost-update mutant that the check
// must reject.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/isolationtest"
)

// checkBound is the per-history time bound every check in this file runs
// under. An [isolationtest.Unknown] verdict fails the test, so the bound can
// never let a history go unchecked; it only stops a pathological one from
// hanging the package. The largest history here (the 8-client run, a few
// hundred operations over two keys) checks in well under a millisecond, so 10 s
// is four orders of magnitude of margin for a loaded host.
const checkBound = 10 * time.Second

type regOp = isolationtest.Operation[isolationtest.RegisterTxn]

// rmw builds a committed read-modify-write on key: read r, write w.
func rmw(key string, r, w, call, ret int64) regOp {
	return regOp{Value: isolationtest.RegisterTxn{Key: key, Reads: true, Read: r, Writes: true, Write: w}, Call: call, Return: ret}
}

// rd builds a read-only transaction on key that observed r.
func rd(key string, r, call, ret int64) regOp {
	return regOp{Value: isolationtest.RegisterTxn{Key: key, Reads: true, Read: r}, Call: call, Return: ret}
}

// wr builds a blind write of w to key.
func wr(key string, w, call, ret int64) regOp {
	return regOp{Value: isolationtest.RegisterTxn{Key: key, Writes: true, Write: w}, Call: call, Return: ret}
}

// TestCheck_VerdictsOnHandBuiltHistories pins the checker's verdict on small
// histories whose answer is known by inspection: each anomaly the model exists
// to refuse, and each legitimate concurrency it must accept. A checker that
// accepted everything would pass every engine test below vacuously; the
// NotLinearizable rows here are what rule that out.
func TestCheck_VerdictsOnHandBuiltHistories(t *testing.T) {
	t.Parallel()
	ambiguous := func(op regOp) regOp {
		op.Value.Ambiguous = true
		op.Return = isolationtest.OpenReturn
		return op
	}
	tests := []struct {
		name string
		ops  []regOp
		want isolationtest.Outcome
	}{
		{"empty history", nil, isolationtest.Linearizable},
		{"sequential increments", []regOp{rmw("k", 0, 1, 1, 2), rmw("k", 1, 2, 3, 4), rd("k", 2, 5, 6)}, isolationtest.Linearizable},
		{"overlapping increments in either order", []regOp{rmw("k", 1, 2, 1, 4), rmw("k", 0, 1, 2, 3)}, isolationtest.Linearizable},
		{"LOST UPDATE: two committed increments both read 0", []regOp{rmw("k", 0, 1, 1, 4), rmw("k", 0, 1, 2, 3)}, isolationtest.NotLinearizable},
		{"LOST UPDATE seen by a later read", []regOp{rmw("k", 0, 1, 1, 3), rmw("k", 0, 1, 2, 4), rd("k", 1, 5, 6)}, isolationtest.NotLinearizable},
		{"STALE READ after the write returned", []regOp{wr("k", 1, 1, 2), rd("k", 0, 3, 4)}, isolationtest.NotLinearizable},
		{"read concurrent with a write may see the old value", []regOp{wr("k", 1, 1, 4), rd("k", 0, 2, 3)}, isolationtest.Linearizable},
		{"read concurrent with a write may see the new value", []regOp{wr("k", 1, 1, 4), rd("k", 1, 2, 3)}, isolationtest.Linearizable},
		{"READ FROM THE FUTURE", []regOp{rd("k", 1, 1, 2), wr("k", 1, 3, 4)}, isolationtest.NotLinearizable},
		{"VALUE NO ONE WROTE", []regOp{rmw("k", 0, 1, 1, 2), rd("k", 7, 3, 4)}, isolationtest.NotLinearizable},
		{"ambiguous increment that did not take effect", []regOp{ambiguous(rmw("k", 0, 1, 1, 2)), rd("k", 0, 3, 4)}, isolationtest.Linearizable},
		{"ambiguous increment that took effect", []regOp{ambiguous(rmw("k", 0, 1, 1, 2)), rd("k", 1, 3, 4)}, isolationtest.Linearizable},
		{"ambiguous increment cannot explain a value it never wrote", []regOp{ambiguous(rmw("k", 0, 1, 1, 2)), rd("k", 2, 3, 4)}, isolationtest.NotLinearizable},
		{"keys are independent: a lost update on one is found beside a clean one", []regOp{
			rmw("a", 0, 1, 1, 2), rmw("b", 0, 1, 1, 4), rmw("b", 0, 1, 2, 3), rd("a", 1, 5, 6),
		}, isolationtest.NotLinearizable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := isolationtest.CheckLinearizable(isolationtest.RegisterModel(nil), tc.ops, checkBound)
			if got.Outcome != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

// TestCheck_NamesTheFailingPartition pins the diagnostic: a failure names the
// key's partition and how far the search got, so a test failure points at the
// register and the operations past the longest linearisable prefix.
func TestCheck_NamesTheFailingPartition(t *testing.T) {
	t.Parallel()
	ops := []regOp{rmw("clean", 0, 1, 1, 2), rmw("lost", 0, 1, 3, 6), rmw("lost", 0, 1, 4, 5)}
	got := isolationtest.CheckLinearizable(isolationtest.RegisterModel(nil), ops, checkBound)
	if got.Outcome != isolationtest.NotLinearizable || got.FailedPartition != 1 || got.FailedOps != 2 || got.Longest != 1 {
		t.Fatalf("got %+v, want NotLinearizable in partition 1 (2 ops, longest prefix 1)", got)
	}
}

// TestCheck_DeadlineYieldsUnknownNotAPass pins the time bound's failure mode:
// running out of time is Unknown, never Linearizable, so a history too hard to
// check inside the bound cannot be mistaken for a clean one.
func TestCheck_DeadlineYieldsUnknownNotAPass(t *testing.T) {
	t.Parallel()
	ops := []regOp{rmw("k", 0, 1, 1, 2)}
	for _, timeout := range []time.Duration{0, -time.Second, time.Nanosecond} {
		if got := isolationtest.CheckLinearizable(isolationtest.RegisterModel(nil), ops, timeout); got.Outcome != isolationtest.Unknown {
			t.Errorf("timeout %v: got %s, want %s", timeout, got, isolationtest.Unknown)
		}
	}
}

// TestCheck_InitialValuesAreHonoured pins RegisterModel's initial map: a history
// that starts from a pre-existing counter value is checked from that value.
func TestCheck_InitialValuesAreHonoured(t *testing.T) {
	t.Parallel()
	ops := []regOp{rmw("k", 41, 42, 1, 2)}
	if got := isolationtest.CheckLinearizable(isolationtest.RegisterModel(map[string]int64{"k": 41}), ops, checkBound); got.Outcome != isolationtest.Linearizable {
		t.Errorf("from 41: got %s, want linearizable", got)
	}
	if got := isolationtest.CheckLinearizable(isolationtest.RegisterModel(nil), ops, checkBound); got.Outcome != isolationtest.NotLinearizable {
		t.Errorf("from 0: got %s, want NOT linearizable", got)
	}
}

// ─── histories recorded against the engine ───────────────────────────────────

// recorder hands out logical timestamps. One atomic counter, read before a
// client's first request and after its last response, orders every call and
// return event in real time, which is all linearizability needs.
type recorder struct{ clock atomic.Int64 }

func (r *recorder) tick() int64 { return r.clock.Add(1) }

const qReadCounter = "MATCH (c:Counter {name:$k}) RETURN c.n AS n"

// readCounter runs the counter read through run (a transaction's Exec or a
// session's autocommit) and returns the value.
func readCounter(run func(string, map[string]expr.Value) (*cypher.Result, error), key string) (int64, error) {
	res, err := run(qReadCounter, map[string]expr.Value{"k": expr.StringValue(key)})
	if err != nil {
		return 0, err
	}
	defer func() { _ = res.Close() }()
	if !res.Next() {
		if err := res.Err(); err != nil {
			return 0, err
		}
		return 0, fmt.Errorf("counter %s: no row", key)
	}
	v, ok := res.ValueAt(0).(expr.IntegerValue)
	if !ok {
		return 0, fmt.Errorf("counter %s: value %v is not an integer", key, res.ValueAt(0))
	}
	return int64(v), res.Err()
}

func writeCounter(run func(string, map[string]expr.Value) (*cypher.Result, error), key string, v int64) error {
	res, err := run("MATCH (c:Counter {name:$k}) SET c.n = $v",
		map[string]expr.Value{"k": expr.StringValue(key), "v": expr.IntegerValue(v)})
	if err != nil {
		return err
	}
	for res.Next() {
	}
	err = res.Err()
	if cerr := res.Close(); err == nil {
		err = cerr
	}
	return err
}

// rmwFunc performs one read-modify-write increment of key and reports the
// recorded operation and whether it committed. pause, when non-nil, runs
// between the read and the write.
type rmwFunc func(ctx context.Context, sess *cypher.Session, rec *recorder, client int, key string, pause func()) (regOp, bool, error)

// rmwInTransaction is the correct client: BEGIN, read, write read+1, COMMIT,
// and its return is recorded once the commit is visible to every session
// (awaitOwnCommit). A serialization conflict is the engine refusing a lost update; the operation
// then committed nothing and is left out of the history.
func rmwInTransaction(ctx context.Context, sess *cypher.Session, rec *recorder, client int, key string, pause func()) (regOp, bool, error) {
	call := rec.tick()
	tx, err := sess.BeginTx(ctx)
	if err != nil {
		return regOp{}, false, err
	}
	refused := func(err error) (regOp, bool, error) {
		_ = tx.Rollback() // the refusal is the outcome; a rollback error on a finished tx is expected
		if errors.Is(err, mvcc.ErrSerializationConflict) {
			return regOp{}, false, nil
		}
		return regOp{}, false, err
	}
	v, err := readCounter(tx.Exec, key)
	if err != nil {
		return refused(err)
	}
	if pause != nil {
		pause()
	}
	if err := writeCounter(tx.Exec, key, v+1); err != nil {
		return refused(err)
	}
	if err := tx.Commit(); err != nil {
		return refused(err)
	}
	if err := awaitOwnCommit(ctx, sess); err != nil {
		return regOp{}, false, err
	}
	return regOp{Client: client, Value: isolationtest.RegisterTxn{Key: key, Reads: true, Read: v, Writes: true, Write: v + 1},
		Call: call, Return: rec.tick()}, true, nil
}

// awaitOwnCommit returns once the session's last commit is visible to every
// new snapshot, by running a read-only statement through the session, which
// first waits for the visible frontier to reach the session's floor
// (cypher.Session.Run).
//
// A commit is acknowledged before it is visible to OTHER sessions: the
// frontier is contiguous, so it stays below a commit while an earlier commit
// timestamp is in flight. Within one session every operation observes the
// session's own commits; across sessions only snapshot isolation is promised
// (graph/lpg/session.go "The guarantee, stated"; docs/isolation-design.md
// "Read-your-own-writes across transactions"). A history that dated the
// increment's return at its acknowledgement would therefore demand real-time
// visibility across sessions, which the engine does not promise: rmp #3750
// measured 16 of 40 runs where one client's autocommit read, called after
// another client's commit returned, read the value before it — a read the
// contract allows. Dating the return at the visibility point keeps every
// anomaly the contract excludes (a lost update, a read of a value no visible
// commit wrote, a read older than a commit already visible) in the check.
func awaitOwnCommit(ctx context.Context, sess *cypher.Session) error {
	res, err := sess.Run(ctx, "RETURN 1", nil)
	if err != nil {
		return err
	}
	for res.Next() {
	}
	err = res.Err()
	if cerr := res.Close(); err == nil {
		err = cerr
	}
	return err
}

// rmwLostUpdateMutant is the SEEDED LOST-UPDATE MUTANT: the same increment
// with the read and the write issued as two separate autocommit statements, so
// nothing makes the pair atomic and no conflict can be detected. The history
// still records it as one read-modify-write — what a client that believed it was
// atomic would claim — which is exactly the claim a lost update falsifies.
func rmwLostUpdateMutant(ctx context.Context, sess *cypher.Session, rec *recorder, client int, key string, pause func()) (regOp, bool, error) {
	call := rec.tick()
	auto := func(q string, p map[string]expr.Value) (*cypher.Result, error) { return sess.RunInTx(ctx, q, p) }
	v, err := readCounter(auto, key)
	if err != nil {
		return regOp{}, false, err
	}
	if pause != nil {
		pause()
	}
	if err := writeCounter(auto, key, v+1); err != nil {
		return regOp{}, false, err
	}
	return regOp{Client: client, Value: isolationtest.RegisterTxn{Key: key, Reads: true, Read: v, Writes: true, Write: v + 1},
		Call: call, Return: rec.tick()}, true, nil
}

// newCounterEngine builds an in-memory engine holding counters c0..c(n-1) at 0.
func newCounterEngine(t *testing.T, n int) *cypher.Engine {
	t.Helper()
	env, err := memEngine()
	if err != nil {
		t.Fatalf("memEngine: %v", err)
	}
	t.Cleanup(func() { _ = env.Close() })
	for k := range n {
		res, err := env.Eng.NewSession().RunInTx(t.Context(), "CREATE (:Counter {name:$k, n:0})",
			map[string]expr.Value{"k": expr.StringValue(fmt.Sprintf("c%d", k))})
		if err != nil {
			t.Fatalf("create counter %d: %v", k, err)
		}
		_ = res.Close()
	}
	return env.Eng
}

// collidingPair runs two increments of c0 whose reads are BOTH taken before
// either write — the lost-update interleaving — and returns the recorded history
// plus how many committed.
//
// The interleaving is forced, so it occurs on every run instead of by luck: a
// two-party barrier holds each client between its read and its write until both
// have read, and client 1 then also waits for client 0's whole increment to
// return before writing. The second wait matters for the mutant: two autocommit
// writes in flight at once collide on their own, and the engine would refuse one
// of them for that reason rather than let the update be lost.
func collidingPair(t *testing.T, fn rmwFunc) ([]regOp, int) {
	t.Helper()
	eng := newCounterEngine(t, 1)
	var (
		rec       recorder
		barrier   sync.WaitGroup
		wg        sync.WaitGroup
		firstDone = make(chan struct{})
		ops       = make([]regOp, 2)
		committed = make([]bool, 2)
		errs      = make([]error, 2)
	)
	barrier.Add(2)
	// arrive is idempotent so a client that fails before its pause still
	// releases the barrier from its deferred call, and the other cannot hang.
	arrive := [2]func(){sync.OnceFunc(barrier.Done), sync.OnceFunc(barrier.Done)}
	for c := range 2 {
		pause := func() {
			arrive[c]()
			barrier.Wait()
			if c == 1 {
				<-firstDone
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer arrive[c]()
			if c == 0 {
				defer close(firstDone)
			}
			ops[c], committed[c], errs[c] = fn(t.Context(), eng.NewSession(), &rec, c, "c0", pause)
		}()
	}
	wg.Wait()
	var hist []regOp
	for c := range 2 {
		if errs[c] != nil {
			t.Fatalf("client %d: %v", c, errs[c])
		}
		if committed[c] {
			hist = append(hist, ops[c])
		}
	}
	// The final state, read after everything: a lost update the history hides
	// from itself is still exposed by the value left behind.
	call := rec.tick()
	v, err := readCounter(func(q string, p map[string]expr.Value) (*cypher.Result, error) {
		return eng.NewSession().RunInTx(t.Context(), q, p)
	}, "c0")
	if err != nil {
		t.Fatalf("final read: %v", err)
	}
	hist = append(hist, rd("c0", v, call, rec.tick()))
	return hist, len(hist) - 1
}

// TestLinearizability_CollidingIncrementsOnHEAD is the passing half of the
// acceptance criterion: on HEAD the forced lost-update interleaving leaves a
// linearizable history, because the engine refuses one of the two increments.
func TestLinearizability_CollidingIncrementsOnHEAD(t *testing.T) {
	t.Parallel()
	hist, committed := collidingPair(t, rmwInTransaction)
	if committed != 1 {
		t.Fatalf("%d of 2 colliding increments committed; first-committer-wins must refuse exactly one", committed)
	}
	if got := isolationtest.CheckLinearizable(isolationtest.RegisterModel(nil), hist, checkBound); got.Outcome != isolationtest.Linearizable {
		t.Fatalf("HEAD history: %s\n%v", got, hist)
	}
}

// TestLinearizability_DetectsSeededLostUpdate is the failing half: the same
// forced interleaving through the non-atomic mutant loses an update on every
// run, and the checker must say so. If this ever passes, the checker — not the
// engine — has gone blind.
func TestLinearizability_DetectsSeededLostUpdate(t *testing.T) {
	t.Parallel()
	hist, committed := collidingPair(t, rmwLostUpdateMutant)
	if committed != 2 {
		t.Fatalf("the mutant committed %d of 2 increments; it must commit both to lose one", committed)
	}
	got := isolationtest.CheckLinearizable(isolationtest.RegisterModel(nil), hist, checkBound)
	if got.Outcome != isolationtest.NotLinearizable {
		t.Fatalf("the seeded lost update was not detected: %s\n%v", got, hist)
	}
	t.Logf("mutant rejected as expected: %s", got)
}

// Size of the free-running concurrent check: enough clients and keys that
// increments genuinely collide and the per-key partitioning is exercised, small
// enough to stay a few milliseconds of engine work.
const (
	concClients = 8
	concOps     = 20
	concKeys    = 2
)

// concurrentHistory runs concClients clients, each issuing concOps increments
// (through fn) and an autocommit read after each, over concKeys counters with
// no forced interleaving, and returns the history of committed operations plus
// the conflict count.
func concurrentHistory(t *testing.T, fn rmwFunc) ([]regOp, int) {
	t.Helper()
	eng := newCounterEngine(t, concKeys)
	var (
		rec       recorder
		wg        sync.WaitGroup
		hists     = make([][]regOp, concClients)
		conflicts = make([]int, concClients)
		errs      = make([]error, concClients)
	)
	for c := range concClients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sess := eng.NewSession()
			auto := func(q string, p map[string]expr.Value) (*cypher.Result, error) {
				return sess.RunInTx(t.Context(), q, p)
			}
			for i := range concOps {
				key := fmt.Sprintf("c%d", (c+i)%concKeys)
				op, ok, err := fn(t.Context(), sess, &rec, c, key, nil)
				if err != nil {
					errs[c] = err
					return
				}
				if ok {
					hists[c] = append(hists[c], op)
				} else {
					conflicts[c]++
				}
				call := rec.tick()
				v, err := readCounter(auto, key)
				if err != nil {
					errs[c] = err
					return
				}
				hists[c] = append(hists[c], regOp{Client: c, Value: isolationtest.RegisterTxn{Key: key, Reads: true, Read: v},
					Call: call, Return: rec.tick()})
			}
		}()
	}
	wg.Wait()
	var hist []regOp
	total := 0
	for c := range concClients {
		if errs[c] != nil {
			t.Fatalf("client %d: %v", c, errs[c])
		}
		hist = append(hist, hists[c]...)
		total += conflicts[c]
	}
	return hist, total
}

// TestLinearizability_ConcurrentIncrementsOnHEAD checks a free-running
// concurrent history — no interleaving forced — for every anomaly the register
// model can express, not only the ones a golden scenario lists.
func TestLinearizability_ConcurrentIncrementsOnHEAD(t *testing.T) {
	t.Parallel()
	hist, conflicts := concurrentHistory(t, rmwInTransaction)
	got := isolationtest.CheckLinearizable(isolationtest.RegisterModel(nil), hist, checkBound)
	if got.Outcome != isolationtest.Linearizable {
		t.Fatalf("HEAD history: %s", got)
	}
	if got.Partitions != concKeys {
		t.Fatalf("%d partitions checked, want %d — the per-key split is not happening", got.Partitions, concKeys)
	}
	t.Logf("%s; %d increments refused with a serialization conflict", got, conflicts)
}
