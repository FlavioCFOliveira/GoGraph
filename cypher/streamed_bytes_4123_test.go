package cypher

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestStreamCountsData_4123: a streamed result counts for MaxResultBytes with the size of its
// values as data, and not with the memory rows took that are gone. Counted with that memory, a
// stream of nodes ended with an error at a fourth of the rows that the limit admits.
func TestStreamCountsData_4123(t *testing.T) {
	testfw.Begin(t)
	const rows = 600
	setup := []string{
		"UNWIND range(1, 600) AS i CREATE (:N {i: i, a: i, b: 'text'})",
		"MATCH (n:N) CREATE (n)-[:REL {w: 1}]->(n)",
	}
	const (
		value = 16
		node  = value + len("N") + value + 3*(1+value) + len("text") // itself, its label, its map
		rel   = value + len("REL") + value + 1 + value
	)
	g := mem3378Engine(t, &EngineOptions{}, setup...).g
	for _, tc := range []struct {
		query string
		size  int
	}{
		{"MATCH (n:N) RETURN n", node},
		{"MATCH (:N)-[r:REL]->() RETURN r", rel},
		{"MATCH p = (:N)-[:REL]->() RETURN p", value + 2*node + rel},
		{"MATCH (n:N) RETURN {k: n.b, l: [1, 2]} AS m", value + 1 + value + 4 + 1 + 3*value},
		{"MATCH (n:N) RETURN n {.b} AS m, 1 AS one", value + 1 + value + 4 + value},
	} {
		for _, direct := range []bool{false, true} {
			for _, short := range []int{0, 1} { // bytes missing for the last row
				e := NewEngineWithOptions(g, EngineOptions{MaxResultBytes: int64(rows*tc.size - short)})
				r, err := e.RunStreamed(context.Background(), tc.query, nil)
				if err != nil {
					t.Fatal(err)
				}
				if direct {
					r.ReadEntitiesDirectly()
				}
				n := 0
				for r.Next() {
					if ent, ok := r.EntityAt(0); ok {
						entityAsValue(ent)
					}
					if r.CheckRow() != nil {
						break
					}
					n++
				}
				err = r.Err()
				if cerr := r.Close(); cerr != nil {
					t.Error(cerr)
				}
				if short == 0 && (n != rows || err != nil) || short == 1 && (n != rows-1 || !errors.Is(err, ErrResultBytesExceeded)) {
					t.Errorf("%s, direct %v, a limit of %d rows less %d bytes: %d rows, error %v", tc.query, direct, rows, short, n, err)
				}
			}
		}
		// A result that is kept holds the rows, and counts them with their memory.
		e := NewEngineWithOptions(g, EngineOptions{MaxResultBytes: int64(rows * tc.size)})
		if n, err := mem3378Drain(e.Run(context.Background(), tc.query, nil)); !errors.Is(err, ErrResultBytesExceeded) {
			t.Errorf("%s kept whole: %d rows, error %v, want the error of the limit", tc.query, n, err)
		}
	}
}
