package projection_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

// TestStoreCSRDuel: the storecsr projection of a random model-checked store
// (writes, deletes and rollbacks, so the node id space has holes) holds, per
// store node id, exactly the model's outgoing arcs — target, relationship id
// and decoded weight, ordered by (target, relationship id) — with empty runs
// for ids the snapshot does not see, MaxNodeID one above the largest live id,
// Order the projected node count, and Size the arc count; unfiltered and under
// random label and type filters.
func TestStoreCSRDuel(t *testing.T) {
	testfw.Begin(t)
	testfw.Iterate(t, func(t *testing.T, env *testfw.Env) {
		ctx := ctxFor(t)
		r := env.Rand()
		s, _, version := openDuelStore(t, env)
		g := s.Graph()
		v, _ := s.Model().At(version)
		p := pin(t, g)
		acct := trackingAccount(t, "battery-projection-duel")
		for i := range 5 {
			fs := filterSpec{}
			if i > 0 {
				fs = randomFilter(r, v)
			}
			c, err := storecsr.Build(ctx, source(p), resolve(ctx, t, g, fs), acct)
			if err != nil {
				t.Fatalf("filter %s: Build: %v", fs, err)
			}
			want, order, maxID := modelArcs(v, fs)
			requireProjection(t, "filter "+fs.String(), c, want, order, maxID)
			c.Release()
		}
		if acct.Used() != 0 {
			t.Fatalf("%d bytes stay charged after every projection was released", acct.Used())
		}
		p.done()
		closeStore(ctx, t, s)
	})
}

// TestStoreCSRBudget: a projection whose account can supply only k bytes,
// for k = 0, 1, the projection's retained cost minus one and random values
// below it, is refused with an error wrapping memtrack.ErrPoolExhausted, and
// the account and the shared pool hold exactly what they held before; a
// budget well above the cost admits it. A nil account is refused with
// csr.ErrProjectionConfig.
func TestStoreCSRBudget(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	r := env.Rand()
	s, _, _ := openDuelStore(t, env)
	g := s.Graph()
	p := pin(t, g)
	src := source(p)
	if _, err := storecsr.Build(ctx, src, storecsr.Filter{}, nil); !errors.Is(err, csr.ErrProjectionConfig) {
		t.Fatalf("Build with a nil account: %v, want csr.ErrProjectionConfig", err)
	}
	probe := trackingAccount(t, "battery-projection-probe")
	c, err := storecsr.Build(ctx, src, storecsr.Filter{}, probe)
	if err != nil {
		t.Fatal(err)
	}
	cost := probe.Used()
	c.Release()
	if cost <= 0 || probe.Used() != 0 {
		t.Fatalf("projection cost %d, %d left after Release", cost, probe.Used())
	}
	ks := make([]int64, 0, 8)
	ks = append(ks, 0, 1, cost-1)
	for range 5 {
		ks = append(ks, r.Int64N(cost))
	}
	total := 4*cost + 1<<20
	for _, k := range ks {
		b, hog, acct := budgetWithFree(t, total, k)
		_, err := storecsr.Build(ctx, src, storecsr.Filter{}, acct)
		if !errors.Is(err, memtrack.ErrPoolExhausted) {
			t.Fatalf("budget of %d bytes below the cost %d: error %v, want memtrack.ErrPoolExhausted", k, cost, err)
		}
		if acct.Used() != 0 || b.Pool().Used() != hog.Used() {
			t.Fatalf("budget of %d bytes: the refused build left %d bytes on its account (pool %d, hog %d)", k, acct.Used(), b.Pool().Used(), hog.Used())
		}
	}
	_, _, acct := budgetWithFree(t, total, total/2)
	c, err = storecsr.Build(ctx, src, storecsr.Filter{}, acct)
	if err != nil {
		t.Fatalf("budget of %d bytes above the cost %d: %v", total/2, cost, err)
	}
	c.Release()
	if acct.Used() != 0 {
		t.Fatalf("%d bytes stay charged after Release", acct.Used())
	}
	env.AddNote(fmt.Sprintf("projection.cost=%d", cost))
	p.done()
	closeStore(ctx, t, s)
}

// budgetWithFree returns a budget of total bytes whose hog account holds all
// but free bytes, the hog, and an empty account of the same budget.
func budgetWithFree(t testing.TB, total, free int64) (*memtrack.Budget, *memtrack.Account, *memtrack.Account) {
	t.Helper()
	b, err := memtrack.NewBudget(total, 0)
	if err != nil {
		t.Fatal(err)
	}
	hog, err := b.Account("battery-projection-hog")
	if err != nil {
		t.Fatal(err)
	}
	if err := hog.Reserve(total - free); err != nil {
		t.Fatal(err)
	}
	acct, err := b.Account("battery-projection-build")
	if err != nil {
		t.Fatal(err)
	}
	return b, hog, acct
}

// revokeDeadline bounds the writes TestStoreCSRRevoked makes to get its
// snapshot revoked.
const revokeDeadline = 30 * time.Second

// TestStoreCSRRevoked: a revocable snapshot held while 16 KiB of undo
// retention is exceeded is revoked (CheckSnapshot returns
// mvcc.ErrSnapshotTooOld); a projection whose Revoked reports that revocation
// fails with an error wrapping mvcc.ErrSnapshotTooOld and leaves nothing
// charged, while a projection at a live snapshot succeeds.
func TestStoreCSRRevoked(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	r := env.Rand()
	s := storetest.Open[string, int64](t, env, storetest.WithTune(func(o *paged.Options) { o.UndoRetentionBytes = 16 << 10 }))
	g := s.Graph()
	var ids []uint64
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		for range 64 {
			id, err := tx.CreateNode(ctx, []string{"R"}, nil)
			if err != nil {
				return err
			}
			if len(ids) > 0 {
				if _, err := tx.CreateRel(ctx, ids[len(ids)-1], id, "NEXT", 1, nil); err != nil {
					return err
				}
			}
			ids = append(ids, id)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	old := pin(t, g)
	g.MarkRevocable(old.snap)
	revoked := func() bool { return errors.Is(g.CheckSnapshot(old.snap), mvcc.ErrSnapshotTooOld) }
	deadline := time.Now().Add(revokeDeadline)
	writes := 0
	for !revoked() {
		if time.Now().After(deadline) {
			t.Fatalf("the revocable snapshot was not revoked after %d writes of 2 KiB under a 16 KiB undo retention", writes)
		}
		blob := value.StringValue(randgen.String(r, randgen.ASCII, 2048))
		if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
			return tx.SetNodeProperty(ctx, testfw.Pick(r, ids), "blob", blob)
		}); err != nil {
			t.Fatal(err)
		}
		writes++
		g.Components().Purger.Notify()
	}
	acct := trackingAccount(t, "battery-projection-revoked")
	src := source(old)
	src.Revoked = revoked
	if _, err := storecsr.Build(ctx, src, storecsr.Filter{}, acct); !errors.Is(err, mvcc.ErrSnapshotTooOld) {
		t.Fatalf("Build at a revoked snapshot: %v, want mvcc.ErrSnapshotTooOld", err)
	}
	if acct.Used() != 0 {
		t.Fatalf("the refused build left %d bytes charged", acct.Used())
	}
	old.done()
	live := pin(t, g)
	lsrc := source(live)
	lsrc.Revoked = func() bool { return errors.Is(g.CheckSnapshot(live.snap), mvcc.ErrSnapshotTooOld) }
	c, err := storecsr.Build(ctx, lsrc, storecsr.Filter{}, acct)
	if err != nil {
		t.Fatalf("Build at a live snapshot: %v", err)
	}
	if c.Size() != uint64(len(ids)-1) {
		t.Fatalf("live projection has %d arcs, want %d", c.Size(), len(ids)-1)
	}
	c.Release()
	live.done()
	env.AddNote(fmt.Sprintf("projection.revokeWrites=%d", writes))
	closeStore(ctx, t, s)
}
