package report

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/stats"
)

// Output file names inside the out directory.
const (
	RecordsFile = "records.jsonl"
	BenchFile   = "bench.txt"
	ReportFile  = "report.txt"
	HeaderFile  = "header.json"
)

// bufSize bounds each buffered writer.
const bufSize = 64 << 10

// Status is the outcome a Sink is closed with. It is a plain value, safe for
// concurrent use.
type Status string

// Run outcomes.
const (
	StatusOK        Status = "ok"
	StatusFailed    Status = "failed"
	StatusCancelled Status = "cancelled"
)

// Options configures NewSink.
//
// Options is plain data, safe for concurrent reads.
type Options struct {
	// Dir is the out directory; it is created when absent and must not
	// already hold a run's files.
	Dir string
	// Script is the parsed script (with overrides applied) and Source its
	// original bytes.
	Script *script.Script
	Source []byte
	// Plan is the bound plan.
	Plan *perf.Plan
	// DataDir is the graph data directory, described in the header.
	DataDir string
	// Stdout receives the printed header and every view; nil discards them.
	Stdout io.Writer
}

// Sink is the report sink of one run: it keeps the records emitted since the
// last ClearStats (bounded by the engine's records.max) and the custom metrics
// added with AddMetric, streams every record and metric to records.jsonl,
// renders views into report.txt, and at Close writes bench.txt (one line per
// kept record, in emission order, then one line per metric) and the final
// header.json. Every write error is sticky and fails the run.
//
// A Sink is safe for concurrent use: every method takes its mutex.
type Sink struct {
	mu      sync.Mutex
	dir     string
	plan    *perf.Plan
	stdout  io.Writer
	header  Header
	recs    []perf.Record
	metrics []Metric
	recF    *os.File
	recW    *bufio.Writer
	repF    *os.File
	repW    *bufio.Writer
	line    []byte
	err     error
	closed  bool
	scriptN string
}

// NewSink creates the out directory's files, writes header.json and prints
// the header.
func NewSink(opts *Options) (*Sink, error) {
	if err := os.MkdirAll(opts.Dir, 0o750); err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(opts.Dir, RecordsFile)); err == nil {
		return nil, fmt.Errorf("report: %s already holds a run", opts.Dir)
	}
	var tree strings.Builder
	if err := script.Print(&tree, opts.Script); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(opts.Source)
	s := &Sink{dir: opts.Dir, plan: opts.Plan, stdout: opts.Stdout}
	if s.stdout == nil {
		s.stdout = io.Discard
	}
	s.scriptN = strings.TrimSuffix(filepath.Base(opts.Plan.Name()), filepath.Ext(opts.Plan.Name()))
	s.header = collectHeader(opts, tree.String(), hex.EncodeToString(sum[:]))
	var err error
	if s.recF, err = os.Create(filepath.Join(opts.Dir, RecordsFile)); err != nil {
		return nil, err
	}
	if s.repF, err = os.Create(filepath.Join(opts.Dir, ReportFile)); err != nil {
		return nil, errors.Join(err, s.recF.Close())
	}
	s.recW, s.repW = bufio.NewWriterSize(s.recF, bufSize), bufio.NewWriterSize(s.repF, bufSize)
	if err := s.writeHeader(); err != nil {
		return nil, errors.Join(err, s.recF.Close(), s.repF.Close())
	}
	if _, err := io.WriteString(s.stdout, s.header.Text()); err != nil {
		return nil, errors.Join(err, s.recF.Close(), s.repF.Close())
	}
	return s, nil
}

// Header returns a copy of the run header as it stands.
func (s *Sink) Header() Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.header
	h.Fixtures = maps.Clone(h.Fixtures)
	h.Annotations = maps.Clone(h.Annotations)
	return h
}

// Emit keeps rec, with a copy of its latency set (valid only during the
// call), and appends it to records.jsonl.
func (s *Sink) Emit(rec perf.Record) error { //nolint:gocritic // hugeParam: perf.Sink takes a Record by value by contract
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	if rec.Latency != nil {
		rec.Latency = rec.Latency.Clone()
	}
	s.recs = append(s.recs, rec)
	s.line = appendRecordJSON(s.line[:0], &rec, s.header.ClockResNs)
	_, s.err = s.recW.Write(s.line)
	return s.err
}

// ClearStats drops the kept records, as Lucene's ClearStats does; the record
// stream keeps them and marks the point with a "clear" line.
func (s *Sink) ClearStats() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.recs = nil
	_, s.err = s.recW.WriteString("{\"type\":\"clear\"}\n")
	return s.err
}

// Annotate records a run fact in the header: keys "fixture/<key>" go to
// fixtures, every other key to annotations.
func (s *Sink) Annotate(key string, value any) error {
	if _, err := json.Marshal(value); err != nil {
		return fmt.Errorf("report: annotation %q: %w", key, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if k, ok := strings.CutPrefix(key, "fixture/"); ok {
		s.header.Fixtures[k] = value
	} else {
		s.header.Annotations[key] = value
	}
	return nil
}

// Records returns a copy of the records kept since the last ClearStats.
func (s *Sink) Records() []perf.Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.recs)
}

// WriteView renders v over the kept records into report.txt and Stdout.
func (s *Sink) WriteView(v View) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	var b strings.Builder
	if err := Render(&b, s.recs, v, s.plan.Properties()); err != nil {
		return err
	}
	if _, s.err = s.repW.WriteString(b.String()); s.err != nil {
		return s.err
	}
	_, err := io.WriteString(s.stdout, b.String())
	return err
}

// Close ends the record stream with the run's status, writes bench.txt from
// the kept records, rewrites header.json with the status and annotations, and
// closes every file. It is idempotent; later calls return nil.
func (s *Sink) Close(status Status, runErr error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	s.header.Status = string(status)
	s.header.LoadAvgEnd = LoadAvg()
	s.header.GOGCEnd = EffectiveGOGC()
	if runErr != nil {
		s.header.Error = runErr.Error()
	}
	errs := []error{s.err}
	end, _ := json.Marshal(struct { //nolint:errchkjson // two strings always marshal
		Type   string `json:"type"`
		Status string `json:"status"`
		Error  string `json:"error,omitempty"`
	}{"end", string(status), s.header.Error})
	if s.err == nil {
		_, err := s.recW.Write(append(end, '\n'))
		errs = append(errs, err)
	}
	errs = append(errs, s.recW.Flush(), s.repW.Flush(), s.recF.Close(), s.repF.Close(), s.writeBench(), s.writeHeader())
	return errors.Join(errs...)
}

func (s *Sink) writeHeader() error {
	b, err := json.MarshalIndent(&s.header, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, HeaderFile+".tmp")
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.dir, HeaderFile))
}

// TickLimit is the number of clock ticks below which a record's ElapsedNs is
// flagged "tick_limited" in records.jsonl: the clock's quantisation is then
// more than 1 % of the value.
const TickLimit = 100

// appendRecordJSON appends rec as one "record" line of records.jsonl. Every
// Record field is written exactly: the timing fields only for a timed record
// (an untimed one carries "untimed":true instead), the allocation fields only
// when measured, the pacing fields only for paced executions ("pace_late":true
// when a start missed its slot by more than the slack), and the latency set
// complete (count, sampling interval, min, max, sum, its exact p50, p99 and
// p999, and every value in ascending order).
func appendRecordJSON(b []byte, r *perf.Record, clockRes int64) []byte {
	b = append(b, `{"type":"record","path":`...)
	b = strconv.AppendQuote(b, r.Path)
	b = append(b, `,"task":`...)
	b = strconv.AppendQuote(b, r.Task)
	b = append(b, `,"unit":`...)
	b = strconv.AppendQuote(b, r.Unit)
	field := func(k string, v int64) {
		b = append(b, ",\""...)
		b = append(b, k...)
		b = append(b, "\":"...)
		b = strconv.AppendInt(b, v, 10)
	}
	ufield := func(k string, v uint64) {
		b = append(b, ",\""...)
		b = append(b, k...)
		b = append(b, "\":"...)
		b = strconv.AppendUint(b, v, 10)
	}
	flag := func(k string, on bool) {
		if on {
			b = append(b, ",\""...)
			b = append(b, k...)
			b = append(b, "\":true"...)
		}
	}
	field("round", int64(r.Round))
	field("run", r.RunNum)
	field("parent", r.Parent)
	field("worker", int64(r.Worker))
	if !r.Untimed {
		field("origin_ns", r.OriginNs)
		field("start_ns", r.StartNs)
		field("window_ns", r.WindowNs)
		field("elapsed_ns", r.ElapsedNs)
	}
	field("count", r.Count)
	field("background", r.Background)
	field("expected", r.Expected)
	b = append(b, `,"digest":"`...)
	b = strconv.AppendUint(b, r.Digest, 16)
	b = append(b, '"')
	if r.AllocMeasured {
		ufield("alloc_bytes", r.AllocBytes)
		ufield("alloc_objects", r.AllocObjects)
		ufield("gc_cycles", r.GCCycles)
	}
	field("overlap", r.Overlap)
	if r.PaceStarts > 0 {
		field("pace_starts", r.PaceStarts)
		if !r.Untimed {
			field("pace_late_ns", r.PaceLateNs)
			field("pace_late_max_ns", r.PaceLateMaxNs)
			field("pace_slack_ns", r.PaceSlackNs)
			field("pace_late_starts", r.PaceLateStarts)
			flag("pace_late", r.PaceLateStarts > 0)
		}
	}
	flag("variable", r.Variable)
	flag("fixture", r.Fixture)
	flag("disabled", r.Disabled)
	flag("untimed", r.Untimed)
	flag("tick_limited", !r.Untimed && clockRes > 0 && r.ElapsedNs < TickLimit*clockRes)
	if h := r.Latency; h != nil && h.Count() > 0 && !r.Untimed {
		b = append(b, `,"latency":{`...)
		b = append(b, `"n":`...)
		b = strconv.AppendUint(b, h.Count(), 10)
		field("every", r.LatencyEvery)
		field("min", h.Min())
		field("max", h.Max())
		field("sum", h.Sum())
		field("p50", h.P50())
		field("p99", h.P99())
		field("p999", h.P999())
		b = append(b, `,"values":[`...)
		for i, v := range h.Values() {
			if i > 0 {
				b = append(b, ',')
			}
			b = strconv.AppendInt(b, v, 10)
		}
		b = append(b, "]}"...)
	}
	return append(b, "}\n"...)
}

// benchName is the Go benchmark name of a record or metric path in round:
// whitespace is dropped from the path so the name stays one field of the
// benchmark-line grammar. A fixture build (perf.Record.Fixture) carries the
// configuration "/fixture=yes" before the round, so benchstat never groups it
// with benchmark throughput.
func (s *Sink) benchName(path string, round int, fixture bool) string {
	var b strings.Builder
	b.WriteString("BenchmarkPerf/")
	b.WriteString(s.scriptN)
	b.WriteByte('/')
	for _, r := range path {
		if !unicode.IsSpace(r) {
			b.WriteRune(r)
		}
	}
	if fixture {
		b.WriteString("/fixture=yes")
	}
	b.WriteString("/round=")
	b.WriteString(strconv.Itoa(round))
	for _, p := range s.plan.Properties() {
		if p.Column != "" {
			b.WriteString("/" + p.Column + "=" + strings.Map(func(r rune) rune {
				if unicode.IsSpace(r) {
					return -1
				}
				return r
			}, p.Values[round%len(p.Values)]))
		}
	}
	return b.String()
}

func ff(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// metricIn is what a bench.txt line is computed from: one record, or the
// records of one key pooled exactly.
type metricIn struct {
	unit     string // benchmark-format work unit; "" for a mixed-unit sequence
	count    int64
	elapsed  int64 // summed ElapsedNs
	wall     int64 // exact union of the measured work (MeasuredUnion)
	hasWall  bool
	untimed  bool
	disabled bool
	alloc    *stats.RuntimeSample
	expected int64
	lat      *stats.Samples
	every    int64
}

// UnitExecution is the work unit of a task whose count is its number of
// executions: only then is expected/op a fraction of executions (audit R7 of
// rmp #3284).
const UnitExecution = "execution"

// benchMetrics returns the value-unit pairs of the bench.txt line of a
// record or of a pooled key. A counted line (a single unit, a non-zero count,
// not disabled) carries ns/op (summed elapsed over count) and the rate
// "<unit>/s", count over the exact union of the measured work, omitted when
// that union is not exactly determinable or is 0 (below the clock's
// resolution); the allocation totals per unit when measured; and expected/op
// only when the unit is "execution". A line without a count (a mixed-unit
// sequence, a disabled item, a zero count) carries the total elapsed time
// ("elapsed-ns") instead. An untimed record (alloc.exact) carries no timing
// at all. The latency quantiles are exact (p50-ns, p99-ns, p999-ns, max-ns),
// named sampled-p50-ns and so on when latency.every sampled one execution in
// several. Every value is the float64 nearest to its exact quotient (one
// rounding: stats.Rate for the rate), written in shortest form.
func benchMetrics(in *metricIn) []MetricValue {
	var m []MetricValue
	counted := in.count > 0 && in.unit != "" && !in.disabled
	if counted {
		c := float64(in.count)
		if !in.untimed {
			m = append(m, MetricValue{float64(in.elapsed) / c, "ns/op"})
			if in.hasWall && in.wall > 0 {
				m = append(m, MetricValue{stats.Rate(in.count, in.wall), in.unit + "/s"})
			}
		}
		if in.alloc != nil {
			m = append(m, MetricValue{float64(in.alloc.AllocBytes) / c, "B/op"},
				MetricValue{float64(in.alloc.AllocObjects) / c, "allocs/op"},
				MetricValue{float64(in.alloc.GCCycles) / c, "gc/op"})
		}
		if in.unit == UnitExecution {
			m = append(m, MetricValue{float64(in.expected) / c, "expected/op"})
		}
	} else if !in.untimed {
		m = append(m, MetricValue{float64(in.elapsed), "elapsed-ns"})
	}
	if h := in.lat; h != nil && h.Count() > 0 && !in.untimed {
		p := ""
		if in.every > 1 {
			p = "sampled-"
		}
		m = append(m, MetricValue{float64(h.P50()), p + "p50-ns"}, MetricValue{float64(h.P99()), p + "p99-ns"},
			MetricValue{float64(h.P999()), p + "p999-ns"}, MetricValue{float64(h.Max()), p + "max-ns"})
	}
	return m
}

// BenchUnit is the benchmark-format token of a work unit: whitespace becomes
// "_".
func BenchUnit(unit string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return '_'
		}
		return r
	}, unit)
}

// BenchLine formats one Go benchmark line: name, iterations and the
// value-unit pairs.
func BenchLine(name string, iters int64, m []MetricValue) string {
	var b strings.Builder
	b.WriteString(name)
	b.WriteByte('\t')
	b.WriteString(strconv.FormatInt(iters, 10))
	for _, v := range m {
		b.WriteByte('\t')
		b.WriteString(ff(v.Value))
		b.WriteByte(' ')
		b.WriteString(v.Unit)
	}
	return b.String()
}

// RecordMetrics returns the bench.txt value-unit pairs of one record.
func RecordMetrics(rec *perf.Record) []MetricValue {
	in := metricIn{unit: BenchUnit(rec.Unit), count: rec.Count, elapsed: rec.ElapsedNs, wall: rec.ElapsedNs, hasWall: true,
		untimed: rec.Untimed, disabled: rec.Disabled, expected: rec.Expected, lat: rec.Latency, every: rec.LatencyEvery}
	if rec.AllocMeasured {
		in.alloc = &stats.RuntimeSample{AllocBytes: rec.AllocBytes, AllocObjects: rec.AllocObjects, GCCycles: rec.GCCycles}
	}
	return benchMetrics(&in)
}

// PooledMetrics returns the value-unit pairs of the records of one key (one
// record path in one round, so one unit, one disabled state and one sampling
// interval) pooled exactly: summed counts, elapsed times and expected errors;
// the rate over the exact union of the records' measured work, so records
// that ran concurrently on parallel workers yield their combined throughput,
// never a per-worker rate (audit R3 of rmp #3284), and no rate when that
// union is not exactly determinable; summed allocations when every record
// measured them; and the union of their latency sets. It is what sample
// writes for a key that has several records in one process; percentiles are
// never averaged.
func PooledMetrics(recs []perf.Record) (iters int64, m []MetricValue) {
	in := metricIn{unit: BenchUnit(recs[0].Unit), disabled: recs[0].Disabled}
	var alloc stats.RuntimeSample
	allMeasured := true
	for i := range recs {
		r := &recs[i]
		in.count += r.Count
		in.elapsed += r.ElapsedNs
		in.expected += r.Expected
		in.untimed = in.untimed || r.Untimed
		if r.AllocMeasured {
			alloc = alloc.Add(stats.RuntimeSample{AllocBytes: r.AllocBytes, AllocObjects: r.AllocObjects, GCCycles: r.GCCycles})
		} else {
			allMeasured = false
		}
		if r.Latency != nil {
			if in.lat == nil {
				in.lat = new(stats.Samples)
			}
			in.lat.Merge(r.Latency)
			in.every = max(in.every, r.LatencyEvery)
		}
	}
	in.wall, in.hasWall = MeasuredUnion(recs)
	if allMeasured {
		in.alloc = &alloc
	}
	return in.count, benchMetrics(&in)
}

func (s *Sink) writeBench() (err error) {
	f, err := os.Create(filepath.Join(s.dir, BenchFile))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	w := bufio.NewWriterSize(f, bufSize)
	for _, kv := range s.header.benchConfig() {
		if _, err := fmt.Fprintf(w, "%s: %s\n", kv[0], kv[1]); err != nil {
			return err
		}
	}
	for i := range s.recs {
		rec := &s.recs[i]
		if _, err := fmt.Fprintln(w, BenchLine(s.benchName(rec.Path, rec.Round, rec.Fixture), rec.Count, RecordMetrics(rec))); err != nil {
			return err
		}
	}
	for i := range s.metrics {
		if _, err := fmt.Fprintln(w, s.metricLine(&s.metrics[i])); err != nil {
			return err
		}
	}
	return w.Flush()
}
