package main

import (
	"io"
	"math"
	"math/big"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestPropertyValueKeepsText_4000: a cell that no integer and no decimal represents is
// a string with its text. A long integer became a rounded float, and names such as Nan
// became numbers.
func TestPropertyValueKeepsText_4000(t *testing.T) {
	r := testfw.Begin(t).Rand()
	long := testfw.AtLeast(r, 50)
	cells := append(make([]string, 0, 15+long), "9223372036854775808", "-9223372036854775809", "12345678901234567890", "Nan", "NaN", "Inf", "-inf",
		"Infinity", "0x1p4", "0x_1p4", "1e400", ".", "e", "+", "1.2.3")
	for range long {
		n := new(big.Int).Lsh(big.NewInt(1+r.Int64N(1<<62)), uint(2+r.IntN(60)))
		cells = append(cells, n.String())
	}
	for _, cell := range cells {
		if n, ok := new(big.Int).SetString(cell, 10); ok && n.IsInt64() {
			continue
		}
		if s, ok := propertyValue(cell, false).String(); !ok || s != cell {
			t.Errorf("cell %q became %v", cell, propertyValue(cell, false))
		}
	}
	for range testfw.AtLeast(r, 50) {
		f := math.Float64frombits(r.Uint64())
		if math.IsNaN(f) || math.IsInf(f, 0) {
			continue
		}
		cell := strconv.FormatFloat(f, 'e', -1, 64)
		if got, ok := propertyValue(cell, false).Float64(); !ok || got != f {
			t.Errorf("cell %q became %v", cell, propertyValue(cell, false))
		}
	}
}

// TestRun_ByteOrderMark_4000: a byte order mark is no part of the first column's name.
func TestRun_ByteOrderMark_4000(t *testing.T) {
	testfw.Begin(t)
	work := t.TempDir()
	dir := filepath.Join(work, "store")
	nodes := writeFile(t, work, "nodes.csv", "\uFEFFname,id\nAlice,n1\n")
	if err := run([]string{"-store", dir, "-nodes", nodes}, io.Discard); err != nil {
		t.Fatal(err)
	}
	keys, err := openStore(t, dir).o.Graph().NodePropertiesCtx(t.Context(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	if name, ok := keys["name"].String(); !ok || name != "Alice" || len(keys) != 1 {
		t.Fatalf("node n1 has the properties %v", keys)
	}
}
