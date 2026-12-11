package csr

// build_ctx_test.go — rmp #3303: BuildFromAdjListCtx stops on cancellation and
// otherwise builds exactly what BuildFromAdjList builds.
//
// Layer: short.

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
)

func ctxFixture(t *testing.T) *adjlist.AdjList[int, float64] {
	t.Helper()
	a := adjlist.New[int, float64](adjlist.Config{})
	for i := range 3 * buildPollEvery / 2 {
		if err := a.AddEdge(i, (i*7+3)%5000, float64(i)); err != nil {
			t.Fatal(err)
		}
	}
	return a
}

func TestBuildFromAdjListCtx(t *testing.T) {
	t.Parallel()
	a := ctxFixture(t)

	t.Run("uncancelled build equals BuildFromAdjList", func(t *testing.T) {
		want := BuildFromAdjList(a)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		got, err := BuildFromAdjListCtx(ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got.VerticesSlice(), want.VerticesSlice()) || !slices.Equal(got.EdgesSlice(), want.EdgesSlice()) ||
			!slices.Equal(got.WeightsSlice(), want.WeightsSlice()) || !slices.Equal(got.HandlesSlice(), want.HandlesSlice()) ||
			got.Order() != want.Order() || got.Size() != want.Size() {
			t.Fatal("BuildFromAdjListCtx built a different CSR from BuildFromAdjList")
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if c, err := BuildFromAdjListCtx(ctx, a); c != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("BuildFromAdjListCtx(cancelled) = (%v, %v), want (nil, context.Canceled)", c, err)
		}
	})

	// The passes themselves poll: a closed done channel stops the build even
	// past the entry check.
	t.Run("passes poll done", func(t *testing.T) {
		done := make(chan struct{})
		close(done)
		if c := buildFromAdjListRawPoll(a, adjlist.At{}, done); c != nil {
			t.Fatal("the build ignored a closed done channel")
		}
	})
}
