package perf

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// RunContext is the shared state of one run: the round counter, the
// properties of the current round, the long-lived states opened by state
// tasks, and the registered inputs. The engine creates one per Engine.Run.
//
// A RunContext is safe for concurrent use. Round and property reads are
// lock-free (an immutable per-round snapshot behind an atomic pointer); state
// and input access takes a mutex, so tasks should fetch states in Setup or
// once per execution, not in an inner loop.
type RunContext struct {
	plan  *Plan
	sink  Sink
	round atomic.Int64
	props atomic.Pointer[map[string]value]

	mu     sync.Mutex
	states map[*stateID]io.Closer
	order  []*stateID
	inputs []Input
}

func newRunContext(p *Plan, sink Sink) *RunContext {
	rc := &RunContext{plan: p, sink: sink, states: make(map[*stateID]io.Closer)}
	rc.setRound(0)
	return rc
}

// setRound publishes round r and its property snapshot.
func (rc *RunContext) setRound(r int64) {
	snap := make(map[string]value, len(rc.plan.props))
	for name := range rc.plan.props {
		vals := rc.plan.props[name].vals
		snap[name] = vals[int(r%int64(len(vals)))]
	}
	rc.props.Store(&snap)
	rc.round.Store(r)
}

// Round returns the current round, starting at 0.
func (rc *RunContext) Round() int { return int(rc.round.Load()) }

func (rc *RunContext) prop(name string, kind Kind) (value, error) {
	v, ok := (*rc.props.Load())[name]
	if !ok {
		return value{}, fmt.Errorf("%w: property %q is not declared", ErrUnknownProperty, name)
	}
	if v.kind != kind {
		return value{}, fmt.Errorf("%w: property %q is %s, not %s", ErrInvalidValue, name, v.kind, kind)
	}
	return v, nil
}

// PropInt returns the current round's value of an int property.
func (rc *RunContext) PropInt(name string) (int64, error) {
	v, err := rc.prop(name, KindInt)
	return v.i, err
}

// PropFloat returns the current round's value of a float property.
func (rc *RunContext) PropFloat(name string) (float64, error) {
	v, err := rc.prop(name, KindFloat)
	return v.f, err
}

// PropDuration returns the current round's value of a duration property.
func (rc *RunContext) PropDuration(name string) (time.Duration, error) {
	v, err := rc.prop(name, KindDuration)
	return v.d, err
}

// PropStr returns the current round's value of a string property.
func (rc *RunContext) PropStr(name string) (string, error) {
	v, err := rc.prop(name, KindString)
	return v.s, err
}

// PropBool returns the current round's value of a bool property.
func (rc *RunContext) PropBool(name string) (bool, error) {
	v, err := rc.prop(name, KindBool)
	return v.b, err
}

// Seed returns the run's seed, the uint64 value of the seed property in the
// current round. It fails when the script does not set the property.
func (rc *RunContext) Seed() (uint64, error) {
	v, err := rc.PropStr(PropSeed)
	if err != nil {
		return 0, err
	}
	if v == "" {
		return 0, fmt.Errorf("%w: property %q is not set", ErrInvalidValue, PropSeed)
	}
	return strconv.ParseUint(v, 10, 64)
}

// Sink returns the sink the run streams its records to, so that report tasks
// can render views over the records it keeps.
func (rc *RunContext) Sink() Sink { return rc.sink }

// Annotate forwards a run fact to the sink when it implements Annotator, and
// does nothing otherwise.
func (rc *RunContext) Annotate(key string, value any) error {
	if a, ok := rc.sink.(Annotator); ok {
		return a.Annotate(key, value)
	}
	return nil
}

// RegisterInput adds an input that ResetInputs rewinds. Inputs are rewound in
// registration order and survive ResetSystem, which resets system state, not
// workload inputs.
func (rc *RunContext) RegisterInput(in Input) {
	rc.mu.Lock()
	rc.inputs = append(rc.inputs, in)
	rc.mu.Unlock()
}

func (rc *RunContext) rewindInputs() error {
	rc.mu.Lock()
	inputs := append([]Input(nil), rc.inputs...)
	rc.mu.Unlock()
	var errs []error
	for _, in := range inputs {
		if err := in.Rewind(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (rc *RunContext) putState(id *stateID, v io.Closer) error {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if _, ok := rc.states[id]; ok {
		return fmt.Errorf("%w: %q", ErrStateExists, id.name)
	}
	rc.states[id] = v
	rc.order = append(rc.order, id)
	return nil
}

func (rc *RunContext) state(id *stateID) (io.Closer, bool) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	v, ok := rc.states[id]
	return v, ok
}

func (rc *RunContext) closeState(id *stateID) error {
	rc.mu.Lock()
	v, ok := rc.states[id]
	if ok {
		delete(rc.states, id)
		if i := indexOf(rc.order, id); i >= 0 {
			rc.order = append(rc.order[:i], rc.order[i+1:]...)
		}
	}
	rc.mu.Unlock()
	if !ok {
		return nil
	}
	if err := v.Close(); err != nil {
		return fmt.Errorf("perf: close state %q: %w", id.name, err)
	}
	return nil
}

func indexOf(ids []*stateID, id *stateID) int {
	for i, x := range ids {
		if x == id {
			return i
		}
	}
	return -1
}

// closeAll closes every state in reverse open order and, when erase is set,
// erases each closed state that implements Eraser. It attempts every state and
// joins the errors.
func (rc *RunContext) closeAll(erase bool) error {
	rc.mu.Lock()
	order := rc.order
	states := rc.states
	rc.order = nil
	rc.states = make(map[*stateID]io.Closer)
	rc.mu.Unlock()

	var errs []error
	for i := len(order) - 1; i >= 0; i-- {
		id := order[i]
		v := states[id]
		if err := v.Close(); err != nil {
			errs = append(errs, fmt.Errorf("perf: close state %q: %w", id.name, err))
		}
		if e, ok := v.(Eraser); ok && erase {
			if err := e.Erase(); err != nil {
				errs = append(errs, fmt.Errorf("perf: erase state %q: %w", id.name, err))
			}
		}
	}
	return errors.Join(errs...)
}
