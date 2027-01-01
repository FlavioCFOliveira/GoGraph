package paged_test

// Regression tests of rmp #3968: a write that failed after it logged a part of
// its change left the transaction free to commit that part. Every kind of write
// is interrupted at each point where it looks at its context; the caller
// ignores the error and commits.
//
// Layer: short.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// expiringCtx is a context that is cancelled when it has been looked at n
// times, by Err or Done: with n = 0, 1, 2, … it interrupts an operation at each
// of its cancellation points in turn, the same ones on every run.
type expiringCtx struct {
	context.Context //nolint:containedctx // it is a context
	mu              sync.Mutex
	left            int
	done            chan struct{}
}

func expireAfter(ctx context.Context, n int) *expiringCtx {
	return &expiringCtx{Context: ctx, left: n, done: make(chan struct{})}
}

// look counts one look and reports whether the context has ended.
func (c *expiringCtx) look() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.left > 0:
		c.left--
		return false
	case c.left == 0:
		c.left = -1
		close(c.done)
	}
	return true
}

func (c *expiringCtx) Done() <-chan struct{} { c.look(); return c.done }

func (c *expiringCtx) Err() error {
	if c.look() {
		return context.Canceled
	}
	return nil
}

func (c *expiringCtx) Deadline() (time.Time, bool) { return time.Time{}, false }

// store3968 is the store every kind of write runs on: nodes 1–8 keyed by their
// number, node 1 with relationships 1→2, 1→3 and 4→1; when asked for, node 5 one
// relationship short of the dense form and node 4 in it.
type store3968 struct {
	t   *testing.T
	dir string
	o   *store.Opened[int, float64]
	g   *paged.Graph[int, float64]

	id     [9]uint64 // node ids by key
	rels   []uint64  // the relationships of node 1
	dense  uint64    // a relationship from node 4, in the dense form, to node 7
	schema []uint32  // the definitions created
}

// propLong is a value that is stored in a chain of its own.
var propLong = value.StringValue(strings.Repeat("x", 6000))

// openStore3968 opens the store; dense adds the relationships of nodes 4 and 5.
func openStore3968(t *testing.T, dense bool) *store3968 {
	t.Helper()
	s := &store3968{t: t, dir: filepath.Join(t.TempDir(), "db")}
	opts := smallPaged()
	opts.NoSync = true
	o, err := store.OpenPagedCtx(t.Context(), s.dir, store.Options[int, float64]{
		Codec: codec.Int(), WeightCodec: codec.Float64Weight(), // a weight that the adjacency copies (D18)
	}, opts)
	if err != nil {
		t.Fatal(err)
	}
	s.o, s.g = o, o.Paged()
	t.Cleanup(func() {
		if s.o != nil {
			_ = s.o.CloseCtx(context.Background()) // the test already failed
		}
	})
	ctx := t.Context()
	s.update(func(tx *paged.Tx[int, float64]) error {
		for k := 1; k < len(s.id); k++ {
			id, _, err := tx.CreateKeyedNode(ctx, k, []string{"L"}, []paged.Property{{Key: "p", Value: value.Int64Value(int64(k))}})
			if err != nil {
				return err
			}
			s.id[k] = id
		}
		for _, p := range [][2]int{{1, 2}, {1, 3}, {4, 1}} {
			r, err := tx.CreateRel(ctx, s.id[p[0]], s.id[p[1]], "R", 1, []paged.Property{{Key: "w", Value: value.Int64Value(1)}})
			if err != nil {
				return err
			}
			s.rels = append(s.rels, r)
		}
		if !dense {
			return nil
		}
		tok, err := s.g.Tokens().Create(ctx, record.TokenRelType, "D")
		if err != nil {
			return err
		}
		d, _, err := s.g.Tokens().Token(ctx, record.TokenRelType, tok)
		if err != nil {
			return err
		}
		for range d.DenseThreshold {
			if _, err := tx.CreateRel(ctx, s.id[5], s.id[6], "D", 1, nil); err != nil {
				return err
			}
			if _, err := tx.CreateRel(ctx, s.id[4], s.id[6], "D", 1, nil); err != nil {
				return err
			}
		}
		s.dense, err = tx.CreateRel(ctx, s.id[4], s.id[7], "D", 1, nil)
		return err
	})
	for _, spec := range []paged.IndexSpec{
		{Name: "lp", Token: "L", PropKey: "p", Entity: record.SchemaNodes, Kind: 2},
		{Name: "mp", Token: "M", PropKey: "p", Entity: record.SchemaNodes, Kind: 2},
		{Name: "rw", Token: "R", PropKey: "w", Entity: record.SchemaRelationships, Kind: 4},
	} {
		id, err := s.g.CreateIndex(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		s.schema = append(s.schema, id)
	}
	return s
}

func (s *store3968) update(fn func(tx *paged.Tx[int, float64]) error) {
	s.t.Helper()
	if err := s.g.Update(s.t.Context(), fn); err != nil {
		s.t.Fatal(err)
	}
}

func (s *store3968) begin() *paged.Tx[int, float64] {
	s.t.Helper()
	tx, err := s.g.Begin(s.t.Context())
	if err != nil {
		s.t.Fatal(err)
	}
	return tx
}

// state is what a new transaction reads: every node with its key, labels,
// properties and relationships from both sides, and every definition.
func (s *store3968) state() string {
	s.t.Helper()
	ctx := s.t.Context()
	v, err := s.g.View(ctx)
	if err != nil {
		s.t.Fatal(err)
	}
	r, ok := v.(*paged.ReadView[int, float64])
	if !ok {
		s.t.Fatalf("View returned a %T", v)
	}
	defer r.Close()
	var b strings.Builder
	must := func(err error) {
		s.t.Helper()
		if err != nil {
			s.t.Fatal(err)
		}
	}
	for id := graph.NodeID(0); id < 64; id++ {
		exists, err := r.NodeExists(ctx, id)
		must(err)
		if !exists {
			continue
		}
		key, _, err := r.NodeKeyOf(ctx, id)
		must(err)
		labels, err := r.NodeLabelsOf(ctx, id)
		must(err)
		props, err := r.NodePropertiesOf(ctx, id)
		must(err)
		fmt.Fprintf(&b, "node %d key %d %v %v\n", id, key, labels, props)
		from, err := r.RelsFrom(ctx, id)
		must(err)
		to, err := r.RelsTo(ctx, id)
		must(err)
		for _, side := range [][]paged.BackendRel{from, to} {
			slices.SortFunc(side, func(a, b paged.BackendRel) int { return cmp.Compare(a.Handle, b.Handle) })
			for _, e := range side {
				rp, err := r.RelPropertiesOf(ctx, e.Handle)
				must(err)
				fmt.Fprintf(&b, "  %v %v\n", e, rp)
			}
			b.WriteString("  --\n")
		}
	}
	for k := range 64 {
		if id, ok, err := r.NodeIDOf(ctx, k); err != nil || ok {
			must(err)
			fmt.Fprintf(&b, "key %d -> %d\n", k, id)
		}
	}
	for id := range uint32(32) {
		if def, ok, err := s.g.Components().Schema.Committed(ctx, id); err != nil || ok {
			must(err)
			fmt.Fprintf(&b, "schema %+v\n", def)
		}
	}
	return b.String()
}

// check closes the store and checks its files.
func (s *store3968) check() {
	s.t.Helper()
	o := s.o
	s.o = nil
	if err := o.CloseCtx(s.t.Context()); err != nil {
		s.t.Fatal(err)
	}
	rep, err := storecheck.Check(s.t.Context(), storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: s.dir}, storecheck.LevelCrossRef)
	if err != nil {
		s.t.Fatalf("storecheck: %v", err)
	}
	if !rep.OK() {
		s.t.Errorf("store check after the commits: %v", rep)
	}
}

// write3968 is one kind of write. one marks a write that logs a single record:
// it is refused whole or done whole, so no interruption leaves a part of it. The
// removal of labels is one since the relationships are not counted by the labels of their
// ends (rmp #4247): the bits of the label index go with purge.
type write3968 struct {
	name  string
	one   bool
	dense bool // it needs the relationships of nodes 4 and 5
	do    func(ctx context.Context, s *store3968, tx *paged.Tx[int, float64]) error
}

func writes3968() []write3968 {
	type tx = *paged.Tx[int, float64]
	long := []paged.Property{{Key: "long", Value: propLong}, {Key: "p", Value: value.Int64Value(77)}}
	return []write3968{
		{name: "CreateNode", do: func(ctx context.Context, _ *store3968, x tx) error {
			_, err := x.CreateNode(ctx, []string{"L", "M"}, long)
			return err
		}},
		{name: "CreateKeyedNode", do: func(ctx context.Context, _ *store3968, x tx) error {
			_, _, err := x.CreateKeyedNode(ctx, 40, []string{"L"}, long)
			return err
		}},
		{name: "MergeNode", do: func(ctx context.Context, _ *store3968, x tx) error {
			_, _, err := x.MergeNode(ctx, 41)
			return err
		}},
		{name: "AddLabel", do: func(ctx context.Context, s *store3968, x tx) error {
			_, err := x.AddLabel(ctx, s.id[1], "M")
			return err
		}},
		{name: "RemoveLabel", one: true, do: func(ctx context.Context, s *store3968, x tx) error {
			_, err := x.RemoveLabel(ctx, s.id[1], "L")
			return err
		}},
		{name: "SetNodeProperty", do: func(ctx context.Context, s *store3968, x tx) error {
			return x.SetNodeProperty(ctx, s.id[1], "p", value.Int64Value(99))
		}},
		{name: "SetNodeProperty in a chain", do: func(ctx context.Context, s *store3968, x tx) error {
			return x.SetNodeProperty(ctx, s.id[1], "long", propLong)
		}},
		{name: "RemoveNodeProperty", one: true, do: func(ctx context.Context, s *store3968, x tx) error {
			_, err := x.RemoveNodeProperty(ctx, s.id[1], "p")
			return err
		}},
		{name: "DeleteNode", do: func(ctx context.Context, s *store3968, x tx) error {
			return x.DeleteNode(ctx, s.id[8])
		}},
		{name: "DetachDeleteNode", do: func(ctx context.Context, s *store3968, x tx) error {
			return x.DetachDeleteNode(ctx, s.id[1])
		}},
		{name: "CreateRel", do: func(ctx context.Context, s *store3968, x tx) error {
			_, err := x.CreateRel(ctx, s.id[2], s.id[7], "R", 5, []paged.Property{{Key: "w", Value: value.Int64Value(5)}})
			return err
		}},
		{name: "CreateRel moving the adjacency", dense: true, do: func(ctx context.Context, s *store3968, x tx) error {
			_, err := x.CreateRel(ctx, s.id[5], s.id[7], "D", 5, nil)
			return err
		}},
		{name: "DeleteRel", do: func(ctx context.Context, s *store3968, x tx) error {
			return x.DeleteRel(ctx, s.rels[0])
		}},
		{name: "SetRelWeight", do: func(ctx context.Context, s *store3968, x tx) error {
			return x.SetRelWeight(ctx, s.rels[0], 9)
		}},
		{name: "SetRelWeight in both forms", dense: true, do: func(ctx context.Context, s *store3968, x tx) error {
			return x.SetRelWeight(ctx, s.dense, 9)
		}},
		{name: "SetRelProperty", do: func(ctx context.Context, s *store3968, x tx) error {
			return x.SetRelProperty(ctx, s.rels[0], "w", value.Int64Value(9))
		}},
		{name: "RemoveRelProperty", one: true, do: func(ctx context.Context, s *store3968, x tx) error {
			_, err := x.RemoveRelProperty(ctx, s.rels[0], "w")
			return err
		}},
		{name: "AddLabels", do: func(ctx context.Context, s *store3968, x tx) error {
			_, err := x.AddLabels(ctx, s.id[1], []string{"M", "N", "O"})
			return err
		}},
		{name: "RemoveLabels", one: true, do: func(ctx context.Context, s *store3968, x tx) error {
			_, err := x.RemoveLabels(ctx, s.id[1], []string{"L", "M"})
			return err
		}},
		{name: "EditNodeProperties", do: func(ctx context.Context, s *store3968, x tx) error {
			_, _, err := x.EditNodeProperties(ctx, s.id[1], paged.PropEdit{Set: long, Replace: true})
			return err
		}},
		{name: "SetNodeProperties", do: func(ctx context.Context, s *store3968, x tx) error {
			return x.SetNodeProperties(ctx, s.id[1], long)
		}},
		{name: "EditRelProperties", do: func(ctx context.Context, s *store3968, x tx) error {
			_, _, err := x.EditRelProperties(ctx, s.rels[0], paged.PropEdit{Set: long, Remove: []string{"w"}})
			return err
		}},
		{name: "SetRelProperties", do: func(ctx context.Context, s *store3968, x tx) error {
			return x.SetRelProperties(ctx, s.rels[0], long)
		}},
		{name: "CreateSchema", do: func(ctx context.Context, s *store3968, x tx) error {
			l, err := s.g.Tokens().Create(s.t.Context(), record.TokenLabel, "L")
			if err != nil {
				return err
			}
			p, err := s.g.Tokens().Create(s.t.Context(), record.TokenPropKey, "w")
			if err != nil {
				return err
			}
			_, err = x.CreateSchema(ctx, record.SchemaDef{
				Name: "lw", Kind: record.SchemaIndex, Entity: record.SchemaNodes, SubKind: 2,
				TokenID: l, PropKeyID: p, State: record.SchemaPopulating,
			})
			return err
		}},
		{name: "SetSchemaState", one: true, do: func(ctx context.Context, s *store3968, x tx) error {
			return x.SetSchemaState(ctx, s.schema[0], record.SchemaPopulating)
		}},
		{name: "DropSchema", one: true, do: func(ctx context.Context, s *store3968, x tx) error {
			return x.DropSchema(ctx, s.schema[1])
		}},
	}
}

// TestInterruptedWriteNeverCommitsAPart interrupts each kind of write at its
// cancellation points, ignores the error and commits. Whatever the
// commit answers, the store holds what it held before; the store check of the
// closed store finds nothing.
func TestInterruptedWriteNeverCommitsAPart(t *testing.T) {
	testfw.Begin(t)
	for _, w := range writes3968() {
		t.Run(w.name, func(t *testing.T) {
			testfw.Begin(t)
			s := openStore3968(t, w.dense)
			defer s.check()
			before := s.state()
			refused, committed := 0, 0
			for n := 0; ; n += 1 + n/24 { // every point of the first 24, then ever fewer
				tx := s.begin()
				werr := w.do(expireAfter(t.Context(), n), s, tx)
				if werr == nil {
					if err := tx.Rollback(t.Context()); err != nil {
						t.Fatal(err)
					}
					break
				}
				if !errors.Is(werr, context.Canceled) {
					t.Errorf("interruption %d: %v, want context.Canceled", n, werr)
				}
				cerr := tx.Commit(t.Context())
				if cerr == nil {
					committed++
				} else {
					refused++
				}
				if after := s.state(); after != before {
					t.Fatalf("interruption %d (%v), commit %v: the store changed\nbefore:\n%s\nafter:\n%s", n, werr, cerr, before, after)
				}
			}
			t.Logf("%d interruptions refused the commit, %d left nothing", refused, committed)
			if committed == 0 {
				t.Error("no write refused before it logged anything let the transaction commit")
			}
			if (refused == 0) != w.one {
				t.Errorf("%d commits refused, want none: %t", refused, w.one)
			}
		})
	}
}

// partial makes tx hold a part of a write: relationship 2→7 is created and its
// adjacency entries are not all written. It returns the error of the write.
func (s *store3968) partial(tx *paged.Tx[int, float64]) error {
	s.t.Helper()
	for n := 0; ; n++ {
		_, err := tx.CreateRel(expireAfter(s.t.Context(), n), s.id[2], s.id[7], "R", 5, nil)
		switch {
		case err == nil:
			s.t.Fatal("no interruption left a part of the relationship")
		case errors.Is(err, record.ErrRelIncomplete):
			return err
		}
	}
}

// TestPartialWriteRefusedOnEveryWayToCommit leaves a part of a relationship in
// a transaction and ends it in each way that commits.
func TestPartialWriteRefusedOnEveryWayToCommit(t *testing.T) {
	testfw.Begin(t)
	s := openStore3968(t, false)
	defer s.check()
	before := s.state()
	ctx := t.Context()
	refused := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, paged.ErrWriteFailed) || !errors.Is(err, context.Canceled) {
			t.Errorf("commit: %v, want ErrWriteFailed and the error of the write", err)
		}
		if after := s.state(); after != before {
			t.Errorf("the store changed\nbefore:\n%s\nafter:\n%s", before, after)
		}
	}
	t.Run("CommitTS after more writes", func(t *testing.T) {
		tx := s.begin()
		_ = s.partial(tx) // ignored: the defect under test
		if _, err := tx.CreateNode(ctx, []string{"L"}, nil); !errors.Is(err, paged.ErrWriteFailed) {
			t.Errorf("a write after the partial one: %v, want ErrWriteFailed", err)
		}
		ts, err := tx.CommitTS(ctx)
		if ts != 0 {
			t.Errorf("commit timestamp %d, want 0", ts)
		}
		refused(t, err)
	})
	t.Run("Update", func(t *testing.T) {
		refused(t, s.g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
			_ = s.partial(tx) // ignored: the defect under test
			return nil
		}))
	})
	t.Run("the backend transaction", func(t *testing.T) {
		for n := 0; ; n++ {
			tx, err := s.g.BeginWrite(ctx)
			if err != nil {
				t.Fatal(err)
			}
			_, werr := tx.CreateRel(expireAfter(ctx, n), graph.NodeID(s.id[2]), graph.NodeID(s.id[7]), 5, "R", nil)
			if werr == nil {
				t.Fatal("no interruption left a part of the relationship")
			}
			if !errors.Is(werr, record.ErrRelIncomplete) {
				if err := tx.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				continue
			}
			_, err = tx.Commit(ctx)
			refused(t, err)
			return
		}
	})
	t.Run("a write that does not end", func(t *testing.T) {
		tx := s.begin()
		if err := paged.DeleteRelUnendedForTest(ctx, tx, s.rels[0]); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); !errors.Is(err, paged.ErrWriteFailed) {
			t.Errorf("commit: %v, want ErrWriteFailed", err)
		}
		if after := s.state(); after != before {
			t.Error("the store changed")
		}
	})
}

// TestPanicInAWriteNeverCommitsAPart raises a panic in a write that has logged
// a change, recovers it as a caller may, and commits.
func TestPanicInAWriteNeverCommitsAPart(t *testing.T) {
	testfw.Begin(t)
	s := openStore3968(t, false)
	defer s.check()
	before := s.state()
	tx := s.begin()
	boom := errors.New("panic in a write")
	func() {
		defer func() {
			if p := recover(); p != boom { //nolint:errorlint // identity: the panic must arrive unchanged
				t.Errorf("recovered %v, want %v", p, boom)
			}
		}()
		_ = paged.DeleteRelPanickingForTest(t.Context(), tx, s.rels[0], boom) // it panics
	}()
	if err := tx.Commit(t.Context()); !errors.Is(err, paged.ErrWriteFailed) {
		t.Errorf("commit: %v, want ErrWriteFailed", err)
	}
	if after := s.state(); after != before {
		t.Errorf("the store changed\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// TestIgnoredUniqueViolationNeverCommits ignores the violation of a UNIQUE
// constraint, whose record is written before the entry is refused.
func TestIgnoredUniqueViolationNeverCommits(t *testing.T) {
	testfw.Begin(t)
	s := openStore3968(t, false)
	defer s.check()
	ctx := t.Context()
	if _, err := s.g.CreateConstraint(ctx, paged.ConstraintSpec{
		Name: "u", Token: "L", PropKey: "p", Entity: record.SchemaNodes, Kind: index.ConstraintUnique,
	}); err != nil {
		t.Fatal(err)
	}
	before := s.state()
	for _, c := range []struct {
		name  string
		write func(tx *paged.Tx[int, float64]) error
	}{
		{"SetNodeProperty", func(tx *paged.Tx[int, float64]) error {
			return tx.SetNodeProperty(ctx, s.id[1], "p", value.Int64Value(2))
		}},
		{"CreateNode", func(tx *paged.Tx[int, float64]) error {
			_, err := tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: value.Int64Value(2)}})
			return err
		}},
		{"InsertUnique", func(tx *paged.Tx[int, float64]) error {
			return tx.InsertUnique(ctx, s.g.Constraints().Since(0, nil)[0], value.Int64Value(2), s.id[1])
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			tx := s.begin()
			if err := c.write(tx); !errors.Is(err, index.ErrConstraintViolation) {
				t.Errorf("write: %v, want ErrConstraintViolation", err)
			}
			if err := tx.Commit(ctx); !errors.Is(err, paged.ErrWriteFailed) || !errors.Is(err, index.ErrConstraintViolation) {
				t.Errorf("commit: %v, want ErrWriteFailed and the violation", err)
			}
			if after := s.state(); after != before {
				t.Errorf("the store changed\nbefore:\n%s\nafter:\n%s", before, after)
			}
		})
	}
}

// TestWriteRefusedWholeLeavesTheTransactionUsable: a write refused before it
// logged anything changes nothing; the writes before and after it commit.
func TestWriteRefusedWholeLeavesTheTransactionUsable(t *testing.T) {
	testfw.Begin(t)
	s := openStore3968(t, false)
	defer s.check()
	ctx := t.Context()
	const missing = 1 << 20
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	tx := s.begin()
	if err := tx.SetNodeProperty(ctx, s.id[1], "a", value.Int64Value(1)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		want error
		err  func() error
	}{
		{"missing node", paged.ErrNodeNotFound, func() error { return tx.SetNodeProperty(ctx, missing, "a", value.Int64Value(1)) }},
		{"missing endpoint", paged.ErrNodeNotFound, func() error {
			_, err := tx.CreateRel(ctx, s.id[1], missing, "R", 1, nil)
			return err
		}},
		{"missing relationship", paged.ErrRelNotFound, func() error { return tx.DeleteRel(ctx, missing) }},
		{"node with relationships", paged.ErrNodeHasRelationships, func() error { return tx.DeleteNode(ctx, s.id[1]) }},
		{"invalid value", record.ErrInvalidValue, func() error { return tx.SetNodeProperty(ctx, s.id[1], "a", value.PropertyValue{}) }},
		{"missing definition", record.ErrInvalidSchema, func() error { return tx.DropSchema(ctx, missing) }},
		{"ended context", context.Canceled, func() error {
			_, err := tx.CreateRel(cancelled, s.id[1], s.id[2], "R", 1, nil)
			return err
		}},
	} {
		if err := c.err(); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
	if err := tx.SetNodeProperty(ctx, s.id[1], "b", value.Int64Value(2)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit after refused writes: %v", err)
	}
	if st := s.state(); !strings.Contains(st, "a:") || !strings.Contains(st, "b:") {
		t.Errorf("the committed properties are missing:\n%s", st)
	}
}
