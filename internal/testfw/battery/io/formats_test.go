package iobattery_test

import (
	"context"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/csv"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/graphml"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/ioconf"
)

// reader is one reader of a format: it reads r with byte cap max (0: the
// format's default) and returns the graph's canonical form.
type reader struct {
	name string
	read func(ctx context.Context, r io.Reader, max int64) ([]string, error)
	// props selects payloads written by the property writer.
	props bool
}

// format is one interchange format of the battery.
type format struct {
	name    string
	conf    ioconf.Format
	tooBig  error // the format's ErrInputTooLarge
	readers []reader
}

// canonAdj returns the canonical form of an adjacency-list read.
func canonAdj(a *adjlist.AdjList[string, int64], err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	return ioconf.CanonAdjList(a), nil
}

// lpgCanon is filled by the test with a canonical-form function bound to its t.
type lpgCanon func(g *lpg.Graph[string, int64]) []string

// formats returns the battery's formats; canon renders an lpg graph.
func formats(canon lpgCanon) []format {
	props := func(g *lpg.Graph[string, int64], _ int, err error) ([]string, error) {
		if err != nil {
			return nil, err
		}
		defer func() { _ = g.Close() }() // a read-back graph; close errors do not affect the comparison
		return canon(g), nil
	}
	csvOpts := func(max int64) csv.Options {
		o := csv.DefaultOptions()
		if max > 0 {
			o.MaxBytes = max
		}
		return o
	}
	capOr := func(max, def int64) int64 {
		if max > 0 {
			return max
		}
		return def
	}
	return []format{
		{
			name:   "csv",
			tooBig: csv.ErrInputTooLarge,
			conf: ioconf.Format{
				Name: "csv",
				WriteEdges: func(ctx context.Context, w io.Writer, a *adjlist.AdjList[string, int64]) error {
					_, err := csv.WriteCtx(ctx, w, a, csv.DefaultOptions())
					return err
				},
				StringOK:   func(s string) bool { return !strings.Contains(s, "\r\n") },
				InvalidErr: csv.ErrCRLFInKey,
			},
			readers: []reader{{name: "ReadIntoCtx", read: func(ctx context.Context, r io.Reader, max int64) ([]string, error) {
				a, _, err := csv.ReadIntoCtx(ctx, r, csvOpts(max))
				return canonAdj(a, err)
			}}},
		},
		{
			name:   "graphml",
			tooBig: graphml.ErrInputTooLarge,
			conf: ioconf.Format{
				Name:            "graphml",
				WriteEdges:      graphml.WriteCtx,
				WriteProps:      graphml.WriteWithPropsCtx,
				Isolated:        true,
				StringOK:        xmlChars,
				InvalidErr:      graphml.ErrInvalidXMLChar,
				ValueOK:         ioconf.TemporalInRange,
				InvalidValueErr: lpg.ErrInvalidTemporal,
			},
			readers: []reader{
				{name: "ReadIntoCappedCtx", read: func(ctx context.Context, r io.Reader, max int64) ([]string, error) {
					a, _, err := graphml.ReadIntoCappedCtx(ctx, r, capOr(max, graphml.DefaultMaxBytes))
					return canonAdj(a, err)
				}},
				{name: "ReadWithPropsCappedCtx", props: true, read: func(ctx context.Context, r io.Reader, max int64) ([]string, error) {
					return props(graphml.ReadWithPropsCappedCtx(ctx, r, capOr(max, graphml.DefaultMaxBytes)))
				}},
			},
		},
		{
			name:   "jsonl",
			tooBig: jsonl.ErrInputTooLarge,
			conf: ioconf.Format{
				Name: "jsonl",
				WriteEdges: func(ctx context.Context, w io.Writer, a *adjlist.AdjList[string, int64]) error {
					_, err := jsonl.WriteCtx(ctx, w, a)
					return err
				},
				WriteProps: func(ctx context.Context, w io.Writer, g *lpg.Graph[string, int64]) error {
					_, err := jsonl.WriteWithPropsCtx(ctx, w, g)
					return err
				},
				Isolated:        true,
				StringOK:        utf8.ValidString,
				InvalidErr:      jsonl.ErrInvalidUTF8,
				ValueOK:         ioconf.TemporalInRange,
				InvalidValueErr: lpg.ErrInvalidTemporal,
			},
			readers: []reader{
				{name: "ReadIntoCappedCtx", read: func(ctx context.Context, r io.Reader, max int64) ([]string, error) {
					a, _, err := jsonl.ReadIntoCappedCtx(ctx, r, adjlist.Config{}, capOr(max, jsonl.DefaultMaxBytes))
					return canonAdj(a, err)
				}},
				{name: "ReadWithPropsCappedCtx", props: true, read: func(ctx context.Context, r io.Reader, max int64) ([]string, error) {
					return props(jsonl.ReadWithPropsCappedCtx(ctx, r, lpg.Config{}, capOr(max, jsonl.DefaultMaxBytes)))
				}},
			},
		},
	}
}

// xmlChars reports whether s is valid UTF-8 made only of XML 1.0 Char
// production code points.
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
