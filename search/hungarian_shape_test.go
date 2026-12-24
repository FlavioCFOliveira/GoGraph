package search

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestHungarianShapeErrors is the regression test of rmp #3630: n > m (m = 0
// included) and a cost length other than n*m wrap ErrInvalidInput; n = 0
// yields an empty Assignment and a nil error. Each row runs through Hungarian
// and HungarianCtx.
func TestHungarianShapeErrors(t *testing.T) {
	_ = testfw.Begin(t)
	tests := []struct {
		name    string
		cost    []float64
		n, m    int
		wantErr bool
	}{
		{name: "rows without columns", cost: []float64{}, n: 3, m: 0, wantErr: true},
		{name: "more rows than columns", cost: []float64{1, 2}, n: 2, m: 1, wantErr: true},
		{name: "length mismatch", cost: []float64{1, 2}, n: 3, m: 1, wantErr: true},
		{name: "empty matrix", cost: []float64{}, n: 0, m: 0},
		{name: "no rows", cost: []float64{}, n: 0, m: 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runs := map[string]func() (Assignment, error){
				"Hungarian":    func() (Assignment, error) { return Hungarian(tc.cost, tc.n, tc.m) },
				"HungarianCtx": func() (Assignment, error) { return HungarianCtx(context.Background(), tc.cost, tc.n, tc.m) },
			}
			for fn, run := range runs {
				a, err := run()
				if tc.wantErr {
					if !errors.Is(err, ErrInvalidInput) {
						t.Fatalf("%s(len %d, n=%d, m=%d) error = %v, want ErrInvalidInput", fn, len(tc.cost), tc.n, tc.m, err)
					}
					if a.RowToCol != nil || a.TotalCost != 0 {
						t.Fatalf("%s(len %d, n=%d, m=%d) = %+v with an error, want the zero Assignment", fn, len(tc.cost), tc.n, tc.m, a)
					}
					continue
				}
				if err != nil {
					t.Fatalf("%s(n=%d, m=%d): %v", fn, tc.n, tc.m, err)
				}
				if len(a.RowToCol) != 0 || a.TotalCost != 0 {
					t.Fatalf("%s(n=%d, m=%d) = %+v, want an empty Assignment", fn, tc.n, tc.m, a)
				}
			}
		})
	}
}
