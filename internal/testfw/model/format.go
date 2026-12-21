package model

import (
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

// formatValue renders v canonically: two values render alike exactly when
// they are equal under the package's exact equality (same kind, floats by bit
// pattern, times by instant, temporals and points with ==).
func formatValue(v value.PropertyValue) string {
	var b strings.Builder
	appendValue(&b, v)
	return b.String()
}

// appendValue writes the canonical form of v to b.
func appendValue(b *strings.Builder, v value.PropertyValue) {
	switch v.Kind() {
	case value.PropString:
		s, _ := v.String()
		b.WriteString("s:")
		b.WriteString(strconv.Quote(s))
	case value.PropInt64:
		i, _ := v.Int64()
		b.WriteString("i:")
		b.WriteString(strconv.FormatInt(i, 10))
	case value.PropFloat64:
		f, _ := v.Float64()
		appendFloat(b, "f:", f)
	case value.PropBool:
		x, _ := v.Bool()
		b.WriteString("b:")
		b.WriteString(strconv.FormatBool(x))
	case value.PropTime:
		t, _ := v.Time()
		b.WriteString("t:")
		b.WriteString(strconv.FormatInt(t.UnixNano(), 10))
	case value.PropBytes:
		x, _ := v.Bytes()
		b.WriteString("x:")
		b.WriteString(strconv.QuoteToASCII(string(x)))
	case value.PropTemporal:
		t, _ := v.Temporal()
		b.WriteString("T:")
		b.WriteString(strconv.Itoa(int(t.Kind)))
		for _, f := range [...]int64{t.Days, t.Seconds, t.Months, t.Nanos, int64(t.Offset)} {
			b.WriteByte(',')
			b.WriteString(strconv.FormatInt(f, 10))
		}
		b.WriteByte(',')
		b.WriteString(strconv.Quote(t.Zone))
	case value.PropPoint:
		p, _ := v.Point()
		b.WriteString("P:")
		b.WriteString(strconv.FormatInt(p.SRID, 10))
		appendFloat(b, ",", p.X)
		appendFloat(b, ",", p.Y)
		appendFloat(b, ",", p.Z)
	case value.PropList:
		l, _ := v.List()
		b.WriteString("l:[")
		for i, e := range l {
			if i > 0 {
				b.WriteByte(' ')
			}
			appendValue(b, e)
		}
		b.WriteByte(']')
	default:
		b.WriteString("?kind=")
		b.WriteString(strconv.Itoa(int(v.Kind())))
	}
}

// appendFloat writes prefix, f in shortest form and its bit pattern, so NaN
// payloads and −0 stay distinct.
func appendFloat(b *strings.Builder, prefix string, f float64) {
	b.WriteString(prefix)
	b.WriteString(strconv.FormatFloat(f, 'g', -1, 64))
	b.WriteString("#")
	b.WriteString(strconv.FormatUint(math.Float64bits(f), 16))
}

// formatProps renders a property map in ascending key order.
func formatProps(p map[string]value.PropertyValue) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range slices.Sorted(maps.Keys(p)) {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(strconv.Quote(k))
		b.WriteByte('=')
		appendValue(&b, p[k])
	}
	b.WriteByte('}')
	return b.String()
}

// formatLabels renders a label set in ascending order.
func formatLabels(labels []string) string {
	s := slices.Clone(labels)
	slices.Sort(s)
	var b strings.Builder
	b.WriteByte('[')
	for i, l := range s {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(strconv.Quote(l))
	}
	b.WriteByte(']')
	return b.String()
}
