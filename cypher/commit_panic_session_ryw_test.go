package cypher_test

// commit_panic_session_ryw_test.go — a session keeps read-your-own-writes
// across a commit that panicked after its COMMIT record was durable (sprint
// 382 D653, FINDING 5847 open item 3). The storage commit is then published
// and the panic re-raised, so CommitTS returns no timestamp; the session must
// still record an instant at or above the commit's, or its next operation
// could start below its own commit.

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
)

// TestCommit_PanicAfterDurable_SessionKeepsReadYourWrites commits a session's
// explicit transaction under an AfterDurable hook that records the commit
// timestamp and panics once. The commit must surface as ErrInternalPanic, the
// session's floor must cover the commit's timestamp, and the session's next
// read must see the write.
func TestCommit_PanicAfterDurable_SessionKeepsReadYourWrites(t *testing.T) {
	quietLogs(t)
	var (
		armed, fired atomic.Bool
		commitTS     atomic.Uint64
	)
	hook := func(_, ts uint64) {
		if armed.Load() && fired.CompareAndSwap(false, true) {
			commitTS.Store(ts)
			panic("injected commit-path panic (D653, session)")
		}
	}
	_, eng, closeStore := openPanicStore(t, &paged.Options{CommitHooks: &commithold.Hooks{AfterDurable: hook}})
	ctx := context.Background()
	assertWriteCompletes(t, eng)

	sess := eng.NewSession()
	tx, err := sess.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	execPanicTx(t, tx, "CREATE (:SessionOwn)")
	armed.Store(true)
	commitErr := tx.Commit()
	armed.Store(false)

	if !fired.Load() {
		t.Fatal("the AfterDurable hook never fired: the commit did not reach its durable, unpublished window")
	}
	if !errors.Is(commitErr, cypher.ErrInternalPanic) {
		t.Fatalf("Commit error %v does not wrap cypher.ErrInternalPanic", commitErr)
	}
	if floor, ts := sess.Floor(), commitTS.Load(); floor < ts {
		t.Fatalf("session floor %d is below the panicked commit's timestamp %d: read-your-own-writes is lost", floor, ts)
	}
	res, err := sess.Run(ctx, "MATCH (n:SessionOwn) RETURN count(n) AS c", nil)
	if err != nil {
		t.Fatalf("session read: %v", err)
	}
	var got any
	for res.Next() {
		got = res.Record()["c"]
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		t.Fatalf("session read: %v", err)
	}
	if c, ok := got.(expr.IntegerValue); !ok || int(c) != 1 {
		t.Fatalf("session read count = %v, want 1 (its own committed write)", got)
	}
	assertCloseCompletes(t, closeStore)
}

// TestAutocommit_PanicAfterDurable_SessionKeepsReadYourWrites is the
// autocommit form (Session.RunInTx → paged.Graph.UpdateTS): after a commit
// that panicked once its COMMIT record was durable, the session's floor must
// cover the commit's timestamp and its next read must see the write. The
// panic reaches the caller as cypher.ErrInternalPanic.
func TestAutocommit_PanicAfterDurable_SessionKeepsReadYourWrites(t *testing.T) {
	quietLogs(t)
	var (
		armed, fired atomic.Bool
		commitTS     atomic.Uint64
	)
	hook := func(_, ts uint64) {
		if armed.Load() && fired.CompareAndSwap(false, true) {
			commitTS.Store(ts)
			panic("injected commit-path panic (D653, autocommit session)")
		}
	}
	_, eng, closeStore := openPanicStore(t, &paged.Options{CommitHooks: &commithold.Hooks{AfterDurable: hook}})
	ctx := context.Background()
	assertWriteCompletes(t, eng)

	sess := eng.NewSession()
	armed.Store(true)
	runErr, raised := func() (err error, r any) {
		defer func() { r = recover() }()
		res, err := sess.RunInTx(ctx, "CREATE (:AutoOwn)", nil)
		if err == nil {
			for res.Next() { // intentional full drain
			}
			err = errors.Join(res.Err(), res.Close())
		}
		return err, nil
	}()
	armed.Store(false)

	if !fired.Load() {
		t.Fatal("the AfterDurable hook never fired: the commit did not reach its durable, unpublished window")
	}
	if raised != nil || !errors.Is(runErr, cypher.ErrInternalPanic) {
		t.Fatalf("RunInTx returned %v and raised %v, want an error wrapping cypher.ErrInternalPanic", runErr, raised)
	}
	if floor, ts := sess.Floor(), commitTS.Load(); floor < ts {
		t.Fatalf("session floor %d is below the panicked commit's timestamp %d: read-your-own-writes is lost", floor, ts)
	}
	res, err := sess.Run(ctx, "MATCH (n:AutoOwn) RETURN count(n) AS c", nil)
	if err != nil {
		t.Fatalf("session read: %v", err)
	}
	var got any
	for res.Next() {
		got = res.Record()["c"]
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		t.Fatalf("session read: %v", err)
	}
	if c, ok := got.(expr.IntegerValue); !ok || int(c) != 1 {
		t.Fatalf("session read count = %v, want 1 (its own committed write)", got)
	}
	assertCloseCompletes(t, closeStore)
}
