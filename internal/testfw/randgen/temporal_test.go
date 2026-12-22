package randgen

import (
	"archive/zip"
	"io"
	"math"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// zoneinfoZip is the slim IANA database the TCK pins (Makefile ZONEINFO).
const zoneinfoZip = "../../../cypher/tck/testdata/zoneinfo-slim.zip"

// TestTemporalValidAndBounds checks that every generated temporal is Valid,
// lies in the openCypher year range the write boundary accepts (rmp #3767),
// and survives its binary encoding, that every kind is produced, and that the
// bounds are reached: both end years of each dated kind, offsets, nanoseconds.
func TestTemporalValidAndBounds(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	kinds := map[value.TemporalKind]bool{}
	hit := map[string]bool{}
	for range 20_000 {
		v := Temporal(r)
		if !v.Valid() {
			t.Fatalf("invalid temporal %+v", v)
		}
		if !v.YearInRange() {
			t.Fatalf("temporal %+v lies outside the openCypher year range", v)
		}
		b, err := v.AppendBinary(nil)
		if err != nil {
			t.Fatalf("AppendBinary(%+v): %v", v, err)
		}
		var back value.Temporal
		if err := back.UnmarshalBinary(b); err != nil || back != v {
			t.Fatalf("binary round trip of %+v: %+v, %v", v, back, err)
		}
		kinds[v.Kind] = true
		hasOffset := v.Kind == value.TemporalTime || v.Kind == value.TemporalDateTime
		hit["offset-max"] = hit["offset-max"] || hasOffset && v.Offset == maxOffsetSeconds
		hit["offset-min"] = hit["offset-min"] || hasOffset && v.Offset == -maxOffsetSeconds
		hit["nanos-0"] = hit["nanos-0"] || v.Kind != value.TemporalDate && v.Nanos == 0
		hit["nanos-day-max"] = hit["nanos-day-max"] || v.Kind == value.TemporalLocalTime && v.Nanos == nanosPerDay-1
		hit["nanos-sec-max"] = hit["nanos-sec-max"] || v.Kind == value.TemporalDuration && v.Nanos == nanosPerSecond-1
		hit["days-min"] = hit["days-min"] || v.Kind == value.TemporalDate && v.Days == minCypherDays
		hit["days-max"] = hit["days-max"] || v.Kind == value.TemporalDate && v.Days == maxCypherDays
		hit["ldt-min"] = hit["ldt-min"] || v.Kind == value.TemporalLocalDateTime && v.Seconds == minCypherSec
		hit["ldt-max"] = hit["ldt-max"] || v.Kind == value.TemporalLocalDateTime && v.Seconds == maxCypherSec
		wall := v.Seconds + int64(v.Offset)
		hit["wall-min"] = hit["wall-min"] || v.Kind == value.TemporalDateTime && wall == minCypherSec
		hit["wall-max"] = hit["wall-max"] || v.Kind == value.TemporalDateTime && wall == maxCypherSec
		hit["zone"] = hit["zone"] || v.Zone != ""
	}
	for k := value.TemporalDate; k <= value.TemporalDuration; k++ {
		if !kinds[k] {
			t.Errorf("kind %d never produced", k)
		}
	}
	for _, name := range []string{"offset-max", "offset-min", "nanos-0", "nanos-day-max", "nanos-sec-max", "days-min", "days-max", "ldt-min", "ldt-max", "wall-min", "wall-max", "zone"} {
		if !hit[name] {
			t.Errorf("bound %s never reached", name)
		}
	}
}

// loadZone reads zone name from the slim zoneinfo archive.
func loadZone(t *testing.T, zr *zip.ReadCloser, name string) *time.Location {
	t.Helper()
	f, err := zr.Open(name)
	if err != nil {
		t.Fatalf("zone %s not in %s: %v", name, zoneinfoZip, err)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read zone %s: %v", name, err)
	}
	loc, err := time.LoadLocationFromTZData(name, data)
	if err != nil {
		t.Fatalf("parse zone %s: %v", name, err)
	}
	return loc
}

// TestZoneTables checks the DST transition and fixed-zone tables against the
// slim zoneinfo archive: every zone is present, each transition changes the
// offset from Before to After at At, and each fixed zone has its offset at
// instants decades apart.
func TestZoneTables(t *testing.T) {
	testfw.Begin(t)
	zr, err := zip.OpenReader(zoneinfoZip)
	if err != nil {
		t.Fatalf("open %s: %v", zoneinfoZip, err)
	}
	defer zr.Close()
	offsetAt := func(loc *time.Location, sec int64) int32 {
		_, off := time.Unix(sec, 0).In(loc).Zone()
		return int32(off)
	}
	for _, d := range dstTransitions {
		loc := loadZone(t, zr, d.Zone)
		if got := offsetAt(loc, d.At-1); got != d.Before {
			t.Errorf("%s at %d-1: offset %d, table %d", d.Zone, d.At, got, d.Before)
		}
		if got := offsetAt(loc, d.At); got != d.After {
			t.Errorf("%s at %d: offset %d, table %d", d.Zone, d.At, got, d.After)
		}
	}
	for _, z := range fixedZones {
		loc := loadZone(t, zr, z.Zone)
		for _, sec := range []int64{-2e9, 0, 1.7e9, 4e9} {
			if got := offsetAt(loc, sec); got != z.Offset {
				t.Errorf("%s at %d: offset %d, table %d", z.Zone, sec, got, z.Offset)
			}
		}
	}
}

// TestPointBounds checks that every point survives its binary encoding, that
// each SRID is produced, that WGS-84 coordinates stay within their ranges
// and reach ±90 and ±180, and that 2D points carry Z = 0.
func TestPointBounds(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	srids := map[int64]bool{}
	edges := map[float64]bool{}
	for range 20_000 {
		p := Point(r)
		b, err := p.AppendBinary(nil)
		if err != nil {
			t.Fatalf("AppendBinary(%+v): %v", p, err)
		}
		var back value.Point
		if err := back.UnmarshalBinary(b); err != nil || !samePoint(back, p) {
			t.Fatalf("binary round trip of %+v: %+v, %v", p, back, err)
		}
		srids[p.SRID] = true
		switch p.SRID {
		case sridWGS84, sridWGS843D:
			if p.X < -180 || p.X > 180 || p.Y < -90 || p.Y > 90 {
				t.Fatalf("WGS-84 point out of range: %+v", p)
			}
			for _, e := range []float64{-180, 180} {
				if p.X == e {
					edges[e] = true
				}
			}
			for _, e := range []float64{-90, 90} {
				if p.Y == e {
					edges[e+1000] = true // latitude edges keyed apart from longitude ones
				}
			}
		}
		if (p.SRID == sridWGS84 || p.SRID == sridCartesian) && p.Z != 0 {
			t.Fatalf("2D point with Z: %+v", p)
		}
	}
	for _, s := range []int64{sridWGS84, sridWGS843D, sridCartesian, sridCartesian3D} {
		if !srids[s] {
			t.Errorf("SRID %d never produced", s)
		}
	}
	if len(edges) != 4 {
		t.Errorf("WGS-84 edges reached: %v, want ±180 longitude and ±90 latitude", edges)
	}
}

// samePoint compares points bitwise, so NaN coordinates compare equal.
func samePoint(a, b value.Point) bool {
	return a.SRID == b.SRID && math.Float64bits(a.X) == math.Float64bits(b.X) &&
		math.Float64bits(a.Y) == math.Float64bits(b.Y) && math.Float64bits(a.Z) == math.Float64bits(b.Z)
}
