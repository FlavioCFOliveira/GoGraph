package cypher_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
)

// TestStatementsOnManyLongValues: a node or a relationship with more long values than purge
// once took (4,096) is changed or deleted by an ordinary statement. The store goes on, also
// after a new open, and the space of the values is free (rmp #4057). The soak layer does the
// same with more than 65,536 values, some 2 GiB of files.
func TestStatementsOnManyLongValues(t *testing.T) {
	testfw.Begin(t).Parallel()
	sizes := []int{4200}
	if testfw.Layer() >= testfw.Soak {
		sizes = append(sizes, 70_000)
	}
	const rel = "MATCH (:Big)-[r:R]->() "
	for _, n := range sizes {
		for _, tc := range []struct {
			then string
			left int  // long values of the entity afterwards
			slow bool // writes the entity once per value: too slow for the soak size
		}{
			{"MATCH (n:Big) DETACH DELETE n", 0, false},
			{"MATCH (n:Big) SET n.p1 = 1", n - 1, false},
			{"MATCH (n:Big) SET n = {}", 0, true},
			{"MATCH (n:Big) SET n = $m", n, true},
			{"MATCH (n:Big) REMOVE n.p1", n - 1, false},
			{rel + "DELETE r", 0, false},
			{rel + "SET r = {}", 0, true},
		} {
			if tc.slow && n > sizes[0] {
				continue
			}
			t.Run(fmt.Sprintf("%d/%s", n, tc.then), func(t *testing.T) {
				t.Parallel()
				dir := filepath.Join(t.TempDir(), "s")
				open := func() (*store.Opened[string, float64], *cypher.Engine) {
					o, err := store.OpenPagedCtx(t.Context(), dir, store.Options[string, float64]{Codec: codec.String(), WeightCodec: codec.Float64Weight()}, &paged.Options{NoSync: true})
					if err != nil {
						t.Fatal(err)
					}
					return o, cypher.NewEngineWithOpened(o)
				}
				m := map[string]any{}
				for i := range n {
					m[fmt.Sprint("p", i)] = strings.Repeat("a", 2100)
				}
				params, err := cypher.BindParams(map[string]any{"m": m})
				if err != nil {
					t.Fatal(err)
				}
				o, e := open()
				run := func(q string) (last any) {
					t.Helper()
					res, err := e.RunInTx(context.Background(), q, params)
					if err != nil {
						t.Fatalf("%s: %v", q, err)
					}
					for res.Next() {
						if row := res.Record(); len(row) == 1 {
							last = row["c"]
						}
					}
					if err := errors.Join(res.Err(), res.Close()); err != nil {
						t.Fatalf("%s: %v", q, err)
					}
					return last
				}
				idle := func() {
					t.Helper()
					c := o.Paged().Components()
					end, seen := time.Time{}, uint64(0)
					for ; ; time.Sleep(time.Millisecond) {
						if err := c.Purger.Err(); err != nil {
							t.Fatal(err)
						}
						s := c.Purger.Stats()
						if s.History == 0 && s.PurgedThrough >= c.Clock.ReadTS() {
							return
						}
						if end.IsZero() || s.Records != seen { // it goes on, however slow the host is
							end, seen = time.Now().Add(2*time.Minute), s.Records
						}
						if time.Now().After(end) {
							t.Fatalf("purge has stopped before its end: %+v", s)
						}
					}
				}
				entity := "MATCH (x:Big)"
				if strings.HasPrefix(tc.then, rel) {
					run("CREATE (:Big)-[:R $m]->()")
					entity = "MATCH (:Big)-[x:R]->()"
				} else {
					run("CREATE (:Big $m)")
				}
				run(tc.then)
				for reopened := range 2 {
					idle()
					run("CREATE (:Other)")
					got := run(entity + " WITH properties(x) AS m UNWIND keys(m) AS k WITH m[k] AS v WHERE size(toString(v)) = 2100 RETURN count(*) AS c")
					if got != any(expr.IntegerValue(int64(tc.left))) {
						t.Errorf("open %d: %v long values, want %d", reopened, got, tc.left)
					}
					if err := errors.Join(e.Close(), o.CloseCtx(t.Context())); err != nil {
						t.Fatal(err)
					}
					if reopened == 0 {
						o, e = open()
					}
				}
				rep, err := check.Verify(t.Context(), dir, check.VerifyOptions{CrossReferences: true})
				if err != nil || !rep.OK() || rep.StaleIndexEntries != 0 {
					t.Errorf("Verify: %+v, %v", rep, err)
				}
			})
		}
	}
}
