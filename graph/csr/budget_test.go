package csr

import (
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// budgetAccount returns a memory account bounded by limit bytes (0: unbounded).
func budgetAccount(t testing.TB, limit int64) *memtrack.Account {
	t.Helper()
	b, err := memtrack.NewBudget(limit, 0)
	if err != nil {
		t.Fatalf("NewBudget(%d): %v", limit, err)
	}
	a, err := b.Account("csr-test")
	if err != nil {
		t.Fatalf("Account: %v", err)
	}
	return a
}

// budgetFixture is one source CSR of the budgeted-builder tests.
type budgetFixture struct {
	name string
	c    *CSR[int64]
}

// budgetFixtures returns weighted CSRs with handles: an empty graph, a small
// multigraph with self-loops, and a random graph with one hub whose runs
// exceed both ordering cutoffs (so ordering scratch is charged), plus a
// weightless one.
func budgetFixtures(t testing.TB) ([]budgetFixture, *CSR[struct{}]) {
	t.Helper()
	empty := BuildFromAdjList(adjlist.New[int, int64](adjlist.Config{}))

	small := adjlist.New[int, int64](adjlist.Config{})
	h := uint64(1)
	for _, e := range [][3]int{{0, 1, 5}, {0, 1, 6}, {1, 1, 7}, {1, 2, 8}, {2, 0, 9}, {3, 3, 1}} {
		if err := small.AddEdgeH(e[0], e[1], int64(e[2]), h); err != nil {
			t.Fatal(err)
		}
		h++
	}

	rng := rand.New(rand.NewPCG(3503, 1)) //nolint:gosec // deterministic test RNG
	big := adjlist.New[int, int64](adjlist.Config{})
	for i := range 400 { // hub 0 → 400 arcs; every node i → 0 too
		if err := big.AddEdgeH(0, 1+rng.IntN(300), int64(i), h); err != nil {
			t.Fatal(err)
		}
		h++
		if err := big.AddEdgeH(1+rng.IntN(300), 0, -int64(i), h); err != nil {
			t.Fatal(err)
		}
		h++
	}

	unweighted := adjlist.New[int, struct{}](adjlist.Config{})
	for i := range 50 {
		if err := unweighted.AddEdge(i%7, (i*3)%11, struct{}{}); err != nil {
			t.Fatal(err)
		}
	}
	return []budgetFixture{
		{name: "empty", c: empty},
		{name: "small", c: BuildFromAdjList(small)},
		{name: "hub", c: BuildFromAdjList(big)},
	}, BuildFromAdjList(unweighted)
}

// equalArrays reports whether a and b hold the same four columns.
func equalArrays[W comparable](a, b *CSR[W]) bool {
	return slices.Equal(a.vertices, b.vertices) && slices.Equal(a.edges, b.edges) &&
		slices.Equal(a.weights, b.weights) && slices.Equal(a.handles, b.handles) &&
		(a.weights == nil) == (b.weights == nil) && (a.handles == nil) == (b.handles == nil) &&
		a.order == b.order && a.size == b.size && a.symmetric == b.symmetric
}

// retained returns the bytes of c's arrays as the budgeted builders charge
// them: offsets, edges, weights (when present), handles (when present).
func retained[W any](c *CSR[W]) int64 {
	n := int64(len(c.vertices))*8 + int64(len(c.edges))*8 + int64(len(c.handles))*8
	if c.weights != nil {
		n += int64(len(c.weights)) * int64(sizeOf[W]())
	}
	return n
}

// peakNeed returns the smallest budget at which build succeeds.
func peakNeed[W any](t testing.TB, build func(*memtrack.Account) (*CSR[W], error)) int64 {
	t.Helper()
	lo, hi := int64(1), int64(1<<26)
	for lo < hi {
		mid := (lo + hi) / 2
		c, err := build(budgetAccount(t, mid))
		if err == nil {
			c.Release()
			hi = mid
			continue
		}
		if !errors.Is(err, memtrack.ErrPoolExhausted) {
			t.Fatalf("limit %d: unexpected error %v", mid, err)
		}
		lo = mid + 1
	}
	return lo
}

// checkBudgeted proves one budgeted builder against its unbudgeted twin: equal
// arrays at the peak need, exactly the retained arrays charged, Release back
// to zero (idempotent); one byte below the need a typed refusal, no CSR and
// nothing charged.
func checkBudgeted[W comparable](t *testing.T, want *CSR[W], build func(*memtrack.Account) (*CSR[W], error)) {
	t.Helper()
	need := peakNeed(t, build)
	if need-1 > 0 {
		acct := budgetAccount(t, need-1)
		c, err := build(acct)
		if !errors.Is(err, memtrack.ErrPoolExhausted) || c != nil {
			t.Fatalf("limit need-1 = %d: CSR %v, err %v; want ErrPoolExhausted and no CSR", need-1, c != nil, err)
		}
		if acct.Used() != 0 {
			t.Fatalf("limit need-1: Used = %d after refusal", acct.Used())
		}
	}
	acct := budgetAccount(t, need)
	got, err := build(acct)
	if err != nil {
		t.Fatalf("limit need = %d: %v", need, err)
	}
	if !equalArrays(got, want) {
		t.Fatalf("budgeted result differs from the unbudgeted builder")
	}
	if acct.Used() != retained(got) {
		t.Fatalf("Used = %d, want retained arrays %d", acct.Used(), retained(got))
	}
	if need < retained(got) {
		t.Fatalf("peak need %d below the retained arrays %d", need, retained(got))
	}
	got.Release()
	got.Release()
	if acct.Used() != 0 {
		t.Fatalf("Used after Release = %d", acct.Used())
	}
}

// TestBuildReverseBudget proves BuildReverseBudget equals BuildReverse and
// charges exactly its arrays, refusing one byte below its need with nothing
// left charged.
func TestBuildReverseBudget(t *testing.T) {
	fx, unw := budgetFixtures(t)
	for _, f := range fx {
		t.Run(f.name, func(t *testing.T) {
			checkBudgeted(t, f.c.BuildReverse(), f.c.BuildReverseBudget)
		})
	}
	t.Run("weightless", func(t *testing.T) {
		checkBudgeted(t, unw.BuildReverse(), unw.BuildReverseBudget)
	})
}

// TestBuildSymmetricBudget proves BuildSymmetricBudget equals BuildSymmetric,
// charges its arrays and its ordering scratch (the peak need of the hub
// fixture exceeds its retained arrays) and releases the scratch.
func TestBuildSymmetricBudget(t *testing.T) {
	fx, unw := budgetFixtures(t)
	for _, f := range fx {
		t.Run(f.name, func(t *testing.T) {
			want := f.c.BuildSymmetric()
			checkBudgeted(t, want, f.c.BuildSymmetricBudget)
			if f.name == "hub" {
				if need := peakNeed(t, f.c.BuildSymmetricBudget); need <= retained(want) {
					t.Fatalf("peak need %d does not exceed retained %d: ordering scratch not charged", need, retained(want))
				}
			}
		})
	}
	t.Run("weightless", func(t *testing.T) {
		checkBudgeted(t, unw.BuildSymmetric(), unw.BuildSymmetricBudget)
	})
}

// TestBuildReverseBudgetOfSymmetric proves the reverse of a CSR symmetric by
// construction shares its arrays, charges nothing, and releasing it does not
// release the forward's reservation.
func TestBuildReverseBudgetOfSymmetric(t *testing.T) {
	fx, _ := budgetFixtures(t)
	acct := budgetAccount(t, 0)
	sym, err := fx[2].c.BuildSymmetricBudget(acct)
	if err != nil {
		t.Fatal(err)
	}
	held := acct.Used()
	rv, err := sym.BuildReverseBudget(acct)
	if err != nil {
		t.Fatal(err)
	}
	if acct.Used() != held {
		t.Fatalf("reverse of a symmetric CSR charged %d bytes", acct.Used()-held)
	}
	if !equalArrays(rv, sym) || &rv.edges[0] != &sym.edges[0] {
		t.Fatal("reverse of a symmetric CSR does not share its arrays")
	}
	rv.Release()
	if acct.Used() != held {
		t.Fatalf("releasing the reverse released %d bytes of the forward", held-acct.Used())
	}
	sym.Release()
	if acct.Used() != 0 {
		t.Fatalf("Used = %d", acct.Used())
	}
}

// TestBudgetNilAccount proves a nil account is a configuration error.
func TestBudgetNilAccount(t *testing.T) {
	fx, _ := budgetFixtures(t)
	if _, err := fx[1].c.BuildReverseBudget(nil); !errors.Is(err, ErrProjectionConfig) {
		t.Fatalf("BuildReverseBudget(nil): %v", err)
	}
	if _, err := fx[1].c.BuildSymmetricBudget(nil); !errors.Is(err, ErrProjectionConfig) {
		t.Fatalf("BuildSymmetricBudget(nil): %v", err)
	}
	if _, err := NewReservation(nil); !errors.Is(err, ErrProjectionConfig) {
		t.Fatalf("NewReservation(nil): %v", err)
	}
}

// TestReservation proves the reservation contract: overflowing sizes refuse
// with ErrPoolExhausted and charge nothing; a nil reservation never fails;
// ReleaseAll returns the charge exactly once under concurrent calls.
func TestReservation(t *testing.T) {
	acct := budgetAccount(t, 1<<20)
	r, err := NewReservation(acct)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		n    uint64
		elem uintptr
	}{
		{"product-overflow", math.MaxUint64 / 2, 8},
		{"above-int64", math.MaxInt64/8 + 1, 8},
		{"above-budget", 1 << 20, 2},
	} {
		if err := r.ReserveArray(tc.n, tc.elem); !errors.Is(err, memtrack.ErrPoolExhausted) {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}
	if err := r.ReserveColumns(math.MaxInt64/16, true, true, 8); !errors.Is(err, memtrack.ErrPoolExhausted) {
		t.Fatalf("ReserveColumns overflow: %v", err)
	}
	if acct.Used() != 0 {
		t.Fatalf("refusals charged %d", acct.Used())
	}
	if err := r.ReserveArray(100, 8); err != nil {
		t.Fatal(err)
	}
	if err := r.Reserve(200); err != nil {
		t.Fatal(err)
	}
	r.Release(200)
	if acct.Used() != 800 {
		t.Fatalf("Used = %d, want 800", acct.Used())
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(r.ReleaseAll)
	}
	wg.Wait()
	if acct.Used() != 0 {
		t.Fatalf("Used after concurrent ReleaseAll = %d", acct.Used())
	}

	var nilR *Reservation
	if nilR.Reserve(1) != nil || nilR.ReserveArray(math.MaxUint64, 8) != nil || nilR.ReserveColumns(1, true, true, 8) != nil {
		t.Fatal("nil reservation failed")
	}
	nilR.Release(1)
	nilR.ReleaseAll()
}

// TestFromRunsBudgetRefusal proves that when the ordering scratch is refused,
// FromRunsBudget returns ErrPoolExhausted, reorders no run, and leaves the
// caller's charges in the reservation for ReleaseAll; when admitted, the runs
// are ordered by (destination, handle) and the scratch is released.
func TestFromRunsBudgetRefusal(t *testing.T) {
	const n = 300 // one run above both ordering cutoffs
	mk := func() ([]uint64, []graph.NodeID, []int64, []uint64) {
		vertices := []uint64{0, n, n}
		edges := make([]graph.NodeID, n)
		weights := make([]int64, n)
		handles := make([]uint64, n)
		for i := range n {
			edges[i] = graph.NodeID(n - i)
			weights[i] = int64(i)
			handles[i] = uint64(i + 1)
		}
		return vertices, edges, weights, handles
	}
	cols := int64(3*8 + n*24)

	acct := budgetAccount(t, cols+1)
	r, _ := NewReservation(acct)
	if err := r.Reserve(cols); err != nil {
		t.Fatal(err)
	}
	v, e, w, h := mk()
	orig := slices.Clone(e)
	c, err := FromRunsBudget(v, e, w, h, 1, r)
	if !errors.Is(err, memtrack.ErrPoolExhausted) || c != nil {
		t.Fatalf("CSR %v, err %v; want refusal", c != nil, err)
	}
	if !slices.Equal(e, orig) {
		t.Fatal("a refused ordering reordered a run")
	}
	if acct.Used() != cols {
		t.Fatalf("Used = %d, want the caller's %d", acct.Used(), cols)
	}
	r.ReleaseAll()
	if acct.Used() != 0 {
		t.Fatalf("Used after ReleaseAll = %d", acct.Used())
	}

	acct = budgetAccount(t, 0)
	r, _ = NewReservation(acct)
	if err := r.Reserve(cols); err != nil {
		t.Fatal(err)
	}
	v, e, w, h = mk()
	c, err = FromRunsBudget(v, e, w, h, 1, r)
	if err != nil {
		t.Fatal(err)
	}
	if !c.RunsOrdered() || acct.Used() != cols {
		t.Fatalf("ordered %v, Used %d (want %d: scratch released)", c.RunsOrdered(), acct.Used(), cols)
	}
	for i := range n {
		if c.weights[i] != int64(c.handles[i]-1) {
			t.Fatalf("slot %d: weight %d not permuted with handle %d", i, c.weights[i], c.handles[i])
		}
	}
	c.Release()
	if acct.Used() != 0 {
		t.Fatalf("Used = %d", acct.Used())
	}
}
