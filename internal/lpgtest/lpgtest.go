// Package lpgtest builds the graphs of the module's tests: an lpg.Graph over
// the paged engine's in-memory mode, failed on error and closed when the test
// ends.
//
// # Responsibility and boundaries
//
// It owns only test construction and teardown. Graph semantics belong to
// graph/lpg; codecs to graph/codec. It is internal, so it adds no public API.
//
// # Concurrency
//
// The functions are safe to call from any goroutine; each returns a graph of
// its own, whose own contract is graph/lpg's.
package lpgtest

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// CloseTimeout bounds the Close each graph runs at the end of its test.
const CloseTimeout = 30 * time.Second

// New returns lpg.New(cfg, keys, weights), failing tb on error, and registers
// its CloseCtx (bounded by [CloseTimeout]) with tb.Cleanup, so the engine's
// goroutines are gone before goleak checks.
func New[N comparable, W any](tb testing.TB, cfg lpg.Config, keys codec.Codec[N], weights codec.WeightCodec[W]) *lpg.Graph[N, W] {
	tb.Helper()
	g, err := lpg.NewCtx[N, W](context.Background(), cfg, keys, weights)
	if err != nil {
		tb.Fatalf("lpg.NewCtx: %v", err)
	}
	tb.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), CloseTimeout)
		defer cancel()
		if err := g.CloseCtx(ctx); err != nil {
			tb.Errorf("lpg.Graph.CloseCtx: %v", err)
		}
	})
	return g
}

// StringFloat64 returns a [string, float64] graph.
func StringFloat64(tb testing.TB) *lpg.Graph[string, float64] {
	tb.Helper()
	return New[string, float64](tb, lpg.Config{}, codec.String(), codec.Float64Weight())
}

// StringInt64 returns a [string, int64] graph.
func StringInt64(tb testing.TB) *lpg.Graph[string, int64] {
	tb.Helper()
	return New[string, int64](tb, lpg.Config{}, codec.String(), codec.Int64Weight())
}

// IntInt64 returns an [int, int64] graph.
func IntInt64(tb testing.TB) *lpg.Graph[int, int64] {
	tb.Helper()
	return New[int, int64](tb, lpg.Config{}, codec.Int(), codec.Int64Weight())
}

// Int64Int64 returns an [int64, int64] graph.
func Int64Int64(tb testing.TB) *lpg.Graph[int64, int64] {
	tb.Helper()
	return New[int64, int64](tb, lpg.Config{}, codec.Int64(), codec.Int64Weight())
}

// Int64Float64 returns an [int64, float64] graph.
func Int64Float64(tb testing.TB) *lpg.Graph[int64, float64] {
	tb.Helper()
	return New[int64, float64](tb, lpg.Config{}, codec.Int64(), codec.Float64Weight())
}

// StringWeightless returns a weightless [string, struct{}] graph.
func StringWeightless(tb testing.TB) *lpg.Graph[string, struct{}] {
	tb.Helper()
	return New[string, struct{}](tb, lpg.Config{Weightless: true}, codec.String(), nil)
}
