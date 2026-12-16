package lpg_test

// Tests of the constructors and the lifecycle of a Graph over the paged
// engine (tasks 3532, 3497): argument validation, the in-memory mode's
// temporary directory, Close, and the routing of reads and writes.

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// memDirs returns the in-memory stores' directories under dir.
func memDirs(t *testing.T, dir string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "gograph-mem-*"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestNewRefusesInvalidArguments: every refused call returns the typed error
// and leaves no temporary directory behind.
func TestNewRefusesInvalidArguments(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	cases := []struct {
		name string
		call func() error
		want error
	}{
		{"nil key codec", func() error {
			_, err := lpg.New[string, float64](lpg.Config{}, nil, codec.Float64Weight())
			return err
		}, lpg.ErrInvalidConfig},
		{"weightless with a weight codec", func() error {
			_, err := lpg.New[string, float64](lpg.Config{Weightless: true}, codec.String(), codec.Float64Weight())
			return err
		}, lpg.ErrInvalidConfig},
		{"weighted without a weight codec", func() error {
			_, err := lpg.New[string, float64](lpg.Config{}, codec.String(), nil)
			return err
		}, lpg.ErrInvalidConfig},
		{"page cache below the minimum", func() error {
			_, err := lpg.New[string, float64](lpg.Config{PageCacheBytes: 1}, codec.String(), codec.Float64Weight())
			return err
		}, lpg.ErrInvalidOptions},
		{"page size other than the format's", func() error {
			_, err := lpg.New[string, float64](lpg.Config{PageSize: 4096}, codec.String(), codec.Float64Weight())
			return err
		}, lpg.ErrInvalidOptions},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(); !errors.Is(err, tc.want) {
				t.Fatalf("New = %v, want %v", err, tc.want)
			}
			if d := memDirs(t, tmp); len(d) != 0 {
				t.Fatalf("refused New left %v", d)
			}
		})
	}
}

// TestNewWithBackendRefusesNil: a nil backend is refused.
func TestNewWithBackendRefusesNil(t *testing.T) {
	t.Parallel()
	if _, err := lpg.NewWithBackend[string, float64](nil); !errors.Is(err, lpg.ErrInvalidConfig) {
		t.Fatalf("NewWithBackend(nil) = %v, want ErrInvalidConfig", err)
	}
}

// TestNewCtxCancelled: a cancelled context refuses the creation and leaves
// no temporary directory behind.
func TestNewCtxCancelled(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	g, err := lpg.NewCtx[string, float64](ctx, lpg.Config{}, codec.String(), codec.Float64Weight())
	if err == nil {
		_ = g.Close() // the assertion below reports the defect
		t.Fatal("NewCtx with a cancelled context succeeded")
	}
	if d := memDirs(t, tmp); len(d) != 0 {
		t.Fatalf("refused NewCtx left %v", d)
	}
}

// TestCloseReleasesTheStore: Close removes the temporary directory, is
// idempotent, and every later write is refused with ErrClosed.
func TestCloseReleasesTheStore(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	g, err := lpg.New[string, float64](lpg.Config{}, codec.String(), codec.Float64Weight())
	if err != nil {
		t.Fatal(err)
	}
	if d := memDirs(t, tmp); len(d) != 1 {
		t.Fatalf("an open graph holds %v, want one store directory", d)
	}
	if err := g.AddNode("a"); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := g.CloseCtx(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if d := memDirs(t, tmp); len(d) != 0 {
		t.Fatalf("a closed graph left %v", d)
	}
	if err := g.AddNode("b"); !errors.Is(err, lpg.ErrClosed) {
		t.Fatalf("AddNode after Close = %v, want ErrClosed", err)
	}
}

// TestCloseCtxBoundedByOpenTransaction: an explicit transaction never ended
// makes a bounded Close return ErrTransactionsRemain; the store is released.
func TestCloseCtxBoundedByOpenTransaction(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	g, err := lpg.New[string, float64](lpg.Config{}, codec.String(), codec.Float64Weight())
	if err != nil {
		t.Fatal(err)
	}
	tx := g.BeginVersionedTx()
	if err := g.Writer(tx).AddNode("a"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := g.CloseCtx(ctx); !errors.Is(err, lpg.ErrTransactionsRemain) {
		t.Fatalf("CloseCtx with an open transaction = %v, want ErrTransactionsRemain", err)
	}
	g.EndVersionedTx(tx) // fails on the closed store; nothing of it remains
	if d := memDirs(t, tmp); len(d) != 0 {
		t.Fatalf("a closed graph left %v", d)
	}
}

// TestGraphRoundTrip: writes through the graph are read back through the
// graph, a snapshot view, and the GraphV2 surface.
func TestGraphRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	g := lpgtest.StringFloat64(t)
	for _, n := range []string{"a", "b", "c"} {
		if err := g.AddNode(n); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.SetNodeLabel("a", "Person"); err != nil {
		t.Fatal(err)
	}
	if err := g.SetNodeProperty("a", "age", lpg.Int64Value(30)); err != nil {
		t.Fatal(err)
	}
	if err := g.AddEdgeLabeled("a", "b", 1.5, "KNOWS"); err != nil {
		t.Fatal(err)
	}
	h, err := g.AddEdgeH("b", "c", 2.5)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.SetEdgePropertyByHandle("b", "c", h, "since", lpg.Int64Value(2020)); err != nil {
		t.Fatal(err)
	}

	if got := g.NodeLabels("a"); !slices.Equal(got, []string{"Person"}) {
		t.Fatalf("NodeLabels(a) = %v, want [Person]", got)
	}
	if v, ok := g.GetNodeProperty("a", "age"); !ok || v != lpg.Int64Value(30) {
		t.Fatalf("GetNodeProperty(a, age) = %v, %v; want 30", v, ok)
	}
	if got := g.EdgeLabels("a", "b"); !slices.Equal(got, []string{"KNOWS"}) {
		t.Fatalf("EdgeLabels(a, b) = %v, want [KNOWS]", got)
	}
	if p := g.EdgePropertiesByHandle("b", "c", h); p["since"] != lpg.Int64Value(2020) {
		t.Fatalf("EdgePropertiesByHandle(b, c) = %v, want since=2020", p)
	}
	if n, err := g.Order(ctx); err != nil || n != 3 {
		t.Fatalf("Order = %d, %v; want 3", n, err)
	}
	if n, err := g.Size(ctx); err != nil || n != 2 {
		t.Fatalf("Size = %d, %v; want 2", n, err)
	}

	s := g.BeginRead()
	defer g.EndRead(s)
	if err := g.SetNodeProperty("a", "age", lpg.Int64Value(31)); err != nil {
		t.Fatal(err)
	}
	v := g.ReadAt(s)
	if p, ok := v.GetNodeProperty("a", "age"); !ok || p != lpg.Int64Value(30) {
		t.Fatalf("snapshot read of a.age = %v, %v; want 30 (the value at the snapshot)", p, ok)
	}
	if !v.HasEdge("a", "b") || v.HasEdge("b", "a") {
		t.Fatal("snapshot HasEdge disagrees with the edges written")
	}
	if p, ok := g.GetNodeProperty("a", "age"); !ok || p != lpg.Int64Value(31) {
		t.Fatalf("present read of a.age = %v, %v; want 31", p, ok)
	}
}

// TestApplyVersionedIsAtomic: a bracket whose function fails leaves nothing.
func TestApplyVersionedIsAtomic(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	boom := errors.New("boom")
	err := g.ApplyVersioned(func(tx lpg.WriteTx) error {
		if err := g.Writer(tx).AddNode("x"); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("ApplyVersioned = %v, want boom", err)
	}
	if n, err := g.Order(t.Context()); err != nil || n != 0 {
		t.Fatalf("Order after a failed bracket = %d, %v; want 0", n, err)
	}
}

// TestWeightlessGraph: a weightless graph stores edges without weights.
func TestWeightlessGraph(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringWeightless(t)
	if err := g.AddEdge("a", "b", struct{}{}); err != nil {
		t.Fatal(err)
	}
	if ok, err := g.HasEdge(t.Context(), "a", "b"); err != nil || !ok {
		t.Fatalf("HasEdge(a, b) = %v, %v; want true", ok, err)
	}
}

// refuseKey is a schema validator that refuses every value of one key.
type refuseKey string

var errRefused = errors.New("refused by the test validator")

func (r refuseKey) Validate(name string, _ lpg.PropertyValue) error {
	if name == string(r) {
		return errRefused
	}
	return nil
}

// TestValidatorRoutesToTheEngine: the validator installed on the graph runs
// on the engine's writes and refuses before anything is written.
func TestValidatorRoutesToTheEngine(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	g.SetValidator(refuseKey("bad"))
	if g.Validator() == nil {
		t.Fatal("Validator() = nil after SetValidator")
	}
	if err := g.AddNode("a"); err != nil {
		t.Fatal(err)
	}
	if err := g.SetNodeProperty("a", "bad", lpg.Int64Value(1)); !errors.Is(err, errRefused) {
		t.Fatalf("SetNodeProperty(bad) = %v, want the validator's refusal", err)
	}
	if _, ok := g.GetNodeProperty("a", "bad"); ok {
		t.Fatal("a refused property was written")
	}
	if err := g.ValidateProperty("bad", lpg.Int64Value(1)); !errors.Is(err, errRefused) {
		t.Fatalf("ValidateProperty(bad) = %v, want the validator's refusal", err)
	}
}

// BenchmarkNewCtx measures the creation and close of an in-memory graph with
// the default configuration, and reports the goroutines one open graph runs.
func BenchmarkNewCtx(b *testing.B) {
	ctx := context.Background()
	base := runtime.NumGoroutine()
	var open int
	b.ReportAllocs()
	for b.Loop() {
		g, err := lpg.NewCtx[string, float64](ctx, lpg.Config{}, codec.String(), codec.Float64Weight())
		if err != nil {
			b.Fatal(err)
		}
		open = runtime.NumGoroutine() - base
		if err := g.Close(); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(open), "goroutines/graph")
}
