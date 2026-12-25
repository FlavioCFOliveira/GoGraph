package calendar_test

import (
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/calendar"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestZoneName_4000: a zone of the database has its name, with or without a slash; a
// fixed offset has none, whatever it is called.
func TestZoneName_4000(t *testing.T) {
	r := testfw.Begin(t).Rand()
	at := time.Unix(r.Int64N(1<<31), 0)
	for name, want := range map[string]string{
		"Europe/Lisbon": "Europe/Lisbon", "CET": "CET", "Japan": "Japan", "EST5EDT": "EST5EDT",
		"Etc/GMT+5": "Etc/GMT+5", "UTC": "", "Universal": "Universal", "GMT": "GMT",
		"GMT0": "GMT0", "Greenwich": "Greenwich", "UCT": "UCT", "Zulu": "Zulu", "EST": "",
	} {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Fatal(err)
		}
		if got := calendar.ZoneName(at.In(loc)); got != want {
			t.Errorf("zone %s at %v: %q, want %q", name, at, got, want)
		}
	}
	for _, c := range []struct {
		name   string
		offset int
		want   string
	}{
		{"", 3600, ""}, {"GMT", 0, "GMT"}, {"GMT", 3600, ""}, {"CET", 0, ""}, {"CET", 3600, ""}, {"+01:00", 3600, ""}, {"UTC+01:00", 3600, ""},
		{"Europe/Lisbon", 5 * 3600, ""}, {"Future/Zone", 3600, "Future/Zone"},
	} {
		if got := calendar.ZoneName(at.In(time.FixedZone(c.name, c.offset))); got != c.want {
			t.Errorf("fixed zone %q at %d: %q, want %q", c.name, c.offset, got, c.want)
		}
	}
	if got := calendar.ZoneName(at.In(time.Local)); got != "" && time.Local.String() == "Local" {
		t.Errorf("time.Local: %q", got)
	}
}
