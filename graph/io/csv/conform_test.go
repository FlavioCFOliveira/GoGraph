package csv_test

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/csv"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/ioconf"
)

// TestConformance runs the ioconf identity suite over the CSV edge list: an
// edge list carries neither isolated nodes, labels nor properties.
func TestConformance(t *testing.T) {
	testfw.Begin(t)
	opts := csv.DefaultOptions()
	ioconf.Run(t, &ioconf.Format{
		Name: "csv",
		WriteEdges: func(ctx context.Context, w io.Writer, a *adjlist.AdjList[string, int64]) error {
			_, err := csv.WriteCtx(ctx, w, a, opts)
			return err
		},
		ReadEdges: func(ctx context.Context, r io.Reader) (*adjlist.AdjList[string, int64], error) {
			a, _, err := csv.ReadIntoCtx(ctx, r, opts)
			return a, err
		},
		WriteStore: func(ctx context.Context, w io.Writer, g *ioconf.Store) error {
			_, err := csv.WriteStoreCtx(ctx, w, g, opts)
			return err
		},
		ImportStore: func(ctx context.Context, r io.Reader, g *ioconf.Store) error {
			_, err := csv.ImportStore(ctx, r, g, opts)
			return err
		},
		BuildStore: func(ctx context.Context, r io.Reader, dir string) error {
			_, err := csv.BuildStore(ctx, r, dir, opts)
			return err
		},
		Defects: []ioconf.Defect{{
			Name:   "crlf-in-key",
			Awaits: "rmp #3761: csv round trip turns CR LF inside a key into LF",
			String: func(s string) bool { return strings.Contains(s, "\r\n") },
		}},
	})
}
