package txn

// The token-length predicate of the mutators (rmp #2742, #2747): a string past
// the token cap is refused with a typed error before anything is staged.

import (
	"errors"
	"strings"
	"testing"
)

// TestCheckWALSchemaString_2742 pins the uint16 predicate at its exact
// boundary, so a later edit cannot tighten or loosen it by one byte unnoticed.
func TestCheckWALSchemaString_2742(t *testing.T) {
	t.Parallel()

	if maxWALSchemaStringLen != 1<<16-1 {
		t.Fatalf("maxWALSchemaStringLen = %d, want 65535 (the uint16 prefix capacity)", maxWALSchemaStringLen)
	}
	if err := checkWALSchemaString("probe", strings.Repeat("x", maxWALSchemaStringLen)); err != nil {
		t.Fatalf("over-restricted: a %d-byte string was refused: %v", maxWALSchemaStringLen, err)
	}
	err := checkWALSchemaString("probe", strings.Repeat("x", maxWALSchemaStringLen+1))
	if err == nil {
		t.Fatal("a 65536-byte string was accepted; the uint16 prefix would wrap to 0")
	}
	if !errors.Is(err, ErrFieldTooLong) {
		t.Fatalf("error %v does not wrap ErrFieldTooLong", err)
	}
	if got, want := err.Error(), "probe is 65536 bytes, maximum 65535"; !strings.Contains(got, want) {
		t.Fatalf("refusal message %q does not name the field and both lengths (want it to contain %q)", got, want)
	}
}
