package exec_test

// eager_3927_test.go — the error of an Eager's drain is never lost (rmp #3927).

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// failingChild fails in its first Next; closeErr is what its Close returns.
type failingChild struct{ nextErr, closeErr error }

func (c *failingChild) Init(context.Context) error   { return nil }
func (c *failingChild) Next(*exec.Row) (bool, error) { return false, c.nextErr }
func (c *failingChild) Close() error                 { return c.closeErr }

// TestEagerDrainErrorIsGivenOnce_3927: the error of the drain reaches the caller once,
// through the first of Next, Close and a second Init.
func TestEagerDrainErrorIsGivenOnce_3927(t *testing.T) {
	testfw.Begin(t)
	errDrain, errClose := errors.New("drain"), errors.New("close")
	var row exec.Row
	next := func(op exec.Operator) error { _, err := op.Next(&row); return err }
	reinit := func(op exec.Operator) error { return op.Init(context.Background()) }
	shut := func(op exec.Operator) error { return op.Close() }
	for _, c := range []struct {
		name  string
		limit bool
		steps []func(exec.Operator) error
		want  []error
	}{
		{"Next, then Close", false, []func(exec.Operator) error{next, shut}, []error{errDrain, errClose}},
		{"Close alone", false, []func(exec.Operator) error{shut, shut}, []error{errDrain, errClose}},
		{"second Init", false, []func(exec.Operator) error{reinit, shut}, []error{errDrain, errClose}},
		{"LIMIT 0, Close", true, []func(exec.Operator) error{next, shut}, []error{nil, errDrain}},
		{"LIMIT 0, second Init", true, []func(exec.Operator) error{next, reinit, shut}, []error{nil, errDrain, errClose}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var op exec.Operator = exec.NewEager(&failingChild{errDrain, errClose}, 0)
			if c.limit {
				l, err := exec.NewLimit(op, 0)
				if err != nil {
					t.Fatal(err)
				}
				op = l
			}
			if err := op.Init(context.Background()); err != nil {
				t.Fatalf("Init: %v", err)
			}
			for i, step := range c.steps {
				if err := step(op); !errors.Is(err, c.want[i]) || (err == nil) != (c.want[i] == nil) {
					t.Fatalf("step %d: %v, want %v", i, err, c.want[i])
				}
			}
		})
	}
}
