package cypher_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// hub4033 is a graph with one hub (:H) of 160 relationships T to (:L {i}), 10 below the
// number at which they leave the record of the hub for a tree of their own, and move is
// the statement of another writer that makes them do so.
type hub4033 struct {
	t   *testing.T
	eng *cypher.Engine
}

const move4033 = "MATCH (h:H) UNWIND range(1000, 1039) AS i CREATE (h)-[:T {i: i}]->(:L {i: i})"

func newHub4033(t *testing.T, reg expr.FunctionRegistry) *hub4033 {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	h := &hub4033{t: t, eng: cypher.NewEngineWithOptions(g, cypher.EngineOptions{Registry: reg})}
	h.must("CREATE (h:H) WITH h UNWIND range(0, 159) AS i CREATE (h)-[:T {i: i}]->(:L {i: i})")
	return h
}

// ints4033 returns the integers of the only row of a result, none when it has no row.
func ints4033(res *cypher.Result, err error) ([]int64, error) {
	if err != nil {
		return nil, err
	}
	var out []int64
	for res.Next() {
		for i := range res.Columns() {
			if n, ok := res.ValueAt(i).(expr.IntegerValue); ok {
				out = append(out, int64(n))
			}
		}
	}
	return out, errors.Join(res.Err(), res.Close())
}

func (h *hub4033) must(q string) []int64 {
	h.t.Helper()
	got, err := ints4033(h.eng.RunInTx(context.Background(), q, nil))
	if err != nil {
		h.t.Fatalf("%s: %v", q, err)
	}
	return got
}

// begin opens a transaction and gives it its snapshot.
func (h *hub4033) begin() *cypher.ExplicitTx {
	h.t.Helper()
	tx, err := h.eng.BeginTx(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = tx.Rollback() }) // ended already, unless the test failed
	if got, err := ints4033(tx.Exec("MATCH (h:H) RETURN count(h)", nil)); err != nil || !slices.Equal(got, []int64{1}) {
		h.t.Fatalf("snapshot: %v %v", got, err)
	}
	return tx
}

// TestHubThatBecameDense_4033: a transaction that began before the relationships of a hub
// moved out of its record writes to the hub. It is refused with a serialization conflict,
// or it finds its own writes, and what it commits is what its statements say.
func TestHubThatBecameDense_4033(t *testing.T) {
	t.Parallel()
	const (
		create = "MATCH (h:H), (l:L {i: 0}) CREATE (h)-[:T {own: 1}]->(l)"
		remove = "MATCH (:L {i: 5})<-[r:T]-() DELETE r"
		own    = "MATCH ()-[r:T {own: 1}]->() RETURN count(r)"
		fifth  = "MATCH (:L {i: 5})<-[r:T]-() RETURN count(r)"
	)
	for _, tc := range []struct {
		name  string
		first string
		then  string // reads want, or writes when it returns nothing
		want  int64
		check string // after a commit
		after int64
	}{
		{"expand", create, "MATCH (:H)-[r:T {own: 1}]->() RETURN count(r)", 1, own, 1},
		{"expand, both ends bound", create, "MATCH (h:H), (l:L {i: 0}) MATCH (h)-[r:T {own: 1}]->(l) RETURN count(r)", 1, own, 1},
		{"expand, every type", create, "MATCH (:H)-[r]->() RETURN count(r)", 161, own, 1},
		{"COUNT", create, "MATCH (h:H) RETURN COUNT { (h)-[:T]->() }", 161, own, 1},
		{"variable length", create, "MATCH (:H)-[r:T*1..1 {own: 1}]->() RETURN count(r)", 1, own, 1},
		{"from the leaf", create, "MATCH (:L {i: 0})<-[r:T {own: 1}]-() RETURN count(r)", 1, own, 1},
		{"MERGE", create, "MATCH (h:H), (l:L {i: 0}) MERGE (h)-[r:T {own: 1}]->(l)", 0, own, 1},
		{"DELETE", create, "MATCH (h:H)-[r:T {own: 1}]->() DELETE r", 0, own, 0},
		{"SET", create, "MATCH (h:H)-[r:T {own: 1}]->() SET r.own = 2", 0, "MATCH ()-[r:T {own: 2}]->() RETURN count(r)", 1},
		{"DETACH DELETE", create, "MATCH (h:H) DETACH DELETE h", 0, own, 0},
		{"DETACH DELETE alone", "MATCH (h:H) DETACH DELETE h", "MATCH (h:H) RETURN count(h)", 0, "MATCH ()-[r:T]->() RETURN count(r)", 0},
		{"count after a delete", remove, "MATCH (:H)-[r:T]->() RETURN count(r)", 159, fifth, 0},
		{"MERGE after a delete", remove, "MATCH (h:H), (l:L {i: 5}) MERGE (h)-[:T]->(l)", 0, fifth, 1},
		{"incoming", "MATCH (h:H), (l:L {i: 0}) CREATE (l)-[:T {own: 1}]->(h)", "MATCH (h:H), (l:L {i: 0}) MERGE (h)<-[:T {own: 1}]-(l)", 0, own, 1},
		{"loop", "MATCH (h:H) CREATE (h)-[:T {own: 1}]->(h)", "MATCH (h:H)-[r:T {own: 1}]-(h) RETURN count(r)", 1, own, 1},
		{"another type", "MATCH (h:H), (l:L {i: 0}) CREATE (h)-[:U]->(l)", "MATCH (:H)-[r:U]->() RETURN count(r)", 1, "MATCH ()-[r:U]->() RETURN count(r)", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHub4033(t, nil)
			tx := h.begin()
			h.must(move4033)
			for _, q := range []string{tc.first, tc.then} {
				got, err := ints4033(tx.Exec(q, nil))
				if errors.Is(err, mvcc.ErrSerializationConflict) {
					return
				}
				if err != nil {
					t.Fatalf("%s: error %v, want none or a serialization conflict", q, err)
				}
				if len(got) > 0 && got[0] != tc.want {
					t.Errorf("in the transaction: %s = %d, want %d", q, got[0], tc.want)
				}
			}
			if err := tx.Commit(); errors.Is(err, mvcc.ErrSerializationConflict) {
				return
			} else if err != nil {
				t.Fatal(err)
			}
			if got := h.must(tc.check); got[0] != tc.after {
				t.Errorf("committed: %s = %d, want %d", tc.check, got[0], tc.after)
			}
		})
	}
}

// otherWriter4033 is the default registry with a function otherWriter() that runs f.
type otherWriter4033 func()

func (f otherWriter4033) Resolve(name string) (expr.BuiltinFn, bool) {
	if !strings.EqualFold(name, "otherWriter") {
		return funcs.DefaultRegistry.Resolve(name)
	}
	return func([]expr.Value) (expr.Value, error) {
		f()
		return expr.IntegerValue(1), nil
	}, true
}

// TestHubThatBecomesDenseUnderAStatement_4033: the same within one autocommit statement, which
// runs again after the conflict: 300 rows with 30 keys leave 30 relationships.
func TestHubThatBecomesDenseUnderAStatement_4033(t *testing.T) {
	t.Parallel()
	var h *hub4033
	calls := 0
	h = newHub4033(t, otherWriter4033(func() {
		calls++
		if calls == 1 {
			h.must(move4033)
		}
	}))
	h.must("MATCH (h:H), (l:L {i: 0}) WITH h, l, otherWriter() AS one UNWIND range(0, 299) AS n MERGE (h)-[:T {k: n % 30}]->(l)")
	if calls < 2 {
		t.Errorf("the statement ran %d times, want 2: the hub moved under the first run, which must be refused", calls)
	}
	if got := h.must("MATCH ()-[r:T]->() WHERE r.k IS NOT NULL RETURN count(r), count(DISTINCT r.k)"); !slices.Equal(got, []int64{30, 30}) {
		t.Errorf("relationships and keys %v, want 30 and 30", got)
	}
}

// TestWritersOfADenseHub_4033: on a hub whose relationships have their own tree already,
// transactions that overlap add different relationships, and change the hub, without a conflict.
func TestWritersOfADenseHub_4033(t *testing.T) {
	t.Parallel()
	h := newHub4033(t, nil)
	h.must(move4033)
	tx := h.begin()
	h.must("MATCH (h:H), (l:L {i: 1}) CREATE (h)-[:T {other: 1}]->(l)")
	h.must("MATCH (h:H) SET h.x = 1")
	h.must("MATCH (h:H) SET h.x = 2")
	for _, q := range []string{"MATCH (h:H), (l:L {i: 0}) CREATE (h)-[:T {own: 1}]->(l)", "MATCH (:L {i: 5})<-[r:T]-() DELETE r"} {
		if _, err := ints4033(tx.Exec(q, nil)); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	got, err := ints4033(tx.Exec("MATCH (:H)-[r:T]->() RETURN count(r), count(r.own), count(r.other)", nil))
	if err != nil || !slices.Equal(got, []int64{200, 1, 0}) {
		t.Errorf("in the transaction %v %v, want 200 relationships, 1 of its own and none of the other", got, err)
	}
	if err := tx.Commit(); err != nil {
		t.Errorf("commit: %v", err)
	}
	if got := h.must("MATCH (:H)-[r:T]->() RETURN count(r), count(r.own), count(r.other)"); !slices.Equal(got, []int64{201, 1, 1}) {
		t.Errorf("committed %v, want 201, 1 and 1", got)
	}
}

// TestWritersOfAnInlineHub_4033 states the rule the conflict above follows: any commit to a hub whose
// relationships are in its record refuses a transaction that began before it.
func TestWritersOfAnInlineHub_4033(t *testing.T) {
	t.Parallel()
	h := newHub4033(t, nil)
	tx := h.begin()
	h.must("MATCH (h:H), (l:L {i: 1}) CREATE (h)-[:T]->(l)")
	_, err := ints4033(tx.Exec("MATCH (h:H), (l:L {i: 0}) CREATE (h)-[:T]->(l)", nil))
	if !errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Errorf("error %v, want a serialization conflict", err)
	}
	if err != nil && !strings.Contains(err.Error(), "adjacency") {
		t.Errorf("the conflict does not name the adjacency: %v", err)
	}
}
