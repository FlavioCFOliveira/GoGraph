package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestInitEmpty_FreshDirectory verifies that initEmpty creates the
// data-dir layout from scratch: the paged WAL control file and the data
// files directory exist.
func TestInitEmpty_FreshDirectory(t *testing.T) {
	dir := t.TempDir()
	if isInitialised(dir) {
		t.Fatalf("pre-condition: t.TempDir() must be empty")
	}
	if err := initEmpty(dir); err != nil {
		t.Fatalf("initEmpty: %v", err)
	}
	if !isInitialised(dir) {
		t.Fatalf("post-condition: no paged store written")
	}
	if _, err := os.Stat(filepath.Join(dir, pagefile.PagesDir)); err != nil {
		t.Fatalf("data files directory: %v", err)
	}
}

// TestInitEmpty_Idempotent verifies that running initEmpty on a
// directory that already holds a store is a no-op and does not rewrite
// its WAL control file.
func TestInitEmpty_Idempotent(t *testing.T) {
	dir := t.TempDir()
	if err := initEmpty(dir); err != nil {
		t.Fatalf("initEmpty (first): %v", err)
	}
	manifest := wal.ControlPath(walPathOf(dir))
	infoBefore, err := os.Stat(manifest)
	if err != nil {
		t.Fatalf("stat WAL control file after first init: %v", err)
	}
	if err := initEmpty(dir); err != nil {
		t.Fatalf("initEmpty (second): %v", err)
	}
	infoAfter, err := os.Stat(manifest)
	if err != nil {
		t.Fatalf("stat WAL control file after second init: %v", err)
	}
	if !infoBefore.ModTime().Equal(infoAfter.ModTime()) {
		t.Fatalf("WAL control file mtime changed: before=%v after=%v (initEmpty must be a no-op on existing dirs)",
			infoBefore.ModTime(), infoAfter.ModTime())
	}
}

// TestInitEmpty_Reopenable verifies that the directory produced by
// initEmpty is openable by openStore (i.e., store.OpenCtx opens the empty
// paged store the bootstrap created).
func TestInitEmpty_Reopenable(t *testing.T) {
	dir := t.TempDir()
	if err := initEmpty(dir); err != nil {
		t.Fatalf("initEmpty: %v", err)
	}
	o, err := openStore(context.Background(), dir)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	t.Cleanup(func() {
		if err := o.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
	})
	if o.graph == nil {
		t.Fatalf("openedStore.graph is nil")
	}
	if o.engine == nil {
		t.Fatalf("openedStore.engine is nil")
	}
}

// TestOpenStore_MissingManifest confirms that opening a directory
// without a manifest produces a helpful error pointing to `init`.
func TestOpenStore_MissingManifest(t *testing.T) {
	dir := t.TempDir()
	_, err := openStore(context.Background(), dir)
	if err == nil {
		t.Fatalf("openStore: want error on missing manifest, got nil")
	}
}
