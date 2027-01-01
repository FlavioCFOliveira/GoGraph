package index_test

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
)

// TestTokenCandidates_4146: the candidates of a label hold every node that carries it at a
// registered snapshot, whatever committed or rolled back since. A scan that finds a node
// outside them would prove a statement wrong that takes a missing bit for a missing label.
func TestTokenCandidates_4146(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	g := openGraph(t)
	ids := createNodes(ctx, t, g, 400)
	r := env.Rand()
	errBack := errors.New("rolled back")
	change := func(n int, back bool) {
		t.Helper()
		err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
			for range n {
				id := ids[r.IntN(len(ids))]
				var err error
				if r.IntN(2) == 0 {
					_, err = tx.AddLabel(ctx, id, "L")
				} else {
					_, err = tx.RemoveLabel(ctx, id, "L")
				}
				if err != nil {
					return err
				}
			}
			if back {
				return errBack
			}
			return nil
		})
		if err != nil && !errors.Is(err, errBack) {
			t.Fatal(err)
		}
	}
	change(200, false)
	tok := labelToken(ctx, t, g, "L")
	labels := g.Components().Indexes.Labels()
	for round := range 12 {
		rd, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		change(60, round%3 == 2)
		change(60, false)
		maybe := map[uint64]bool{}
		if err := nodeseam.TokenCandidates(ctx, labels, tok, 0, func(base, bits uint64) error {
			for b := range uint64(64) {
				if bits&(1<<b) != 0 {
					maybe[base|b] = true
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, id := range scanAll(ctx, t, labels, []uint32{tok}, 0, 0, rd.View().PagedSnapshot()) {
			if !maybe[id] {
				t.Fatalf("round %d: node %d carries the label and is no candidate", round, id)
			}
		}
		if err := rd.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if err := nodeseam.TokenCandidates(ended, labels, tok, 0, func(uint64, uint64) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("under an ended context: %v", err)
	}
	if err := nodeseam.TokenCandidates[index.TokenIndex](ctx, labels, tok, 0, func(uint64, uint64) error { return errBack }); !errors.Is(err, errBack) {
		t.Errorf("the error of the caller is lost: %v", err)
	}
}
