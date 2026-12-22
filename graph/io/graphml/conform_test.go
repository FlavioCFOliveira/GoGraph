package graphml_test

import (
	"context"
	"io"
	"testing"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/graphml"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/ioconf"
)

// TestConformance runs the ioconf identity suite over GraphML: nodes,
// labels, typed properties and weighted edges; a string outside the XML 1.0
// Char production is refused with ErrInvalidXMLChar.
func TestConformance(t *testing.T) {
	testfw.Begin(t)
	ioconf.Run(t, &ioconf.Format{
		Name:       "graphml",
		WriteEdges: graphml.WriteCtx,
		ReadEdges: func(ctx context.Context, r io.Reader) (*adjlist.AdjList[string, int64], error) {
			a, _, err := graphml.ReadIntoCtx(ctx, r)
			return a, err
		},
		WriteProps: graphml.WriteWithPropsCtx,
		ReadProps: func(ctx context.Context, r io.Reader) (*lpg.Graph[string, int64], error) {
			g, _, err := graphml.ReadWithPropsCtx(ctx, r)
			return g, err
		},
		WriteStore: graphml.WriteStoreWithPropsCtx,
		ImportStore: func(ctx context.Context, r io.Reader, g *ioconf.Store) error {
			_, err := graphml.ImportStore(ctx, r, g, graphml.DefaultMaxBytes)
			return err
		},
		BuildStore: func(ctx context.Context, r io.Reader, dir string) error {
			_, err := graphml.BuildStore(ctx, r, dir, graphml.DefaultMaxBytes)
			return err
		},
		Isolated:   true,
		StringOK:   xmlChars,
		InvalidErr: graphml.ErrInvalidXMLChar,
		Defects: []ioconf.Defect{{
			Name:   "extended-year-temporal",
			Awaits: "rmp #3762: graphml writes temporal values with a year outside 0000-9999 that its reader refuses",
			Value:  ioconf.ExtendedYearTemporal,
		}},
	})
}

// xmlChars reports whether s is valid UTF-8 made only of XML 1.0 Char
// production code points (#x9, #xA, #xD, #x20-#xD7FF, #xE000-#xFFFD,
// #x10000-#x10FFFF).
func xmlChars(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, c := range s {
		if c != 0x9 && c != 0xA && c != 0xD && (c < 0x20 || c > 0xD7FF) && (c < 0xE000 || c > 0xFFFD) && (c < 0x10000 || c > 0x10FFFF) {
			return false
		}
	}
	return true
}
