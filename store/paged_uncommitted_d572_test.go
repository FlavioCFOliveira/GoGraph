package store_test

// paged_uncommitted_d572_test.go — regression test of sprint decision D572
// (task 3448): a directory holding only the bulk builder's staging directory
// (a creation killed while the builder created its WAL, before any data
// file) is an uncommitted creation. OpenPaged refuses it with
// ErrUncommittedStore and an operator message, and changes nothing. Before
// D572 the directory read as empty and the creation path failed with
// bulk.ErrTargetNotEmpty.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func TestD572StagingOnlyIsUncommitted(t *testing.T) {
	cases := []struct {
		name  string
		files []string // relative to the staging directory; empty = the bare directory
	}{
		{name: "bare staging directory"},
		{name: "staging with a WAL control temporary", files: []string{"wal.control.tmp"}},
		{name: "staging with a WAL segment", files: []string{"wal.d/0000000000000001.seg"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "db")
			staging := filepath.Join(dir, bulk.StagingDirName)
			if err := os.MkdirAll(staging, 0o700); err != nil {
				t.Fatal(err)
			}
			for _, f := range tc.files {
				p := filepath.Join(staging, f)
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte("partial"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before := d572Listing(t, dir)
			opts := store.Options[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec()}
			o, err := store.OpenPaged(dir, opts, t3489Opts(t))
			if err == nil {
				_ = o.Close() // the test already failed
				t.Fatal("OpenPaged opened a directory holding only the staging directory")
			}
			if !errors.Is(err, store.ErrUncommittedStore) {
				t.Fatalf("OpenPaged = %v, want ErrUncommittedStore", err)
			}
			if !strings.Contains(err.Error(), "remove the directory and create the store again") {
				t.Errorf("error %q carries no operator instruction", err)
			}
			if after := d572Listing(t, dir); !slices.Equal(before, after) {
				t.Errorf("the refused open changed the directory:\n%v\n%v", before, after)
			}
		})
	}
}

// d572Listing lists every path under dir with its size, sorted.
func d572Listing(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		out = append(out, fmt.Sprintf("%s|%v|%d", rel, info.Mode(), info.Size()))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}
