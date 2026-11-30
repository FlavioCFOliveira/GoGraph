package fuzzconsume

import (
	"math"
	"testing"
)

// TestConsumer_Primitives pins the byte grammar the seed corpora under
// testdata/fuzz are written in: big-endian multi-byte reads, odd-byte booleans,
// one-byte Intn for n <= 256 and two-byte otherwise, and a length-prefixed
// String.
func TestConsumer_Primitives(t *testing.T) {
	c := New([]byte{
		0x03,       // Bool: odd -> true
		0x02,       // Bool: even -> false
		0x01, 0x02, // Uint16
		0, 0, 0, 0, 0, 0, 0, 0x2a, // Int64
		0x0b,       // Intn(10): 11 % 10
		0x01, 0x05, // Intn(1000): 261 % 1000
		0x03, 'a', 'b', 'c', // String(8): length 3
	})
	if !c.Bool() || c.Bool() {
		t.Fatal("Bool grammar: want true then false")
	}
	if got := c.Uint16(); got != 0x0102 {
		t.Fatalf("Uint16 = %#x, want 0x0102", got)
	}
	if got := c.Int64(); got != 42 {
		t.Fatalf("Int64 = %d, want 42", got)
	}
	if got := c.Intn(10); got != 1 {
		t.Fatalf("Intn(10) = %d, want 1", got)
	}
	if got := c.Intn(1000); got != 261 {
		t.Fatalf("Intn(1000) = %d, want 261", got)
	}
	if got := c.String(8); got != "abc" {
		t.Fatalf("String(8) = %q, want %q", got, "abc")
	}
	if !c.Exhausted() || c.Remaining() != 0 {
		t.Fatalf("Exhausted = %v, Remaining = %d after reading every byte", c.Exhausted(), c.Remaining())
	}
}

// TestConsumer_ExhaustionIsSticky pins that an exhausted Consumer yields zero
// values and that a short multi-byte read is zero-padded on the right.
func TestConsumer_ExhaustionIsSticky(t *testing.T) {
	c := New([]byte{0xff})
	if got := c.Uint16(); got != 0xff00 {
		t.Fatalf("short Uint16 = %#x, want 0xff00 (zero-padded)", got)
	}
	if !c.Exhausted() {
		t.Fatal("not exhausted after the only byte")
	}
	if c.Byte() != 0 || c.Bool() || c.Uint64() != 0 || c.Intn(7) != 0 || c.String(9) != "" {
		t.Fatal("exhausted Consumer returned a non-zero value")
	}
	if f := c.Float64(); f != 0 || math.Signbit(f) {
		t.Fatalf("exhausted Float64 = %v, want +0", f)
	}
	if c.Remaining() != 0 {
		t.Fatalf("Remaining = %d after exhaustion, want 0", c.Remaining())
	}
}

// TestConsumer_StringIsBoundedByInput pins that String never reads past the
// input even when the drawn length exceeds what remains.
func TestConsumer_StringIsBoundedByInput(t *testing.T) {
	c := New([]byte{0x05, 'x', 'y'})
	if got := c.String(16); got != "xy" {
		t.Fatalf("String = %q, want %q", got, "xy")
	}
}
