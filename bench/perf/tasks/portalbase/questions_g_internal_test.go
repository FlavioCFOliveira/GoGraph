package portalbase

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// TestSectionGRestored: each round of Q097–Q099 leaves the write namespace
// non-empty, so checkRestored fails while Q100 has not run; Q100 then returns
// exactly what the pending rounds wrote (contracts created, distinct flags,
// distinct reviewed contracts) and its check, checkRestored, passes. Rounds
// 2 and 3 skip Q100, so round 4's Q100 must also remove their writes.
func TestSectionGRestored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := questionFixture(t)
	qs := sectionQuestions(t, 'G')
	if ids := []string{qs[0].id, qs[1].id, qs[2].id, qs[3].id}; !slices.Equal(ids, []string{"Q097", "Q098", "Q099", "Q100"}) {
		t.Fatalf("section G = %v", ids)
	}
	q097, q098, q100 := qs[0], qs[1], qs[3]
	drawers := make([]drawer, 3)
	var probe [2]drawer
	flags := map[expr.Value]bool{}    // distinct Q097 flags pending removal
	reviewed := map[expr.Value]bool{} // distinct Q098 contracts pending reset
	created := 0                      // Q099 contracts pending removal
	for round, skip := range []bool{false, false, true, true, false, false} {
		w := perf.Worker{Index: 0, Width: 1, Iter: int64(round)}
		for i, q := range []*question{q097, q098} {
			d, err := probe[i].draw(s, q, w)
			if err != nil {
				t.Fatal(err)
			}
			args, err := q.args(&d)
			if err != nil {
				t.Fatal(err)
			}
			if q == q097 {
				flags[args["flag"]] = true
			} else {
				reviewed[args["contractId"]] = true
			}
		}
		for i, q := range qs[:3] {
			if _, _, err := runQuestion(ctx, s, q, &drawers[i], w); err != nil {
				t.Fatalf("round %d %s: %v", round, q.id, err)
			}
		}
		created++
		if err := s.checkRestored(ctx); !errors.Is(err, ErrMismatch) {
			t.Fatalf("round %d, Q100 not run: checkRestored = %v, want ErrMismatch", round, err)
		}
		if skip {
			continue
		}
		var r qResult
		if err := s.execute(ctx, q100, nil, nil, &r); err != nil {
			t.Fatalf("round %d Q100: %v", round, err)
		}
		// finish runs Q100's check, which is checkRestored.
		if _, err := s.finish(ctx, q100, nil, nil, &r); err != nil {
			t.Fatalf("round %d Q100 check: %v", round, err)
		}
		want := []expr.Value{expr.IntegerValue(created), expr.IntegerValue(len(flags)), expr.IntegerValue(len(reviewed))}
		if r.rows != 1 || !slices.Equal(r.Row(0), want) {
			t.Fatalf("round %d Q100 = %d rows %v, want 1 row %v", round, r.rows, r.vals, want)
		}
		if err := s.checkRestored(ctx); err != nil {
			t.Fatalf("round %d, after Q100: %v", round, err)
		}
		clear(flags)
		clear(reviewed)
		created = 0
	}
}
