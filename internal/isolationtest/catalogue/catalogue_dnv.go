package catalogue

// catalogue_dnv.go — durable-not-visible: the FP01-FP03, SE02, SE03 fsync and
// SE04 rows on the paged engine (task 3488, decision D591).
//
// The in-memory engine's rows held a commit between timestamp allocation and
// publication (lpg.Graph.AllocateCommitTS) and observed later commits being
// acknowledged but not visible. The paged engine makes a commit visible on
// return (D577), so those observables no longer exist. Every row now tests the
// property that survives: a commit held after its COMMIT record is durable and
// before it is published (the internal/commithold seam) is seen by NO snapshot
// until it is published, and by EVERY snapshot taken after publication; a
// snapshot taken while it was held keeps not seeing it.
//
// The writer s0 is an lpg transaction that writes x.v = 1 and ends with the
// commit held (s0h), then released (s0p). The reader s1 pins a snapshot (s1b),
// reads through it before and after the release, and takes a fresh read on each
// side. Step names carry the expected verdict: *_pre and *_pinned read 0,
// *_post reads 1 ([durableNotVisible]).

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/isolationtest"
)

const (
	dnvRead = "MATCH (n:Item {name:'x'}) RETURN n.v AS v"
	// dnvBound bounds every wait of the commit hold: a harness failure, never
	// a slow machine.
	dnvBound = 10 * time.Second

	dnvFP01Doc = "FP01 on the paged engine (D591). s0 writes x.v = 1 and its commit is held after\n" +
		"the WAL fsync, before publication. No snapshot sees it while it is held; every\n" +
		"snapshot taken after publication does; the snapshot pinned during the hold does not."
	dnvFP02Doc = "FP02 on the paged engine (D591): a commit past its WAL fsync cannot be abandoned, so\n" +
		"the row tests the held commit's release. Durable-not-visible until publication,\n" +
		"visible to every later snapshot."
	dnvFP03Doc = "FP03 on the paged engine (D591): a read during the hold neither waits nor sees the\n" +
		"held commit; it returns the committed state at once."
	dnvSE02Doc = "SE02 on the paged engine (D591): the held straggler holds visibility, not reads:\n" +
		"reads during the hold return the pre-commit state; reads after publication see it."
	dnvSE03Doc = "SE03 fsync arm on the paged engine (D591): a commit past its fsync is never\n" +
		"abandoned; once released it is visible to every later snapshot and to no earlier one."
	dnvSE04Doc = "SE04 on the paged engine (D591): the reader's own snapshot, pinned during the hold,\n" +
		"never sees the held commit, also after it is published (repeatable read)."
)

// heldCommit is one commit the commit-path hook holds after its WAL fsync.
type heldCommit struct {
	reached chan struct{} // closed when the commit reached the hook
	release chan struct{} // closed to let it publish
	done    chan error    // the commit's result
}

// afterDurable is the store's commithold.Hooks.AfterDurable: it holds the
// armed commit, if any, until it is released.
func (w *world) afterDurable(_, _ uint64) {
	h := w.hold.Swap(nil)
	if h == nil {
		return
	}
	close(h.reached)
	<-h.release
}

// holdCommit ends s's transaction with its commit held after the WAL fsync:
// the commit runs on its own goroutine and the step returns once the commit
// record is durable and not yet published.
func (w *world) holdCommit(name string, s *lpgSession) isolationtest.Step {
	return isolationtest.Step{Name: name, Label: "lpg: Session.EndVersionedTx, held after its WAL fsync (durable, not published)",
		Hook: func(context.Context) error {
			if !s.tx.Valid() {
				return errors.New("lpg session has no open transaction")
			}
			h := &heldCommit{reached: make(chan struct{}), release: make(chan struct{}), done: make(chan error, 1)}
			if !w.hold.CompareAndSwap(nil, h) {
				return errors.New("a commit is already held")
			}
			w.heldTx = h
			tx := s.tx
			s.tx = lpg.WriteTx{}
			go func() {
				s.sess.EndVersionedTx(tx)
				h.done <- tx.Err()
			}()
			select {
			case <-h.reached:
				return nil
			case err := <-h.done:
				return fmt.Errorf("the commit returned before reaching the hold: %w", err)
			case <-time.After(dnvBound):
				return errors.New("the commit did not reach the hold")
			}
		}}
}

// releaseCommit publishes the held commit and waits for its result.
func (w *world) releaseCommit(name string) isolationtest.Step {
	return isolationtest.Step{Name: name, Label: "<release the held commit; it publishes>",
		Hook: func(context.Context) error { return w.releaseHeldCommit() }}
}

// releaseHeldCommit releases the held commit, if any, and returns its result.
func (w *world) releaseHeldCommit() error {
	h := w.heldTx
	if h == nil {
		return nil
	}
	w.heldTx = nil
	w.hold.CompareAndSwap(h, nil)
	close(h.release)
	select {
	case err := <-h.done:
		return err
	case <-time.After(dnvBound):
		return errors.New("the released commit did not return")
	}
}

// dnvSpec builds one durable-not-visible row; lpgReads selects the lpg driver
// for the reader, else Cypher.
func dnvSpec(name, doc string, lpgReads bool) func(*world) *isolationtest.Spec {
	return func(w *world) *isolationtest.Spec {
		s0 := w.lpgSession()
		w.closers = append(w.closers, func() { _ = w.releaseHeldCommit() })
		var reader []isolationtest.Step
		if lpgReads {
			s1, fresh := w.lpgSession(), w.lpgSession()
			reader = steps(s1.beginRead("s1b"), s1.read("s1r_pre", "x.v"), fresh.read("s1f_pre", "x.v"),
				s1.read("s1r_pinned", "x.v"), s1.endRead("s1c"), fresh.read("s1f_post", "x.v"))
		} else {
			reader = steps(beginRead("s1b"), q("s1r_pre", dnvRead), w.sessionless("s1f_pre", dnvRead),
				q("s1r_pinned", dnvRead), commit("s1c"), w.sessionless("s1f_post", dnvRead))
		}
		return &isolationtest.Spec{
			Name:  name,
			Doc:   doc,
			Setup: steps(w.lpgFixture(lpgNode{key: "x", labels: []string{"Item"}, props: map[string]int64{"v": 0}})),
			Sessions: []*isolationtest.Session{
				{Name: "s0", Setup: steps(s0.begin("s0b")), Steps: steps(
					s0.set("s0w", "x", "v", 1), w.holdCommit("s0h", s0), w.releaseCommit("s0p"))},
				{Name: "s1", Steps: reader},
			},
			Permutations: perms(
				"s0w s0h s1b s1r_pre s1f_pre s0p s1r_pinned s1c s1f_post",
				"s1b s0w s0h s1r_pre s1f_pre s0p s1r_pinned s1c s1f_post",
			),
			Final: steps(q("final", dnvRead)),
		}
	}
}

// durableNotVisible asserts D591 on every read: *_pre and *_pinned read the
// pre-commit value 0, *_post reads the published value 1.
func durableNotVisible() isolationtest.Observer {
	return func(o isolationtest.Observation) error {
		var want string
		switch {
		case hasSuffix(o.Step, "_pre"), hasSuffix(o.Step, "_pinned"):
			want = "0"
		case hasSuffix(o.Step, "_post"):
			want = "1"
		default:
			return nil
		}
		if o.Err != nil {
			return fmt.Errorf("%s failed: %w", o.Step, o.Err)
		}
		if len(o.Rows) != 1 || len(o.Rows[0]) != 1 || o.Rows[0][0] != want {
			return fmt.Errorf("%s read %v, want %s", o.Step, o.Rows, want)
		}
		return nil
	}
}

func hasSuffix(s, suf string) bool { return len(s) >= len(suf) && s[len(s)-len(suf):] == suf }
