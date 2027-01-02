package txn_test

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

// hookCall is one AfterDurable call and what the hook observed inside it.
type hookCall struct {
	txid, commitTS uint64
	// status is the commit-status state of txid inside the hook.
	status mvcc.TxStatus
	// readTS is the start of a snapshot taken inside the hook; seen reports
	// whether that snapshot saw the committing write.
	readTS uint64
	seen   bool
}

// hookProbe is the AfterDurable hook of the test store. Inside the hook it
// records the call, the commit-status state, and whether a fresh snapshot sees
// the committing transaction's write of probeKey; hold, when set, blocks the
// hook until the channel is closed.
type hookProbe struct {
	g        atomic.Pointer[graphT]
	probe    atomic.Uint64 // node id whose "w" property the committing transaction writes
	probeVal atomic.Int64  // the value it writes
	hold     atomic.Pointer[chan struct{}]
	entered  chan struct{}
	mu       sync.Mutex
	calls    []hookCall
}

func (h *hookProbe) afterDurable(txid, commitTS uint64) {
	g := h.g.Load()
	if g == nil {
		return // the epilogue's reopen: not observed
	}
	c := hookCall{txid: txid, commitTS: commitTS}
	c.status, _ = g.Components().Status.Resolve(txid)
	s := g.BeginRead()
	c.readTS = s.StartTS()
	if v, ok := g.PagedView(s).(*viewT); ok && v != nil {
		pv, found, err := v.NodePropertyOf(context.Background(), graph.NodeID(h.probe.Load()), "w")
		n, _ := pv.Int64()
		c.seen = err == nil && found && n == h.probeVal.Load()
	}
	g.EndRead(s)
	h.mu.Lock()
	h.calls = append(h.calls, c)
	h.mu.Unlock()
	if ch := h.hold.Load(); ch != nil {
		h.entered <- struct{}{}
		<-*ch
	}
}

// count returns the number of recorded calls.
func (h *hookProbe) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.calls)
}

// take returns and clears the recorded calls.
func (h *hookProbe) take() []hookCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.calls
	h.calls = nil
	return c
}

// TestCommitHooks checks internal/commithold.Hooks.AfterDurable against its
// documentation: it runs once per commit that wrote — never for a read-only
// commit or a rollback — with the transaction's txid and the commit timestamp
// the commit returns; inside it the transaction is still ACTIVE in the
// commit-status table and no snapshot sees its write (durable, not yet
// published); after the commit returns a new snapshot sees it. A hook that
// blocks holds the commit, and by in-order publication the visibility and the
// acknowledgement of every later commit, until it returns.
func TestCommitHooks(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	r := env.Rand()
	h := &hookProbe{entered: make(chan struct{}, 1)}
	hooks := &commithold.Hooks{AfterDurable: h.afterDurable}
	s := storetest.Open[string, int64](t, env, storetest.WithTune(func(o *paged.Options) { o.CommitHooks = hooks }))
	g := s.Graph()
	var ids [2]uint64
	if err := g.Update(ctx, func(tx *txT) error {
		for i := range ids {
			id, err := tx.CreateNode(ctx, nil, []paged.Property{{Key: "w", Value: value.Int64Value(0)}})
			if err != nil {
				return err
			}
			ids[i] = id
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.g.Store(g)
	t.Cleanup(func() { h.g.Store(nil) })

	var lastTS uint64
	for i := range testfw.AtLeast(r, 30) {
		val := int64(i + 1)
		h.probe.Store(ids[0])
		h.probeVal.Store(val)
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		kind := r.IntN(4)
		if kind != 0 { // kind 0 is read-only
			if err := tx.SetNodeProperty(ctx, ids[0], "w", value.Int64Value(val)); err != nil {
				t.Fatal(errors.Join(err, tx.Rollback(ctx)))
			}
		}
		var ts uint64
		if kind == 3 {
			err = tx.Rollback(ctx)
		} else {
			ts, err = tx.CommitTS(ctx)
		}
		if err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		txid := tx.TxID()
		calls := h.take()
		switch {
		case kind == 0 || kind == 3:
			if len(calls) != 0 {
				t.Fatalf("step %d (%s): AfterDurable ran %d times, want never", i, []string{"read-only", "", "", "rollback"}[kind], len(calls))
			}
			continue
		case len(calls) != 1:
			t.Fatalf("step %d: AfterDurable ran %d times for one commit, want once", i, len(calls))
		}
		c := calls[0]
		switch {
		case c.txid != txid || c.commitTS != ts:
			t.Fatalf("step %d: AfterDurable(%#x, %d), want the transaction's txid %#x and commit timestamp %d", i, c.txid, c.commitTS, txid, ts)
		case c.status != mvcc.StatusActive:
			t.Fatalf("step %d: inside AfterDurable the transaction resolves as %v, want ACTIVE (not yet published)", i, c.status)
		case c.seen || c.readTS >= ts:
			t.Fatalf("step %d: a snapshot taken inside AfterDurable (start %d) sees the commit at %d (seen=%t)", i, c.readTS, ts, c.seen)
		case ts <= lastTS:
			t.Fatalf("step %d: commit timestamp %d not above the previous %d", i, ts, lastTS)
		}
		lastTS = ts
		if !readW(ctx, t, g, ids[0], val) {
			t.Fatalf("step %d: a snapshot taken after the commit returned does not see it", i)
		}
	}

	// A held commit holds the visibility of a later one.
	h.probe.Store(ids[0])
	h.probeVal.Store(-1)
	release := make(chan struct{})
	h.hold.Store(&release)
	held := make(chan error, 1)
	go func() {
		held <- g.Update(ctx, func(tx *txT) error { return tx.SetNodeProperty(ctx, ids[0], "w", value.Int64Value(-1)) })
	}()
	select {
	case <-h.entered:
	case <-time.After(time.Minute):
		t.Fatal("the held commit never reached AfterDurable")
	}
	h.hold.Store(nil)
	later, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := later.SetNodeProperty(ctx, ids[1], "w", value.Int64Value(-2)); err != nil {
		t.Fatal(errors.Join(err, later.Rollback(ctx)))
	}
	// Its context ends while it waits, which is no failure of a commit. A checkpoint can wait for the held
	// commit too, so a waiter alone does not say that the later commit is durable: its AfterDurable does.
	commitCtx, cancelCommit := context.WithCancel(ctx)
	defer cancelCommit()
	clock := g.Components().Clock
	acked := make(chan error, 1)
	go func() {
		_, err := later.CommitTS(commitCtx)
		acked <- err
	}()
	for (h.count() < 2 || clock.AwaitingVisible() == 0) && len(acked) == 0 {
		runtime.Gosched()
	}
	cancelCommit()
	seen := readW(ctx, t, g, ids[1], -2)
	early := len(acked) != 0
	close(release)
	if err := errors.Join(<-held, <-acked); err != nil {
		t.Fatalf("the held commit and the later one: %v", err)
	}
	if early || seen {
		t.Fatalf("while an earlier commit is held, a later one was acknowledged: %t, was visible: %t", early, seen)
	}
	if !readW(ctx, t, g, ids[0], -1) || !readW(ctx, t, g, ids[1], -2) {
		t.Fatal("after the hold was released, a new snapshot does not see both commits")
	}
	h.take()
	closeStore(ctx, t, s)
}

// readW reports whether a new snapshot of g reads node id's "w" as want.
func readW(ctx context.Context, t *testing.T, g *graphT, id uint64, want int64) bool {
	t.Helper()
	s := g.BeginRead()
	defer g.EndRead(s)
	pv, ok, err := snapView(t, g, s).NodePropertyOf(ctx, graph.NodeID(id), "w")
	if err != nil {
		t.Fatalf("read node %d: %v", id, err)
	}
	n, _ := pv.Int64()
	return ok && n == want
}
