package csv_test

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	csv "github.com/FlavioCFOliveira/GoGraph/graph/io/csv"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestWrite_CRLFInKey_3761: a key holding CR LF, as the source or the
// destination of an edge, makes Write fail with ErrCRLFInKey, because the
// reader (encoding/csv) would read the CR LF back as LF; a lone CR or LF
// round-trips, and a CR LF key on an isolated node, which an edge list does
// not write, is not refused. Before rmp #3761 the writer wrote the key and the
// reader silently altered it.
func TestWrite_CRLFInKey_3761(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		name, src, dst string
		refused        bool
	}{
		{"crlf-src", "a\r\nb", "c", true},
		{"crlf-dst", "a", "x\r\n", true},
		{"lone-cr", "a\rb", "c\r", false},
		{"lone-lf", "a\nb", "\nc", false},
		{"lf-cr", "a\n\rb", "c", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := adjlist.New[string, int64](adjlist.Config{})
			if err := a.AddEdge(tc.src, tc.dst, 7); err != nil {
				t.Fatalf("AddEdge: %v", err)
			}
			if err := a.AddNode("isolated\r\n"); err != nil {
				t.Fatalf("AddNode: %v", err)
			}
			var b bytes.Buffer
			_, err := csv.Write(&b, a, csv.DefaultOptions())
			if tc.refused {
				if !errors.Is(err, csv.ErrCRLFInKey) {
					t.Fatalf("Write: error %v, want one wrapping ErrCRLFInKey", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Write: %v", err)
			}
			back, _, err := csv.ReadInto(bytes.NewReader(b.Bytes()), csv.DefaultOptions())
			if err != nil {
				t.Fatalf("ReadInto: %v\n%q", err, b.Bytes())
			}
			var got []string
			for dst, w := range back.Neighbours(tc.src) {
				got = append(got, fmt.Sprintf("%q:%d", dst, w))
			}
			if want := fmt.Sprintf("%q:7", tc.dst); len(got) != 1 || got[0] != want || back.Order() != 2 {
				t.Fatalf("read back %d nodes, edges from %q %v, want 2 nodes and [%s]: %q", back.Order(), tc.src, got, want, b.Bytes())
			}
		})
	}
}
