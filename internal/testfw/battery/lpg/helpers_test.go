package lpg_test

// Shared helpers: contexts, graphs, value equality and rendering.

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// opTimeout bounds the engine work of one test.
const opTimeout = 5 * time.Minute

// ctxFor returns a context bounded by opTimeout, cancelled at the test's end.
func ctxFor(tb testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	tb.Cleanup(cancel)
	return ctx
}

// newMemGraph returns an lpg.New graph (the in-memory mode) with a 4 MiB page
// cache, closed when the test ends.
func newMemGraph(t testing.TB) *lpg.Graph[string, float64] {
	t.Helper()
	g, err := lpg.New[string, float64](lpg.Config{PageCacheBytes: 4 << 20}, codec.String(), codec.Float64Weight())
	if err != nil {
		t.Fatalf("lpg.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := g.CloseCtx(ctx); err != nil {
			t.Errorf("close in-memory graph: %v", err)
		}
	})
	return g
}

// sameFloat reports whether a and b are the same float64: both NaN, or the
// same bits (so -0 and +0 differ).
func sameFloat(a, b float64) bool {
	if math.IsNaN(a) || math.IsNaN(b) {
		return math.IsNaN(a) && math.IsNaN(b)
	}
	return math.Float64bits(a) == math.Float64bits(b)
}

// sameValue reports whether b is the value a: same kind and payload, floats
// compared by sameFloat, times by instant, lists element by element.
func sameValue(a, b lpg.PropertyValue) bool {
	if a.Kind() != b.Kind() {
		return false
	}
	switch a.Kind() {
	case lpg.PropString:
		x, _ := a.String()
		y, _ := b.String()
		return x == y
	case lpg.PropInt64:
		x, _ := a.Int64()
		y, _ := b.Int64()
		return x == y
	case lpg.PropFloat64:
		x, _ := a.Float64()
		y, _ := b.Float64()
		return sameFloat(x, y)
	case lpg.PropBool:
		x, _ := a.Bool()
		y, _ := b.Bool()
		return x == y
	case lpg.PropTime:
		x, _ := a.Time()
		y, _ := b.Time()
		return x.Equal(y)
	case lpg.PropBytes:
		x, _ := a.Bytes()
		y, _ := b.Bytes()
		return bytes.Equal(x, y)
	case lpg.PropList:
		x, _ := a.List()
		y, _ := b.List()
		return slices.EqualFunc(x, y, sameValue)
	case lpg.PropTemporal:
		x, _ := a.Temporal()
		y, _ := b.Temporal()
		return x == y
	case lpg.PropPoint:
		x, _ := a.Point()
		y, _ := b.Point()
		return samePoint(x, y)
	}
	return false
}

// samePoint reports whether a and b are the same point, coordinates by
// sameFloat.
func samePoint(a, b lpg.Point) bool {
	return a.SRID == b.SRID && sameFloat(a.X, b.X) && sameFloat(a.Y, b.Y) && sameFloat(a.Z, b.Z)
}

// sameProps reports whether two property bags hold the same keys and values.
func sameProps(a, b map[string]lpg.PropertyValue) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		w, ok := b[k]
		if !ok || !sameValue(v, w) {
			return false
		}
	}
	return true
}

// render returns a deterministic text of v for diagnostics and snapshot dumps.
func render(v lpg.PropertyValue) string {
	switch v.Kind() {
	case lpg.PropString:
		s, _ := v.String()
		return strconv.Quote(s)
	case lpg.PropInt64:
		i, _ := v.Int64()
		return strconv.FormatInt(i, 10)
	case lpg.PropFloat64:
		f, _ := v.Float64()
		return fmt.Sprintf("f%x", math.Float64bits(f))
	case lpg.PropBool:
		b, _ := v.Bool()
		return strconv.FormatBool(b)
	case lpg.PropTime:
		tm, _ := v.Time()
		return "t" + strconv.FormatInt(tm.UnixNano(), 10)
	case lpg.PropBytes:
		b, _ := v.Bytes()
		return fmt.Sprintf("b%x", b)
	case lpg.PropList:
		l, _ := v.List()
		parts := make([]string, len(l))
		for i, e := range l {
			parts[i] = render(e)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case lpg.PropTemporal:
		tv, _ := v.Temporal()
		return fmt.Sprintf("T%+v", tv)
	case lpg.PropPoint:
		p, _ := v.Point()
		return fmt.Sprintf("P%d;%x;%x;%x", p.SRID, math.Float64bits(p.X), math.Float64bits(p.Y), math.Float64bits(p.Z))
	}
	return fmt.Sprintf("kind%d", v.Kind())
}

// renderProps renders a property bag with its keys sorted.
func renderProps(m map[string]lpg.PropertyValue) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s;", k, render(m[k]))
	}
	return b.String()
}
