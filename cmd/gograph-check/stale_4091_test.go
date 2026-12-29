package main

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
)

// TestStaleEntriesAreNoDamage_4091: stale index entries are counted and leave the exit
// status alone; damage beside them does not hide behind them.
func TestStaleEntriesAreNoDamage_4091(t *testing.T) {
	testfw.Begin(t)
	stale := check.VerifyFinding{File: "pages/index.bin", Page: 11, Offset: 64, Rule: "stale-index-entry", Text: "stale", Harmless: true}
	damage := check.VerifyFinding{File: "pages/index.bin", Page: 12, Offset: -1, Rule: "property-index", Text: "misses an entry"}
	for _, tc := range []struct {
		findings []check.VerifyFinding
		code     int
		want     string
	}{
		{[]check.VerifyFinding{stale}, exitSound, "the store is sound"},
		{[]check.VerifyFinding{stale, damage}, exitDamaged, "THE STORE IS DAMAGED"},
	} {
		var out, errw strings.Builder
		code := printReport(&out, &errw, &check.VerifyReport{Findings: tc.findings, StaleIndexEntries: 7}, "the store is sound")
		if s := out.String(); code != tc.code || !strings.Contains(s, tc.want) || !strings.Contains(s, "7 stale index entries (harmless)") || errw.Len() != 0 {
			t.Errorf("exit %d, want %d: %s%s", code, tc.code, s, &errw)
		}
	}
}
