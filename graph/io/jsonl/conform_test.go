package jsonl_test

import (
	"context"
	"io"
	"testing"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/ioconf"
)

// TestConformance runs the ioconf identity suite over JSON Lines: node
// records with labels, typed property records and weighted edge records; a
// string that is not valid UTF-8 is refused with ErrInvalidUTF8, a temporal
// with a year outside -999999999..+999999999 with lpg.ErrInvalidTemporal.
func TestConformance(t *testing.T) {
	testfw.Begin(t)
	ioconf.Run(t, &ioconf.Format{
		Name: "jsonl",
		WriteEdges: func(ctx context.Context, w io.Writer, a *adjlist.AdjList[string, int64]) error {
			_, err := jsonl.WriteCtx(ctx, w, a)
			return err
		},
		ReadEdges: func(ctx context.Context, r io.Reader) (*adjlist.AdjList[string, int64], error) {
			a, _, err := jsonl.ReadIntoCtx(ctx, r, adjlist.Config{})
			return a, err
		},
		WriteProps: func(ctx context.Context, w io.Writer, g *lpg.Graph[string, int64]) error {
			_, err := jsonl.WriteWithPropsCtx(ctx, w, g)
			return err
		},
		ReadProps: func(ctx context.Context, r io.Reader) (*lpg.Graph[string, int64], error) {
			g, _, err := jsonl.ReadWithPropsCtx(ctx, r, lpg.Config{})
			return g, err
		},
		WriteStore: func(ctx context.Context, w io.Writer, g *ioconf.Store) error {
			_, err := jsonl.WriteStoreWithPropsCtx(ctx, w, g)
			return err
		},
		ImportStore: func(ctx context.Context, r io.Reader, g *ioconf.Store) error {
			_, err := jsonl.ImportStore(ctx, r, g, jsonl.DefaultMaxBytes)
			return err
		},
		BuildStore: func(ctx context.Context, r io.Reader, dir string) error {
			_, err := jsonl.BuildStore(ctx, r, dir, jsonl.DefaultMaxBytes)
			return err
		},
		Isolated:        true,
		StringOK:        utf8.ValidString,
		InvalidErr:      jsonl.ErrInvalidUTF8,
		ValueOK:         ioconf.TemporalInRange,
		InvalidValueErr: lpg.ErrInvalidTemporal,
	})
}
