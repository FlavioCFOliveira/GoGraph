package publish

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestQuantileNearestRank(t *testing.T) {
	t.Parallel()
	s := make([]int64, 1000)
	for i := range s {
		s[i] = int64(i + 1)
	}
	for _, c := range []struct {
		q    float64
		want int64
	}{{0.5, 500}, {0.99, 990}, {0.999, 999}, {1, 1000}} {
		if got := quantile(s, c.q); got != c.want {
			t.Errorf("quantile(1..1000, %v) = %d, want %d", c.q, got, c.want)
		}
	}
	if got := quantile([]int64{7}, 0.999); got != 7 {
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

// TestGroupAndSeconds pins exact formatting (audit C22): values are written
// with float64's 15 guaranteed significant digits, scaled textually.
func TestGroupAndSeconds(t *testing.T) {
	t.Parallel()
	for _, c := range [][2]string{
		{group(1234567.891), "1,234,567.891"}, {group(999), "999"}, {group(1000), "1,000"}, {group(0.0004), "0.0004"},
		{seconds(5.36e-8), "53.6 ns"}, {seconds(1.79e-4), "179 µs"}, {seconds(0.01027), "10.27 ms"}, {seconds(1.5), "1.5 s"},
		{seconds(1.2345678901e-5), "12.345678901 µs"}, {seconds(1.6895849999999998e-4), "168.9585 µs"},
	} {
		if c[0] != c[1] {
			t.Errorf("got %q, want %q", c[0], c[1])
		}
	}
}
