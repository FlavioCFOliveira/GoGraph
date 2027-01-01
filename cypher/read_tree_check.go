package cypher

// read_tree_check.go — an engine that compares its kept trees with new builds ([planseam.CheckKeptTrees],
// docs/design-plan-reuse.md section 9). Only tests switch it on: the openCypher TCK runs with it.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/planseam"
)

// errTreeDiffers is the failure of a statement whose kept tree gives other rows than a new build.
var errTreeDiffers = errors.New("cypher: a kept operator tree gives other rows than a new build")

// checkTree runs the statement of entry at snap through a kept tree that has just served other
// parameters, and through a new build, and returns errTreeDiffers when their rows, the order of
// the rows or their errors are not the same. It does nothing when no kept tree serves the
// statement.
func (e *Engine) checkTree(ctx context.Context, entry *planCacheEntry, params map[string]expr.Value, now time.Time, streamed bool, snap *lpg.Snapshot, mem *memtrack.Stmt) error {
	run := func(kept bool, params map[string]expr.Value) (rows []string, used bool, err error) {
		life := stmtLife{g: e.g}
		life.borrow(snap)
		defer life.release()
		var op exec.Operator
		var cols []string
		if kept {
			t, terr := e.treeFor(ctx, entry, params, now, streamed, &life, mem)
			if t == nil {
				return nil, false, terr
			}
			op, cols = t.op, t.cols
		} else {
			op, cols, err = e.buildReadPhysicalNotes(ctx, entry, entry.plan, params, newNowAwareRegistry(e.reg, now), nil, snap, nil, nil, nil, streamed, &life)
			if err != nil {
				return nil, true, err
			}
		}
		rows, err = treeRows(life.ctx, op, cols)
		if err == nil {
			err = life.check()
		}
		life.endTree(err == nil)
		return rows, true, err
	}
	_, _, _ = run(true, otherValues(params)) // what it leaves behind must not show below
	got, used, gerr := run(true, params)
	if !used {
		return nil // built as always; an error comes again there
	}
	want, _, werr := run(false, params)
	if ctx.Err() != nil {
		return nil //nolint:nilerr // the statement was cancelled, at another row in each run: nothing to compare
	}
	planseam.KeptTreeChecks.Add(1)
	if fmt.Sprint(gerr) != fmt.Sprint(werr) || !slices.Equal(got, want) {
		return fmt.Errorf("%w: %d rows (%v), a new build %d (%v)", errTreeDiffers, len(got), gerr, len(want), werr) //nolint:errorlint // gerr and werr are compared values, either may be nil; errTreeDiffers is the cause
	}
	return nil
}

// treeRows runs op as a Result does, by chunks when it fills them, and returns its rows as text.
func treeRows(ctx context.Context, op exec.Operator, cols []string) (rows []string, err error) {
	rs := exec.Run(ctx, op, cols)
	defer func() { err = errors.Join(err, rs.Close()) }()
	add := func(row []expr.Value) {
		boxEntityCells(row)
		rows = append(rows, fmt.Sprintf("%#v", row))
	}
	cp, chunked := rs.ColumnarProducer()
	if !chunked || len(cols) == 0 {
		for rs.Next() {
			add(rs.Row())
		}
		return rows, rs.Err()
	}
	const size = 32
	chunk := cp.NewOutputChunk(size)
	for {
		chunk.Reset()
		n, ferr := cp.FillChunk(chunk, size)
		for i := range n {
			add(chunk.BoxRow(i, nil))
		}
		if ferr != nil {
			return rows, ferr
		}
		if !chunk.TakePartial() && n < size {
			return rows, ctx.Err()
		}
	}
}

// otherValues returns params with another value of the same kind for each number, string and
// truth value.
func otherValues(params map[string]expr.Value) map[string]expr.Value {
	out := make(map[string]expr.Value, len(params))
	for k, v := range params {
		switch x := v.(type) {
		case expr.IntegerValue:
			v = x + 1
		case expr.FloatValue:
			v = x + 1
		case expr.StringValue:
			v = x + "~"
		case expr.BoolValue:
			v = !x
		}
		out[k] = v
	}
	return out
}
