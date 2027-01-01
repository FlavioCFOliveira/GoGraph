package oracle

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/sourceconf"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// Variant is one entry point of an algorithm, bound to its input.
type Variant[R any] struct {
	Name string
	// Run calls the entry point with ctx, or ignores ctx when it takes none.
	Run func(ctx context.Context) (R, error)
	// Compare judges the result against the base; nil means [Identical].
	Compare Compare[R]
}

// Duel runs base once and every variant once with context.Background, one
// subtest per variant, and fails a variant whose result its Compare rejects or
// whose error differs. Two errors are equal when both are nil or one wraps the
// other's root cause; after equal errors the results are not compared.
func Duel[R any](t *testing.T, base Variant[R], variants ...Variant[R]) {
	t.Helper()
	want, wantErr := base.Run(context.Background())
	for _, v := range variants {
		t.Run(v.Name, func(t *testing.T) {
			got, err := v.Run(context.Background())
			if err := judge(want, got, wantErr, err, v.Compare); err != nil {
				t.Errorf("%s against %s: %v", v.Name, base.Name, err)
			}
		})
	}
}

// judge compares two outcomes.
func judge[R any](want, got R, wantErr, gotErr error, compare Compare[R]) error {
	if !sameError(wantErr, gotErr) {
		return fmt.Errorf("error %w, want %w", orNone(gotErr), orNone(wantErr))
	}
	if wantErr == nil && compare == nil {
		return Identical(want, got)
	}
	if wantErr == nil {
		return compare(want, got)
	}
	return nil // both failed alike
}

// sameError reports whether a and b are both nil or have the same root cause.
func sameError(a, b error) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return errors.Is(a, rootCause(b)) || errors.Is(b, rootCause(a))
}

func rootCause(err error) error {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return err
		}
		err = next
	}
}

// WorkerCounts returns the worker counts a parallel entry point is tried with:
// -1, 0, 1, 2, 3, 7, GOMAXPROCS and live+5 (more workers than nodes), without
// repetitions.
func WorkerCounts(live int) []int {
	n := []int{-1, 0, 1, 2, 3, 7, runtime.GOMAXPROCS(0), live + 5}
	slices.Sort(n)
	return slices.Compact(n)
}

// DuelParallel runs a parallel entry point twice for every [WorkerCounts] count,
// one subtest per count: the two runs must be [Identical] (determinism for equal
// worker counts) and the first must satisfy compare (nil: Identical) against
// base.
func DuelParallel[R any](t *testing.T, base Variant[R], live int, run func(workers int) (R, error), compare Compare[R]) {
	t.Helper()
	want, wantErr := base.Run(context.Background())
	for _, nw := range WorkerCounts(live) {
		t.Run(fmt.Sprintf("workers=%d", nw), func(t *testing.T) {
			first, err := run(nw)
			if err := judge(want, first, wantErr, err, compare); err != nil {
				t.Errorf("against %s: %v", base.Name, err)
			}
			second, err2 := run(nw)
			if err := judge(first, second, err, err2, nil); err != nil {
				t.Errorf("two runs with equal worker counts: %v", err)
			}
		})
	}
}

// DuelBuffers checks a ...Into entry point that writes into caller buffers of n
// entries (n = CSR.MaxNodeID). into calls it with the given buffers and returns
// the result read back from them. The buffers are pre-filled with garbage, which
// must be reset, at length n and at a larger length; a buffer one entry short,
// each of the three in turn, must give search.ErrBufferTooSmall.
func DuelBuffers[W Weight, R any](t *testing.T, r *rand.Rand, n int, base Variant[R],
	into func(dist []W, parent []graph.NodeID, found []bool) (R, error), compare Compare[R],
) {
	t.Helper()
	want, wantErr := base.Run(context.Background())
	buffers := func(size int) ([]W, []graph.NodeID, []bool) {
		dist, parent, found := make([]W, size), make([]graph.NodeID, size), make([]bool, size)
		for i := range size {
			dist[i], parent[i], found[i] = W(1+r.IntN(100)), graph.NodeID(r.Uint64()), true
		}
		return dist, parent, found
	}
	for _, size := range []int{n, n + 1 + r.IntN(8)} {
		dist, parent, found := buffers(size)
		got, err := into(dist, parent, found)
		if err := judge(want, got, wantErr, err, compare); err != nil {
			t.Errorf("garbage-filled buffers of %d entries for %d ids, against %s: %v", size, n, base.Name, err)
		}
	}
	if n == 0 {
		return
	}
	for i, name := range []string{"dist", "parent", "found"} {
		dist, parent, found := buffers(n)
		switch i {
		case 0:
			dist = dist[:n-1]
		case 1:
			parent = parent[:n-1]
		case 2:
			found = found[:n-1]
		}
		if _, err := into(dist, parent, found); !errors.Is(err, search.ErrBufferTooSmall) {
			t.Errorf("%s of %d entries for %d ids: error %v, want ErrBufferTooSmall", name, n-1, n, err)
		}
	}
}

// NamedSource is an adjacency source a duel runs on.
type NamedSource[W any] struct {
	Name   string
	Source search.AdjacencySource[W]
	// RunOrder reports that the source yields arcs in the run order of the
	// CSR of the same graph, so visit orders and witnesses must be identical
	// too; otherwise only values are comparable and witnesses need a
	// certificate.
	RunOrder bool
}

// CSRSource returns the search.CSRSource over the graph's CSR and its reverse.
func (g *Graph[W]) CSRSource(t testing.TB) NamedSource[W] {
	t.Helper()
	c := g.CSR(t)
	return NamedSource[W]{Name: "CSRSource", Source: search.NewCSRSource(c, c.BuildReverse()), RunOrder: true}
}

// DuelSources runs a ...Source entry point over each source, one subtest per
// source, against base, which must have run on the same graph in the same id
// space ([LoadedStore.Graph] for the sources of a store). exact (nil:
// [Identical]) judges a RunOrder source, values the others. run must release the
// memory its result holds: the account must be empty afterwards. The protocol of
// the source is checked with sourceconf.Asserting.
func DuelSources[W, R any](t *testing.T, sources []NamedSource[W], base Variant[R],
	run func(ctx context.Context, src search.AdjacencySource[W], budget *memtrack.Account) (R, error),
	exact, values Compare[R],
) {
	t.Helper()
	want, wantErr := base.Run(context.Background())
	for _, s := range sources {
		t.Run(s.Name, func(t *testing.T) {
			compare := values
			if s.RunOrder {
				compare = exact
			}
			src := sourceconf.Asserting(s.Source)
			acct := NewAccount(t, 0)
			got, err := run(context.Background(), src, acct)
			if err := judge(want, got, wantErr, err, compare); err != nil {
				t.Errorf("against %s: %v", base.Name, err)
			}
			if m := src.Misuse(); len(m) > 0 {
				t.Errorf("source protocol: %v", m)
			}
			if n := acct.Used(); n != 0 {
				t.Errorf("%d bytes still reserved after the run", n)
			}
		})
	}
}

// NewAccount returns a memory account bounded by limit bytes; 0 tracks without
// refusing.
func NewAccount(t testing.TB, limit int64) *memtrack.Account {
	t.Helper()
	b, err := memtrack.NewBudget(limit, 0)
	if err != nil {
		t.Fatalf("memory budget of %d bytes: %v", limit, err)
	}
	a, err := b.Account("oracle")
	if err != nil {
		t.Fatalf("memory account: %v", err)
	}
	return a
}
