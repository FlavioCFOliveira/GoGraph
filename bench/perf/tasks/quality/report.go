package quality

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/report"
)

// Output file names inside the run's out directory.
const (
	TSVFile   = "quality.tsv"
	BenchFile = "quality.txt"
)

// Units of the quality values.
const (
	UnitModularity   = "modularity"
	UnitNMI          = "nmi"
	UnitL1Error      = "l1-error"
	UnitMaxError     = "max-error"
	UnitQErrorMedian = "q-error-median"
	UnitQErrorMax    = "q-error-max"
)

// ErrNoOutDir is returned by QualityReport when the run's sink is not a
// report sink, so the out directory is unknown.
var ErrNoOutDir = errors.New("quality: the run's sink has no out directory")

// value is one quality value.
type value struct {
	round   int
	measure string
	subject string
	unit    string
	v       float64
}

// qualityLog is the run state collecting quality values.
//
// Concurrency: safe for concurrent use.
type qualityLog struct {
	mu   sync.Mutex
	vals []value
}

// Close implements io.Closer; the log holds no resource.
func (*qualityLog) Close() error { return nil }

// record appends values of one measure; a non-finite value is an error, never
// a recorded number.
func (f *family) record(rc *perf.RunContext, measure, subject string, units []string, vals []float64) error {
	l, ok := f.log.Get(rc)
	if !ok {
		l = &qualityLog{}
		if err := f.log.Put(rc, l); err != nil {
			return err
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, u := range units {
		if math.IsNaN(vals[i]) || math.IsInf(vals[i], 0) {
			return fmt.Errorf("quality: %s %s %s is %v", measure, subject, u, vals[i])
		}
		l.vals = append(l.vals, value{round: rc.Round(), measure: measure, subject: subject, unit: u, v: vals[i]})
	}
	return nil
}

// sorted returns the values in (round, measure, subject, unit) order, so the
// files do not depend on worker scheduling.
func (l *qualityLog) sorted() []value {
	l.mu.Lock()
	out := slices.Clone(l.vals)
	l.mu.Unlock()
	slices.SortStableFunc(out, func(a, b value) int {
		return cmp.Or(cmp.Compare(a.round, b.round), cmp.Compare(a.measure, b.measure),
			cmp.Compare(a.subject, b.subject), cmp.Compare(a.unit, b.unit))
	})
	return out
}

// headerSource is the part of *report.Sink QualityReport uses.
type headerSource interface {
	Header() report.Header
}

func fmtFloat(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

func noSpace(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return '_'
		}
		return r
	}, s)
}

func (f *family) reportTask() *perf.TaskType {
	return &perf.TaskType{
		Name: "QualityReport", Unit: "view", Report: true, Packages: []string{"bench/perf/report"},
		New: func(perf.Params) (perf.Task, error) {
			return &adapter{do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
				hs, ok := rc.Sink().(headerSource)
				if !ok {
					return perf.Result{}, ErrNoOutDir
				}
				h := hs.Header()
				var vals []value
				if l, ok := f.log.Get(rc); ok {
					vals = l.sorted()
				}
				script := strings.TrimSuffix(filepath.Base(h.Script), filepath.Ext(h.Script))
				if err := writeTSV(filepath.Join(h.OutDir.Path, TSVFile), vals); err != nil {
					return perf.Result{}, err
				}
				if err := writeBench(filepath.Join(h.OutDir.Path, BenchFile), &h, script, vals); err != nil {
					return perf.Result{}, err
				}
				ann := make(map[string]float64, len(vals))
				for _, v := range vals {
					ann[fmt.Sprintf("r%d/%s/%s/%s", v.round, v.measure, v.subject, v.unit)] = v.v
				}
				return perf.Result{}, rc.Annotate("quality", ann)
			}}, nil
		},
	}
}

func writeFile(path string, fill func(w *bufio.Writer) error) (err error) {
	out, err := os.Create(path) //nolint:gosec // G304: the run's out directory
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	w := bufio.NewWriter(out)
	if err := fill(w); err != nil {
		return err
	}
	return w.Flush()
}

// writeTSV writes one line per value under a header line.
func writeTSV(path string, vals []value) error {
	return writeFile(path, func(w *bufio.Writer) error {
		if _, err := w.WriteString("round\tmeasure\tsubject\tunit\tvalue\n"); err != nil {
			return err
		}
		for _, v := range vals {
			if _, err := fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\n", v.round, v.measure, v.subject, v.unit, fmtFloat(v.v)); err != nil {
				return err
			}
		}
		return nil
	})
}

// writeBench writes the values as Go benchmark lines, one per (round,
// measure, subject) with every unit of the group, after the configuration
// lines benchstat groups by.
func writeBench(path string, h *report.Header, script string, vals []value) error {
	return writeFile(path, func(w *bufio.Writer) error {
		for _, kv := range [][2]string{{"goos", h.GOOS}, {"goarch", h.GOARCH}, {"pkg", "github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/quality"},
			{"script", h.Script}, {"script-sha256", h.ScriptSHA256}, {"commit", h.Commit}, {"dirty", strconv.FormatBool(h.Dirty)}} {
			if _, err := fmt.Fprintf(w, "%s: %s\n", kv[0], kv[1]); err != nil {
				return err
			}
		}
		for i := 0; i < len(vals); {
			j := i
			var b strings.Builder
			fmt.Fprintf(&b, "BenchmarkQuality/%s/%s/%s/round=%d\t1", noSpace(script), noSpace(vals[i].measure), noSpace(vals[i].subject), vals[i].round)
			for ; j < len(vals) && vals[j].round == vals[i].round && vals[j].measure == vals[i].measure && vals[j].subject == vals[i].subject; j++ {
				fmt.Fprintf(&b, "\t%s %s", fmtFloat(vals[j].v), vals[j].unit)
			}
			if _, err := fmt.Fprintln(w, b.String()); err != nil {
				return err
			}
			i = j
		}
		return nil
	})
}
