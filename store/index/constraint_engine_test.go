package index_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Constraints re-hosted on the B+tree (task 3502, proving task 3441): UNIQUE
// under openCypher equality through twin encodings, concurrent creators of
// one value, wait-and-retry on an in-flight holder (coordinator DECISION
// 4749), NOT NULL and PROPERTY TYPE checks, and the creation of a
// constraint over violating data leaving nothing behind.

// createConstraint creates a node constraint of kind on (label, prop).
func createConstraint(ctx context.Context, t tbh, g *graphT, name, label, prop string, kind index.ConstraintKind, typeText string) uint32 {
	t.Helper()
	id, err := g.CreateConstraint(ctx, paged.ConstraintSpec{Name: name, Token: label, PropKey: prop, Entity: record.SchemaNodes, Kind: kind, TypeText: typeText})
	if err != nil {
		t.Fatalf("CreateConstraint %s: %v", name, err)
	}
	return id
}

// createWith creates one node labelled label with prop = v in its own
// transaction and returns the commit's error.
func createWith(ctx context.Context, g *graphT, label, prop string, v value.PropertyValue) error {
	return g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		_, err := tx.CreateNode(ctx, []string{label}, []paged.Property{{Key: prop, Value: v}})
		return err
	})
}

// violation returns the ConstraintError err wraps, or nil.
func violation(err error) *index.ConstraintError {
	var ce *index.ConstraintError
	if errors.As(err, &ce) && errors.Is(err, index.ErrConstraintViolation) {
		return ce
	}
	return nil
}

// TestUniqueEquality pins the value identity of UNIQUE (task 3441 DECISION
// 4744, the current engine's propertyValueToString): integral floats equal
// integers, −0 equals 0, every NaN equals every NaN, the same inside lists,
// while 2^53+1 and the float 2^53, and the string "1" and the number 1, stay
// distinct; oversize values (D21) compare on their full encoding.
func TestUniqueEquality(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	list := func(vs ...value.PropertyValue) value.PropertyValue { return value.ListValue(vs) }
	f := value.Float64Value
	s := value.StringValue
	tests := []struct {
		name       string
		first, dup value.PropertyValue
		violates   bool
	}{
		{"int then integral float", iv(1), f(1), true},
		{"float then int", f(-7), iv(-7), true},
		{"negative zero and zero", f(math.Copysign(0, -1)), iv(0), true},
		{"NaN and NaN", f(math.NaN()), f(math.NaN()), true},
		{"list twins", list(s("a"), iv(1), f(2.5)), list(s("a"), f(1), f(2.5)), true},
		{"list of two twins", list(iv(3), iv(4)), list(f(3), f(4)), true},
		{"2^53+1 and float 2^53", iv(1<<53 + 1), f(1 << 53), false},
		{"MaxInt64 and float 2^63", iv(math.MaxInt64), f(9223372036854775808.0), false},
		{"string and number", s("1"), iv(1), false},
		{"oversize equal", s(bigA), s(bigA), true},
		{"oversize same prefix", s(bigA), s(bigC), false},
		{"bool", value.BoolValue(true), value.BoolValue(true), true},
		{"list order matters", list(iv(1), iv(2)), list(iv(2), iv(1)), false},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			label := fmt.Sprintf("UE%d", i)
			createConstraint(ctx, t, g, label, label, "k", index.ConstraintUnique, "")
			if err := createWith(ctx, g, label, "k", tc.first); err != nil {
				t.Fatalf("first value: %v", err)
			}
			err := createWith(ctx, g, label, "k", tc.dup)
			ce := violation(err)
			switch {
			case tc.violates && (ce == nil || ce.Reason != index.ReasonDuplicate):
				t.Fatalf("duplicate accepted or wrong error: %v", err)
			case !tc.violates && err != nil:
				t.Fatalf("distinct value refused: %v", err)
			}
		})
	}
}

// TestUniqueDeadCandidates proves that entries of dead versions do not
// block (D9a): after the holder is deleted, unlabelled or changes value, its
// former value can be taken; two entities of one transaction with equal
// values violate.
func TestUniqueDeadCandidates(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	createConstraint(ctx, t, g, "ud", "UD", "k", index.ConstraintUnique, "")
	ops := []struct {
		name string
		op   func(tx *paged.Tx[int, float64], id uint64) error
	}{
		{"deleted holder", func(tx *paged.Tx[int, float64], id uint64) error { return tx.DeleteNode(ctx, id) }},
		{"unlabelled holder", func(tx *paged.Tx[int, float64], id uint64) error {
			_, err := tx.RemoveLabel(ctx, id, "UD")
			return err
		}},
		{"holder changed value", func(tx *paged.Tx[int, float64], id uint64) error {
			return tx.SetNodeProperty(ctx, id, "k", value.StringValue("other"))
		}},
		{"holder removed property", func(tx *paged.Tx[int, float64], id uint64) error {
			_, err := tx.RemoveNodeProperty(ctx, id, "k")
			return err
		}},
	}
	for i, tc := range ops {
		t.Run(tc.name, func(t *testing.T) {
			v := iv(int64(100 + i))
			var id uint64
			update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
				var err error
				id, err = tx.CreateNode(ctx, []string{"UD"}, []paged.Property{{Key: "k", Value: v}})
				return err
			})
			update(ctx, t, g, func(tx *paged.Tx[int, float64]) error { return tc.op(tx, id) })
			if err := createWith(ctx, g, "UD", "k", v); err != nil {
				t.Fatalf("value of a dead holder refused: %v", err)
			}
		})
	}
	t.Run("two entities of one transaction", func(t *testing.T) {
		err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
			for range 2 {
				if _, err := tx.CreateNode(ctx, []string{"UD"}, []paged.Property{{Key: "k", Value: iv(7)}}); err != nil {
					return err
				}
			}
			return nil
		})
		if ce := violation(err); ce == nil || ce.Reason != index.ReasonDuplicate {
			t.Fatalf("err = %v, want a duplicate violation", err)
		}
	})
}

// TestUniqueConcurrentCreators proves that concurrent creators of one UNIQUE
// value commit exactly one (task 3441 DECISION 4743): goroutines race to
// create a node holding an equal value (integers and their float twins mixed)
// in rounds; in each round exactly one commits and every other fails with
// a duplicate violation, after waiting out the in-flight holder. Run under
// -race with seeded fsync latency, so commits overlap.
func TestUniqueConcurrentCreators(t *testing.T) {
	ctx := context.Background()
	g := openGraphOpts(t, &paged.Options{PageCacheBytes: 16 << 20, SyncLatency: synclatency.ForTest(t)})
	createConstraint(ctx, t, g, "uc", "UC", "k", index.ConstraintUnique, "")
	const (
		rounds  = 8
		writers = 8
	)
	for r := range rounds {
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			won  int
			errs []error
		)
		start := make(chan struct{})
		for w := range writers {
			v := iv(int64(r))
			if w%2 == 1 {
				v = value.Float64Value(float64(r))
			}
			wg.Go(func() {
				<-start
				err := createWith(ctx, g, "UC", "k", v)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					won++
				case violation(err) == nil:
					errs = append(errs, err)
				}
			})
		}
		close(start)
		wg.Wait()
		if len(errs) > 0 || won != 1 {
			t.Fatalf("round %d: %d committed (want 1), unexpected errors %v", r, won, errs)
		}
	}
	s, done := newestSnapshot(ctx, t, g)
	defer done()
	k := g.Constraints().For(index.EntityNode, labelToken(ctx, t, g, "UC"))
	if len(k) != 1 || k[0].Index == nil {
		t.Fatalf("constraint catalogue: %+v", k)
	}
	for r := range rounds {
		if got := mustSeek(ctx, t, k[0].Index, iv(int64(r)), s); len(got) != 1 {
			t.Fatalf("value %d held by %v, want one node", r, got)
		}
	}
}

// TestUniqueWaitAndRetry proves the in-flight resolution of a UNIQUE insert
// (task 3441 DECISION 4743, coordinator DECISION 4749): a creator whose value
// is held by a bounded transaction in flight waits for it; it commits when
// the holder rolls back and fails with a duplicate violation when the holder
// commits. A holder that is an explicit transaction is never waited for
// (mvcc.CommitStatus.MayWait): the creator gets the retriable conflict.
func TestUniqueWaitAndRetry(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	createConstraint(ctx, t, g, "uw", "UW", "k", index.ConstraintUnique, "")
	errAbort := errors.New("holder aborts")
	tests := []struct {
		name    string
		commit  bool
		wantErr bool
	}{
		{"holder rolls back", false, false},
		{"holder commits", true, true},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := iv(int64(i))
			created, release := make(chan struct{}), make(chan struct{})
			held := make(chan error, 1)
			go func() {
				first := true
				held <- g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
					if _, err := tx.CreateNode(ctx, []string{"UW"}, []paged.Property{{Key: "k", Value: v}}); err != nil {
						return err
					}
					if first {
						first = false
						close(created)
					}
					<-release
					if !tc.commit {
						return errAbort
					}
					return nil
				})
			}()
			<-created
			var once sync.Once
			free := func() { once.Do(func() { close(release) }) }
			defer func() { // a failing check must not leave the holder parked
				free()
				if err := <-held; err != nil && !errors.Is(err, errAbort) {
					t.Errorf("holder: %v", err)
				}
			}()
			res := make(chan error, 1)
			go func() { res <- createWith(ctx, g, "UW", "k", v) }()
			select {
			case err := <-res:
				t.Fatalf("creator did not wait for the in-flight holder: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			free()
			if err := <-held; tc.commit != (err == nil) || (!tc.commit && !errors.Is(err, errAbort)) {
				t.Fatalf("holder: %v", err)
			}
			held <- nil // for the deferred receive
			err := <-res
			if tc.wantErr {
				if ce := violation(err); ce == nil || ce.Reason != index.ReasonDuplicate {
					t.Fatalf("err = %v, want a duplicate violation", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("creator failed after the holder rolled back: %v", err)
			}
		})
	}
	t.Run("explicit holder is not waited for", func(t *testing.T) {
		holder, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Rollback(ctx) }() // ends the holder; its outcome is not under test
		if _, err := holder.CreateNode(ctx, []string{"UW"}, []paged.Property{{Key: "k", Value: iv(50)}}); err != nil {
			t.Fatal(err)
		}
		err = createWith(ctx, g, "UW", "k", iv(50))
		var c *mvcc.Conflict
		if !errors.Is(err, mvcc.ErrSerializationConflict) || !errors.As(err, &c) {
			t.Fatalf("err = %v, want a retriable *mvcc.Conflict", err)
		}
	})
}

// TestConstraintChecks proves NOT NULL and PROPERTY TYPE on the paged path
// (task 3441 DECISION 4742): CheckSet refuses a null write under NOT NULL,
// CheckEntity reports a missing property and a value of the wrong type in an
// entity's final state, and exempts what conforms or does not exist.
func TestConstraintChecks(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	createConstraint(ctx, t, g, "nn", "NN", "p", index.ConstraintNotNull, "")
	createConstraint(ctx, t, g, "ty", "TY", "p", index.ConstraintPropertyType, "INTEGER")
	c := g.Constraints()
	nn, ty := labelToken(ctx, t, g, "NN"), labelToken(ctx, t, g, "TY")
	key, ok, err := g.TokenIDs().PropertyKey(ctx, "p")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	pk := uint32(key) + 1
	if ce := violation(c.CheckSet(index.EntityNode, []uint32{nn}, pk, value.PropertyValue{}, 1)); ce == nil || ce.Reason != index.ReasonNullValue {
		t.Fatal("CheckSet accepted a null write under NOT NULL")
	}
	if err := c.CheckSet(index.EntityNode, []uint32{nn}, pk, iv(1), 1); err != nil {
		t.Fatalf("CheckSet refused a value: %v", err)
	}
	if err := c.CheckSet(index.EntityNode, []uint32{ty}, pk, value.PropertyValue{}, 1); err != nil {
		t.Fatalf("CheckSet refused null under PROPERTY TYPE: %v", err)
	}
	ids := map[string]uint64{}
	// The checks run in the transaction, on its own view, as its commit does: that would
	// refuse these nodes (rmp #4080).
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil {
			t.Errorf("Rollback: %v", err)
		}
	}()
	if err := func() error {
		mk := func(name string, labels []string, props []paged.Property) error {
			id, err := tx.CreateNode(ctx, labels, props)
			ids[name] = id
			return err
		}
		for _, n := range []struct {
			name   string
			labels []string
			props  []paged.Property
		}{
			{"nn-missing", []string{"NN"}, nil},
			{"nn-ok", []string{"NN"}, []paged.Property{{Key: "p", Value: value.StringValue("x")}}},
			{"ty-string", []string{"TY"}, []paged.Property{{Key: "p", Value: value.StringValue("x")}}},
			{"ty-int", []string{"TY"}, []paged.Property{{Key: "p", Value: iv(3)}}},
			{"ty-absent", []string{"TY"}, nil},
			{"ty-float", []string{"TY"}, []paged.Property{{Key: "p", Value: value.Float64Value(3)}}},
			{"unlabelled", nil, nil},
		} {
			if err := mk(n.name, n.labels, n.props); err != nil {
				return err
			}
		}
		return nil
	}(); err != nil {
		t.Fatal(err)
	}
	s := tx.Snapshot()
	tests := []struct {
		name string
		want index.ViolationReason // 0: conforms
	}{
		{"nn-missing", index.ReasonMissing},
		{"nn-ok", 0},
		{"ty-string", index.ReasonType},
		{"ty-int", 0},
		{"ty-absent", 0},
		{"ty-float", index.ReasonType},
		{"unlabelled", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := c.CheckEntity(ctx, index.EntityNode, ids[tc.name], s)
			ce := violation(err)
			switch {
			case tc.want == 0 && err != nil:
				t.Fatalf("conforming entity refused: %v", err)
			case tc.want != 0 && (ce == nil || ce.Reason != tc.want):
				t.Fatalf("err = %v, want reason %d", err, tc.want)
			}
		})
	}
	if err := c.CheckEntity(ctx, index.EntityNode, 1<<40, s); err != nil {
		t.Fatalf("absent entity not exempt: %v", err)
	}
}

// TestCreateConstraintOverViolatingData proves that CREATE CONSTRAINT over
// pre-existing data that violates it fails with the violation and leaves no
// constraint and no backing index (task 3444 DECISION 4951): afterwards the
// duplicate value can still be written.
func TestCreateConstraintOverViolatingData(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	tests := []struct {
		name  string
		kind  index.ConstraintKind
		typ   string
		props [][]paged.Property
	}{
		{"unique over duplicates", index.ConstraintUnique, "", [][]paged.Property{{{Key: "p", Value: iv(1)}}, {{Key: "p", Value: value.Float64Value(1)}}}},
		{"not null over a missing value", index.ConstraintNotNull, "", [][]paged.Property{{{Key: "p", Value: iv(1)}}, nil}},
		{"type over a string", index.ConstraintPropertyType, "INTEGER", [][]paged.Property{{{Key: "p", Value: value.StringValue(strings.Repeat("s", 3))}}}},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			label := fmt.Sprintf("CV%d", i)
			update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
				for _, p := range tc.props {
					if _, err := tx.CreateNode(ctx, []string{label}, p); err != nil {
						return err
					}
				}
				return nil
			})
			before := len(g.Components().Indexes.Indexed(index.EntityNode, labelToken(ctx, t, g, label)))
			_, err := g.CreateConstraint(ctx, paged.ConstraintSpec{Name: label, Token: label, PropKey: "p", Entity: record.SchemaNodes, Kind: tc.kind, TypeText: tc.typ})
			if violation(err) == nil {
				t.Fatalf("CreateConstraint over violating data: %v", err)
			}
			tok := labelToken(ctx, t, g, label)
			if k := g.Constraints().For(index.EntityNode, tok); len(k) != 0 {
				t.Fatalf("failed CREATE left constraints %+v", k)
			}
			if n := len(g.Components().Indexes.Indexed(index.EntityNode, tok)); n != before {
				t.Fatalf("failed CREATE left %d indexes (had %d)", n, before)
			}
			if err := createWith(ctx, g, label, "p", iv(1)); err != nil {
				t.Fatalf("write after the failed CREATE refused: %v", err)
			}
		})
	}
}
