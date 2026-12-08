package publish

import (
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/stats"
)

func TestQuantileNearestRank(t *testing.T) {
	t.Parallel()
	s := make([]int64, 1000)
	for i := range s {
		s[i] = int64(i + 1)
	}
	for _, c := range []struct {
		num, den int
		want     int64
	}{{1, 2, 500}, {99, 100, 990}, {999, 1000, 999}, {1, 1, 1000}} {
		if got := quantile(s, c.num, c.den); got != c.want {
			t.Errorf("quantile(1..1000, %d/%d) = %d, want %d", c.num, c.den, got, c.want)
		}
	}
	if got := quantile([]int64{7}, 999, 1000); got != 7 {
		t.Errorf("single value: %d", got)
	}
}

func TestParseCSV(t *testing.T) {
	t.Parallel()
	const in = "goos: darwin\n,samples.txt,\n,op/s,CI\nLoadTest/class=read/w=1,1024.5,2%\ngeomean,1024.5,\n\n,samples.txt,\n,p50-sec,CI\nLoadTest/class=read/w=1,5.35e-08,∞\n"
	st, err := parseCSV(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if c, err := st.get("LoadTest/class=read/w=1", "op/s"); err != nil || c.center != 1024.5 || c.ci != "2%" {
		t.Errorf("op/s cell %+v, %v", c, err)
	}
	if c, err := st.get("LoadTest/class=read/w=1", "p50-sec"); err != nil || c.ci != "∞" {
		t.Errorf("p50 cell %+v, %v", c, err)
	}
	if _, err := st.get("geomean", "op/s"); err == nil {
		t.Error("geomean row was kept")
	}
}

func TestWriteSectionAppendsWithoutMarkers(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "v1.0.0.md")
	if err := os.WriteFile(p, []byte("# Benchmarks"), 0o600); err != nil {
		t.Fatal(err)
	}
	sec := BeginMarker + "\nx\n" + EndMarker + "\n"
	if err := writeSection(p, []byte(sec)); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p) //nolint:gosec // G304: the test's own file
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "# Benchmarks\n\n"+sec {
		t.Fatalf("got %q", b)
	}
}

// TestPublishedFiguresAreExact is the regression test of the no-rounding rule
// of rmp #3284 (it replaces audit R5's 4-significant-digit rule): a median is
// printed digit for digit, a duration is moved to a larger unit textually, and
// no binary scaling noise or rounding appears.
func TestPublishedFiguresAreExact(t *testing.T) {
	t.Parallel()
	for _, c := range [][2]string{
		{nsText(big.NewRat(337917, 2)), "168.9585 µs"}, // 168958.5 ns: never "169 µs" nor 168.95849999999998
		{nsText(big.NewRat(1314979, 1)), "1.314979 ms"},
		{nsText(big.NewRat(107, 2)), "53.5 ns"},
		{nsText(big.NewRat(1000, 1)), "1 µs"},
		{nsText(big.NewRat(1500000001, 1)), "1.500000001 s"},
		{nsText(big.NewRat(0, 1)), "0 ns"},
		{groupText(stats.DecimalString(big.NewRat(184537950030283, 100000000000))), "1,845.37950030283"},
		{groupText(stats.DecimalString(stats.RateRat(1000, 3000000000))), "333.3333333333333"}, // non-terminating: nearest float64
		{groupInt(1234567), "1,234,567"}, {groupInt(999), "999"}, {shiftLeft("5", 3), "0.005"}, {shiftLeft("12000", 3), "12"},
	} {
		if c[0] != c[1] {
			t.Errorf("got %q, want %q", c[0], c[1])
		}
	}
}

// TestMedianOverIsExact: the median over processes of a rate is the exact
// mean of the two middle exact rates, never the mean of two rounded floats.
func TestMedianOverIsExact(t *testing.T) {
	t.Parallel()
	sd := &sampleDir{}
	for _, ns := range []int64{3, 7, 11, 13} {
		sd.procs = append(sd.procs, &proc{levels: map[int]*level{1: {read: make([]int64, 1), parNs: ns}}})
	}
	got := medianOver(sd, 1, func(l *level) *big.Rat { return classRate(l, classRead) })
	want := new(big.Rat).Add(big.NewRat(1e9, 7), big.NewRat(1e9, 11))
	want.Quo(want, big.NewRat(2, 1))
	if got.Cmp(want) != 0 {
		t.Fatalf("median %s, want %s", got.RatString(), want.RatString())
	}
}
