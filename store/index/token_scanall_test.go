package index_test

import (
	"context"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
)

// scanAll returns the ids ti.ScanAll returns for tokens in [from, to) at s.
func scanAll(ctx context.Context, t *testing.T, ti *index.TokenIndex, tokens []uint32, from, to uint64, s mvcc.Snapshot) []uint64 {
	t.Helper()
	c := ti.ScanAll(ctx, tokens, from, to, s)
	defer c.Close()
	var out []uint64
	for c.Next() {
		out = append(out, c.ID())
	}
	if err := c.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestTokenIndexScanAllMatchesModel (task 3531) labels 700 nodes with L and M
// at random and with N only inside two id windows six 64-id ranges apart, so
// the legs of a conjunction hold different id ranges and must leapfrog, the
// long gap through a re-seek. Every conjunction —
// two and three labels, either order, a repeated label, bounded ranges — equals
// the intersection of the model sets; after L is removed from half its
// carriers, a view opened before the removal still sees the old conjunction
// (stale bits are candidates, rechecked at the snapshot) and a new view sees
// the new one.
func TestTokenIndexScanAllMatchesModel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	g := openGraph(t)
	ids := createNodes(ctx, t, g, 700)
	rng := rand.New(rand.NewPCG(3531, 3505)) //nolint:gosec // G404: a reproducible workload, not a secret
	model := map[string]map[uint64]bool{"L": {}, "M": {}, "N": {}, "P": {}, "Q": {}}
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		for i, id := range ids {
			for _, l := range []string{"L", "M"} {
				if rng.IntN(2) == 0 {
					if _, err := tx.AddLabel(ctx, id, l); err != nil {
						return err
					}
					model[l][id] = true
				}
			}
			if (i >= 130 && i < 200) || (i >= 600 && i < 640) {
				if _, err := tx.AddLabel(ctx, id, "N"); err != nil {
					return err
				}
				model["N"][id] = true
			}
			// P and Q are sparse by 64-id range: P in ranges 2 and 3, Q in
			// ranges 1 and 3, so a Q leg moved to reach range 2 overshoots to
			// range 3, and a leapfrog that accepted the misaligned pair would
			// lose range 3.
			if r := id >> 6; (r == 2 || r == 3) && id&63 < 40 {
				if _, err := tx.AddLabel(ctx, id, "P"); err != nil {
					return err
				}
				model["P"][id] = true
			}
			if r := id >> 6; (r == 1 || r == 3) && id&63 >= 10 && id&63 < 30 {
				if _, err := tx.AddLabel(ctx, id, "Q"); err != nil {
					return err
				}
				model["Q"][id] = true
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	x := g.Components().Indexes.Labels()
	tok := map[string]uint32{
		"L": labelToken(ctx, t, g, "L"), "M": labelToken(ctx, t, g, "M"), "N": labelToken(ctx, t, g, "N"),
		"P": labelToken(ctx, t, g, "P"), "Q": labelToken(ctx, t, g, "Q"),
	}
	want := func(m map[string]map[uint64]bool, names []string, from, to uint64) []uint64 {
		var out []uint64
		for _, id := range ids {
			if id < from || (to != 0 && id >= to) {
				continue
			}
			all := true
			for _, n := range names {
				all = all && m[n][id]
			}
			if all {
				out = append(out, id)
			}
		}
		return out
	}
	toks := func(names []string) []uint32 {
		out := make([]uint32, len(names))
		for i, n := range names {
			out[i] = tok[n]
		}
		return out
	}
	old := view(ctx, t, g)
	defer old.Close()
	cases := []struct {
		names    []string
		from, to uint64
	}{
		{[]string{"L", "M"}, 0, 0},
		{[]string{"M", "L"}, 0, 0},
		{[]string{"L", "M", "N"}, 0, 0},
		{[]string{"N", "L"}, 0, 0},
		{[]string{"L", "L"}, 0, 0},
		{[]string{"L", "M"}, ids[65], ids[611]},
		{[]string{"L", "N"}, ids[150], ids[530]},
		{[]string{"L", "M"}, ids[699] + 1, 0},
		{[]string{"P", "Q"}, 0, 0},
		{[]string{"Q", "P"}, 0, 0},
	}
	for _, tc := range cases {
		got := scanAll(ctx, t, x, toks(tc.names), tc.from, tc.to, old.Snapshot())
		if w := want(model, tc.names, tc.from, tc.to); !slices.Equal(got, w) {
			t.Fatalf("ScanAll %v [%d, %d): %v, want %v", tc.names, tc.from, tc.to, got, w)
		}
	}
	if w := want(model, []string{"P", "Q"}, 0, 0); len(w) == 0 || w[len(w)-1]>>6 != 3 {
		t.Fatalf("fixture: P∧Q = %v must reach id range 3", w)
	}
	if got := scanAll(ctx, t, x, nil, 0, 0, old.Snapshot()); len(got) != 0 {
		t.Fatalf("ScanAll of no token: %v, want empty", got)
	}
	// Remove L from every other carrier: the old view keeps the old answer.
	oldModel := map[string]map[uint64]bool{"L": {}, "M": model["M"], "N": model["N"], "P": model["P"], "Q": model["Q"]}
	newL := map[uint64]bool{}
	i := 0
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		for _, id := range ids {
			if !model["L"][id] {
				continue
			}
			oldModel["L"][id] = true
			if i%2 == 0 {
				if _, err := tx.RemoveLabel(ctx, id, "L"); err != nil {
					return err
				}
			} else {
				newL[id] = true
			}
			i++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cur := view(ctx, t, g)
	defer cur.Close()
	newModel := map[string]map[uint64]bool{"L": newL, "M": model["M"], "N": model["N"], "P": model["P"], "Q": model["Q"]}
	// The removed label in every position: the recheck must test every label,
	// since L's cleared carriers keep their candidate bits until purge.
	for _, names := range [][]string{{"L", "M"}, {"M", "L"}, {"L", "M", "N"}, {"N", "M", "L"}} {
		if got, w := scanAll(ctx, t, x, toks(names), 0, 0, old.Snapshot()), want(oldModel, names, 0, 0); !slices.Equal(got, w) {
			t.Fatalf("old snapshot ScanAll %v: %d ids, want %d", names, len(got), len(w))
		}
		if got, w := scanAll(ctx, t, x, toks(names), 0, 0, cur.Snapshot()), want(newModel, names, 0, 0); !slices.Equal(got, w) {
			t.Fatalf("new snapshot ScanAll %v: %d ids, want %d", names, len(got), len(w))
		}
	}
}
