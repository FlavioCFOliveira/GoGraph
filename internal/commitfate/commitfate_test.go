package commitfate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"testing"
)

// TestFates: each function over errors with no fate, either one and both.
func TestFates(t *testing.T) {
	cause := &fs.PathError{Op: "open", Path: "x", Err: context.Canceled}
	committed := fmt.Errorf("paged: %w: %w", ErrCommitted, cause)
	unknown := fmt.Errorf("paged: %w: %w", ErrUnknown, cause)
	for name, c := range map[string]struct{ err, fate error }{
		"none":      {cause, nil},
		"committed": {committed, ErrCommitted},
		"unknown":   {unknown, ErrUnknown},
		"both":      {errors.Join(committed, unknown), ErrUnknown},
	} {
		if got := Of(c.err); got != c.fate { //nolint:errorlint // one of the two values
			t.Errorf("%s: Of = %v, want %v", name, got, c.fate)
		}
		w := Without(c.err)
		var path *fs.PathError
		if Of(w) != nil || !errors.Is(w, context.Canceled) || !errors.As(w, &path) {
			t.Errorf("%s: Without = %v: it lost a match, or kept the fate", name, w)
		}
		instead := errors.New("the store has stopped")
		if k := Keep(c.err, instead); !errors.Is(k, instead) || Of(k) != c.fate { //nolint:errorlint // as above
			t.Errorf("%s: Keep = %v, want the fate %v", name, k, c.fate)
		}
	}
	if got := Without(committed).Error(); got != "paged: open x: context canceled" {
		t.Errorf("the text is %q", got)
	}
}

// TestUndone: what a statement says after it took back, or failed to take back, what it committed.
func TestUndone(t *testing.T) {
	cause, refused := errors.New("cause"), errors.New("refused")
	fate := func(f error) error { return fmt.Errorf("%w: %w", f, refused) }
	for _, c := range []struct {
		err, undo, want error
	}{
		{fate(ErrCommitted), nil, nil},
		{cause, nil, nil},
		{cause, refused, nil},
		{fate(ErrCommitted), refused, ErrUnknown},
		{cause, fate(ErrUnknown), ErrUnknown},
		{fate(ErrCommitted), fate(ErrCommitted), nil},
	} {
		if got := Undone(c.err, c.undo); got == nil || Of(got) != c.want { //nolint:errorlint // one of the two values
			t.Errorf("Undone(%v, %v) = %v, want the fate %v", c.err, c.undo, got, c.want)
		}
	}
}
