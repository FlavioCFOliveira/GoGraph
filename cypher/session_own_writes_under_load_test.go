package cypher_test

// session_own_writes_under_load_test.go — does Session actually deliver
// read-your-own-writes under sustained multi-writer load? (rmp #2369)
//
// # What this is, and what it is not
//
// #2369 was filed as a P9 ACID CONSISTENCY defect and RETRACTED: the probe used
// bare eng.RunInTx, which cypher/session.go documents as promising nothing
// across statements, so it measured the documented contract rather than a
// violation of it. Engine gives every statement snapshot isolation; Session is
// the read-your-own-writes surface.
//
// What remained genuinely open was narrower: whether Session DELIVERS that
// guarantee under load. It was not established, because the first attempt to
// test it was BROKEN — the count was extracted with a hand-rolled type assertion
// instead of by column name, so the read always yielded 0 and every round
// "failed". That run proved nothing and was discarded.
//
// # How the hazard is forced
//
// With a quiet graph a commit becomes visible immediately and a SESSIONLESS read
// would pass too, so the guarantee is indistinguishable. It bites only while the
// contiguous frontier is held back by an unrelated in-flight commit. An earlier
// version of this test supplied that condition with 16 busy writers for 4 000
// rounds and hoped the scheduler would open the window; measured, the bare-engine
// control saw 0 stale reads in 5 x 4 000 rounds, so a broken Session passed it
// (rmp #3170).
//
// The window is now opened deterministically with the public substrate API: a
// versioned transaction allocates a commit timestamp with
// lpg.Graph.AllocateCommitTS and holds it unpublished, exactly what a durable
// commit does between its allocation and its fsync. Every commit allocated after
// it, the subject's included, is then acknowledged but invisible until the hold is
// released. Each round asserts both sides of the distinction: the bare read MUST
// be stale (the hazard is present) and the session read MUST block until the
// hold is released and then see its own write.

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

const (
	// sessionLoadWriters is the background writer count the task specifies. They
	// keep other commits allocating and publishing above the held timestamp, so
	// the subject's commit is one of many in flight rather than the only one.
	sessionLoadWriters = 16
	// sessionHeldRounds is the number of rounds the subject commits under a held
	// frontier. One round detects a Session that does not wait; several cover a
	// floor carried from commit to commit, which a Session that recorded only its
	// first commit would fail from the second round on.
	sessionHeldRounds = 4
)

// sessionCount reads a count by COLUMN NAME, the way countQ does. It is written
// this way deliberately: the discarded first attempt at this test extracted the
// value positionally through a type assertion that never matched, so every read
// yielded 0 and the whole run was noise. Reading the named column and failing
// loudly when it is absent is what makes a zero here mean zero. It returns an
// error rather than failing the test because it runs on a helper goroutine.
func sessionCount(s *cypher.Session, q string) (int64, error) {
	res, err := s.Run(context.Background(), q, nil)
	if err != nil {
		return 0, fmt.Errorf("session Run %q: %w", q, err)
	}
	defer func() { _ = res.Close() }()
	if !res.Next() {
		if err := res.Err(); err != nil {
			return 0, fmt.Errorf("%q returned no row: %w", q, err)
		}
		return 0, errors.New(q + " returned no row")
	}
	v, ok := res.Record()["c"]
	if !ok {
		return 0, errors.New(q + ": missing column c; the query must project AS c or this reads nothing")
	}
	iv, ok := v.(expr.IntegerValue)
	if !ok {
		return 0, fmt.Errorf("%q: column c is %T, want an integer", q, v)
	}
	return int64(iv), nil
}

// TestSession_DeliversReadYourOwnWritesUnderSixteenWriters is the acceptance
// criterion: under 16 concurrent writers, a session's read issued after its own
// acknowledged commit observes that commit, even while an unrelated earlier
// commit holds the visible frontier below it. The bare engine, which promises
// nothing across statements, is the in-test control: in the same round its read
// must miss the commit, or the round did not exercise the guarantee.
func TestSession_DeliversReadYourOwnWritesUnderSixteenWriters(t *testing.T) {
	eng, g := storelessEngineWithGraph(t)
	ctx := context.Background()

	// Background load on the BARE surface, so no writer ever blocks in a session
	// wait and SessionsWaiting below counts the subject alone.
	var noiseCommits atomic.Int64
	stop := make(chan struct{})
	var noise sync.WaitGroup
	for w := 0; w < sessionLoadWriters; w++ {
		noise.Add(1)
		go func(id int) {
			defer noise.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				res, err := eng.RunInTx(ctx, fmt.Sprintf("CREATE (:Noise {w: %d, n: %d})", id, n), nil)
				if err == nil {
					_ = res.Close() // a CREATE's result carries no rows to drain
					noiseCommits.Add(1)
				}
			}
		}(w)
	}
	defer func() { close(stop); noise.Wait() }()

	s := eng.NewSession()
	for i := 0; i < sessionHeldRounds; i++ {
		want := int64(i + 1)

		// Hold the frontier: an allocated, unpublished commit timestamp.
		hold := g.BeginVersionedTx()
		held := g.AllocateCommitTS(hold)
		if held == 0 {
			g.EndVersionedTx(hold)
			t.Fatal("AllocateCommitTS returned 0: the engine's graph is not MVCC-armed, so no " +
				"frontier can be held and this test cannot exercise the guarantee")
		}
		released := false
		release := func() {
			if !released {
				released = true
				g.EndVersionedTx(hold)
			}
		}

		res, err := s.RunInTx(ctx, fmt.Sprintf("CREATE (:Mine {i: %d})", i), nil)
		if err != nil {
			release()
			t.Fatalf("round %d: acknowledged commit failed: %v", i, err)
		}
		_ = res.Close() // a CREATE's result carries no rows to drain
		if floor := s.Floor(); floor <= held {
			release()
			t.Fatalf("round %d: the session's floor %d is not above the held timestamp %d, so "+
				"its commit is not behind the hold and the round exercises nothing", i, floor, held)
		}

		// CONTROL: the bare engine must NOT see the acknowledged commit yet.
		if got := bareCount(t, eng, "MATCH (n:Mine) RETURN count(n) AS c"); got >= want {
			release()
			t.Fatalf("round %d: the bare read saw %d of %d nodes with timestamp %d held "+
				"unpublished; the frontier was not held, so the round cannot distinguish "+
				"Session from a sessionless read", i, got, want, held)
		}

		// SUBJECT: the session read must wait for the hold, then see its write.
		type reading struct {
			c   int64
			err error
		}
		got := make(chan reading, 1)
		go func() {
			c, err := sessionCount(s, "MATCH (n:Mine) RETURN count(n) AS c")
			got <- reading{c, err}
		}()
		// The background writers use the bare surface and never wait, so a
		// non-zero SessionsWaiting is the subject blocked on its own floor. The
		// bound turns a lost wake-up into a failure instead of a hang.
		deadline := time.Now().Add(10 * time.Second)
		for g.MVCCStats().SessionsWaiting == 0 {
			select {
			case r := <-got:
				release()
				t.Fatalf("round %d: Session did NOT deliver read-your-own-writes: its read "+
					"returned (saw %d of its own %d committed nodes, err=%v) while its commit "+
					"was still behind the held timestamp %d, instead of waiting for it",
					i, r.c, want, r.err, held)
			default:
			}
			if time.Now().After(deadline) {
				release()
				t.Fatalf("round %d: the session read neither returned nor blocked within 10 s", i)
			}
			runtime.Gosched()
		}
		release()
		if r := <-got; r.err != nil || r.c != want {
			t.Fatalf("round %d: after the hold was released the session read saw %d of its own "+
				"%d committed nodes (err=%v)", i, r.c, want, r.err)
		}
	}
	t.Logf("%d held rounds against %d concurrent background commits from %d writers",
		sessionHeldRounds, noiseCommits.Load(), sessionLoadWriters)
}

// bareCount reads a count by column name through the bare engine, which takes
// its snapshot at the visible frontier and waits for nothing.
func bareCount(t *testing.T, eng *cypher.Engine, q string) int64 {
	t.Helper()
	res, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("bare Run %q: %v", q, err)
	}
	defer func() { _ = res.Close() }()
	if !res.Next() {
		t.Fatalf("%q returned no row (err=%v)", q, res.Err())
	}
	v, ok := res.Record()["c"].(expr.IntegerValue)
	if !ok {
		t.Fatalf("%q: column c is %T, want an integer", q, res.Record()["c"])
	}
	return int64(v)
}
