package indexes

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// The bit-sliced index is on Other.v, a label and property no other index of the family
// covers, so that only it can serve the query.
const (
	bsiName      = "other_v_bsi"
	bsiCreate    = "CREATE INDEX " + bsiName + " FOR (n:" + labelOther + ") ON (n." + propV + ") OPTIONS {indexType: 'bsi'}"
	bsiDrop      = "DROP INDEX " + bsiName
	bsiAggregate = "MATCH (n:" + labelOther + ") WHERE n." + propV + " >= $lo AND n." + propV + " <= $hi " +
		"RETURN count(n." + propV + ") AS c, sum(n." + propV + ") AS s, min(n." + propV + ") AS lo, max(n." + propV + ") AS hi"
	// bsiOperator is the operator of a plan that reads the aggregates from the index.
	bsiOperator = "NodeIndexAggregation"
)

// graph/index/bsi holds the definition of the index, which the planner looks up for every
// execution. The paged engine reads the values, and computes the sums, in store/index:
// the bit slices of graph/index/bsi are not on the measured path.
var bsiPackages = []string{"cypher", "graph/index/bsi", "store/index"}

// bsiAnswer is the one row of bsiAggregate; lo and hi are null when count is 0.
type bsiAnswer struct {
	count, sum, lo, hi int64
}

func (a bsiAnswer) digest() uint64 {
	var d uint64
	for _, x := range []int64{a.count, a.sum, a.lo, a.hi} {
		d = mix(d ^ uint64(x)) //nolint:gosec // G115: a bit pattern
	}
	return d
}

// bsiAnswers computes the naive answer of the aggregate over each range of s.ranges.
func (s *state) bsiAnswers() {
	for q := range s.ranges {
		r, a := s.ranges[q], &s.expBSI[q]
		for i, v := range s.v {
			if s.item[i] || v < r.lo || v > r.hi {
				continue
			}
			if a.count == 0 || v < a.lo {
				a.lo = v
			}
			if a.count == 0 || v > a.hi {
				a.hi = v
			}
			a.count++
			a.sum += v
		}
	}
}

// exec runs a schema statement to its end.
func (s *state) exec(ctx context.Context, stmt string) error {
	res, err := s.eng.RunInTx(ctx, stmt, nil)
	if err != nil {
		return err
	}
	for res.Next() {
	}
	return errors.Join(res.Err(), res.Close())
}

// aggregate runs the query over range q.
func (s *state) aggregate(ctx context.Context, params map[string]expr.Value) (a bsiAnswer, err error) {
	res, err := s.eng.Run(ctx, bsiAggregate, params)
	if err != nil {
		return a, err
	}
	defer func() { err = errors.Join(err, res.Close()) }()
	if !res.Next() {
		return a, errors.Join(fmt.Errorf("%w: the aggregate returned no row", ErrVerify), res.Err())
	}
	for i, dst := range []*int64{&a.count, &a.sum, &a.lo, &a.hi} {
		switch v := res.ValueAt(i).(type) {
		case expr.IntegerValue:
			*dst = int64(v)
		default:
			if a.count != 0 || !expr.IsNull(v) {
				return a, fmt.Errorf("%w: column %d is %v", ErrVerify, i, v)
			}
		}
	}
	return a, res.Err()
}

func (s *state) bsiParams(q int) map[string]expr.Value {
	return map[string]expr.Value{"lo": expr.IntegerValue(s.ranges[q].lo), "hi": expr.IntegerValue(s.ranges[q].hi)}
}

// check compares an answer with the naive one of range q.
func (s *state) check(a bsiAnswer, q int) (uint64, error) {
	if a != s.expBSI[q] {
		return 0, fmt.Errorf("%w: aggregate over %+v: %+v, naive %+v", ErrVerify, s.ranges[q], a, s.expBSI[q])
	}
	return a.digest(), nil
}

// newBSIBuild is CREATE INDEX … OPTIONS {indexType: 'bsi'} on the populated graph:
// Setup drops the index if a previous BSIBuild made it (unmeasured); Verify requires
// that the plan of the aggregate reads the index and runs it over every range of the
// table. Count: the Other nodes.
func (f *family) newBSIBuild(perf.Params) (perf.Task, error) {
	var s *state
	return &task{
		setup: func(ctx context.Context, rc *perf.RunContext) error {
			var err error
			if s, err = f.get(rc); err != nil || !s.bsi.Load() {
				return err
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if err := s.exec(ctx, bsiDrop); err != nil {
				return err
			}
			s.bsi.Store(false)
			return nil
		},
		do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if err := s.exec(ctx, bsiCreate); err != nil {
				return perf.Result{}, err
			}
			s.bsi.Store(true)
			return perf.Result{Count: int64(s.n - len(s.items))}, nil
		},
		verify: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
			if err := requireOperator(ctx, s.eng, s.bsiParams(0)); err != nil {
				return 0, err
			}
			var d uint64
			for q := range queryTable {
				a, err := s.aggregate(ctx, s.bsiParams(q))
				if err != nil {
					return 0, err
				}
				one, err := s.check(a, q)
				if err != nil {
					return 0, err
				}
				d += mix(one)
			}
			return d ^ uint64(res.Count), nil //nolint:gosec // G115: count >= 0
		},
	}, nil
}

// newBSIAggregate runs count, sum, min and max over one range of Other.v, which the
// planner answers from the bit-sliced index without reading a node (BSIBuild checks the
// plan).
func (f *family) newBSIAggregate(perf.Params) (perf.Task, error) {
	var (
		s      *state
		q      int
		params map[string]expr.Value
		got    bsiAnswer
	)
	return &setupTask{
		task: task{
			do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
				var err error
				got, err = s.aggregate(ctx, params)
				return perf.Result{Count: 1}, err
			},
			verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
				return s.check(got, q)
			},
		},
		setupWorker: func(_ context.Context, rc *perf.RunContext, w perf.Worker) error {
			var err error
			if s, err = f.get(rc); err != nil {
				return err
			}
			if !s.bsi.Load() {
				return fmt.Errorf("%w: %s: run BSIBuild first", ErrNotBuilt, bsiName)
			}
			q = s.pick(w, 0xB51)
			params = s.bsiParams(q)
			return nil
		},
	}, nil
}

// requireOperator fails unless the plan of the aggregate reads the index.
func requireOperator(ctx context.Context, eng *cypher.Engine, params map[string]expr.Value) error {
	plan, err := eng.ExplainCtx(ctx, bsiAggregate, params)
	if err != nil {
		return err
	}
	if !strings.Contains(plan, bsiOperator) {
		return fmt.Errorf("%w: no %s in the plan of the aggregate:\n%s", ErrVerify, bsiOperator, plan)
	}
	return nil
}

// setupTask is a task whose setup needs its worker, to draw the query before the clock
// starts.
type setupTask struct {
	task
	setupWorker func(context.Context, *perf.RunContext, perf.Worker) error
}

var _ perf.WorkerSetup = (*setupTask)(nil)

// Setup implements perf.Task; the engine calls SetupWorker instead.
func (t *setupTask) Setup(ctx context.Context, rc *perf.RunContext) error {
	return t.SetupWorker(ctx, rc, perf.Worker{Width: 1})
}

// SetupWorker implements perf.WorkerSetup.
func (t *setupTask) SetupWorker(ctx context.Context, rc *perf.RunContext, w perf.Worker) error {
	return t.setupWorker(ctx, rc, w)
}
