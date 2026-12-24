package exec

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// initPanics is an operator whose Init panics, and whose Close does too.
type initPanics struct {
	Operator
	closed int
}

func (o *initPanics) Init(context.Context) error { panic("init") }
func (o *initPanics) Close() error               { o.closed++; panic("close") }

// TestRunClosesTheTreeWhenInitPanics pins that a panic of Init closes what Init opened
// and is not replaced by one of Close (rmp #4016).
func TestRunClosesTheTreeWhenInitPanics(t *testing.T) {
	testfw.Begin(t)
	op := &initPanics{}
	func() {
		defer func() {
			if p := recover(); p != "init" {
				t.Errorf("Run left with panic %v, want the one of Init", p)
			}
		}()
		Run(t.Context(), op, nil)
	}()
	if op.closed != 1 {
		t.Errorf("the tree was closed %d times", op.closed)
	}
}
