package cypher_test

// params_fuzz_test.go — structured fuzzing of Cypher parameters (rmp #3041).
//
// The byte-level PackStream fuzzers stop at the decoder; nothing drove the
// parameter binder and the executor with the typed Go values an embedded caller
// actually holds. FuzzParams decodes its input, through internal/fuzzconsume,
// into a parameter TREE — scalars of every Go numeric width, strings, expr
// temporals and expr pass-through values, []any and map[string]any, typed
// slices, arrays, maps and pointers, deep chains past the bind depth limit, and
// unsupported leaves — and generates, alongside every typed tree, its boxed
// []any / map[string]any equivalent.
//
// Invariants checked on every input:
//
//  1. BindParams never panics, and its outcome matches the model: an
//     unsupported leaf yields an error wrapping ErrUnsupportedParamType, a tree
//     nested past the bind limit yields one wrapping ErrParamNestedTooDeep, and
//     any other tree binds.
//  2. A typed container binds to exactly the value its boxed equivalent binds
//     to (floats compared by bit pattern).
//  3. `RETURN $p` returns exactly the bound value through the embedded API.
//  4. `UNWIND $p` yields one row per element of a bound list.
//  5. When `CREATE (n {v: $p}) RETURN n.v` succeeds, the stored property reads
//     back as exactly the bound value. The transaction is rolled back.

import (
	"context"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/fuzzconsume"
)

// fzBindDepthLimit mirrors cypher's unexported maxParamBindDepth: a node of the
// parameter tree deeper than this is refused with ErrParamNestedTooDeep.
const fzBindDepthLimit = 32

// fzMaxGenDepth bounds ordinary recursion in the generator. Deep trees are
// reached through the explicit deep-chain kind, which costs one input byte.
const fzMaxGenDepth = 5

// fzIntList is a named slice type: the reflection path must bind it like []int.
type fzIntList []int

// fzNode is one generated parameter: the value as a Go caller would hold it,
// its boxed []any / map[string]any equivalent, and the facts the bind outcome
// depends on, computed separately for each form because a pointer adds a
// nesting level to the typed form only.
type fzNode struct {
	typed, boxed           any
	typedDepth, boxedDepth int  // depth of the deepest node below this one (leaf = 0)
	unsupported            bool // an unsupported leaf occurs somewhere in the tree
}

func fzLeaf(v any) fzNode { return fzNode{typed: v, boxed: v} }

// fzGen draws one parameter tree from c. depth is the generator's own recursion
// depth, used only to bound it.
func fzGen(c *fuzzconsume.Consumer, depth int) fzNode {
	const kinds = 26
	k := c.Intn(kinds)
	if depth >= fzMaxGenDepth && k >= 11 && k <= 21 {
		k %= 11 // scalars only below the generator bound
	}
	if k < 11 {
		return fzLeafOf(c, k)
	}
	if k >= 23 {
		return fzGoLeaf(c, k)
	}
	switch k {
	case 11: // []any
		n := c.Intn(5)
		typed, boxed := make([]any, n), make([]any, n)
		node := fzNode{}
		for i := range n {
			ch := fzGen(c, depth+1)
			typed[i], boxed[i] = ch.typed, ch.boxed
			node.absorb(ch, 1)
		}
		node.typed, node.boxed = typed, boxed
		return node
	case 12: // map[string]any
		typed, boxed, node := fzGenMap(c, depth)
		node.typed, node.boxed = typed, boxed
		return node
	case 13: // typed scalar slices and arrays
		return fzTypedSlice(c)
	case 14: // typed scalar maps
		return fzTypedMap(c)
	case 15: // []map[string]any — the UNWIND $rows idiom
		n := c.Intn(4)
		typed, boxed := make([]map[string]any, n), make([]any, n)
		node := fzNode{}
		for i := range n {
			tm, bm, ch := fzGenMap(c, depth+1)
			typed[i], boxed[i] = tm, bm
			node.absorb(ch, 1)
		}
		node.typed, node.boxed = typed, boxed
		return node
	case 16: // [][]string
		n := c.Intn(4)
		typed, boxed := make([][]string, n), make([]any, n)
		node := fzNode{}
		for i := range n {
			m := c.Intn(4)
			inner, innerBoxed := make([]string, m), make([]any, m)
			for j := range m {
				inner[j] = c.String(8)
				innerBoxed[j] = inner[j]
			}
			typed[i], boxed[i] = inner, innerBoxed
			d := 0
			if m > 0 {
				d = 1
			}
			node.absorb(fzNode{typedDepth: d, boxedDepth: d}, 1)
		}
		node.typed, node.boxed = typed, boxed
		return node
	case 17: // map[string][]int
		n := c.Intn(4)
		typed, boxed := make(map[string][]int, n), make(map[string]any, n)
		node := fzNode{}
		for range n {
			key := c.String(6)
			if _, dup := typed[key]; dup {
				continue
			}
			m := c.Intn(4)
			inner, innerBoxed := make([]int, m), make([]any, m)
			for j := range m {
				inner[j] = int(c.Int64())
				innerBoxed[j] = inner[j]
			}
			typed[key], boxed[key] = inner, innerBoxed
			d := 0
			if m > 0 {
				d = 1
			}
			node.absorb(fzNode{typedDepth: d, boxedDepth: d}, 1)
		}
		node.typed, node.boxed = typed, boxed
		return node
	case 18: // pointers to scalars, nil included
		if c.Bool() {
			var p *int64
			return fzNode{typed: p, boxed: nil}
		}
		if c.Bool() {
			s := c.String(8)
			return fzNode{typed: &s, boxed: s, typedDepth: 1}
		}
		v := c.Int64()
		return fzNode{typed: &v, boxed: v, typedDepth: 1}
	case 19: // []*int64 with nil elements
		n := c.Intn(5)
		typed, boxed := make([]*int64, n), make([]any, n)
		node := fzNode{}
		for i := range n {
			if c.Bool() {
				node.absorb(fzNode{}, 1) // nil pointer: a Null at the element level
				continue
			}
			v := c.Int64()
			typed[i], boxed[i] = &v, v
			node.absorb(fzNode{typedDepth: 1}, 1)
		}
		node.typed, node.boxed = typed, boxed
		return node
	case 20: // typed slices of temporals
		n := c.Intn(4)
		d := 0
		if n > 0 {
			d = 1
		}
		if c.Bool() {
			typed, boxed := make([]expr.DateValue, n), make([]any, n)
			for i := range n {
				typed[i] = expr.NewDate(int(int16(c.Uint16())), c.Intn(12)+1, c.Intn(28)+1)
				boxed[i] = typed[i]
			}
			return fzNode{typed: typed, boxed: boxed, typedDepth: d, boxedDepth: d}
		}
		typed, boxed := make([]expr.DurationValue, n), make([]any, n)
		for i := range n {
			typed[i] = expr.NewDuration(int64(int32(c.Uint32())), int64(int32(c.Uint32())), int64(int32(c.Uint32())), int32(c.Uint32()))
			boxed[i] = typed[i]
		}
		return fzNode{typed: typed, boxed: boxed, typedDepth: d, boxedDepth: d}
	case 21: // deep chain of []any, reaching past the bind limit
		levels := c.Intn(fzBindDepthLimit + 8)
		node := fzGen(c, fzMaxGenDepth) // a scalar or unsupported leaf at the bottom
		for range levels {
			node = fzNode{
				typed: []any{node.typed}, boxed: []any{node.boxed},
				typedDepth: node.typedDepth + 1, boxedDepth: node.boxedDepth + 1,
				unsupported: node.unsupported,
			}
		}
		return node
	default: // 22: an unsupported leaf
		var v any
		switch c.Intn(6) {
		case 0:
			v = make(chan int)
		case 1:
			v = func() {}
		case 2:
			v = struct{ A int }{A: 1}
		case 3:
			v = []byte(c.String(4))
		case 4:
			v = map[int]string{1: "x"}
		default:
			v = complex(c.Float64(), 1)
		}
		return fzNode{typed: v, boxed: v, unsupported: true}
	}
}

// fzLeafOf draws a scalar or pass-through leaf of kind k (0 <= k < 11).
func fzLeafOf(c *fuzzconsume.Consumer, k int) fzNode {
	switch k {
	case 0:
		return fzLeaf(nil)
	case 1:
		return fzLeaf(c.Bool())
	case 2:
		return fzLeaf(c.Int64())
	case 3:
		return fzLeaf(int(c.Int64()))
	case 4:
		switch c.Intn(3) {
		case 0:
			return fzLeaf(int8(c.Byte()))
		case 1:
			return fzLeaf(int16(c.Uint16()))
		default:
			return fzLeaf(int32(c.Uint32()))
		}
	case 5:
		switch c.Intn(5) {
		case 0:
			return fzLeaf(uint(c.Uint64()))
		case 1:
			return fzLeaf(c.Byte())
		case 2:
			return fzLeaf(c.Uint16())
		case 3:
			return fzLeaf(c.Uint32())
		default:
			return fzLeaf(c.Uint64())
		}
	case 6:
		return fzLeaf(c.Float64())
	case 7:
		return fzLeaf(math.Float32frombits(c.Uint32()))
	case 8:
		return fzLeaf(c.String(16))
	case 9:
		return fzLeaf(fzTemporal(c))
	default: // 10
		switch c.Intn(4) {
		case 0:
			return fzLeaf(expr.IntegerValue(c.Int64()))
		case 1:
			return fzLeaf(expr.FloatValue(c.Float64()))
		case 2:
			return fzLeaf(expr.StringValue(c.String(8)))
		default:
			// An expr container passes through BindParams unchanged and untraversed.
			return fzLeaf(expr.ListValue{expr.IntegerValue(c.Int64()), expr.Null})
		}
	}
}

// Named scalar types: each must bind exactly as its underlying type.
type (
	fzLabel string
	fzScore float32
	fzFlag  bool
	fzLevel int16
)

// fzGoLeaf draws a Go-native leaf the binder maps by type (rmp #2200): a
// time.Time (DateTime), a time.Duration (Duration), or a named scalar. Its boxed
// twin is the value the binder must treat it as.
func fzGoLeaf(c *fuzzconsume.Consumer, k int) fzNode {
	switch k {
	case 23:
		off := (c.Intn(145) - 72) * 15 * 60
		loc := time.UTC
		if off != 0 {
			loc = time.FixedZone("", off)
		}
		tm := time.Unix(int64(int32(c.Uint32()))*int64(c.Intn(64)+1), int64(c.Uint32()%1_000_000_000)).In(loc)
		return fzNode{typed: tm, boxed: expr.DateTimeValue{T: tm}}
	case 24:
		d := time.Duration(c.Int64())
		return fzNode{typed: d, boxed: expr.NewDuration(0, 0, int64(d/time.Second), int32(d%time.Second))}
	default:
		switch c.Intn(4) {
		case 0:
			s := c.String(8)
			return fzNode{typed: fzLabel(s), boxed: s}
		case 1:
			f := math.Float32frombits(c.Uint32())
			return fzNode{typed: fzScore(f), boxed: f}
		case 2:
			b := c.Bool()
			return fzNode{typed: fzFlag(b), boxed: b}
		default:
			n := int16(c.Uint16())
			return fzNode{typed: fzLevel(n), boxed: n}
		}
	}
}

// absorb folds a child placed `levels` below the receiver into its facts.
func (n *fzNode) absorb(ch fzNode, levels int) {
	n.typedDepth = max(n.typedDepth, ch.typedDepth+levels)
	n.boxedDepth = max(n.boxedDepth, ch.boxedDepth+levels)
	n.unsupported = n.unsupported || ch.unsupported
}

// fzGenMap draws a map[string]any and its boxed twin. A key drawn twice is
// skipped, so every generated child is present in the result and the facts
// describe exactly what is bound.
func fzGenMap(c *fuzzconsume.Consumer, depth int) (map[string]any, map[string]any, fzNode) {
	n := c.Intn(5)
	typed, boxed := make(map[string]any, n), make(map[string]any, n)
	node := fzNode{}
	for range n {
		key := c.String(6)
		if _, dup := typed[key]; dup {
			continue
		}
		ch := fzGen(c, depth+1)
		typed[key], boxed[key] = ch.typed, ch.boxed
		node.absorb(ch, 1)
	}
	return typed, boxed, node
}

// fzTypedSlice draws a typed scalar slice or array and its []any twin.
func fzTypedSlice(c *fuzzconsume.Consumer) fzNode {
	n := c.Intn(5)
	boxed := make([]any, n)
	var typed any
	switch c.Intn(8) {
	case 0:
		s := make([]string, n)
		for i := range s {
			s[i] = c.String(8)
			boxed[i] = s[i]
		}
		typed = s
	case 1:
		s := make([]int64, n)
		for i := range s {
			s[i] = c.Int64()
			boxed[i] = s[i]
		}
		typed = s
	case 2:
		s := make([]int, n)
		for i := range s {
			s[i] = int(c.Int64())
			boxed[i] = s[i]
		}
		typed = s
	case 3:
		s := make([]float64, n)
		for i := range s {
			s[i] = c.Float64()
			boxed[i] = s[i]
		}
		typed = s
	case 4:
		s := make([]bool, n)
		for i := range s {
			s[i] = c.Bool()
			boxed[i] = s[i]
		}
		typed = s
	case 5:
		s := make([]uint16, n)
		for i := range s {
			s[i] = c.Uint16()
			boxed[i] = s[i]
		}
		typed = s
	case 6:
		var a [3]int
		boxed = make([]any, len(a))
		for i := range a {
			a[i] = int(c.Int64())
			boxed[i] = a[i]
		}
		return fzNode{typed: a, boxed: boxed, typedDepth: 1, boxedDepth: 1}
	default:
		s := make(fzIntList, n)
		for i := range s {
			s[i] = int(c.Int64())
			boxed[i] = s[i]
		}
		typed = s
	}
	d := 0
	if n > 0 {
		d = 1
	}
	return fzNode{typed: typed, boxed: boxed, typedDepth: d, boxedDepth: d}
}

// fzTypedMap draws a typed string-keyed scalar map and its map[string]any twin.
func fzTypedMap(c *fuzzconsume.Consumer) fzNode {
	n := c.Intn(5)
	boxed := make(map[string]any, n)
	var typed any
	switch c.Intn(3) {
	case 0:
		m := make(map[string]string, n)
		for range n {
			k, v := c.String(6), c.String(8)
			m[k], boxed[k] = v, v
		}
		typed = m
	case 1:
		m := make(map[string]int64, n)
		for range n {
			k, v := c.String(6), c.Int64()
			m[k], boxed[k] = v, v
		}
		typed = m
	default:
		m := make(map[string]float64, n)
		for range n {
			k, v := c.String(6), c.Float64()
			m[k], boxed[k] = v, v
		}
		typed = m
	}
	d := 0
	if len(boxed) > 0 {
		d = 1
	}
	return fzNode{typed: typed, boxed: boxed, typedDepth: d, boxedDepth: d}
}

// fzTemporal draws one of the six expr temporal values through its public
// constructor, so every generated value is inside the type's documented domain.
func fzTemporal(c *fuzzconsume.Consumer) expr.Value {
	year := int(int16(c.Uint16()))
	month, day := c.Intn(12)+1, c.Intn(28)+1
	h, mi, s, ns := c.Intn(24), c.Intn(60), c.Intn(60), int(c.Uint32()%1_000_000_000)
	off := (c.Intn(36*4+1) - 18*4) * 15 * 60 // -18:00 .. +18:00 in quarter hours
	switch c.Intn(6) {
	case 0:
		return expr.NewDate(year, month, day)
	case 1:
		return expr.NewLocalTime(h, mi, s, ns)
	case 2:
		return expr.NewTime(h, mi, s, ns, off)
	case 3:
		return expr.NewLocalDateTime(year, month, day, h, mi, s, ns)
	case 4:
		return expr.NewDateTime(year, month, day, h, mi, s, ns, time.FixedZone("", off))
	default:
		return expr.NewDuration(int64(int32(c.Uint32())), int64(int32(c.Uint32())), int64(c.Uint32()), int32(c.Uint32()))
	}
}

// fzIdentical reports whether a and b are the same Cypher value: same kind,
// floats equal by bit pattern (so NaN payloads and -0 count), containers equal
// element by element, temporals equal as values and in their rendering.
func fzIdentical(a, b expr.Value) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if a.Kind() != b.Kind() {
		return false
	}
	switch av := a.(type) {
	case expr.FloatValue:
		bv, ok := b.(expr.FloatValue)
		return ok && math.Float64bits(float64(av)) == math.Float64bits(float64(bv))
	case expr.ListValue:
		bv, ok := b.(expr.ListValue)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !fzIdentical(av[i], bv[i]) {
				return false
			}
		}
		return true
	case expr.MapValue:
		bv, ok := b.(expr.MapValue)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, x := range av {
			y, ok := bv[k]
			if !ok || !fzIdentical(x, y) {
				return false
			}
		}
		return true
	case expr.DateTimeValue, expr.LocalDateTimeValue:
		eq, _ := a.Equal(b).(expr.BoolValue)
		return bool(eq) && a.String() == b.String()
	default:
		return reflect.DeepEqual(a, b)
	}
}

// fzCheckBind asserts invariant 1 for one form of the tree and returns the
// bound value, or nil when the model predicts (and BindParams returned) an error.
func fzCheckBind(t *testing.T, form string, v any, depth int, unsupported bool) expr.Value {
	t.Helper()
	bound, err := cypher.BindParams(map[string]any{"p": v})
	tooDeep := depth > fzBindDepthLimit
	switch {
	case !unsupported && !tooDeep:
		if err != nil {
			t.Fatalf("%s form: BindParams refused a supported tree: %v", form, err)
		}
		return bound["p"]
	case unsupported && !tooDeep:
		if !errors.Is(err, cypher.ErrUnsupportedParamType) {
			t.Fatalf("%s form: error = %v, want ErrUnsupportedParamType", form, err)
		}
	case !unsupported && tooDeep:
		if !errors.Is(err, cypher.ErrParamNestedTooDeep) {
			t.Fatalf("%s form (depth %d): error = %v, want ErrParamNestedTooDeep", form, depth, err)
		}
	default:
		if !errors.Is(err, cypher.ErrUnsupportedParamType) && !errors.Is(err, cypher.ErrParamNestedTooDeep) {
			t.Fatalf("%s form: error = %v, want ErrUnsupportedParamType or ErrParamNestedTooDeep", form, err)
		}
	}
	return nil
}

// fzScalar runs q with params and returns the single value of its single row.
func fzScalar(t *testing.T, res *cypher.Result, err error, q string) (expr.Value, bool) {
	t.Helper()
	if err != nil {
		return nil, false
	}
	defer func() { _ = res.Close() }() // read-only drain; the close error carries nothing new
	if !res.Next() {
		if res.Err() != nil {
			return nil, false
		}
		t.Fatalf("%s: no row", q)
	}
	v := res.ValueAt(0)
	if res.Next() {
		t.Fatalf("%s: more than one row", q)
	}
	return v, res.Err() == nil
}

func FuzzParams(f *testing.F) {
	// Seeds live in testdata/fuzz/FuzzParams; one is also added inline so the
	// target exercises the engine even when the corpus directory is absent.
	f.Add([]byte{11, 3, 2, 0, 0, 0, 0, 0, 0, 0, 1, 8, 2, 'h', 'i', 9, 0x07, 0xea, 6, 14, 10, 11, 12, 0, 0, 0, 0, 0})

	g := lpg.New[string, float64](adjlist.Config{})
	eng := cypher.NewEngine(g)
	f.Cleanup(func() { _ = eng.Close() }) // in-memory graph: Close releases nothing durable

	f.Fuzz(func(t *testing.T, data []byte) {
		node := fzGen(fuzzconsume.New(data), 0)

		typedBound := fzCheckBind(t, "typed", node.typed, node.typedDepth, node.unsupported)
		boxedBound := fzCheckBind(t, "boxed", node.boxed, node.boxedDepth, node.unsupported)
		if typedBound != nil && boxedBound != nil && !fzIdentical(typedBound, boxedBound) {
			t.Fatalf("typed %T bound to %v, its boxed equivalent to %v", node.typed, typedBound, boxedBound)
		}
		if typedBound == nil {
			return
		}
		params := map[string]any{"p": node.typed}
		ctx := context.Background()

		const qReturn = "RETURN $p AS p"
		res, err := eng.RunAny(ctx, qReturn, params)
		got, ok := fzScalar(t, res, err, qReturn)
		if !ok {
			t.Fatalf("%s: %v", qReturn, errors.Join(err, resErr(res)))
		}
		if !fzIdentical(got, typedBound) {
			t.Fatalf("%s returned %v (%T), bound %v (%T)", qReturn, got, got, typedBound, typedBound)
		}

		if list, isList := typedBound.(expr.ListValue); isList {
			const qUnwind = "UNWIND $p AS x RETURN count(*) AS c"
			res, err = eng.RunAny(ctx, qUnwind, params)
			got, ok = fzScalar(t, res, err, qUnwind)
			if !ok {
				t.Fatalf("%s: %v", qUnwind, errors.Join(err, resErr(res)))
			}
			if got != expr.IntegerValue(len(list)) {
				t.Fatalf("%s = %v, want %d", qUnwind, got, len(list))
			}
		}

		tx, err := eng.BeginTx(ctx)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		defer func() {
			if rerr := tx.Rollback(); rerr != nil {
				t.Fatalf("Rollback: %v", rerr)
			}
		}()
		const qStore = "CREATE (n:FZ {v: $p}) RETURN n.v AS v"
		res, err = tx.ExecAny(qStore, params)
		// A refused property value is legitimate (maps and heterogeneous lists are
		// not storable); an ACCEPTED one must read back unchanged.
		got, ok = fzScalar(t, res, err, qStore)
		if ok && !fzIdentical(got, typedBound) && !fzKnownTagCollision(typedBound) {
			t.Fatalf("stored %v (%T), read back %v (%T)", typedBound, typedBound, got, got)
		}
	})
}

// fzKnownTagCollision reports whether v holds a string whose first byte is
// 0x01..0x06. The property store keeps temporals as strings tagged with such a
// byte, so a user string with that prefix reads back as a temporal (or as itself
// when its body does not parse) — the KNOWN defect rmp #3186, found by this
// target. The store invariant excludes exactly that case so the target keeps
// exploring past it; delete this exclusion together with the fix.
func fzKnownTagCollision(v expr.Value) bool {
	switch x := v.(type) {
	case expr.StringValue:
		return len(x) > 0 && x[0] >= 0x01 && x[0] <= 0x06
	case expr.ListValue:
		for _, e := range x {
			if fzKnownTagCollision(e) {
				return true
			}
		}
	case expr.MapValue:
		for _, e := range x {
			if fzKnownTagCollision(e) {
				return true
			}
		}
	}
	return false
}

// resErr returns res's terminal error, tolerating a nil Result.
func resErr(res *cypher.Result) error {
	if res == nil {
		return nil
	}
	return res.Err()
}
