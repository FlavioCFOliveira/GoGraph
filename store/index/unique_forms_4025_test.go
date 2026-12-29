package index_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/propeq"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// zones are names of different lengths, one with the byte the encoding escapes.
var zones = []string{"", "Europe/Lisbon", "A\x00B", strings.Repeat("z", 255)}

// element returns a number or a zoned temporal of a small domain, so that two are often
// equal.
func element(r *rand.Rand) value.PropertyValue {
	switch r.IntN(5) {
	case 0:
		return value.Int64Value(r.Int64N(3))
	case 1:
		return value.StringValue(strings.Repeat("s", r.IntN(3)))
	case 2:
		return value.TemporalValue(value.Temporal{Kind: value.TemporalTime, Nanos: 40_000e9 + r.Int64N(2)})
	default:
		return value.TemporalValue(value.Temporal{Kind: value.TemporalDateTime, Seconds: r.Int64N(2)})
	}
}

// respell writes v in another way that is equal to it.
func respell(r *rand.Rand, v value.PropertyValue) value.PropertyValue {
	if i, ok := v.Int64(); ok && r.IntN(2) == 0 {
		return value.Float64Value(float64(i))
	}
	t, ok := v.Temporal()
	if !ok {
		return v
	}
	off := int32(r.IntN(5)-2) * 3600
	if t.Kind == value.TemporalTime {
		t.Nanos += int64(off-t.Offset) * 1e9
	} else {
		t.Zone = zones[r.IntN(len(zones))]
	}
	t.Offset = off
	return value.TemporalValue(t)
}

// TestUniqueFindsEveryForm: a UNIQUE constraint refuses a value that equals a stored one
// and no other, for lists of numbers and zoned temporals. Each element has several
// encodings of different lengths, so equal lists lie far apart in the index, some whole and
// some as prefix and hash (rmp #4025). The oracle compares the values, not their keys.
func TestUniqueFindsEveryForm(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := t.Context()
	g := openGraph(t)
	createConstraint(ctx, t, g, "u", "L", "p", index.ConstraintUnique, "")
	var held []value.PropertyValue
	create := func(v value.PropertyValue) error {
		return g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
			_, err := tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: v}})
			return err
		})
	}
	var refusals, whole, hashed int
	// long is a string that brings a list near the end of a whole key, or moves the end of
	// the prefix of a hashed one through its elements.
	long := func() value.PropertyValue {
		if r.IntN(2) == 0 {
			return value.StringValue(strings.Repeat("f", index.PrefixBytes-60+r.IntN(60)))
		}
		return value.StringValue(strings.Repeat("g", index.MaxInlineValueBytes-400+r.IntN(420)))
	}
	for i := range testfw.AtLeast(r, 500) {
		var elems []value.PropertyValue
		if len(held) > 0 && r.IntN(2) == 0 {
			// Another way to write a stored list, sometimes with one other element.
			from, _ := held[r.IntN(len(held))].List()
			for _, e := range from {
				elems = append(elems, respell(r, e))
			}
			if len(elems) > 0 && r.IntN(3) == 0 {
				elems[r.IntN(len(elems))] = element(r)
			}
		} else {
			n := r.IntN(5)
			if r.IntN(4) == 0 {
				n = 5 + r.IntN(100) // from 256 bytes up to beyond the longest whole key
			}
			for range n {
				elems = append(elems, respell(r, element(r)))
			}
			if r.IntN(3) == 0 {
				elems = slices.Insert(elems, r.IntN(len(elems)+1), long())
			}
		}
		v := value.ListValue(elems)
		want := false
		for _, h := range held {
			want = want || propeq.Equal(h, v)
		}
		err := create(v)
		var c *index.ConstraintError
		if err != nil && !errors.As(err, &c) {
			t.Fatal(err)
		}
		if got := err != nil; got != want {
			t.Fatalf("value %d: refused = %t, want %t: %d elements %v", i, got, want, len(elems), elems)
		}
		if want {
			refusals++
			continue
		}
		held = append(held, v)
		enc, err := index.AppendKey(nil, v)
		if err != nil {
			t.Fatal(err)
		}
		if len(enc) > index.MaxInlineValueBytes {
			hashed++
		} else {
			whole++
		}
	}
	t.Logf("%d refused, %d stored whole and %d as prefix and hash", refusals, whole, hashed)
	if refusals == 0 || whole == 0 || hashed == 0 {
		t.Error("a form was not covered")
	}
	// Every pair of keys agrees with the values.
	for i := range held {
		a, err := index.AppendFoldedKey(nil, held[i])
		if err != nil {
			t.Fatal(err)
		}
		again, _ := held[i].List()
		for k := range again {
			again[k] = respell(r, again[k])
		}
		b, err := index.AppendFoldedKey([]byte("x"), value.ListValue(again))
		if err != nil || !bytes.Equal(b[1:], a) {
			t.Fatalf("two ways to write list %d fold to different keys: %v", i, err)
		}
	}
}

// zonedAt is the DateTime of the epoch in zone.
func zonedAt(zone string) value.PropertyValue {
	return value.TemporalValue(value.Temporal{Kind: value.TemporalDateTime, Zone: zone})
}

// insertUnder inserts v under the UNIQUE constraint of L(p) and returns the error.
func insertUnder(ctx context.Context, g *graphT, v value.PropertyValue) error {
	return g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		_, err := tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: v}})
		return err
	})
}

// TestUniqueAcceptsAValueBesideALongerZone: the search for equal values met a stored zone
// name longer than that of the value, went on with a prefix longer than a key can be, and
// refused the legal value with "entry too large".
func TestUniqueAcceptsAValueBesideALongerZone(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openGraph(t)
	createConstraint(ctx, t, g, "u", "L", "p", index.ConstraintUnique, "")
	if err := insertUnder(ctx, g, value.ListValue([]value.PropertyValue{zonedAt("America/Argentina/ComodRivadavia"), value.StringValue("a")})); err != nil {
		t.Fatal(err)
	}
	// Each length from one whose forms are all stored whole to one that is hashed.
	for n := 3980; n <= 4040; n++ {
		v := func(zone string) value.PropertyValue {
			return value.ListValue([]value.PropertyValue{zonedAt(zone), value.StringValue(strings.Repeat("s", n))})
		}
		if err := insertUnder(ctx, g, v("")); err != nil {
			t.Fatalf("a string of %d bytes: %v", n, err)
		}
		var c *index.ConstraintError
		if err := insertUnder(ctx, g, v("Europe/Lisbon")); !errors.As(err, &c) {
			t.Fatalf("a string of %d bytes in another zone: %v, want a violation", n, err)
		}
	}
}

// TestUniqueCostFollowsTheEntries: the check of a list reads each stored list that begins
// like it once. It searched the tree again for each element.
func TestUniqueCostFollowsTheEntries(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := t.Context()
	const stored, probes = 200, 5
	for name, c := range map[string]struct {
		n    int
		elem func() value.PropertyValue
	}{
		"one time in many zones": {290, func() value.PropertyValue {
			off := r.Int32N(3600)
			return value.TemporalValue(value.Temporal{Kind: value.TemporalTime, Nanos: 30_000e9 + int64(off)*1e9, Offset: off})
		}},
		"integers and floats": {430, func() value.PropertyValue {
			if r.IntN(2) == 0 {
				return value.Int64Value(1)
			}
			return value.Float64Value(1)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			g := openGraph(t)
			createConstraint(ctx, t, g, "u", "L", "p", index.ConstraintUnique, "")
			insert := func(i int) {
				elems := make([]value.PropertyValue, c.n, c.n+1)
				for k := range elems {
					elems[k] = c.elem()
				}
				if err := insertUnder(ctx, g, value.ListValue(append(elems, value.Int64Value(int64(i))))); err != nil {
					t.Fatal(err)
				}
			}
			for i := range stored {
				insert(1000 + i)
			}
			pager := g.Components().Pager
			before := pager.Stats()
			start := time.Now()
			for i := range probes {
				insert(5000 + i)
			}
			took := time.Since(start) / probes
			after := pager.Stats()
			pages := (after.Hits + after.Faults - before.Hits - before.Faults) / probes
			t.Logf("%d page accesses and %v for a list of %d beside %d", pages, took, c.n, stored)
			// Some 4 for each stored list; 290 and 430 times as many before.
			if pages > 20*stored {
				t.Errorf("%d page accesses to check a list of %d elements beside %d others", pages, c.n, stored)
			}
		})
	}
}

// blockingCtx is a context whose Err waits, once armed, when the check of a UNIQUE value
// asks it: the check then holds the lock of the value.
type blockingCtx struct {
	context.Context //nolint:containedctx // it wraps the context of one insert
	reached         chan struct{}
	resume          chan struct{}
	once            sync.Once
}

func (c *blockingCtx) Err() error {
	var pcs [32]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for f, more := frames.Next(); more; f, more = frames.Next() {
		if strings.HasSuffix(f.Function, ".tryInsertUnique") {
			c.once.Do(func() {
				close(c.reached)
				<-c.resume
			})
			break
		}
	}
	return c.Context.Err()
}

// TestUniqueWaitHonoursItsContext: a writer that waits for the check of an equal value by
// another one stops when its context ends.
func TestUniqueWaitHonoursItsContext(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openGraph(t)
	createConstraint(ctx, t, g, "u", "L", "p", index.ConstraintUnique, "")
	holder := &blockingCtx{Context: ctx, reached: make(chan struct{}), resume: make(chan struct{})}
	first := make(chan error, 1)
	go func() { first <- insertUnder(holder, g, value.Int64Value(1)) }()
	<-holder.reached

	waiting, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	second := make(chan error, 1)
	go func() { second <- insertUnder(waiting, g, value.Float64Value(1)) }()
	select {
	case err := <-second:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("the waiting writer: %v, want the error of its context", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the writer still waits 5 s after its context ended")
		defer func() { t.Logf("once the lock is free: %v", <-second) }()
	}
	close(holder.resume)
	if err := <-first; err != nil {
		t.Errorf("the writer that held the lock: %v", err)
	}
}

// TestUniqueReportsACutKey: an entry key that lost bytes at its end is corruption, not a
// panic. What is left is read as a value that ends early and an id.
func TestUniqueReportsACutKey(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	v := value.TemporalValue(value.Temporal{Kind: value.TemporalTime, Nanos: 20_000e9})
	key, _, err := index.AppendEntryKey(nil, v, 7)
	if err != nil {
		t.Fatal(err)
	}
	for lost := 1; lost <= 12; lost++ {
		t.Run(fmt.Sprintf("%d of %d bytes", lost, len(key)), func(t *testing.T) {
			testfw.Begin(t)
			g := openGraph(t)
			_, p := createIndex(ctx, t, g, "i", "L", "p", record.SchemaNodes, kindBTree)
			if err := index.InsertKeyForTest(ctx, p, key[:len(key)-lost]); err != nil {
				t.Fatal(err)
			}
			if _, err := index.EqualEntriesForTest(ctx, g.Components().Constraints, p, v); !errors.Is(err, record.ErrCorrupt) {
				t.Errorf("%v, want corruption", err)
			}
		})
	}
}
