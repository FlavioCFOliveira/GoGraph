package jsonl_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestRead_InvalidUTF8_3766: every reader refuses a line that is not valid
// UTF-8 — a node key, an edge endpoint, a string property value — with
// ErrInvalidUTF8 naming the row, instead of importing U+FFFD. Before rmp
// #3766 encoding/json replaced the invalid bytes without an error. A
// well-formed multi-byte key still reads, and a byte cap that cuts a
// multi-byte rune still reports ErrInputTooLarge.
func TestRead_InvalidUTF8_3766(t *testing.T) {
	env := testfw.Begin(t)
	const (
		node     = `{"type":"node","id":"n"}` + "\n"
		badKey   = `{"type":"node","id":"a` + "\xff" + `b"}` + "\n"
		badEdge  = `{"type":"edge","src":"n","dst":"a` + "\xff" + `b"}` + "\n"
		badValue = `{"type":"property","id":"n","key":"p","value":"a` + "\xff" + `b","kind":"string"}` + "\n"
	)
	ctx := context.Background()
	readers := []struct {
		name string
		read func(in string) error
	}{
		{"ReadIntoCtx", func(in string) error {
			a, _, err := jsonl.ReadIntoCtx(ctx, strings.NewReader(in), adjlist.Config{})
			if a != nil {
				t.Errorf("ReadIntoCtx returned a graph with error %v", err)
			}
			return err
		}},
		{"ReadWithPropsCtx", func(in string) error {
			g, _, err := jsonl.ReadWithPropsCtx(ctx, strings.NewReader(in), lpg.Config{})
			if g != nil {
				t.Errorf("ReadWithPropsCtx returned a graph with error %v", err)
				if cerr := g.Close(); cerr != nil {
					t.Errorf("Close: %v", cerr)
				}
			}
			return err
		}},
		{"BuildStore", func(in string) error {
			_, err := jsonl.BuildStore(ctx, strings.NewReader(in), filepath.Join(env.TempDir(), "db"), jsonl.DefaultMaxBytes)
			return err
		}},
	}
	for _, tc := range []struct {
		name, in string
		props    bool // the line is a property record: readers of edges reject its type
	}{
		{"node-key", node + badKey, false},
		{"edge-endpoint", node + badEdge, false},
		{"string-value", node + badValue, true},
	} {
		for _, r := range readers {
			if tc.props && r.name == "ReadIntoCtx" {
				continue
			}
			t.Run(tc.name+"/"+r.name, func(t *testing.T) {
				err := r.read(tc.in)
				if !errors.Is(err, jsonl.ErrInvalidUTF8) {
					t.Fatalf("error %v, want one wrapping ErrInvalidUTF8", err)
				}
				if !strings.Contains(err.Error(), "row 2") {
					t.Fatalf("error %q does not name row 2", err)
				}
			})
		}
	}

	t.Run("valid-multibyte-key", func(t *testing.T) {
		const key = "caf\u00e9"
		in := `{"type":"node","id":"` + key + `"}` + "\n" + `{"type":"property","id":"` + key + `","key":"p","value":"` + key + `","kind":"rawstring"}` + "\n"
		g, _, err := jsonl.ReadWithPropsCtx(ctx, strings.NewReader(in), lpg.Config{})
		if err != nil {
			t.Fatalf("ReadWithPropsCtx: %v", err)
		}
		defer func() {
			if err := g.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}()
		if v, ok := g.GetNodeProperty(key, "p"); !ok {
			t.Fatalf("property of node %q not read back", key)
		} else if s, _ := v.String(); s != key {
			t.Fatalf("property of node %q read back as %q", key, s)
		}
	})

	t.Run("cap-cuts-a-rune", func(t *testing.T) {
		in := `{"type":"node","id":"caf` + "\u00e9" + `"}` + "\n"
		cut := int64(strings.Index(in, "\u00e9") + 1) // the first of the rune's two bytes
		_, _, err := jsonl.ReadIntoCappedCtx(ctx, strings.NewReader(in), adjlist.Config{}, cut)
		if !errors.Is(err, jsonl.ErrInputTooLarge) {
			t.Fatalf("error %v, want ErrInputTooLarge", err)
		}
	})
}
