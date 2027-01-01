package endurance_test

// The rule that decides whether a measure grows.

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

const (
	// minSamples is the smallest number of samples after the warm-up that the
	// rule judges.
	minSamples = 6
	// maxJudged bounds the samples of one judgement, whose cost is quadratic;
	// more are thinned evenly.
	maxJudged = 600
)

// limit is how much a measure may drift: the larger of an absolute amount and a
// share of its median. A drift within half of the measure's own scatter is no
// growth either: the slope of a sawtooth depends on where its samples begin.
type limit struct{ abs, rel float64 }

// growth is the judgement of one measure.
type growth struct {
	samples        int
	median         float64
	perHour, drift float64 // the slope, and what it adds up to over the samples
	allowed        float64
	grows          bool
}

func (g *growth) String() string {
	s := "steady"
	if g.grows {
		s = "GROWS"
	}
	return fmt.Sprintf("%-6s median %.4g, drift %+.4g of %.4g allowed, %+.4g per hour, %d samples", s, g.median, g.drift, g.allowed, g.perHour, g.samples)
}

// judge decides whether ys, sampled at ts, grows after the warm-up, the first
// quarter of the time. ok is false for too few samples.
func judge(ts []time.Duration, ys []float64, l limit) (g growth, ok bool) {
	if len(ts) == 0 {
		return g, false
	}
	from := ts[0] + (ts[len(ts)-1]-ts[0])/4
	i, _ := slices.BinarySearch(ts, from)
	ts, ys = ts[i:], ys[i:]
	step := len(ts)/maxJudged + 1
	var x, y []float64
	for i := 0; i < len(ts); i += step {
		x, y = append(x, ts[i].Hours()), append(y, ys[i])
	}
	if len(x) < minSamples {
		return g, false
	}
	slopes := make([]float64, 0, len(x)*(len(x)-1)/2)
	for i := range x {
		for j := range i {
			if x[i] > x[j] {
				slopes = append(slopes, (y[i]-y[j])/(x[i]-x[j]))
			}
		}
	}
	if len(slopes) == 0 {
		return g, false
	}
	g = growth{samples: len(x), median: median(slices.Clone(y)), perHour: median(slopes)}
	g.drift = g.perHour * (x[len(x)-1] - x[0])
	scatter := make([]float64, len(x))
	for i := range x {
		scatter[i] = y[i] - g.perHour*x[i]
	}
	slices.Sort(scatter)
	g.allowed = max(l.abs, l.rel*g.median, (scatter[len(x)*3/4]-scatter[len(x)/4])/2)
	g.grows = g.drift > g.allowed
	return g, true
}

// median sorts v.
func median(v []float64) float64 {
	slices.Sort(v)
	return v[len(v)/2]
}

// TestJudge pins the rule on series whose growth is known.
func TestJudge(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	noise := func() float64 { return 40 * (r.Float64() - 0.5) }
	for _, c := range []struct {
		name string
		at   func(i int) float64
		want bool
	}{
		{"constant", func(int) float64 { return 100 }, false},
		{"noise", func(int) float64 { return 100 + noise() }, false},
		{"growth under noise", func(i int) float64 { return 100 + float64(i)/4 + noise() }, true},
		{"growth in the warm-up only", func(i int) float64 { return float64(min(i, 40)) * 10 }, false},
		{"sawtooth", func(i int) float64 { return float64(100 + i%25*8) }, false},
		{"growth under a sawtooth", func(i int) float64 { return float64(100+i%25*8) + float64(i)/2 }, true},
		{"one late spike", func(i int) float64 { return 100 + float64(i/199)*10_000 }, false},
		{"fall", func(i int) float64 { return 1000 - float64(i) }, false},
	} {
		ts, ys := make([]time.Duration, 0, 200), make([]float64, 0, 200)
		for i := range 200 {
			ts, ys = append(ts, time.Duration(i)*time.Minute), append(ys, c.at(i))
		}
		g, ok := judge(ts, ys, limit{abs: 10, rel: 0.1})
		if !ok || g.grows != c.want {
			t.Errorf("%s: judged %t, %v; want growth %t", c.name, ok, &g, c.want)
		}
	}
	if _, ok := judge([]time.Duration{0, 1, 2}, []float64{1, 2, 3}, limit{}); ok {
		t.Error("three samples were judged")
	}
}
