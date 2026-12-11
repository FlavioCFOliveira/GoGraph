package report

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/stats"
)

// maxStreamLine bounds one line of records.jsonl: a record carries every
// latency sample of its execution (about 8 bytes each), so the bound is set
// far above any run within records.max; the scanner grows its buffer only as
// far as a line needs.
const maxStreamLine = 1 << 30

// ErrInvalidStream reports a records.jsonl line that does not decode.
var ErrInvalidStream = errors.New("report: invalid record stream")

// Stream is the decoded content of a records.jsonl file: the records after
// its last "clear" line in stream order, every metric line (metrics survive
// ClearStats), and the status and error of its "end" line ("" when absent).
//
// A Stream is plain data: safe for concurrent reads.
type Stream struct {
	Records []perf.Record
	Metrics []Metric
	Status  string
	Error   string
}

type jsonLatency struct {
	N      uint64  `json:"n"`
	Every  int64   `json:"every"`
	Min    int64   `json:"min"`
	Max    int64   `json:"max"`
	Sum    int64   `json:"sum"`
	Values []int64 `json:"values"`
}

type jsonLine struct {
	Type          string       `json:"type"`
	Path          string       `json:"path"`
	Task          string       `json:"task"`
	Unit          string       `json:"unit"`
	Round         int          `json:"round"`
	Run           int64        `json:"run"`
	Parent        int64        `json:"parent"`
	Worker        int          `json:"worker"`
	OriginNs      int64        `json:"origin_ns"`
	StartNs       int64        `json:"start_ns"`
	WindowNs      int64        `json:"window_ns"`
	ElapsedNs     int64        `json:"elapsed_ns"`
	Count         int64        `json:"count"`
	Background    int64        `json:"background"`
	Expected      int64        `json:"expected"`
	Digest        string       `json:"digest"`
	AllocBytes    *uint64      `json:"alloc_bytes"`
	AllocObjects  *uint64      `json:"alloc_objects"`
	GCCycles      *uint64      `json:"gc_cycles"`
	Overlap       int64        `json:"overlap"`
	PaceStarts    int64        `json:"pace_starts"`
	PaceLateNs    int64        `json:"pace_late_ns"`
	PaceLateMaxNs int64        `json:"pace_late_max_ns"`
	PaceSlackNs   int64        `json:"pace_slack_ns"`
	PaceLateStart int64        `json:"pace_late_starts"`
	Variable      bool         `json:"variable"`
	Fixture       bool         `json:"fixture"`
	Disabled      bool         `json:"disabled"`
	Untimed       bool         `json:"untimed"`
	Latency       *jsonLatency `json:"latency"`
	Name          string       `json:"name"`
	Values        []struct {
		Unit  string  `json:"unit"`
		Value float64 `json:"value"`
	} `json:"values"`
	Status string `json:"status"`
	Error  string `json:"error"`
}

// ReadStream decodes a records.jsonl stream as the report sink writes it.
// Every field of every record is restored exactly, its latency set
// included.
func ReadStream(r io.Reader) (*Stream, error) {
	st := &Stream{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxStreamLine)
	line := 0
	for sc.Scan() {
		line++
		var j jsonLine
		if err := json.Unmarshal(sc.Bytes(), &j); err != nil {
			return nil, fmt.Errorf("%w: line %d: %w", ErrInvalidStream, line, err)
		}
		switch j.Type {
		case "clear":
			st.Records = st.Records[:0]
		case "end":
			st.Status, st.Error = j.Status, j.Error
		case "metric":
			m := Metric{Name: j.Name, Round: j.Round}
			for _, v := range j.Values {
				m.Values = append(m.Values, MetricValue{Value: v.Value, Unit: v.Unit})
			}
			st.Metrics = append(st.Metrics, m)
		case "record":
			rec, err := j.record()
			if err != nil {
				return nil, fmt.Errorf("%w: line %d: %w", ErrInvalidStream, line, err)
			}
			st.Records = append(st.Records, rec)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidStream, err)
	}
	return st, nil
}

func (j *jsonLine) record() (perf.Record, error) {
	d, err := strconv.ParseUint(j.Digest, 16, 64)
	if err != nil {
		return perf.Record{}, fmt.Errorf("digest %q: %w", j.Digest, err)
	}
	rec := perf.Record{
		Path: j.Path, Task: j.Task, Unit: j.Unit, Round: j.Round, RunNum: j.Run, Parent: j.Parent, Worker: j.Worker,
		OriginNs: j.OriginNs, StartNs: j.StartNs, WindowNs: j.WindowNs, ElapsedNs: j.ElapsedNs,
		Count: j.Count, Background: j.Background, Expected: j.Expected, Digest: d, Overlap: j.Overlap,
		PaceStarts: j.PaceStarts, PaceLateNs: j.PaceLateNs, PaceLateMaxNs: j.PaceLateMaxNs, PaceSlackNs: j.PaceSlackNs,
		PaceLateStarts: j.PaceLateStart, Variable: j.Variable, Fixture: j.Fixture, Disabled: j.Disabled, Untimed: j.Untimed,
	}
	switch {
	case j.AllocBytes != nil && j.AllocObjects != nil && j.GCCycles != nil:
		rec.AllocMeasured = true
		rec.AllocBytes, rec.AllocObjects, rec.GCCycles = *j.AllocBytes, *j.AllocObjects, *j.GCCycles
	case j.AllocBytes != nil || j.AllocObjects != nil || j.GCCycles != nil:
		return perf.Record{}, errors.New("partial allocation fields")
	}
	if l := j.Latency; l != nil {
		h := stats.FromValues(l.Values)
		if h.Count() != l.N || h.Min() != l.Min || h.Max() != l.Max || h.Sum() != l.Sum || l.Every < 1 {
			return perf.Record{}, fmt.Errorf("latency n %d min %d max %d sum %d every %d disagree with its %d values",
				l.N, l.Min, l.Max, l.Sum, l.Every, len(l.Values))
		}
		rec.Latency, rec.LatencyEvery = h, l.Every
	}
	return rec, nil
}
