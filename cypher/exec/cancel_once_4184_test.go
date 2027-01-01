package exec

// cancel_once_4184_test.go — the context of a statement is asked for its error once for each
// row, where the row comes from, and no operator above turns that error into an end of the
// rows (rmp #4184). The group key of a row is not allocated again (rmp #4187).
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// askedCtx counts the questions for its error, which fail sets as a failed read does: Done
// stays open.
type askedCtx struct {
	context.Context //nolint:containedctx // it is a context
	asked           int
	failed          error
}

func (c *askedCtx) Err() error { c.asked++; return c.failed }

var errRead4184 = errors.New("torn page")

func column4184(row Row) (expr.Value, error) { return row[0], nil }

func project4184(t *testing.T, child Operator, eval func(Row) (expr.Value, error)) *Project {
	t.Helper()
	p, err := NewProject(child, []ProjectionItem{{Alias: "v", Eval: eval}})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestContextAskedOncePerRow_4184 drives ten operators over a scan, through the result set
// and column by column.
func TestContextAskedOncePerRow_4184(t *testing.T) {
	testfw.Begin(t).Parallel()
	const rows = 1000
	yes := func(Row) (expr.Value, error) { return expr.BoolValue(true), nil }
	for _, columnar := range []bool{false, true} {
		var op Operator = NewAllNodesScan(idWalker{n: rows})
		for range 4 {
			op = project4184(t, NewFilter(op, yes), column4184)
		}
		skip, err := NewSkip(op, 1)
		if err != nil {
			t.Fatal(err)
		}
		limit, err := NewLimit(skip, 2*rows)
		if err != nil {
			t.Fatal(err)
		}
		ctx := &askedCtx{Context: t.Context()}
		got := 0
		if columnar {
			put := func(row Row, dst *Chunk, col int) error { dst.PutValue(col, row[0]); return nil }
			cp, err := NewColumnarProject(limit, []ProjectionItem{{Alias: "v", Eval: column4184}}, []ColumnFiller{put})
			if err != nil {
				t.Fatal(err)
			}
			if err := cp.Init(ctx); err != nil {
				t.Fatal(err)
			}
			if got, err = cp.FillChunk(cp.NewOutputChunk(2*rows), 2*rows); err != nil {
				t.Fatal(err)
			}
			if err := cp.Close(); err != nil {
				t.Fatal(err)
			}
		} else {
			rs := Run(ctx, limit, []string{"v"})
			for rs.Next() {
				got++
			}
			if err := errors.Join(rs.Err(), rs.Close()); err != nil {
				t.Fatal(err)
			}
		}
		if got != rows-1 {
			t.Fatalf("%d rows, want %d", got, rows-1)
		}
		// Besides the rows: the starts, and one question of each operator at the end.
		if ctx.asked > rows+20 {
			t.Errorf("columnar %v: asked %d times for %d rows", columnar, ctx.asked, rows)
		}
	}
}

// quietSource gives n rows and does not look at the context, so that what stands above it
// has to.
type quietSource struct{ n, next int }

func (s *quietSource) Init(context.Context) error { s.next = 0; return nil }
func (s *quietSource) Close() error               { return nil }
func (s *quietSource) Next(out *Row) (bool, error) {
	if s.next == s.n {
		return false, nil
	}
	*out = Row{expr.IntegerValue(s.next)}
	s.next++
	return true, nil
}

// TestFailedReadIsNoEndOfRows_4184: a read of the last row fails behind a value. Every
// operator that relies on its child ends with that error.
func TestFailedReadIsNoEndOfRows_4184(t *testing.T) {
	testfw.Begin(t).Parallel()
	const rows = 5
	for name, build := range map[string]func(failing Operator) Operator{
		"Filter":  func(op Operator) Operator { return op },
		"Project": func(op Operator) Operator { return project4184(t, op, column4184) },
		"Limit": func(op Operator) Operator {
			l, err := NewLimit(op, rows-1)
			if err != nil {
				t.Fatal(err)
			}
			return l
		},
		"Skip": func(op Operator) Operator {
			s, err := NewSkip(op, 1)
			if err != nil {
				t.Fatal(err)
			}
			return s
		},
		"UnionAll left":  func(op Operator) Operator { return NewUnionAll(op, &quietSource{n: 1}) },
		"UnionAll right": func(op Operator) Operator { return NewUnionAll(&quietSource{n: 1}, op) },
		"EntityCheck":    func(op Operator) Operator { return NewEntityCheck(op, nil) },
	} {
		ctx := &askedCtx{Context: t.Context()}
		fail := func(row Row) (expr.Value, error) {
			// The value could not be read: a stand-in, which drops the last rows.
			if v, _ := row[0].(expr.IntegerValue); v >= rows-2 {
				ctx.failed = errRead4184
				return expr.Null, nil
			}
			return expr.BoolValue(true), nil
		}
		op := build(NewFilter(&quietSource{n: rows}, fail))
		if err := op.Init(ctx); err != nil {
			t.Fatal(err)
		}
		var err error
		for ok := true; ok && err == nil; {
			var row Row
			ok, err = op.Next(&row)
		}
		if !errors.Is(err, errRead4184) {
			t.Errorf("%s: the rows ended with %v, want the failure", name, err)
		}
	}

	// The predicate of a column filter, over a source of batches.
	ctx := &askedCtx{Context: t.Context()}
	cf := NewColumnarFilter(&partialSource{n: rows, size: rows}, func(Row) (expr.Value, error) {
		ctx.failed = errRead4184
		return expr.Null, nil
	}, nil)
	if err := cf.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := cf.FillChunk(cf.NewOutputChunk(16), 16); !errors.Is(err, errRead4184) {
		t.Errorf("ColumnarFilter: %d rows and %v, want the failure", n, err)
	}

	// A limit that is reached does not ask its child again.
	ctx = &askedCtx{Context: t.Context()}
	limit, err := NewLimit(&quietSource{n: rows}, 1)
	if err != nil {
		t.Fatal(err)
	}
	rs := Run(ctx, limit, []string{"v"})
	if !rs.Next() {
		t.Fatal(rs.Err())
	}
	ctx.failed = errRead4184
	if rs.Next() || !errors.Is(rs.Err(), errRead4184) {
		t.Errorf("reached Limit: %v, want the failure", rs.Err())
	}
}

// TestCancelledMidway_4184 cancels each kind of operator between two rows. The next pull
// ends with the error.
func TestCancelledMidway_4184(t *testing.T) {
	testfw.Begin(t).Parallel()
	const rows = 50
	scan := func() Operator { return NewAllNodesScan(idWalker{n: rows}) }
	yes := func(Row) (expr.Value, error) { return expr.BoolValue(true), nil }
	sorted, err := NewSort(scan(), []SortKey{{Ascending: true}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for name, op := range map[string]Operator{
		"scan":     scan(),
		"Filter":   NewFilter(scan(), yes),
		"Project":  project4184(t, scan(), column4184),
		"stack":    project4184(t, NewFilter(project4184(t, scan(), column4184), yes), column4184),
		"UnionAll": NewUnionAll(scan(), scan()),
		"Distinct": NewDistinct(scan(), 0),
		"Eager":    project4184(t, NewEager(scan(), 0), column4184),
		"Sort":     project4184(t, sorted, column4184),
		"grouping": project4184(t, aggregate4187(t, scan()), column4184),
		"relationships": NewFilter(NewDirectedRelationshipTypeScan(&RelIndexScanConfig{
			Fetch: func() []RelIndexHit { return make([]RelIndexHit, rows) },
		}), yes),
	} {
		ctx, cancel := context.WithCancel(t.Context())
		if err := op.Init(ctx); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var row Row
		for range 3 {
			if ok, err := op.Next(&row); !ok || err != nil {
				t.Fatalf("%s: %v %v", name, ok, err)
			}
		}
		cancel()
		if ok, err := op.Next(&row); ok || !errors.Is(err, context.Canceled) {
			t.Errorf("%s: %v %v after the cancellation", name, ok, err)
		}
		if err := op.Close(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func aggregate4187(t *testing.T, child Operator) *EagerAggregation {
	t.Helper()
	op, err := NewEagerAggregation(child, []int{0}, []funcs.AggregatorFactory{funcs.NewCountAgg()}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return op
}

// overwriting gives rows in one buffer, which it writes over for each row.
type overwriting struct {
	n, next int
	buf     Row
}

func (s *overwriting) Init(context.Context) error { s.next, s.buf = 0, make(Row, 2); return nil }
func (s *overwriting) Close() error               { return nil }
func (s *overwriting) Next(out *Row) (bool, error) {
	if s.next == s.n {
		clear(s.buf)
		return false, nil
	}
	s.buf[0], s.buf[1] = expr.StringValue(fmt.Sprint("group ", s.next%3)), expr.IntegerValue(s.next)
	*out = s.buf
	s.next++
	return true, nil
}

// TestGroupKeysCopiedOnce_4187: a row of a known group allocates nothing, and a group keeps
// its own key when the child writes over the row.
func TestGroupKeysCopiedOnce_4187(t *testing.T) {
	testfw.Begin(t)
	op := aggregate4187(t, &overwriting{n: 30})
	rows, err := Drain(t.Context(), op)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(rows); got != `[["group 0" 10] ["group 1" 10] ["group 2" 10]]` {
		t.Errorf("groups %s", got)
	}

	op = aggregate4187(t, &overwriting{n: 1})
	if err := op.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = op.Close() }()
	op.groups = map[uint64][]*groupEntry{}
	row := Row{expr.StringValue("group"), expr.IntegerValue(1)}
	first, err := op.getOrCreate(row)
	if err != nil {
		t.Fatal(err)
	}
	if n := testing.AllocsPerRun(100, func() {
		if e, err := op.getOrCreate(row); err != nil || e != first {
			t.Error("another group", err)
		}
	}); n != 0 {
		t.Errorf("%v allocations for a row of a known group", n)
	}
}
