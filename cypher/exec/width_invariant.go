//go:build gograph_invariants

package exec

// width_invariant.go — in a build with the tag gograph_invariants, every operator is
// checked to emit rows of the width the plan gives it (internal/widthseam, rmp #4023).

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/internal/widthseam"
)

func init() {
	widthseam.Register(func(op any, width int, node string, profiled bool) any {
		o, ok := op.(Operator)
		if !ok {
			return op
		}
		return checkWidth(o, declaredWidth{width: width, node: node, checkOnly: !profiled})
	})
}

// declaredWidth is the number of columns the plan node node gives its rows.
type declaredWidth struct {
	width int
	node  string
	// checkOnly says that nobody asked for the measurements of the wrapper.
	checkOnly bool
}

// checksOnly reports whether op is wrapped for the check alone, so that a plan renders it
// as it renders an operator without a wrapper.
func checksOnly(op Operator) bool {
	switch w := op.(type) {
	case *profiledWidthOp:
		return w.declared.checkOnly
	case *profiledWidthChunkOp:
		return w.declared.checkOnly
	case *profiledWidthNodeIDOp:
		return w.declared.checkOnly
	}
	return false
}

func (d declaredWidth) check(op Operator, got int) error {
	if got == d.width {
		return nil
	}
	return fmt.Errorf("exec: invariant: %T emits rows of %d columns, the plan node %s has %d", op, got, d.node, d.width)
}

// checkWidth wraps op as [Profiler.Wrap] does, so a plan keeps its shape. An operator that
// is wrapped already was checked for the node that built it. The wrappers are named like those
// of the profiler, which the censuses of the operators leave out.
func checkWidth(op Operator, d declaredWidth) Operator {
	if _, wrapped := op.(profiledNode); wrapped {
		return op
	}
	cp, columnar := op.(ChunkProducer)
	if !columnar {
		return &profiledWidthOp{profiledOp{inner: op}, d}
	}
	c := profiledWidthChunkOp{profiledChunkOp{profiledOp{inner: cp}, cp}, d}
	if _, nodeIDs := cp.(NodeIDColumnProducer); nodeIDs {
		return &profiledWidthNodeIDOp{c}
	}
	return &c
}

type profiledWidthOp struct {
	profiledOp
	declared declaredWidth
}

func (w *profiledWidthOp) Next(out *Row) (bool, error) {
	ok, err := w.profiledOp.Next(out)
	if ok && err == nil {
		err = w.declared.check(w.inner, len(*out))
	}
	return ok && err == nil, err
}

type profiledWidthChunkOp struct {
	profiledChunkOp
	declared declaredWidth
}

func (w *profiledWidthChunkOp) Next(out *Row) (bool, error) {
	ok, err := w.profiledChunkOp.Next(out)
	if ok && err == nil {
		err = w.declared.check(w.inner, len(*out))
	}
	return ok && err == nil, err
}

func (w *profiledWidthChunkOp) FillChunk(dst *Chunk, maxRows int) (int, error) {
	n, err := w.profiledChunkOp.FillChunk(dst, maxRows)
	if n > 0 && err == nil {
		err = w.declared.check(w.inner, dst.NumCols())
	}
	return n, err
}

type profiledWidthNodeIDOp struct{ profiledWidthChunkOp }

func (w *profiledWidthNodeIDOp) nodeIDColumnProducer() {}

var (
	_ profiledNode         = (*profiledWidthOp)(nil)
	_ profiledNode         = (*profiledWidthChunkOp)(nil)
	_ NodeIDColumnProducer = (*profiledWidthNodeIDOp)(nil)
)
