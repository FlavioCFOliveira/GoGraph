package report

import (
	"cmp"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
)

// timedSpan is the window of a record's measured work on the run timeline
// (perf.Record: [OriginNs+StartNs, +WindowNs]) and its elapsed time.
type timedSpan struct {
	start, end, elapsed int64
	contiguous          bool
}

func spanOfRecord(r *perf.Record) timedSpan {
	s := r.OriginNs + r.StartNs
	return timedSpan{start: s, end: s + r.WindowNs, elapsed: r.ElapsedNs,
		contiguous: r.ElapsedNs == r.WindowNs || r.PaceStarts > 0}
}

// MeasuredUnion returns the length of the union of the measured work of recs
// on the run timeline and whether it is exactly determinable from the
// records (audits D3 and R3 of rmp #3284).
//
// A record's measured work lies inside its window, [OriginNs+StartNs,
// OriginNs+StartNs+WindowNs], and fills [OriginNs+StartNs,
// OriginNs+StartNs+ElapsedNs] exactly when it is contiguous: a task, a paced
// execution, or any record whose ElapsedNs equals its WindowNs. The union is
// therefore exact when every group of records with overlapping windows is a
// single record (it contributes its ElapsedNs) or consists of contiguous
// records only (their intervals are merged). A group that mixes overlapping
// windows with a non-contiguous record, an untimed record, or an empty recs
// makes it undeterminable: the caller then prints no rate rather than an
// approximation.
func MeasuredUnion(recs []perf.Record) (int64, bool) {
	if len(recs) == 0 {
		return 0, false
	}
	spans := make([]timedSpan, 0, len(recs))
	for i := range recs {
		if recs[i].Untimed {
			return 0, false
		}
		spans = append(spans, spanOfRecord(&recs[i]))
	}
	slices.SortFunc(spans, func(a, b timedSpan) int { return cmp.Compare(a.start, b.start) })
	var total int64
	for i := 0; i < len(spans); {
		j, end := i+1, spans[i].end
		for j < len(spans) && spans[j].start < end {
			end = max(end, spans[j].end)
			j++
		}
		group := spans[i:j]
		i = j
		if len(group) == 1 {
			total += group[0].elapsed
			continue
		}
		var cur timedSpan
		for k, x := range group {
			if !x.contiguous {
				return 0, false
			}
			e := x.start + x.elapsed
			switch {
			case k == 0:
				cur = timedSpan{start: x.start, end: e}
			case x.start <= cur.end:
				cur.end = max(cur.end, e)
			default:
				total += cur.end - cur.start
				cur = timedSpan{start: x.start, end: e}
			}
		}
		total += cur.end - cur.start
	}
	return total, true
}

// rateRecord reports whether rec's count is a rate numerator: a timed record
// of a single unit whose work counts (not disabled).
func rateRecord(rec *perf.Record) bool {
	return !rec.Untimed && !rec.Disabled && rec.Unit != ""
}
