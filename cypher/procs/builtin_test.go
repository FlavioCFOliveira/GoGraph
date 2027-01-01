package procs_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/label"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// newManagerWithLabel creates an index.Manager with a single label index
// registered under name.
func newManagerWithLabel(t *testing.T, name string) *index.Manager {
	t.Helper()
	mgr := index.NewManager()
	lbl := label.NewIndex()
	if err := mgr.CreateIndex(name, lbl); err != nil {
		t.Fatalf("CreateIndex %q: %v", name, err)
	}
	return mgr
}

// ─────────────────────────────────────────────────────────────────────────────
// RegisterBuiltins
// ─────────────────────────────────────────────────────────────────────────────

func TestRegisterBuiltins_RegistersAll(t *testing.T) {
	t.Parallel()
	reg := procs.NewRegistry()
	procs.RegisterBuiltins(reg, nil, procs.BuiltinSources{})

	expected := []struct {
		ns   []string
		name string
	}{
		{[]string{"db"}, "indexes"},
		{[]string{"db"}, "constraints"},
		{[]string{"db"}, "labels"},
		{[]string{"db"}, "relationshipTypes"},
		{[]string{"db"}, "propertyKeys"},
		{[]string{"db", "schema"}, "visualization"},
	}
	for _, tc := range expected {
		_, err := reg.Lookup(tc.ns, tc.name)
		if err != nil {
			t.Errorf("Lookup %v.%s: %v", tc.ns, tc.name, err)
		}
	}
}

func TestRegisterBuiltins_Idempotent_Error(t *testing.T) {
	t.Parallel()
	// Calling RegisterBuiltins twice should panic on the second call because
	// the procedures are already registered. Verify it panics.
	reg := procs.NewRegistry()
	procs.RegisterBuiltins(reg, nil, procs.BuiltinSources{})
	defer func() {
		if r := recover(); r == nil {
			t.Error("expected panic on double registration, got none")
		}
	}()
	procs.RegisterBuiltins(reg, nil, procs.BuiltinSources{})
}

// ─────────────────────────────────────────────────────────────────────────────
// db.indexes()
// ─────────────────────────────────────────────────────────────────────────────

func TestDbIndexes_NilManager(t *testing.T) {
	t.Parallel()
	reg := procs.NewRegistry()
	procs.RegisterBuiltins(reg, nil, procs.BuiltinSources{})
	entry, _ := reg.Lookup([]string{"db"}, "indexes")
	rows, err := entry.Impl(context.Background(), nil)
	if err != nil {
		t.Fatalf("db.indexes() with nil mgr: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("expected 0 rows with nil manager, got %d", len(rows))
	}
}

func TestDbIndexes_WithManager(t *testing.T) {
	t.Parallel()
	mgr := newManagerWithLabel(t, "Person")
	reg := procs.NewRegistry()
	procs.RegisterBuiltins(reg, mgr, procs.BuiltinSources{})
	entry, _ := reg.Lookup([]string{"db"}, "indexes")
	rows, err := entry.Impl(context.Background(), nil)
	if err != nil {
		t.Fatalf("db.indexes(): %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(rows))
	}
	if rows[0][0] != expr.StringValue("Person") {
		t.Errorf("name = %v, want Person", rows[0][0])
	}
	if rows[0][1] != expr.StringValue("label") {
		t.Errorf("type = %v, want label", rows[0][1])
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// db.constraints()
// ─────────────────────────────────────────────────────────────────────────────

func TestDbConstraints_NilCallback(t *testing.T) {
	t.Parallel()
	reg := procs.NewRegistry()
	procs.RegisterBuiltins(reg, nil, procs.BuiltinSources{})
	entry, _ := reg.Lookup([]string{"db"}, "constraints")
	rows, err := entry.Impl(context.Background(), nil)
	if err != nil {
		t.Fatalf("db.constraints() with nil callback: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("expected 0 rows, got %d", len(rows))
	}
}

func TestDbConstraints_WithCallback(t *testing.T) {
	t.Parallel()
	callback := func() [][]expr.Value {
		return [][]expr.Value{
			{
				expr.StringValue("Person.name"),
				expr.StringValue("UNIQUE"),
				expr.StringValue("Person"),
				expr.StringValue("name"),
			},
		}
	}
	reg := procs.NewRegistry()
	procs.RegisterBuiltins(reg, nil, procs.BuiltinSources{ListConstraints: callback})
	entry, _ := reg.Lookup([]string{"db"}, "constraints")
	rows, err := entry.Impl(context.Background(), nil)
	if err != nil {
		t.Fatalf("db.constraints(): %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(rows))
	}
	if rows[0][0] != expr.StringValue("Person.name") {
		t.Errorf("name = %v, want Person.name", rows[0][0])
	}
	if rows[0][1] != expr.StringValue("UNIQUE") {
		t.Errorf("type = %v, want UNIQUE", rows[0][1])
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// db.labels()
// ─────────────────────────────────────────────────────────────────────────────

// TestDbLabels_NilClosure verifies db.labels() returns an empty result set when
// its Labels source closure is nil.
func TestDbLabels_NilClosure(t *testing.T) {
	t.Parallel()
	reg := procs.NewRegistry()
	procs.RegisterBuiltins(reg, nil, procs.BuiltinSources{})
	entry, _ := reg.Lookup([]string{"db"}, "labels")
	rows, err := entry.Impl(context.Background(), nil)
	if err != nil {
		t.Fatalf("db.labels() with nil Labels closure: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("expected 0 rows, got %d", len(rows))
	}
}

// TestDbLabels_WithClosure verifies db.labels() yields one single-column row
// per name returned by the Labels closure, in closure order. db.labels() now
// reads the labels in use on live nodes via this closure, independently of any
// index registered in the index.Manager.
func TestDbLabels_WithClosure(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		labels []string
		want   []string
	}{
		{name: "two labels", labels: []string{"Person", "Movie"}, want: []string{"Person", "Movie"}},
		{name: "single label", labels: []string{"Admin"}, want: []string{"Admin"}},
		{name: "empty slice", labels: []string{}, want: []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reg := procs.NewRegistry()
			procs.RegisterBuiltins(reg, nil, procs.BuiltinSources{
				Labels: func() []string { return tc.labels },
			})
			entry, _ := reg.Lookup([]string{"db"}, "labels")
			rows, err := entry.Impl(context.Background(), nil)
			if err != nil {
				t.Fatalf("db.labels(): %v", err)
			}
			if len(rows) != len(tc.want) {
				t.Fatalf("got %d rows, want %d", len(rows), len(tc.want))
			}
			for i, want := range tc.want {
				if len(rows[i]) != 1 {
					t.Fatalf("row %d width = %d, want 1", i, len(rows[i]))
				}
				if rows[i][0] != expr.StringValue(want) {
					t.Errorf("row %d = %v, want %q", i, rows[i][0], want)
				}
			}
		})
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// db.relationshipTypes() / db.propertyKeys() / db.schema.visualization()
// ─────────────────────────────────────────────────────────────────────────────

func TestDbRelationshipTypes_Empty(t *testing.T) {
	t.Parallel()
	reg := procs.NewRegistry()
	procs.RegisterBuiltins(reg, nil, procs.BuiltinSources{})
	entry, _ := reg.Lookup([]string{"db"}, "relationshipTypes")
	rows, err := entry.Impl(context.Background(), nil)
	if err != nil || len(rows) != 0 {
		t.Errorf("db.relationshipTypes(): got rows=%v err=%v", rows, err)
	}
}

func TestDbRelationshipTypes_WithClosure(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		types []string
		want  []string
	}{
		{name: "two types", types: []string{"KNOWS", "LIKES"}, want: []string{"KNOWS", "LIKES"}},
		{name: "single type", types: []string{"REL"}, want: []string{"REL"}},
		{name: "empty slice", types: []string{}, want: []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reg := procs.NewRegistry()
			procs.RegisterBuiltins(reg, nil, procs.BuiltinSources{
				RelationshipTypes: func() []string { return tc.types },
			})
			entry, _ := reg.Lookup([]string{"db"}, "relationshipTypes")
			rows, err := entry.Impl(context.Background(), nil)
			if err != nil {
				t.Fatalf("db.relationshipTypes(): %v", err)
			}
			if len(rows) != len(tc.want) {
				t.Fatalf("got %d rows, want %d", len(rows), len(tc.want))
			}
			for i, want := range tc.want {
				if len(rows[i]) != 1 {
					t.Fatalf("row %d width = %d, want 1", i, len(rows[i]))
				}
				if rows[i][0] != expr.StringValue(want) {
					t.Errorf("row %d = %v, want %q", i, rows[i][0], want)
				}
			}
		})
	}
}

func TestDbPropertyKeys_Empty(t *testing.T) {
	t.Parallel()
	reg := procs.NewRegistry()
	procs.RegisterBuiltins(reg, nil, procs.BuiltinSources{})
	entry, _ := reg.Lookup([]string{"db"}, "propertyKeys")
	rows, err := entry.Impl(context.Background(), nil)
	if err != nil || len(rows) != 0 {
		t.Errorf("db.propertyKeys(): got rows=%v err=%v", rows, err)
	}
}

func TestDbPropertyKeys_WithClosure(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		keys []string
		want []string
	}{
		{name: "two keys", keys: []string{"name", "age"}, want: []string{"name", "age"}},
		{name: "single key", keys: []string{"score"}, want: []string{"score"}},
		{name: "empty slice", keys: []string{}, want: []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reg := procs.NewRegistry()
			procs.RegisterBuiltins(reg, nil, procs.BuiltinSources{
				PropertyKeys: func() []string { return tc.keys },
			})
			entry, _ := reg.Lookup([]string{"db"}, "propertyKeys")
			rows, err := entry.Impl(context.Background(), nil)
			if err != nil {
				t.Fatalf("db.propertyKeys(): %v", err)
			}
			if len(rows) != len(tc.want) {
				t.Fatalf("got %d rows, want %d", len(rows), len(tc.want))
			}
			for i, want := range tc.want {
				if len(rows[i]) != 1 {
					t.Fatalf("row %d width = %d, want 1", i, len(rows[i]))
				}
				if rows[i][0] != expr.StringValue(want) {
					t.Errorf("row %d = %v, want %q", i, rows[i][0], want)
				}
			}
		})
	}
}

// TestDbSchemaVisualization pins the row the procedure builds from the schema graph of
// its source (rmp #3271): one, also for an empty graph, with virtual entities whose ids no
// stored entity has.
func TestDbSchemaVisualization(t *testing.T) {
	testfw.Begin(t)
	failure := errors.New("source failed")
	node := func(id int64, label string) expr.Value {
		return expr.NodeValue{ID: uint64(id), Labels: []string{label}, Properties: expr.MapValue{"name": expr.StringValue(label)}}
	}
	rel := func(id, from, to int64, typ string) expr.Value {
		return expr.RelationshipValue{ID: uint64(id), StartID: uint64(from), EndID: uint64(to), Type: typ, Properties: expr.MapValue{}}
	}
	type graph = func(context.Context) ([]string, [][3]string, error)
	for _, tc := range []struct {
		name  string
		graph graph
		want  [][]expr.Value
		err   error
	}{
		{"no source", nil, nil, nil},
		{"empty graph", func(context.Context) ([]string, [][3]string, error) { return nil, nil, nil },
			[][]expr.Value{{expr.ListValue{}, expr.ListValue{}}}, nil},
		{"two labels", func(context.Context) ([]string, [][3]string, error) {
			return []string{"A", "B"}, [][3]string{{"A", "R", "B"}, {"B", "S", "B"}}, nil
		}, [][]expr.Value{{
			expr.ListValue{node(-1, "A"), node(-2, "B")},
			expr.ListValue{rel(-1, -1, -2, "R"), rel(-2, -2, -2, "S")},
		}}, nil},
		{"failure", func(context.Context) ([]string, [][3]string, error) { return nil, nil, failure }, nil, failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			reg := procs.NewRegistry()
			procs.RegisterBuiltins(reg, nil, procs.BuiltinSources{SchemaGraph: tc.graph})
			entry, _ := reg.Lookup([]string{"db", "schema"}, "visualization")
			rows, err := entry.Impl(t.Context(), nil)
			if !errors.Is(err, tc.err) || !reflect.DeepEqual(rows, tc.want) {
				t.Errorf("rows %v, %v, want %v, %v", rows, err, tc.want, tc.err)
			}
		})
	}
}
