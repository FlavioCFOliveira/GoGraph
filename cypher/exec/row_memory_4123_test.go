package exec

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestProcedureRowsCount_4123: the rows of a procedure count for the statement that calls it.
func TestProcedureRowsCount_4123(t *testing.T) {
	testfw.Begin(t)
	reg := procs.NewRegistry()
	err := reg.Register(procs.Signature{Name: "many", Outputs: []procs.NamedType{{Name: "v"}}},
		func(context.Context, []expr.Value) ([][]expr.Value, error) {
			rows := make([][]expr.Value, 10_000)
			for i := range rows {
				rows[i] = []expr.Value{expr.IntegerValue(int64(i))}
			}
			return rows, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int64{256 << 10, 4 << 20} {
		pool := memtrack.NewPool(0)
		ctx, st, err := pool.Begin(t.Context(), 0, 0, limit)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := Drain(ctx, NewProcedureCallOp(nil, "many", nil, []string{"v"}, nil, reg))
		if small := limit < 1<<20; small != errors.Is(err, memtrack.ErrStatementExceeded) || !small && (err != nil || len(rows) != 10_000) {
			t.Errorf("limit %d: %d rows, error %v", limit, len(rows), err)
		}
		if used := st.Used(); used != 0 {
			t.Errorf("limit %d: the closed operator holds %d bytes", limit, used)
		}
		st.Close()
	}
}
