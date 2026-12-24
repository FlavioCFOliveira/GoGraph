package lpg_test

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

// zoneinfoZip is the slim time-zone database the TCK pins (the Makefile
// exports it as ZONEINFO); its entry names are the IANA zones drawn here.
const zoneinfoZip = "../../../../cypher/tck/testdata/zoneinfo-slim.zip"

// valuesPerKind is the number of randgen values per PropertyKind of the
// round trips (F11: at least 1 000).
const valuesPerKind = 1000

// zoneNames returns the IANA zone names of zoneinfoZip that the zip's own data
// loads (time.LoadLocationFromTZData), in archive order.
func zoneNames(t testing.TB) []string {
	t.Helper()
	zr, err := zip.OpenReader(zoneinfoZip)
	if err != nil {
		t.Fatalf("open %s: %v", zoneinfoZip, err)
	}
	defer func() { _ = zr.Close() }() // read-only archive: Close cannot lose data
	var names []string
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || !strings.Contains(f.Name, "/") || f.UncompressedSize64 > 1<<20 {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open %s in %s: %v", f.Name, zoneinfoZip, err)
		}
		data := make([]byte, f.UncompressedSize64)
		_, err = io.ReadFull(rc, data)
		_ = rc.Close() // a read-only zip entry
		if err != nil {
			t.Fatalf("read %s in %s: %v", f.Name, zoneinfoZip, err)
		}
		if _, err := time.LoadLocationFromTZData(f.Name, data); err == nil {
			names = append(names, f.Name)
		}
	}
	if len(names) < 100 {
		t.Fatalf("%s holds %d loadable zones, want at least 100", zoneinfoZip, len(names))
	}
	return names
}

// zonedDateTime returns a DateTime in the zone named name at a random instant
// of years 1..9999, its Offset the zone's offset at that instant as
// time.LoadLocation reports it (the database the conversions use).
func zonedDateTime(t testing.TB, r *rand.Rand, name string) (lpg.Temporal, bool) {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		return lpg.Temporal{}, false // this build's database lacks the zone
	}
	lo := time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	hi := time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC).Unix()
	sec := randgen.Int64(r, lo, hi)
	ns := randgen.Int64(r, 0, 999_999_999)
	_, off := time.Unix(sec, 0).In(loc).Zone()
	return lpg.Temporal{Kind: lpg.TemporalDateTime, Seconds: sec, Nanos: ns, Offset: int32(off), Zone: name}, true
}

// TestPropertyRoundTrip writes valuesPerKind randgen values of every
// PropertyKind (and as many DateTimes in random IANA zones of the slim
// database) as node properties of a storetest store in ApplyVersioned batches,
// and reads every one back through NodePropertiesCtx, before and after a
// close and reopen of the store.
func TestPropertyRoundTrip(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := ctxFor(t)
	zones := zoneNames(t)
	kinds := randgen.Kinds()
	want := make([]map[string]lpg.PropertyValue, valuesPerKind)
	for i := range want {
		props := make(map[string]lpg.PropertyValue, len(kinds)+1)
		for _, k := range kinds {
			props[fmt.Sprintf("k%d", k)] = randgen.PropertyValue(r, []lpg.PropertyKind{k}, testfw.Pick(r, []int{0, 16, 256, 4096}))
		}
		zt := lpg.Temporal{Kind: lpg.TemporalDateTime, Seconds: randgen.Int64(r, -1<<40, 1<<40), Offset: int32(r.IntN(18*3600*2+1) - 18*3600), Zone: testfw.Pick(r, zones)}
		props["zoned"] = lpg.TemporalValue(zt)
		want[i] = props
	}
	s := storetest.Open[string, float64](t, env)
	defer func() {
		if err := s.Close(ctx); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()
	const perTx = 100
	g := s.Opened().Graph()
	for lo := 0; lo < len(want); lo += perTx {
		if err := g.ApplyVersioned(func(tx lpg.WriteTx) error {
			wv := g.Writer(tx)
			for i := lo; i < min(lo+perTx, len(want)); i++ {
				for k, v := range want[i] {
					if err := wv.SetNodeProperty(fmt.Sprintf("v%04d", i), k, v); err != nil {
						return fmt.Errorf("node %d property %s = %s: %w", i, k, render(v), err)
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("write batch at %d: %v", lo, err)
		}
	}
	check := func(stage string) {
		t.Helper()
		g := s.Opened().Graph()
		for i, props := range want {
			got, err := g.NodePropertiesCtx(ctx, fmt.Sprintf("v%04d", i))
			if err != nil {
				t.Fatalf("%s: read node %d: %v", stage, i, err)
			}
			for k, v := range props {
				if gv, ok := got[k]; !ok || !sameValue(gv, v) {
					t.Fatalf("%s: node %d property %s reads %s (present %v), wrote %s", stage, i, k, render(gv), ok, render(v))
				}
			}
			if len(got) != len(props) {
				t.Fatalf("%s: node %d has %d properties, wrote %d", stage, i, len(got), len(props))
			}
		}
	}
	check("before reopen")
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := s.Reopen(ctx); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	check("after reopen")
}

// invalidTemporal returns a copy of tv that is not Valid: one field its kind
// forbids or one out of range.
func invalidTemporal(r *rand.Rand, tv lpg.Temporal) lpg.Temporal {
	bad := tv
	switch r.IntN(4) {
	case 0:
		bad.Kind = lpg.TemporalKind(7 + r.IntN(200))
	case 1:
		if tv.Kind == lpg.TemporalDateTime {
			bad.Offset = 18*3600 + 1 + int32(r.IntN(1000))
		} else {
			bad.Zone = "Europe/Lisbon"
		}
	case 2:
		switch tv.Kind {
		case lpg.TemporalLocalTime, lpg.TemporalTime:
			bad.Nanos = 86_400_000_000_000 + int64(r.IntN(1000))
		case lpg.TemporalDate:
			bad.Nanos = 1
		default:
			bad.Nanos = 1_000_000_000 + int64(r.IntN(1000))
		}
	default:
		if tv.Kind == lpg.TemporalDuration {
			bad.Nanos = -1
		} else {
			bad.Months = 1 + int64(r.IntN(100))
		}
	}
	return bad
}

// TestTemporalAndPointEncodings: valuesPerKind randgen values of each
// temporal kind and of points (plus zoned DateTimes of the slim database)
// round-trip through AppendBinary/UnmarshalBinary and
// MarshalText/UnmarshalText, a temporal's String through ParseTemporal; a
// truncated encoding is refused; a temporal that is not Valid and a point
// with an unsupported SRID or a 2D Z are refused by both encoders.
func TestTemporalAndPointEncodings(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	zones := zoneNames(t)
	perKind := map[lpg.TemporalKind]int{}
	for n := 0; len(perKind) < 6 || slices.Min(mapValues(perKind)) < valuesPerKind; n++ {
		var tv lpg.Temporal
		if n%7 == 6 {
			zt, ok := zonedDateTime(t, r, testfw.Pick(r, zones))
			if !ok {
				continue
			}
			tv = zt
		} else {
			tv = randgen.Temporal(r)
		}
		perKind[tv.Kind]++
		b, err := tv.AppendBinary(nil)
		if err != nil {
			t.Fatalf("AppendBinary(%+v): %v", tv, err)
		}
		var back lpg.Temporal
		if err := back.UnmarshalBinary(b); err != nil || back != tv {
			t.Fatalf("binary round trip of %+v = %+v, %v", tv, back, err)
		}
		if err := back.UnmarshalBinary(b[:len(b)-1]); !errors.Is(err, lpg.ErrInvalidTemporal) {
			t.Fatalf("UnmarshalBinary of %+v truncated by one byte: %v, want ErrInvalidTemporal", tv, err)
		}
		txt, err := tv.MarshalText()
		if err != nil {
			t.Fatalf("MarshalText(%+v): %v", tv, err)
		}
		minSeconds := tv.Kind == lpg.TemporalDuration && tv.Seconds == math.MinInt64 && tv.Nanos == 0
		if yearDigits(tv) <= 9 && !minSeconds { // the exclusions: TestTemporalTextYearBeyondNineDigits, TestDurationTextMinSeconds (rmp #3665)
			back = lpg.Temporal{}
			if err := back.UnmarshalText(txt); err != nil || back != tv {
				t.Fatalf("text round trip of %+v via %q = %+v, %v", tv, txt, back, err)
			}
			if p, ok := lpg.ParseTemporal(tv.Kind, tv.String()); !ok || p != tv {
				t.Fatalf("ParseTemporal(%d, %q) = %+v, %v; want %+v", tv.Kind, tv.String(), p, ok, tv)
			}
		}
		bad := invalidTemporal(r, tv)
		if bad.Valid() {
			t.Fatalf("%+v reports Valid", bad)
		}
		if _, err := bad.AppendBinary(nil); !errors.Is(err, lpg.ErrInvalidTemporal) {
			t.Fatalf("AppendBinary(%+v): %v, want ErrInvalidTemporal", bad, err)
		}
		if _, err := bad.MarshalText(); !errors.Is(err, lpg.ErrInvalidTemporal) {
			t.Fatalf("MarshalText(%+v): %v, want ErrInvalidTemporal", bad, err)
		}
	}
	for range valuesPerKind {
		p := randgen.Point(r)
		b, err := p.AppendBinary(nil)
		if err != nil {
			t.Fatalf("AppendBinary(%+v): %v", p, err)
		}
		var back lpg.Point
		if err := back.UnmarshalBinary(b); err != nil || !samePoint(back, p) {
			t.Fatalf("binary round trip of %+v = %+v, %v", p, back, err)
		}
		if err := back.UnmarshalBinary(b[:len(b)-1-r.IntN(len(b)-1)]); err == nil {
			t.Fatalf("UnmarshalBinary of a truncated %+v succeeded", p)
		}
		txt, err := p.MarshalText()
		if err != nil {
			t.Fatalf("MarshalText(%+v): %v", p, err)
		}
		back = lpg.Point{}
		if err := back.UnmarshalText(txt); err != nil || !samePoint(back, p) {
			t.Fatalf("text round trip of %+v via %q = %+v, %v", p, txt, back, err)
		}
		bad := p
		if r.IntN(2) == 0 {
			bad.SRID = testfw.Pick(r, []int64{0, -1, 4327, 7204, math.MaxInt64})
		} else {
			bad.SRID = testfw.Pick(r, []int64{4326, 7203})
			bad.Z = randgen.Float64(r, 1e-300, math.MaxFloat64)
		}
		if _, err := bad.AppendBinary(nil); err == nil {
			t.Fatalf("AppendBinary accepted the invalid point %+v", bad)
		}
		if _, err := bad.MarshalText(); err == nil {
			t.Fatalf("MarshalText accepted the invalid point %+v", bad)
		}
	}
}

// yearDigits returns the number of digits of the year in t's canonical text,
// 0 for a kind without a year.
func yearDigits(t lpg.Temporal) int {
	switch t.Kind {
	case lpg.TemporalDate, lpg.TemporalLocalDateTime, lpg.TemporalDateTime:
	default:
		return 0
	}
	s := strings.TrimLeft(t.String(), "+-")
	return strings.IndexByte(s, '-')
}

// TestTemporalTextYearBeyondNineDigits: a valid Date, LocalDateTime or
// DateTime whose year has ten or more digits round-trips through MarshalText
// and UnmarshalText, and its String through ParseTemporal.
func TestTemporalTextYearBeyondNineDigits(t *testing.T) {
	testfw.Begin(t)
	sec := time.Date(9999999999, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	for _, tv := range []lpg.Temporal{
		{Kind: lpg.TemporalDate, Days: sec / 86400},
		{Kind: lpg.TemporalLocalDateTime, Seconds: sec},
		{Kind: lpg.TemporalDateTime, Seconds: -sec},
	} {
		txt, err := tv.MarshalText()
		if err != nil {
			t.Fatalf("MarshalText(%+v): %v", tv, err)
		}
		var back lpg.Temporal
		if err := back.UnmarshalText(txt); err != nil || back != tv {
			t.Errorf("text round trip of %+v via %q = %+v, %v", tv, txt, back, err)
		}
		if p, ok := lpg.ParseTemporal(tv.Kind, tv.String()); !ok || p != tv {
			t.Errorf("ParseTemporal(%d, %q) = %+v, %v; want %+v", tv.Kind, tv.String(), p, ok, tv)
		}
	}
}

// TestDurationTextMinSeconds: a valid Duration of math.MinInt64 seconds
// round-trips through MarshalText and UnmarshalText.
func TestDurationTextMinSeconds(t *testing.T) {
	testfw.Begin(t)
	tv := lpg.Temporal{Kind: lpg.TemporalDuration, Seconds: math.MinInt64}
	txt, err := tv.MarshalText()
	if err != nil {
		t.Fatalf("MarshalText(%+v): %v", tv, err)
	}
	var back lpg.Temporal
	if err := back.UnmarshalText(txt); err != nil || back != tv {
		t.Fatalf("text round trip of %+v via %q = %+v, %v", tv, txt, back, err)
	}
}

// mapValues returns the values of m.
func mapValues(m map[lpg.TemporalKind]int) []int {
	out := make([]int, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// sameKindTemporal draws a temporal of kind k: a fresh randgen value of that
// kind, or (half the time) a near relative of a, which shares its instant or
// fields so that ties and offset-only differences occur.
func sameKindTemporal(r *rand.Rand, k lpg.TemporalKind, a lpg.Temporal) lpg.Temporal {
	if r.IntN(2) == 0 {
		b := a
		switch r.IntN(3) {
		case 0: // identical
		case 1:
			switch k {
			case lpg.TemporalTime, lpg.TemporalDateTime:
				b.Offset = int32(r.IntN(18*3600*2+1) - 18*3600)
			case lpg.TemporalDate:
				b.Days += int64(r.IntN(3) - 1)
			default:
				b.Nanos = max(0, b.Nanos+int64(r.IntN(3)-1))
			}
		default:
			if k == lpg.TemporalDateTime {
				b.Zone = testfw.Pick(r, []string{"", "Europe/Lisbon", "Asia/Tokyo"})
			}
		}
		if b.Valid() {
			return b
		}
	}
	for {
		if c := randgen.Temporal(r); c.Kind == k {
			return c
		}
	}
}

// instantOf returns t with its offset and zone taken out: a Time as nanoseconds from
// midnight UTC. A DateTime holds its instant already.
func instantOf(t lpg.Temporal) lpg.Temporal {
	if t.Kind == lpg.TemporalTime {
		t.Nanos -= int64(t.Offset) * 1e9
	}
	t.Offset, t.Zone = 0, ""
	return t
}

// TestCompareTemporalOrder: on random triples of one ordered kind
// CompareTemporal reports ok, is antisymmetric (c(a,b) = -c(b,a)), returns 0
// exactly when both are equal, and is transitive; across kinds and for Duration it
// reports not ok.
func TestCompareTemporalOrder(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for i := range testfw.AtLeast(r, 6000) {
		a := randgen.Temporal(r)
		b := sameKindTemporal(r, a.Kind, a)
		c := sameKindTemporal(r, a.Kind, testfw.Pick(r, []lpg.Temporal{a, b}))
		ab, okAB := lpg.CompareTemporal(a, b)
		ba, okBA := lpg.CompareTemporal(b, a)
		if a.Kind == lpg.TemporalDuration {
			if okAB || okBA {
				t.Fatalf("triple %d: Duration %+v and %+v compare ok", i, a, b)
			}
			continue
		}
		bc, okBC := lpg.CompareTemporal(b, c)
		ac, okAC := lpg.CompareTemporal(a, c)
		if !okAB || !okBA || !okBC || !okAC {
			t.Fatalf("triple %d: kind %d values do not compare: %+v %+v %+v", i, a.Kind, a, b, c)
		}
		if ab != -ba {
			t.Fatalf("triple %d: not antisymmetric: c(a,b)=%d c(b,a)=%d for %+v, %+v", i, ab, ba, a, b)
		}
		// A DateTime and a Time are equal by instant: without its offset and zone, a value
		// is its fields.
		ia, ib := instantOf(a), instantOf(b)
		if (ab == 0) != (ia == ib) {
			t.Fatalf("triple %d: c(a,b)=%d but equal is %v for %+v, %+v", i, ab, ia == ib, a, b)
		}
		if ab <= 0 && bc <= 0 && ac > 0 || ab >= 0 && bc >= 0 && ac < 0 {
			t.Fatalf("triple %d: not transitive: c(a,b)=%d c(b,c)=%d c(a,c)=%d for %+v, %+v, %+v", i, ab, bc, ac, a, b, c)
		}
		other := randgen.Temporal(r)
		if other.Kind != a.Kind {
			if _, ok := lpg.CompareTemporal(a, other); ok {
				t.Fatalf("triple %d: kinds %d and %d compare ok", i, a.Kind, other.Kind)
			}
		}
	}
}

// TestPointEquality: == on a randgen point (the property layer's equality) is
// reflexive exactly when no coordinate is NaN, and a copy with one coordinate
// changed is unequal.
func TestPointEquality(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range valuesPerKind {
		p := randgen.Point(r)
		q := p
		nan := math.IsNaN(p.X) || math.IsNaN(p.Y) || math.IsNaN(p.Z)
		if (p == q) == nan {
			t.Fatalf("%+v == its copy is %v, NaN coordinate %v", p, p == q, nan)
		}
		if nan {
			continue
		}
		switch r.IntN(3) {
		case 0:
			if math.IsInf(p.X, 0) {
				q.X = 0
			} else {
				q.X = math.Nextafter(p.X, math.Inf(1))
			}
		case 1:
			q.Y = math.NaN()
		default:
			q.SRID++
		}
		if p == q {
			t.Fatalf("%+v == %+v after one change", p, q)
		}
	}
}

// TestKeySequence: eight goroutines each Add a random step 300 times; each
// sees strictly increasing values, all values are distinct, and the final Load
// is the sum of the steps. SeedOnce raises the sequence only on its first call
// and only upwards.
func TestKeySequence(t *testing.T) {
	env := testfw.Begin(t)
	var seq lpg.KeySequence
	start := uint64(env.Rand().IntN(1 << 20))
	seq.SeedOnce(func() uint64 { return start })
	seq.SeedOnce(func() uint64 { return start + 1<<30 }) // a second call is ignored
	if got := seq.Load(); got != start {
		t.Fatalf("Load after SeedOnce(%d) twice = %d", start, got)
	}
	const workers, adds = 8, 300
	got := make([][]uint64, workers)
	sums := make([]uint64, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wr := env.Fork()
		wg.Go(func() {
			vals := make([]uint64, adds)
			for i := range vals {
				step := uint64(1 + wr.IntN(3))
				sums[w] += step
				vals[i] = seq.Add(step)
			}
			got[w] = vals
		})
	}
	wg.Wait()
	seen := make(map[uint64]bool, workers*adds)
	total := start
	for w, vals := range got {
		total += sums[w]
		for i, v := range vals {
			if i > 0 && v <= vals[i-1] {
				t.Fatalf("worker %d: Add returned %d after %d", w, v, vals[i-1])
			}
			if seen[v] {
				t.Fatalf("worker %d: value %d handed out twice", w, v)
			}
			seen[v] = true
		}
	}
	if seq.Load() != total {
		t.Fatalf("Load = %d, want start + steps = %d", seq.Load(), total)
	}
	var fresh lpg.KeySequence
	fresh.Add(10)
	fresh.SeedOnce(func() uint64 { return 3 })
	if fresh.Load() != 10 {
		t.Fatalf("SeedOnce(3) lowered a sequence at 10 to %d", fresh.Load())
	}
}

// TestCheckToken: CheckToken accepts every name of at most MaxTokenLen bytes
// and refuses every longer one with ErrTokenTooLong, at the bound and at
// random lengths, ASCII and multi-byte.
func TestCheckToken(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	lengths := make([]int, 0, 46)
	lengths = append(lengths, 0, 1, lpg.MaxTokenLen-1, lpg.MaxTokenLen, lpg.MaxTokenLen+1, lpg.MaxTokenLen+2)
	for range 40 {
		lengths = append(lengths, r.IntN(2*lpg.MaxTokenLen))
	}
	for _, n := range lengths {
		for _, unit := range []string{"a", "é", "🐘"} {
			name := strings.Repeat(unit, n/len(unit)) + strings.Repeat("x", n%len(unit))
			err := lpg.CheckToken("node label", name)
			if len(name) <= lpg.MaxTokenLen && err != nil {
				t.Fatalf("CheckToken of %d bytes: %v", len(name), err)
			}
			if len(name) > lpg.MaxTokenLen && !errors.Is(err, lpg.ErrTokenTooLong) {
				t.Fatalf("CheckToken of %d bytes: %v, want ErrTokenTooLong", len(name), err)
			}
		}
	}
}
