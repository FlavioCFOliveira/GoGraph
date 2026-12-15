package storeproj

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestMain verifies that the paged stores the tests open stop every
// background goroutine on Close.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// openSource opens an in-memory paged store holding a small directed
// multigraph with a self-loop, pins a snapshot and returns its source; both
// are released with t.
func openSource(t *testing.T) storecsr.Source[int64] {
	t.Helper()
	ctx := context.Background()
	g, err := paged.OpenInMemory(ctx, paged.Config[int, int64]{Codec: txn.NewIntCodec(), WeightCodec: txn.NewInt64WeightCodec()},
		&paged.Options{PageCacheBytes: 4 << 20})
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	err = g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		ids := make([]uint64, 8)
		for k := range ids {
			id, _, err := tx.CreateKeyedNode(ctx, k, nil, nil)
			if err != nil {
				return err
			}
			ids[k] = id
		}
		for i, e := range [][2]int{{0, 1}, {1, 2}, {2, 0}, {2, 3}, {3, 4}, {4, 4}, {5, 6}, {6, 5}, {0, 1}, {7, 0}} {
			if _, err := tx.CreateRel(ctx, ids[e[0]], ids[e[1]], "R", int64(i+1), nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	s := g.BeginRead()
	t.Cleanup(func() { g.EndRead(s) })
	v := g.PagedView(s).(*paged.ReadView[int, int64])
	dec := txn.NewInt64WeightCodec()
	return storecsr.Source[int64]{
		Kernel:   g.Kernel(),
		Snapshot: v.PagedSnapshot(),
		Decode:   func(b []byte) (int64, error) { w, _, err := dec.Decode(b); return w, err },
	}
}

// account returns a memory account bounded by limit bytes (0: unbounded).
func account(t *testing.T, limit int64) *memtrack.Account {
	t.Helper()
	b, err := memtrack.NewBudget(limit, 0)
	if err != nil {
		t.Fatal(err)
	}
	a, err := b.Account("storeproj-test")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// sameArrays reports whether a and b hold equal columns.
func sameArrays(a, b *csr.CSR[int64]) bool {
	return slices.Equal(a.VerticesSlice(), b.VerticesSlice()) && slices.Equal(a.EdgesSlice(), b.EdgesSlice()) &&
		slices.Equal(a.WeightsSlice(), b.WeightsSlice()) && slices.Equal(a.HandlesSlice(), b.HandlesSlice())
}

// wantProjection returns the unbudgeted reference CSR of proj.
func wantProjection(t *testing.T, src storecsr.Source[int64], proj Projection) *csr.CSR[int64] {
	t.Helper()
	out, err := storecsr.Build(context.Background(), src, storecsr.Filter{}, account(t, 0))
	if err != nil {
		t.Fatal(err)
	}
	switch proj {
	case Incoming:
		return out.BuildReverse()
	case Undirected:
		return out.BuildSymmetric()
	}
	return out
}

const stateBytes = 4096 // the working set every test run declares

// TestRunProjections proves Run hands the algorithm the requested projection
// (outgoing, reverse or symmetric of the store projection), holds the
// projection and the declared working state while run executes, and returns
// the account to zero.
func TestRunProjections(t *testing.T) {
	src := openSource(t)
	for _, proj := range []Projection{Outgoing, Incoming, Undirected} {
		t.Run(proj.String(), func(t *testing.T) {
			want := wantProjection(t, src, proj)
			acct := account(t, 0)
			called := false
			err := Run(context.Background(), src, storecsr.Filter{}, proj, acct,
				func(c *csr.CSR[int64], ws *WorkingSet) { ws.Array(stateBytes, 1) },
				func(c *csr.CSR[int64]) error {
					called = true
					if !sameArrays(c, want) {
						t.Errorf("projection differs from the reference")
					}
					if held := acct.Used(); held < stateBytes+int64(len(c.EdgesSlice()))*24 {
						t.Errorf("Used during run = %d, below projection + working state", held)
					}
					return nil
				})
			if err != nil || !called {
				t.Fatalf("Run: err %v, called %v", err, called)
			}
			if acct.Used() != 0 {
				t.Fatalf("Used after Run = %d", acct.Used())
			}
		})
	}
}

// TestRunBudgetRefusal proves that one byte below the peak need of each
// projection (projection, derived projection, working state) Run returns an
// error wrapping memtrack.ErrPoolExhausted, does not call run, and leaves
// nothing charged; at the need it succeeds.
func TestRunBudgetRefusal(t *testing.T) {
	src := openSource(t)
	for _, proj := range []Projection{Outgoing, Incoming, Undirected} {
		t.Run(proj.String(), func(t *testing.T) {
			try := func(limit int64) (bool, *memtrack.Account, error) {
				acct := account(t, limit)
				called := false
				err := Run(context.Background(), src, storecsr.Filter{}, proj, acct,
					func(c *csr.CSR[int64], ws *WorkingSet) { ws.Array(stateBytes, 1) },
					func(c *csr.CSR[int64]) error { called = true; return nil })
				return called, acct, err
			}
			lo, hi := int64(1), int64(1<<22)
			for lo < hi {
				mid := (lo + hi) / 2
				if _, _, err := try(mid); err == nil {
					hi = mid
				} else {
					lo = mid + 1
				}
			}
			need := lo
			if need <= stateBytes {
				t.Fatalf("need %d does not include the working state", need)
			}
			for _, lim := range []int64{1, stateBytes, need - stateBytes, need - 1} {
				called, acct, err := try(lim)
				if !errors.Is(err, memtrack.ErrPoolExhausted) || called || acct.Used() != 0 {
					t.Fatalf("limit %d: err %v, run called %v, Used %d", lim, err, called, acct.Used())
				}
			}
			if called, acct, err := try(need); err != nil || !called || acct.Used() != 0 {
				t.Fatalf("limit need %d: err %v, called %v, Used %d", need, err, called, acct.Used())
			}
		})
	}
}

// TestRunReleasesOnFailure proves the reservations are returned when run
// fails or panics, that run's error is returned unchanged and the panic
// propagates, and that the projection's errors (revoked snapshot, nil kernel)
// and Run's own (nil budget, undeclared projection, working-set overflow)
// leave nothing charged.
func TestRunReleasesOnFailure(t *testing.T) {
	src := openSource(t)
	ctx := context.Background()
	errRun := errors.New("run failed")
	state := func(c *csr.CSR[int64], ws *WorkingSet) { ws.Array(stateBytes, 1) }

	for _, proj := range []Projection{Outgoing, Incoming, Undirected} {
		acct := account(t, 0)
		if err := Run(ctx, src, storecsr.Filter{}, proj, acct, state, func(*csr.CSR[int64]) error { return errRun }); err != errRun { //nolint:errorlint // Run's contract: run's error is returned unchanged, so identity is the claim
			t.Fatalf("%s: err %v, want run's error unchanged", proj, err)
		}
		if acct.Used() != 0 {
			t.Fatalf("%s: Used %d after run error", proj, acct.Used())
		}
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("%s: panic swallowed", proj)
				}
			}()
			_ = Run(ctx, src, storecsr.Filter{}, proj, acct, state, func(*csr.CSR[int64]) error { panic("boom") })
		}()
		if acct.Used() != 0 {
			t.Fatalf("%s: Used %d after run panic", proj, acct.Used())
		}
	}

	never := func(*csr.CSR[int64]) error { t.Fatal("run called"); return nil }
	acct := account(t, 0)
	revoked := src
	revoked.Revoked = func() bool { return true }
	if err := Run(ctx, revoked, storecsr.Filter{}, Undirected, acct, state, never); !errors.Is(err, mvcc.ErrSnapshotTooOld) {
		t.Fatalf("revoked: %v", err)
	}
	noKernel := src
	noKernel.Kernel = nil
	if err := Run(ctx, noKernel, storecsr.Filter{}, Outgoing, acct, state, never); !errors.Is(err, csr.ErrProjectionConfig) {
		t.Fatalf("nil kernel: %v", err)
	}
	if err := Run(ctx, src, storecsr.Filter{}, Outgoing, nil, state, never); !errors.Is(err, ErrNoBudget) {
		t.Fatalf("nil budget: %v", err)
	}
	if err := Run(ctx, src, storecsr.Filter{}, Undirected+1, acct, state, never); !errors.Is(err, ErrProjection) {
		t.Fatalf("undeclared projection: %v", err)
	}
	huge := func(c *csr.CSR[int64], ws *WorkingSet) { ws.Matrix(math.MaxUint32, math.MaxUint32, 8) }
	if err := Run(ctx, src, storecsr.Filter{}, Incoming, acct, huge, never); !errors.Is(err, memtrack.ErrPoolExhausted) {
		t.Fatalf("working-set overflow: %v", err)
	}
	if acct.Used() != 0 {
		t.Fatalf("Used = %d", acct.Used())
	}
}

// TestWorkingSet proves the sums and the overflow rule of WorkingSet.
func TestWorkingSet(t *testing.T) {
	for _, tc := range []struct {
		name string
		fill func(*WorkingSet)
		want int64 // -1: overflow
	}{
		{"empty", func(*WorkingSet) {}, 0},
		{"array", func(s *WorkingSet) { s.Array(10, 8) }, 80},
		{"matrix", func(s *WorkingSet) { s.Matrix(3, 10, 8) }, 240},
		{"grown", func(s *WorkingSet) { s.Grown(10, 8) }, 160},
		{"map", func(s *WorkingSet) { s.Map(10, 16) }, 340},
		{"zero-dims", func(s *WorkingSet) { s.Matrix(0, 10, 8); s.Array(0, 8); s.Array(5, 0) }, 0},
		{"sum", func(s *WorkingSet) { s.Array(10, 8); s.Grown(1, 4) }, 88},
		{"product-overflow", func(s *WorkingSet) { s.Matrix(math.MaxUint32, math.MaxUint32, 8) }, -1},
		{"elem-overflow", func(s *WorkingSet) { s.Array(2, math.MaxUint64) }, -1},
		{"map-entry-max", func(s *WorkingSet) { s.Map(1, math.MaxUint64) }, -1},
		{"sum-overflow", func(s *WorkingSet) { s.Array(math.MaxInt64/2, 1); s.Array(math.MaxInt64/2, 1); s.Array(2, 1) }, -1},
		{"sticky", func(s *WorkingSet) { s.Array(2, math.MaxUint64); s.Array(1, 1) }, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s WorkingSet
			tc.fill(&s)
			n, err := s.Bytes()
			if tc.want < 0 {
				if !errors.Is(err, memtrack.ErrPoolExhausted) {
					t.Fatalf("Bytes = %d, %v; want ErrPoolExhausted", n, err)
				}
				return
			}
			if err != nil || n != tc.want {
				t.Fatalf("Bytes = %d, %v; want %d", n, err, tc.want)
			}
		})
	}
}
