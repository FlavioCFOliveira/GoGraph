package ir

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestClassifyDDL_FirstLetter: the look at the first letter (rmp #4179) turns away no schema
// statement, whatever blanks and comments come first and in whatever case it is written.
func TestClassifyDDL_FirstLetter(t *testing.T) {
	r := testfw.Begin(t).Rand()
	blanks := []string{"", " ", "\n\t", "/* RETURN 1 */", "// MATCH (n)\n", "\u00a0", " /**/ // x\r"}
	statements := map[string]string{
		"CREATE INDEX i FOR (n:L) ON (n.p)":     ddlCreateIndex,
		"CREATE LOOKUP INDEX i":                 ddlCreateLookupIndex,
		"CREATE CONSTRAINT c":                   ddlCreateConstraint,
		"DROP INDEX i":                          ddlDropIndex,
		"DROP CONSTRAINT c":                     ddlDropConstraint,
		"SHOW INDEXES":                          ddlShow,
		"SHOW CONSTRAINT":                       ddlShow,
		"CREATE (n)":                            "",
		"SHOW DEFAULT DATABASE":                 "",
		"DELETE n":                              "",
		"MATCH (n) RETURN n":                    "",
		"ſHOW INDEXES":                          "",
		"`CREATE` INDEX":                        "",
		"(CREATE INDEX":                         "",
		"/* open CREATE INDEX i FOR (n) ON n.p": "",
		"":                                      "",
	}
	for q, want := range statements {
		for _, blank := range blanks {
			text := blank + q
			switch r.IntN(3) {
			case 0:
				text = blank + strings.ToLower(q)
			case 1:
				text = blank + strings.ToUpper(q)
			}
			if strings.HasPrefix(q, "ſ") {
				text = blank + q // upper case would make it an S
			}
			if got, _ := classifyDDL(text); got != want {
				t.Errorf("%q: %q, want %q", text, got, want)
			}
		}
	}
}
