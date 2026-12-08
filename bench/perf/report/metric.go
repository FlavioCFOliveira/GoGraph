package report

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
)

// MetricPrefix is the path segment that starts the benchmark name of every
// custom metric line in bench.txt, so a metric can never take the name of a
// record line: BenchmarkPerf/<script>/metric/<name>/round=<r>[/<sweep>=<v>…].
const MetricPrefix = "metric"

// Errors returned by AddMetric.
var (
	// ErrInvalidMetric reports a metric with an empty or invalid name or
	// unit, a non-finite value, or no value at all.
	ErrInvalidMetric = errors.New("report: invalid metric")
	// ErrDuplicateMetric reports a second metric with the name and round of
	// one already added: two lines of one key would be pooled as one sample.
	ErrDuplicateMetric = errors.New("report: duplicate metric")
)

// MetricValue is one value of a metric with its unit, for example
// {0.75, "modularity"}. Unit is one benchmark-format token: no whitespace.
//
// A MetricValue is plain data, safe for concurrent reads.
type MetricValue struct {
	Value float64
	Unit  string
}

// Metric is a named result value of a run that is not a timing, such as the
// modularity of a partition or a planner's q-error (Lucene §11 #20: quality
// is reported apart from speed). Name is "/"-separated, without whitespace;
// Round is the round it belongs to.
//
// A Metric is plain data, safe for concurrent reads.
type Metric struct {
	Name   string
	Round  int
	Values []MetricValue
}

// metricWriter is the part of *Sink AddMetric uses.
type metricWriter interface {
	AddMetric(Metric) error
}

// AddMetric adds m to the report sink of the run behind rc. It fails with
// ErrNoReportSink when the run's sink keeps no metrics.
func AddMetric(rc *perf.RunContext, m Metric) error {
	w, ok := rc.Sink().(metricWriter)
	if !ok {
		return ErrNoReportSink
	}
	return w.AddMetric(m)
}

func validToken(s string) bool {
	return s != "" && !strings.ContainsFunc(s, unicode.IsSpace)
}

func (m *Metric) validate() error {
	if !validToken(m.Name) || strings.HasPrefix(m.Name, "/") || strings.HasSuffix(m.Name, "/") || m.Round < 0 {
		return fmt.Errorf("%w: name %q, round %d", ErrInvalidMetric, m.Name, m.Round)
	}
	if len(m.Values) == 0 {
		return fmt.Errorf("%w: %s has no value", ErrInvalidMetric, m.Name)
	}
	for _, v := range m.Values {
		if !validToken(v.Unit) {
			return fmt.Errorf("%w: %s: unit %q", ErrInvalidMetric, m.Name, v.Unit)
		}
		if math.IsNaN(v.Value) || math.IsInf(v.Value, 0) {
			return fmt.Errorf("%w: %s %s is %v", ErrInvalidMetric, m.Name, v.Unit, v.Value)
		}
	}
	return nil
}

// AddMetric keeps m for bench.txt, where Close writes it as one Go benchmark
// line with one iteration and m's values with their units (benchstat reads
// them as any other unit), after every record line. It also appends a
// "metric" line to records.jsonl. Metrics survive ClearStats: they are
// results, not timings of a warm-up phase.
func (s *Sink) AddMetric(m Metric) error {
	if err := m.validate(); err != nil {
		return err
	}
	m.Values = append([]MetricValue(nil), m.Values...)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	if s.closed {
		return fmt.Errorf("%w: sink closed before metric %s", ErrInvalidMetric, m.Name)
	}
	for i := range s.metrics {
		if s.metrics[i].Name == m.Name && s.metrics[i].Round == m.Round {
			return fmt.Errorf("%w: %s round %d", ErrDuplicateMetric, m.Name, m.Round)
		}
	}
	s.metrics = append(s.metrics, m)
	b := s.line[:0]
	b = append(b, `{"type":"metric","name":`...)
	b = strconv.AppendQuote(b, m.Name)
	b = append(b, `,"round":`...)
	b = strconv.AppendInt(b, int64(m.Round), 10)
	b = append(b, `,"values":[`...)
	for i, v := range m.Values {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, `{"unit":`...)
		b = strconv.AppendQuote(b, v.Unit)
		b = append(b, `,"value":`...)
		b = strconv.AppendFloat(b, v.Value, 'g', -1, 64)
		b = append(b, '}')
	}
	b = append(b, "]}\n"...)
	s.line = b
	_, s.err = s.recW.Write(b)
	return s.err
}

// metricLine is the bench.txt line of m.
func (s *Sink) metricLine(m *Metric) string {
	var b strings.Builder
	b.WriteString(s.benchName(MetricPrefix+"/"+m.Name, m.Round, false))
	b.WriteString("\t1")
	for _, v := range m.Values {
		b.WriteByte('\t')
		b.WriteString(ff(v.Value)) // shortest decimal of the float64, no exponent
		b.WriteByte(' ')
		b.WriteString(v.Unit)
	}
	return b.String()
}
