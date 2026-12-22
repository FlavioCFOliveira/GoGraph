package jsonl_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestWrite_InvalidUTF8_3763: a node key or a string value (a list element
// included) that is not valid UTF-8 makes the writers fail
// with ErrInvalidUTF8 instead of writing U+FFFD; a literal, well-formed U+FFFD
// is valid UTF-8 and round-trips. Before rmp #3763 encoding/json replaced the
// invalid bytes without an error.
func TestWrite_InvalidUTF8_3763(t *testing.T) {
	testfw.Begin(t)
	const bad = "a\xffb"

	t.Run("edge-writer-key", func(t *testing.T) {
		a := adjlist.New[string, int64](adjlist.Config{})
		if err := a.AddEdge("x", bad, 1); err != nil {
			t.Fatalf("AddEdge: %v", err)
		}
		if _, err := jsonl.Write(&bytes.Buffer{}, a); !errors.Is(err, jsonl.ErrInvalidUTF8) {
			t.Fatalf("Write: error %v, want one wrapping ErrInvalidUTF8", err)
		}
	})

	for _, tc := range []struct {
		name  string
		build func(g *lpg.Graph[string, int64]) error
	}{
		{"key", func(g *lpg.Graph[string, int64]) error { return g.AddNode(bad) }},
		{"string-value", func(g *lpg.Graph[string, int64]) error {
			return g.SetNodeProperty("n", "p", lpg.StringValue(bad))
		}},
		{"list-element", func(g *lpg.Graph[string, int64]) error {
			return g.SetNodeProperty("n", "p", lpg.ListValue([]lpg.PropertyValue{lpg.StringValue("ok"), lpg.StringValue(bad)}))
		}},
	} {
		t.Run("props-writer-"+tc.name, func(t *testing.T) {
			g := lpgtest.StringInt64(t)
			if err := g.AddNode("n"); err != nil {
				t.Fatalf("AddNode: %v", err)
			}
			if err := tc.build(g); err != nil {
				t.Fatalf("build: %v", err)
			}
			if _, err := jsonl.WriteWithProps(&bytes.Buffer{}, g); !errors.Is(err, jsonl.ErrInvalidUTF8) {
				t.Fatalf("WriteWithProps: error %v, want one wrapping ErrInvalidUTF8", err)
			}
		})
	}

	t.Run("literal-replacement-char", func(t *testing.T) {
		g := lpgtest.StringInt64(t)
		const key = "a\uFFFDb"
		if err := g.AddNode(key); err != nil {
			t.Fatalf("AddNode: %v", err)
		}
		if err := g.SetNodeProperty(key, "p", lpg.StringValue(key)); err != nil {
			t.Fatalf("SetNodeProperty: %v", err)
		}
		var b bytes.Buffer
		if _, err := jsonl.WriteWithProps(&b, g); err != nil {
			t.Fatalf("WriteWithProps: %v", err)
		}
		back, _, err := jsonl.ReadWithProps(bytes.NewReader(b.Bytes()), lpg.Config{})
		if err != nil {
			t.Fatalf("ReadWithProps: %v", err)
		}
		defer func() {
			if err := back.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}()
		if s, ok := back.NodeProperties(key)["p"].String(); !ok || s != key {
			t.Fatalf("property of %q read back as %q (string %v), want %q", key, s, ok, key)
		}
	})
}
