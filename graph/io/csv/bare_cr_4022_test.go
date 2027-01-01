package csv_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/io/csv"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestReadersRefuseBareCRLineEnds_4022: a file whose lines end in CR alone gave no rows
// and no error, because the header or a comment took the whole file.
func TestReadersRefuseBareCRLineEnds_4022(t *testing.T) {
	testfw.Begin(t)
	for name, c := range map[string]struct {
		text   string
		header bool
		rows   int // -1: refused
	}{
		"header":             {"src,dst,weight\ra,b,1\rb,c,2\r", true, -1},
		"comment":            {"# edges\ra,b,1\rb,c,2\r", false, -1},
		"CR LF":              {"src,dst,weight\r\na,b,1\r\nb,c,2\r\n", true, 2},
		"CR in a quoted key": {"\"a\rx\",b,1\nb,c,2\n", false, 2},
	} {
		for _, delim := range []rune{',', 'é'} {
			opts := csv.DefaultOptions()
			opts.HasHeader, opts.Delimiter = c.header, delim
			text := strings.ReplaceAll(c.text, ",", string(delim))
			check := func(reader string, rows int, err error) {
				t.Helper()
				if c.rows < 0 && !errors.Is(err, csv.ErrBareCR) || c.rows >= 0 && (err != nil || rows != c.rows) {
					t.Errorf("%s, delimiter %c, %s: %d rows and %v, want %d", name, delim, reader, rows, err, c.rows)
				}
			}
			_, rows, err := csv.ReadInto(strings.NewReader(text), opts)
			check("ReadInto", rows, err)
			rows, err = csv.BuildStore(t.Context(), strings.NewReader(text), filepath.Join(t.TempDir(), "s"), opts)
			check("BuildStore", rows, err)
		}
	}
}
