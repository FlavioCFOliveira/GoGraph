package paged_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

func openNames(t *testing.T, dir string) *store.Opened[string, float64] {
	t.Helper()
	o, err := store.OpenPagedCtx(t.Context(), dir, store.Options[string, float64]{Codec: codec.String(), WeightCodec: codec.Float64Weight()}, &paged.Options{NoSync: true, PageCacheBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// TestNamesOfManyWriters: concurrent transactions create the same and other names, half of
// them roll back. Every name has one id and every id one name, in the live store, in a copy
// of its files as a kill leaves them, and after a close (rmp #4066).
func TestNamesOfManyWriters(t *testing.T) {
	testfw.Begin(t)
	const writers, names = 4, 150
	dir := filepath.Join(t.TempDir(), "s")
	o := openNames(t, dir)
	name := func(k record.TokenKind, w, i int) string {
		if i%3 == 0 {
			w = 0 // a name that every writer creates
		}
		return fmt.Sprintf("%d/%d/%d", k, w, i)
	}
	kinds := []record.TokenKind{record.TokenLabel, record.TokenRelType, record.TokenPropKey}
	back := errors.New("roll back")
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for lo := 0; lo < names; lo += 50 {
				err := o.Paged().Update(context.Background(), func(tx *paged.Tx[string, float64]) error {
					var labels []string
					var props []paged.Property
					for i := lo; i < lo+50; i++ {
						labels = append(labels, name(record.TokenLabel, w, i))
						props = append(props, paged.Property{Key: name(record.TokenPropKey, w, i), Value: lpg.Int64Value(int64(i))})
					}
					if _, err := tx.CreateNode(context.Background(), labels, props); err != nil {
						return err
					}
					id, err := tx.CreateNode(context.Background(), nil, nil)
					if err != nil {
						return err
					}
					if _, err := tx.CreateRel(context.Background(), id, id, name(record.TokenRelType, w, lo), 0, nil); err != nil {
						return err
					}
					if w%2 == 1 {
						return back
					}
					return nil
				})
				if err != nil && !errors.Is(err, back) {
					t.Errorf("writer %d: %v", w, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	want := map[string]uint32{}
	verify := func(when string, o *store.Opened[string, float64]) {
		t.Helper()
		found := 0
		for _, k := range kinds {
			ids := map[uint32]string{}
			for w := range writers {
				for i := range names {
					n := name(k, w, i)
					id, ok, err := o.Paged().Tokens().Lookup(t.Context(), k, n)
					if err != nil {
						t.Fatal(err)
					}
					if !ok {
						// Of the types, only the first name of each transaction was created.
						if _, had := want[n]; had || k != record.TokenRelType || i%50 == 0 {
							t.Fatalf("%s: %s %q is not found", when, k, n)
						}
						continue
					}
					found++
					if other, taken := ids[id]; taken && other != n {
						t.Fatalf("%s: %s id %d names %q and %q", when, k, id, other, n)
					}
					ids[id] = n
					if tok, ok, err := o.Paged().Tokens().Token(t.Context(), k, id); err != nil || !ok || tok.Name != n {
						t.Fatalf("%s: %s %d is %+v, %t, %v; want %q", when, k, id, tok, ok, err, n)
					}
					if old, had := want[n]; had && old != id {
						t.Fatalf("%s: %s %q has id %d, before %d", when, k, n, id, old)
					}
					want[n] = id
				}
			}
		}
		if found < 2*writers*names {
			t.Fatalf("%s: only %d names found", when, found)
		}
	}
	verify("live", o)
	img := filepath.Join(t.TempDir(), "killed")
	if err := o.Paged().Components().WAL.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := o.Paged().Components().Checkpoint.TriggerCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(img, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	killed := openNames(t, img)
	verify("killed", killed)
	if err := errors.Join(killed.Close(), o.Close()); err != nil {
		t.Fatal(err)
	}
	o = openNames(t, dir)
	verify("closed", o)
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestTooManyLabels: a node takes 65,535 labels; the refusal of one more is typed, names the
// limit, and leaves the node and the store as they were (rmp #4066).
func TestTooManyLabels(t *testing.T) {
	if raceEnabled {
		testlayers.RequireSoak(t) // 65,536 new names take more than a minute with it
	}
	testfw.Begin(t)
	ctx := t.Context()
	o := openNames(t, filepath.Join(t.TempDir(), "s"))
	defer func() {
		if err := o.Close(); err != nil {
			t.Error(err)
		}
	}()
	labels := make([]string, lpg.MaxNodeLabels+1)
	for i := range labels {
		labels[i] = fmt.Sprintf("L%05d", i)
	}
	refused := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, lpg.ErrTooManyLabels) || !strings.Contains(err.Error(), "65535") {
			t.Errorf("%s: %v, want ErrTooManyLabels with the limit", what, err)
		}
	}
	var id uint64
	create := func(l []string) error {
		return o.Paged().Update(ctx, func(tx *paged.Tx[string, float64]) (err error) {
			id, err = tx.CreateNode(ctx, l, nil)
			return err
		})
	}
	refused("create", create(labels))
	if err := create(labels[:lpg.MaxNodeLabels]); err != nil {
		t.Fatal(err)
	}
	refused("add one", o.Paged().Update(ctx, func(tx *paged.Tx[string, float64]) error {
		_, err := tx.AddLabel(ctx, id, labels[lpg.MaxNodeLabels])
		return err
	}))
	refused("add a list", o.Paged().Update(ctx, func(tx *paged.Tx[string, float64]) error {
		_, err := tx.AddLabels(ctx, id, labels[lpg.MaxNodeLabels-1:])
		return err
	}))
	if n, err := o.Paged().Order(ctx); err != nil || n != 1 {
		t.Errorf("%d nodes, %v; want 1", n, err)
	}
	// With one label less there is room for one more.
	if err := o.Paged().Update(ctx, func(tx *paged.Tx[string, float64]) error {
		if _, err := tx.RemoveLabel(ctx, id, labels[0]); err != nil {
			return err
		}
		n, err := tx.AddLabels(ctx, id, labels[lpg.MaxNodeLabels-1:])
		if err == nil && n != 1 {
			err = fmt.Errorf("%d labels added, want 1", n)
		}
		return err
	}); err != nil {
		t.Error(err)
	}
}
