package report

import (
	"context"
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
)

// ErrNoReportSink is returned by a report task whose run does not stream to a
// report Sink.
var ErrNoReportSink = errors.New("report: the run's sink renders no views")

// viewWriter is the part of *Sink a report task uses.
type viewWriter interface {
	WriteView(View) error
}

// viewTask renders one view of the run's sink. It is never timed, recorded
// or counted (perf.TaskType.Report).
type viewTask struct{ v View }

func (t *viewTask) Setup(context.Context, *perf.RunContext) error { return nil }

func (t *viewTask) Do(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
	w, ok := rc.Sink().(viewWriter)
	if !ok {
		return perf.Result{}, ErrNoReportSink
	}
	return perf.Result{}, w.WriteView(t.v)
}

func (t *viewTask) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }

// Register declares the report tasks RepAll, RepSumByName, RepSumByNameRound,
// RepSumByPref(prefix), RepSumByPrefRound(prefix) and
// RepSelectByPref(prefix).
func Register(reg *perf.Registry) error {
	prefix := []perf.ParamSpec{{Name: "prefix", Kind: perf.KindString, Required: true, Doc: "task-name prefix"}}
	kinds := []Kind{All, SumByName, SumByNameRound, SumByPrefix, SumByPrefixRound, SelectByPrefix}
	errs := make([]error, 0, len(kinds))
	for _, k := range kinds {
		tt := perf.TaskType{Name: kindTitles[k], Unit: "view", Report: true, Packages: []string{"bench/perf/report"}}
		if k == SumByPrefix || k == SumByPrefixRound || k == SelectByPrefix {
			tt.Params = prefix
		}
		tt.New = func(p perf.Params) (perf.Task, error) {
			v := View{Kind: k}
			if tt.Params != nil {
				s, err := p.Str("prefix")
				if err != nil {
					return nil, err
				}
				v.Prefix = s
			}
			return &viewTask{v: v}, nil
		}
		errs = append(errs, reg.Register(&tt))
	}
	return errors.Join(errs...)
}
