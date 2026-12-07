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
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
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

// Emit keeps rec and appends it to records.jsonl.
func (s *Sink) Emit(rec perf.Record) error { //nolint:gocritic // hugeParam: perf.Sink takes a Record by value by contract
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.recs = append(s.recs, rec)
	s.line = appendRecordJSON(s.line[:0], &rec)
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

// appendRecordJSON appends rec as one "record" line of records.jsonl.
func appendRecordJSON(b []byte, r *perf.Record) []byte {
	b = append(b, `{"type":"record","path":`...)
	b = strconv.AppendQuote(b, r.Path)
	b = append(b, `,"task":`...)
	b = strconv.AppendQuote(b, r.Task)
	b = append(b, `,"unit":`...)
	b = strconv.AppendQuote(b, r.Unit)
	for _, f := range []struct {
		k string
		v int64
	}{
		{"round", int64(r.Round)}, {"run", r.RunNum}, {"parent", r.Parent}, {"worker", int64(r.Worker)},
		{"start_ns", r.StartNs}, {"elapsed_ns", r.ElapsedNs}, {"count", r.Count}, {"expected", r.Expected},
	} {
		b = append(b, ",\""...)
		b = append(b, f.k...)
		b = append(b, "\":"...)
		b = strconv.AppendInt(b, f.v, 10)
	}
	b = append(b, `,"digest":"`...)
	b = strconv.AppendUint(b, r.Digest, 16)
	b = append(b, `","alloc_bytes":`...)
	b = strconv.AppendUint(b, r.AllocBytes, 10)
	b = append(b, `,"alloc_objects":`...)
	b = strconv.AppendUint(b, r.AllocObjects, 10)
	b = append(b, `,"gc_cycles":`...)
	b = strconv.AppendUint(b, r.GCCycles, 10)
	b = append(b, `,"overlap":`...)
	b = strconv.AppendInt(b, r.Overlap, 10)
	if r.Variable {
		b = append(b, `,"variable":true`...)
	}
	if h := r.Latency; h != nil && h.Count() > 0 {
		b = append(b, `,"latency":{"n":`...)
		b = strconv.AppendUint(b, h.Count(), 10)
		for _, q := range []struct {
			k string
			v int64
		}{{"p50", h.Quantile(0.5)}, {"p99", h.Quantile(0.99)}, {"p999", h.Quantile(0.999)}, {"max", h.Max()}} {
			b = append(b, ",\""...)
			b = append(b, q.k...)
			b = append(b, "\":"...)
			b = strconv.AppendInt(b, q.v, 10)
		}
		b = append(b, '}')
	}
	return append(b, "}\n"...)
}

// benchName is the Go benchmark name of a record or metric path in round:
// whitespace is dropped from the path so the name stays one field of the
// benchmark-line grammar.
func (s *Sink) benchName(path string, round int) string {
	var b strings.Builder
	b.WriteString("BenchmarkPerf/")
	b.WriteString(s.scriptN)
	b.WriteByte('/')
	for _, r := range path {
		if !unicode.IsSpace(r) {
			b.WriteRune(r)
		}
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
		iters := max(rec.Count, 1)
		el := float64(rec.ElapsedNs)
		rate := 0.0
		if rec.ElapsedNs > 0 {
			rate = float64(rec.Count) / (el / 1e9)
		}
		unit := strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return '_'
			}
			return r
		}, rec.Unit)
		line := fmt.Sprintf("%s\t%d\t%s ns/op\t%s %s/s\t%s B/op\t%s allocs/op",
			s.benchName(rec.Path, rec.Round), iters, ff(el/float64(iters)), ff(math.Round(rate*1000)/1000), unit,
			ff(float64(rec.AllocBytes)/float64(iters)), ff(float64(rec.AllocObjects)/float64(iters)))
		if h := rec.Latency; h != nil && h.Count() > 0 {
			line += fmt.Sprintf("\t%d p50-ns\t%d p99-ns\t%d p999-ns", h.Quantile(0.5), h.Quantile(0.99), h.Quantile(0.999))
		}
		if _, err := fmt.Fprintln(w, line); err != nil {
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
