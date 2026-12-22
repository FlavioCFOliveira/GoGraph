package index_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// uniqueRounds is the number of rounds of TestUniqueRace (task acceptance).
const uniqueRounds = 100

// TestUniqueRace: under a UNIQUE constraint on (:U).uk, eight transactions
// insert a node holding the same value at once, for 100 values. Exactly one
// transaction of each round commits; every other fails at the insert or at
// its commit with an error wrapping index.ErrConstraintViolation or
// mvcc.ErrSerializationConflict. The store then holds exactly one :U node
// per value.
func TestUniqueRace(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	s := storetest.Open[string, int64](t, env)
	g := s.Graph()
	if _, err := g.CreateConstraint(ctx, paged.ConstraintSpec{
		Name: "u_uk", Token: "U", PropKey: "uk", Entity: record.SchemaNodes, Kind: index.ConstraintUnique,
	}); err != nil {
		t.Fatalf("create UNIQUE constraint: %v", err)
	}
	const writers = stress.MaxShortLevel
	violations, conflicts := 0, 0
	for round := range uniqueRounds {
		v := value.Int64Value(int64(round))
		errs := make([]error, writers)
		var start, wg sync.WaitGroup
		start.Add(1)
		for w := range writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				start.Wait()
				errs[w] = insertUnique(ctx, g, v)
			}()
		}
		start.Done()
		wg.Wait()
		commits := 0
		for w, err := range errs {
			switch {
			case err == nil:
				commits++
			case errors.Is(err, index.ErrConstraintViolation):
				violations++
			case errors.Is(err, mvcc.ErrSerializationConflict):
				conflicts++
			default:
				t.Fatalf("round %d writer %d: unexpected error %v", round, w, err)
			}
		}
		if commits != 1 {
			t.Fatalf("round %d: %d of %d transactions committed the same UNIQUE value, want exactly 1 (errors %v)", round, commits, writers, errs)
		}
	}
	got := uniqueValues(ctx, t, g)
	if len(got) != uniqueRounds {
		t.Fatalf("the store holds %d :U nodes, want %d", len(got), uniqueRounds)
	}
	for v, n := range got {
		if n != 1 {
			t.Fatalf("value %d is held by %d :U nodes", v, n)
		}
	}
	env.AddNote(fmt.Sprintf("index.unique violations=%d conflicts=%d", violations, conflicts))
	closeStore(ctx, t, s)
}

// insertUnique runs one transaction that creates a :U node holding uk = v and
// commits it; it returns the insert's or the commit's error.
func insertUnique(ctx context.Context, g *graphT, v value.PropertyValue) error {
	tx, err := g.Begin(ctx)
	if err != nil {
		return err
	}
	if _, err := tx.CreateNode(ctx, []string{"U"}, []paged.Property{{Key: "uk", Value: v}}); err != nil {
		return errors.Join(err, tx.Rollback(ctx))
	}
	return tx.Commit(ctx)
}

// uniqueValues counts the :U nodes of the newest committed state of g per
// value of uk.
func uniqueValues(ctx context.Context, t testing.TB, g *graphT) map[int64]int {
	t.Helper()
	tok, ok := tokenID(ctx, t, g, record.TokenLabel, "U")
	if !ok {
		t.Fatal("label U does not exist")
	}
	rv, done := readView(t, g)
	defer done()
	lc := g.Kernel().LabelScanCursor()
	defer lc.Close()
	out := map[int64]int{}
	lc.InitLabel(ctx, rv.Snapshot(), tok, 0, 0)
	for lc.Next() {
		pv, has, err := rv.NodePropertyOf(ctx, graph.NodeID(lc.ID()), "uk")
		if err != nil || !has {
			t.Fatalf(":U node %d: uk %v present=%v", lc.ID(), err, has)
		}
		i, _ := pv.Int64()
		out[i]++
	}
	if err := lc.Err(); err != nil {
		t.Fatalf("label scan: %v", err)
	}
	return out
}

// TestConstraintCreationRefused: a UNIQUE, a NOT NULL and a PROPERTY TYPE
// constraint created over data that violates each return an
// *index.ConstraintError, leave no schema definition and put nothing in force:
// a write that violates each afterwards commits.
func TestConstraintCreationRefused(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	s := storetest.Open[string, int64](t, env)
	g := s.Graph()
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		for _, props := range [][]paged.Property{
			{{Key: "a", Value: value.Int64Value(1)}, {Key: "b", Value: value.Int64Value(1)}},
			{{Key: "a", Value: value.Int64Value(1)}, {Key: "t", Value: value.StringValue("text")}},
		} {
			if _, err := tx.CreateNode(ctx, []string{"C"}, props); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("load: %v", err)
	}
	for _, tc := range []struct {
		spec    paged.ConstraintSpec
		violate []paged.Property // a write that would violate the constraint if it were in force
	}{
		{paged.ConstraintSpec{Name: "c_unique", Token: "C", PropKey: "a", Entity: record.SchemaNodes, Kind: index.ConstraintUnique},
			[]paged.Property{{Key: "a", Value: value.Int64Value(1)}, {Key: "b", Value: value.Int64Value(2)}}},
		{paged.ConstraintSpec{Name: "c_notnull", Token: "C", PropKey: "b", Entity: record.SchemaNodes, Kind: index.ConstraintNotNull},
			[]paged.Property{{Key: "a", Value: value.Int64Value(3)}}},
		{paged.ConstraintSpec{Name: "c_type", Token: "C", PropKey: "t", TypeText: "INTEGER", Entity: record.SchemaNodes, Kind: index.ConstraintPropertyType},
			[]paged.Property{{Key: "t", Value: value.StringValue("again")}}},
	} {
		t.Run(tc.spec.Name, func(t *testing.T) {
			_, err := g.CreateConstraint(ctx, tc.spec)
			var ce *index.ConstraintError
			if !errors.As(err, &ce) || !errors.Is(err, index.ErrConstraintViolation) {
				t.Fatalf("CreateConstraint over violating data: error %v, want an *index.ConstraintError", err)
			}
			requireNoConstraint(ctx, t, g, &tc.spec)
			if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
				_, err := tx.CreateNode(ctx, []string{"C"}, tc.violate)
				return err
			}); err != nil {
				t.Fatalf("a write the refused constraint would forbid failed: %v", err)
			}
		})
	}
	closeStore(ctx, t, s)
}

// TestConstraintWritePaths: with NOT NULL on (:P).name and PROPERTY TYPE
// INTEGER on (:P).age, every Cypher write path that would break either — CREATE,
// SET of a property (to a wrong type or to null), REMOVE of a property, SET of
// the label, MERGE creating, MERGE ON CREATE SET and ON MATCH SET — fails
// with a ConstraintViolationError of the right kind and leaves the graph
// unchanged; the writes the constraints admit commit, REMOVE of the label
// included, after which the node is exempt.
func TestConstraintWritePaths(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	s := storetest.Open[string, float64](t, env)
	eng := newEngine(t, env, s)
	mustTx(ctx, t, eng, "CREATE (:P {name: 'ok', age: 1}), (:Q {age: 3})")
	mustTx(ctx, t, eng, "CREATE CONSTRAINT p_name FOR (n:P) REQUIRE n.name IS NOT NULL")
	mustTx(ctx, t, eng, "CREATE CONSTRAINT p_age FOR (n:P) REQUIRE n.age IS :: INTEGER")
	const state = "MATCH (n) RETURN labels(n), n.name, n.age"
	for _, tc := range []struct {
		q, kind string
	}{
		{"CREATE (:P {age: 2})", "NOT NULL"},
		{"CREATE (:P {name: 'x', age: 'two'})", "PROPERTY TYPE"},
		{"MATCH (n:P {name: 'ok'}) SET n.age = 'one'", "PROPERTY TYPE"},
		{"MATCH (n:P {name: 'ok'}) SET n.name = null", "NOT NULL"},
		{"MATCH (n:P {name: 'ok'}) REMOVE n.name", "NOT NULL"},
		{"MATCH (n:Q) SET n:P", "NOT NULL"},
		{"MERGE (n:P {age: 4})", "NOT NULL"},
		{"MERGE (n:P {name: 'm'}) ON CREATE SET n.age = 'x'", "PROPERTY TYPE"},
		{"MERGE (n:P {name: 'ok'}) ON MATCH SET n.age = 1.5", "PROPERTY TYPE"},
	} {
		before, err := rows(ctx, eng, state)
		if err != nil {
			t.Fatal(err)
		}
		err = runTx(ctx, eng, tc.q)
		var cv *exec.ConstraintViolationError
		if !errors.As(err, &cv) || cv.Kind != tc.kind {
			t.Fatalf("%s: error %v, want a %s ConstraintViolationError", tc.q, err, tc.kind)
		}
		after, err := rows(ctx, eng, state)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(before, "\n") != strings.Join(after, "\n") {
			t.Fatalf("%s: the refused write changed the graph:\nbefore %v\nafter  %v", tc.q, before, after)
		}
	}
	for _, q := range []string{
		"MATCH (n:P {name: 'ok'}) SET n.age = 7",
		"MERGE (n:P {name: 'm2'}) ON CREATE SET n.age = 2",
		"MATCH (n:Q) SET n.name = 'q' SET n:P",
		"MATCH (n:P {name: 'ok'}) REMOVE n:P",
		"MATCH (n {name: 'ok'}) REMOVE n.name SET n.age = 'free'",
	} {
		mustTx(ctx, t, eng, q)
	}
	got, err := rows(ctx, eng, "MATCH (n:P) RETURN n.name, n.age")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{`"m2" | 2`, `"q" | 3`}; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf(":P nodes %v, want %v", got, want)
	}
	closeAll(ctx, t, s, eng)
}
