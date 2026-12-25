package jsonl_test

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	jsonl "github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestReadInto_LineTooLong asserts that a single record exceeding the
// line cap, MaxLineBytes, surfaces the typed ErrLineTooLong sentinel
// (errors.Is-able) rather than the raw bufio "token too long" string.
// The byte cap is well above the line, so the line cap trips first (#1442).
func TestReadInto_LineTooLong(t *testing.T) {
	t.Parallel()

	line := &secIORepeatReader{b: 'x', remaining: jsonl.MaxLineBytes + 1024}
	_, _, err := jsonl.ReadInto(line, adjlist.Config{})
	if !errors.Is(err, jsonl.ErrLineTooLong) {
		t.Fatalf("err = %v, want ErrLineTooLong", err)
	}
}

// TestReadWithProps_LineTooLong is the property-graph analogue.
func TestReadWithProps_LineTooLong(t *testing.T) {
	t.Parallel()

	line := &secIORepeatReader{b: 'x', remaining: jsonl.MaxLineBytes + 1024}
	_, _, err := jsonl.ReadWithPropsCappedCtx(context.Background(),
		line, lpg.Config{}, 0) // cap disabled
	if !errors.Is(err, jsonl.ErrLineTooLong) {
		t.Fatalf("err = %v, want ErrLineTooLong", err)
	}
}
