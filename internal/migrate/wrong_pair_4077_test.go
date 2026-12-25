package migrate_test

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// TestRemovalWithAnotherPair_4077: the logs of testdata/legacy/wrong-pair-*, written by v0.19.0,
// remove the handle of c->d with the pair (a, b), and then set a property of c->d by its handle and
// pair. v0.19.0 removed nothing and set the property; so must the migration, whether c->d is
// created in the log or comes from the snapshot.
func TestRemovalWithAnotherPair_4077(t *testing.T) {
	testfw.Begin(t)
	for _, name := range []string{"wrong-pair-log", "wrong-pair-snapshot"} {
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			dir := filepath.Join(t.TempDir(), "store")
			copyTree(t, filepath.Join("testdata", "legacy", name), dir)
			if _, err := migrateDir(t.Context(), dir); err != nil {
				t.Fatal(err)
			}
			o, err := store.OpenPagedCtx(t.Context(), dir, gateOpts(), pagedOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = o.CloseCtx(context.Background()) }()
			for pair, want := range map[[2]string]map[string]lpg.PropertyValue{
				{"a", "b"}: {"k": lpg.Int64Value(1)},
				{"c", "d"}: {"k": lpg.Int64Value(2), "late": lpg.Int64Value(5)},
			} {
				got, err := o.Graph().EdgePropertiesCtx(t.Context(), pair[0], pair[1])
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Errorf("%v: %v, %v; want %v", pair, got, err, want)
				}
			}
		})
	}
}
