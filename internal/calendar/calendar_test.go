package calendar_test

import (
	"archive/zip"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/calendar"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// TestDateForms compares every constructor with a walk over the days of a few years, the
// leap years and the years of 53 weeks included.
func TestDateForms(t *testing.T) {
	env := testfw.Begin(t)
	years := []int{
		1900, 2000, 2015, 2019, 2020, 2021, -4, calendar.MinYear, calendar.MaxYear,
		env.Rand().IntN(20_000) - 10_000,
	}
	for _, year := range years {
		first := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)
		days, weeks := map[calendar.Date]bool{}, int64(0)
		for d := first; d.Year() == year; d = d.AddDate(0, 0, 1) {
			want := calendar.Date{Year: d.Year(), Month: int(d.Month()), Day: d.Day()}
			days[want] = true
			y, w := d.ISOWeek()
			if y == year {
				weeks = max(weeks, int64(w))
			}
			q := (int64(d.Month()) + 2) / 3
			start := time.Date(year, time.Month(q*3-2), 1, 0, 0, 0, 0, time.UTC)
			got := []calendar.Date{
				must(t)(calendar.FromMonth(int64(year), int64(d.Month()), int64(d.Day()))),
				must(t)(calendar.FromOrdinal(int64(year), int64(d.YearDay()))),
				must(t)(calendar.FromQuarter(int64(year), q, int64(d.Sub(start).Hours()/24)+1)),
			}
			if y >= calendar.MinYear && y <= calendar.MaxYear {
				got = append(got, must(t)(calendar.FromWeek(int64(y), int64(w), int64(calendar.ISOWeekday(d)))))
			}
			for i, g := range got {
				if g != want {
					t.Fatalf("constructor %d of %v gives %v", i, want, g)
				}
			}
		}
		if got := calendar.WeeksIn(int64(year)); year < calendar.MaxYear && got != weeks {
			t.Errorf("WeeksIn(%d) = %d, want %d", year, got, weeks)
		}
		if _, err := calendar.FromOrdinal(int64(year), int64(len(days)+1)); err == nil {
			t.Errorf("year %d: day %d accepted", year, len(days)+1)
		}
		for m := int64(-1); m <= 14; m++ {
			for d := int64(-1); d <= 33; d++ {
				_, err := calendar.FromMonth(int64(year), m, d)
				if exists := days[calendar.Date{Year: year, Month: int(m), Day: int(d)}]; exists != (err == nil) {
					t.Fatalf("FromMonth(%d, %d, %d): error %v, exists %v", year, m, d, err, exists)
				}
			}
		}
	}
}

func must(t *testing.T) func(calendar.Date, error) calendar.Date {
	return func(d calendar.Date, err error) calendar.Date {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
}

func TestZone(t *testing.T) {
	testfw.Begin(t)
	at := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		zone, name string
		offset     int
	}{
		{"+18:00", "+18:00", 64800}, {"-00:30", "-00:30", -1800}, {"+01:30:30", "+01:30:30", 5430},
		{"+00:00", "UTC", 0}, {"Z", "UTC", 0}, {"utc", "UTC", 0}, {"gmt", "GMT", 0}, {"zulu", "Zulu", 0}, {"UTC+01:00", "UTC+01:00", 3600},
		{"europe/STOCKHOLM", "Europe/Stockholm", 3600}, {"America/New York", "America/New_York", -18000},
		{"Etc/GMT+5", "Etc/GMT+5", -18000}, {"America/Port-au-Prince", "America/Port-au-Prince", -18000},
	} {
		loc, err := calendar.Zone(c.zone)
		if err != nil {
			t.Errorf("Zone(%q): %v", c.zone, err)
			continue
		}
		if _, off := at.In(loc).Zone(); off != c.offset || loc.String() != c.name {
			t.Errorf("Zone(%q) = %s at %d, want %s at %d", c.zone, loc, off, c.name, c.offset)
		}
	}
	for _, zone := range []string{
		"", " ", "Local", "EST", "GMT+0", "Nowhere/Land", "../x", "/etc/localtime", "posix/Europe/Lisbon", "zone.tab",
		"+", "-", "+1", "+01", "+0100", "+01:0", "+01:60", "+01:00:60", "+18:01", "+18:00:01", "+99:99", "+0a:00", "+-1:00",
		"UTC+1", "UTC+19:00", "+01:00 ", " +01:00", "+01:00[Europe/Lisbon]",
	} {
		if loc, err := calendar.Zone(zone); err == nil {
			t.Errorf("Zone(%q) = %v, want an error", zone, loc)
		}
	}
}

// TestZoneList compares the accepted names with the time zone database that the
// repository keeps. A failure after a new release of the database means that zoneList
// needs the new names.
func TestZoneList(t *testing.T) {
	testfw.Begin(t)
	db, err := zip.OpenReader("../../cypher/tck/testdata/zoneinfo-slim.zip")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }() // read only
	refused := map[string]bool{"EST": true, "HST": true, "MST": true, "ROC": true, "GMT+0": true, "GMT-0": true, "Factory": true}
	names := 0
	for _, f := range db.File {
		if strings.HasSuffix(f.Name, "/") {
			continue
		}
		names++
		if _, err := calendar.NamedZone(f.Name); (err != nil) != refused[f.Name] {
			t.Errorf("NamedZone(%q): error %v, want one: %v", f.Name, err, refused[f.Name])
		}
	}
	if names < 500 {
		t.Fatalf("the database holds %d names", names)
	}
}
