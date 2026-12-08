package observability

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bench/contention"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
)

// recorder is implemented by the report sink: the records emitted since the
// last ClearStats, in emission order.
type recorder interface {
	Records() []perf.Record
}

// newVerifyTask builds MetricsMark (check false) or MetricsCheck (check
// true). Both snapshot the sum of the named counters and the sink's record
// count under the key (counters, task); MetricsCheck first verifies that the
// counter delta since the previous snapshot equals the number of records of
// task emitted since then, and reports that number as its count.
//
// Digests: MetricsMark digests the counter sum it snapshotted; MetricsCheck
// digests the verified sum and the execution count it equals. Both are
// deterministic: a counter that grows by exactly one per recorded execution
// sums to the executions recorded so far. Under the no-op backend there is no
// exposition, nothing is verified, and the digest stays zero.
//
// The comparison requires every execution of task between the two snapshots
// to be recorded: no '>' sequence and no ClearStats in between. A ClearStats
// is detected and fails the check.
func newVerifyTask(k keys, p perf.Params, check bool) (perf.Task, error) {
	if err := checkVerify(p); err != nil {
		return nil, err
	}
	list, _ := p.Str("counters") // validated by checkVerify
	name, _ := p.Str("task")     // validated by checkVerify
	counters := splitCounters(list)
	name = strings.TrimSpace(name)
	key := strings.Join(counters, ",") + "|" + name
	return &task{do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
		s, err := k.state(rc)
		if err != nil {
			return perf.Result{}, err
		}
		if s.reg == nil {
			return perf.Result{}, nil // the no-op backend exports nothing to verify
		}
		src, ok := rc.Sink().(recorder)
		if !ok {
			return perf.Result{}, errors.New("observability: the run's sink keeps no records to verify against")
		}
		recs := src.Records()
		var buf bytes.Buffer
		if err := s.reg.WriteText(&buf); err != nil {
			return perf.Result{}, err
		}
		value, err := counterSum(buf.Bytes(), counters)
		if err != nil {
			return perf.Result{}, err
		}
		s.mu.Lock()
		prev, marked := s.marks[key]
		s.marks[key] = mark{value: value, records: len(recs)}
		s.mu.Unlock()
		if !check {
			return perf.Result{Count: 1, Digest: contention.Digest(value)}, nil
		}
		if !marked {
			return perf.Result{}, fmt.Errorf("observability: MetricsCheck(%s) without an earlier MetricsMark", key)
		}
		if prev.records > len(recs) {
			return perf.Result{}, fmt.Errorf("observability: MetricsCheck(%s): records were cleared since the mark (%d > %d)", key, prev.records, len(recs))
		}
		var n uint64
		for i := prev.records; i < len(recs); i++ {
			if isTask(recs[i].Task, name) {
				n++
			}
		}
		if delta := value - prev.value; delta != n {
			return perf.Result{}, fmt.Errorf("%w: %s grew by %d, but %d %s executions were recorded", ErrMismatch, strings.Join(counters, " + "), delta, n, name)
		}
		return perf.Result{Count: int64(n), Digest: contention.Digest(value, n)}, nil
	}}, nil
}

// isTask reports whether a record's task text (script.FormatTask: the name,
// then the parameters in parentheses when there are any) is of task type name.
func isTask(text, name string) bool {
	rest, ok := strings.CutPrefix(text, name)
	return ok && (rest == "" || rest[0] == '(')
}

// sanitize maps a metric name onto the exposition's name grammar exactly as
// internal/metrics/prometheus does: [A-Za-z_:] kept, digits kept except in
// first position (prefixed with '_'), every other rune replaced by '_'.
func sanitize(name string) string {
	var b strings.Builder
	b.Grow(len(name) + 1)
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_', r == ':':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			if i == 0 {
				b.WriteByte('_')
			}
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "_"
	}
	return b.String()
}

// counterSum sums, over the exposition text, every sample of the named counter
// families, labelled or not. A family absent from the exposition counts zero.
func counterSum(text []byte, names []string) (uint64, error) {
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[sanitize(n)] = true
	}
	var sum uint64
	sc := bufio.NewScanner(bytes.NewReader(text))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || line[0] == '#' {
			continue
		}
		end := strings.IndexAny(line, " {")
		if end < 0 || !want[line[:end]] {
			continue
		}
		sp := strings.LastIndexByte(line, ' ')
		v, err := strconv.ParseUint(line[sp+1:], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("observability: %q is not a counter sample: %w", line, err)
		}
		sum += v
	}
	return sum, sc.Err()
}
