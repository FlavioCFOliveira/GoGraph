package metrics_test

// A validating parser of the Prometheus text exposition format, version 0.0.4
// (https://prometheus.io/docs/instrumenting/exposition_formats/, "Text-based
// format"), sized to what the battery asserts: metric and label name grammar,
// label value escapes, TYPE lines preceding and grouping their family's
// samples, numeric values, and the histogram invariants (le ascending,
// cumulative bucket counts, a +Inf bucket equal to _count).

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
)

// sample is one exposition line: a metric name, its labels and value.
type sample struct {
	name   string
	labels map[string]string
	value  float64
}

// family is one metric family: its TYPE and samples, in exposition order.
type family struct {
	name, typ string
	samples   []sample
}

// exposition is a parsed exposition, families by name.
type exposition map[string]*family

func validMetricName(s string) bool {
	if s == "" {
		return false
	}
	for i, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_', c == ':':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

func validLabelName(s string) bool {
	if s == "" || strings.HasPrefix(s, "__") {
		return false
	}
	for i, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// parseLabels parses the body of a {…} label set and returns the labels and
// the rest of the line after the closing brace.
func parseLabels(s string) (map[string]string, string, error) {
	labels := map[string]string{}
	for {
		s = strings.TrimLeft(s, " ")
		if strings.HasPrefix(s, "}") {
			return labels, s[1:], nil
		}
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			return nil, "", errors.New("label without '='")
		}
		name := strings.TrimSpace(s[:eq])
		if !validLabelName(name) {
			return nil, "", fmt.Errorf("invalid label name %q", name)
		}
		if _, dup := labels[name]; dup {
			return nil, "", fmt.Errorf("label %q repeated", name)
		}
		s = s[eq+1:]
		if !strings.HasPrefix(s, `"`) {
			return nil, "", fmt.Errorf("label %q value not quoted", name)
		}
		var b strings.Builder
		i := 1
		for ; i < len(s); i++ {
			c := s[i]
			if c == '"' {
				break
			}
			if c == '\n' {
				return nil, "", errors.New("raw newline in a label value")
			}
			if c == '\\' {
				i++
				if i == len(s) {
					return nil, "", errors.New("dangling escape")
				}
				switch s[i] {
				case '\\':
					b.WriteByte('\\')
				case '"':
					b.WriteByte('"')
				case 'n':
					b.WriteByte('\n')
				default:
					return nil, "", fmt.Errorf("invalid escape \\%c", s[i])
				}
				continue
			}
			b.WriteByte(c)
		}
		if i == len(s) {
			return nil, "", fmt.Errorf("label %q value not terminated", name)
		}
		labels[name] = b.String()
		s = s[i+1:]
		s = strings.TrimLeft(s, " ")
		if strings.HasPrefix(s, ",") {
			s = s[1:]
		} else if !strings.HasPrefix(s, "}") {
			return nil, "", fmt.Errorf("expected ',' or '}' after label %q", name)
		}
	}
}

// familyOf returns the family a sample name belongs to under typ.
func familyOf(name, typ string) string {
	if typ == "histogram" {
		for _, suf := range []string{"_bucket", "_sum", "_count"} {
			if b, ok := strings.CutSuffix(name, suf); ok {
				return b
			}
		}
	}
	return name
}

// parseExposition parses and validates text.
func parseExposition(text string) (exposition, error) {
	out := exposition{}
	var cur *family
	for n, line := range strings.Split(text, "\n") {
		ln := n + 1
		if line == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "#"); ok {
			fields := strings.Fields(rest)
			if len(fields) >= 1 && fields[0] == "TYPE" {
				if len(fields) != 3 {
					return nil, fmt.Errorf("line %d: malformed TYPE line %q", ln, line)
				}
				name, typ := fields[1], fields[2]
				if !validMetricName(name) {
					return nil, fmt.Errorf("line %d: invalid metric name %q", ln, name)
				}
				switch typ {
				case "counter", "gauge", "histogram", "summary", "untyped":
				default:
					return nil, fmt.Errorf("line %d: unknown type %q", ln, typ)
				}
				if _, dup := out[name]; dup {
					return nil, fmt.Errorf("line %d: second TYPE line for %q", ln, name)
				}
				cur = &family{name: name, typ: typ}
				out[name] = cur
			}
			continue
		}
		end := strings.IndexAny(line, "{ ")
		if end < 0 {
			return nil, fmt.Errorf("line %d: no value: %q", ln, line)
		}
		s := sample{name: line[:end], labels: map[string]string{}}
		if !validMetricName(s.name) {
			return nil, fmt.Errorf("line %d: invalid metric name %q", ln, s.name)
		}
		rest := line[end:]
		if strings.HasPrefix(rest, "{") {
			var err error
			if s.labels, rest, err = parseLabels(rest[1:]); err != nil {
				return nil, fmt.Errorf("line %d: %w: %q", ln, err, line)
			}
		}
		fields := strings.Fields(rest)
		if len(fields) < 1 || len(fields) > 2 {
			return nil, fmt.Errorf("line %d: expected a value and an optional timestamp: %q", ln, line)
		}
		v, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			return nil, fmt.Errorf("line %d: value %q: %w", ln, fields[0], err)
		}
		if len(fields) == 2 {
			if _, err := strconv.ParseInt(fields[1], 10, 64); err != nil {
				return nil, fmt.Errorf("line %d: timestamp %q: %w", ln, fields[1], err)
			}
		}
		s.value = v
		if cur == nil || familyOf(s.name, cur.typ) != cur.name {
			return nil, fmt.Errorf("line %d: sample %q outside its family's TYPE group", ln, s.name)
		}
		if cur.typ == "counter" && (v < 0 || math.IsNaN(v)) {
			return nil, fmt.Errorf("line %d: counter %q = %v", ln, s.name, v)
		}
		cur.samples = append(cur.samples, s)
	}
	for _, f := range out {
		if f.typ == "histogram" {
			if err := checkHistogram(f); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// seriesKey renders a label set, without le, in name order.
func seriesKey(labels map[string]string) string {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		if k == "le" {
			continue
		}
		fmt.Fprintf(&b, "%s=%q,", k, labels[k])
	}
	return b.String()
}

// checkHistogram checks every series of a histogram family: buckets with
// ascending le, cumulative counts, a +Inf bucket equal to _count, a _sum.
func checkHistogram(f *family) error {
	type bucket struct{ le, n float64 }
	buckets := map[string][]bucket{}
	counts, sums := map[string]float64{}, map[string]bool{}
	for _, s := range f.samples {
		k := seriesKey(s.labels)
		switch s.name {
		case f.name + "_bucket":
			le, err := strconv.ParseFloat(s.labels["le"], 64)
			if err != nil {
				return fmt.Errorf("histogram %s{%s}: le %q: %w", f.name, k, s.labels["le"], err)
			}
			buckets[k] = append(buckets[k], bucket{le, s.value})
		case f.name + "_count":
			counts[k] = s.value
		case f.name + "_sum":
			sums[k] = true
		default:
			return fmt.Errorf("histogram %s: sample %q", f.name, s.name)
		}
	}
	for k, bs := range buckets {
		if !slices.IsSortedFunc(bs, func(a, b bucket) int { return cmp.Compare(a.le, b.le) }) {
			return fmt.Errorf("histogram %s{%s}: le not ascending", f.name, k)
		}
		for i := 1; i < len(bs); i++ {
			if bs[i].n < bs[i-1].n {
				return fmt.Errorf("histogram %s{%s}: bucket le=%v holds %v below le=%v's %v", f.name, k, bs[i].le, bs[i].n, bs[i-1].le, bs[i-1].n)
			}
		}
		last := bs[len(bs)-1]
		c, ok := counts[k]
		if !math.IsInf(last.le, 1) || !ok || last.n != c || !sums[k] {
			return fmt.Errorf("histogram %s{%s}: +Inf bucket %v (le %v), _count %v (present %v), _sum present %v", f.name, k, last.n, last.le, c, ok, sums[k])
		}
	}
	if len(buckets) != len(counts) {
		return fmt.Errorf("histogram %s: %d bucket series, %d _count series", f.name, len(buckets), len(counts))
	}
	return nil
}

// fullKey renders a label set, le included, in name order.
func fullKey(labels map[string]string) string {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		fmt.Fprintf(&b, "%s=%q,", k, labels[k])
	}
	return b.String()
}

// value returns the value of the sample named name (a family name, or a
// histogram's _bucket, _sum or _count line) with exactly labels, false when
// absent.
func (e exposition) value(name string, labels map[string]string) (float64, bool) {
	f, ok := e[name]
	if !ok {
		for _, suf := range []string{"_bucket", "_sum", "_count"} {
			if b, cut := strings.CutSuffix(name, suf); cut {
				if f, ok = e[b]; ok {
					break
				}
			}
		}
	}
	if !ok {
		return 0, false
	}
	want := fullKey(labels)
	for _, s := range f.samples {
		if s.name == name && fullKey(s.labels) == want {
			return s.value, true
		}
	}
	return 0, false
}
