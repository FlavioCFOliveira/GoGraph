package store_test

// Tests of the identity of a store in format 2.0 (rmp #3996): the codec names, and the
// refusal of stores of another format before anything is written.

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// renamed is a codec under another name.
type renamed[N comparable] struct {
	codec.Codec[N]
	name string
}

func (r renamed[N]) CodecName() string { return r.name }

// unnamed hides the name of a codec.
type unnamed[N comparable] struct{ codec.Codec[N] }

func openWith3996[N comparable](t *testing.T, dir string, c codec.Codec[N]) error {
	t.Helper()
	o, err := store.OpenPaged(dir, store.Options[N, int64]{Codec: c, WeightCodec: codec.Int64Weight()}, t3489Opts(t))
	if err != nil {
		return err
	}
	return o.Close()
}

// tree3996 returns every file of dir with its content.
func tree3996(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: a file of the test
		out[p] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) < 8 {
		t.Fatalf("only %d files found in the store", len(out))
	}
	return out
}

func requireSame3996(t *testing.T, before, after map[string]string) {
	t.Helper()
	for p, b := range before {
		if after[p] != b {
			t.Errorf("the refused open changed %s", p)
		}
	}
}

// TestCodecNamesAreChecked: before, a store opened with any codec, and read keys as other
// values or wrote them in a second form.
func TestCodecNamesAreChecked(t *testing.T) {
	env := testfw.Begin(t)
	mine := renamed[int]{codec.Int(), "mine/1"}
	plain := unnamed[int]{codec.Int()}
	for _, tc := range []struct {
		name   string
		create codec.Codec[int]
		open   func(dir string) error
		ok     bool
	}{
		{"same", codec.Int(), func(d string) error { return openWith3996(t, d, codec.Int()) }, true},
		{"same bytes, other type", codec.Int(), func(d string) error { return openWith3996(t, d, codec.Int64()) }, true},
		{"other built-in", codec.Int(), func(d string) error { return openWith3996(t, d, codec.String()) }, false},
		{"own, same name", mine, func(d string) error { return openWith3996[int](t, d, mine) }, true},
		{"own, next version", mine, func(d string) error { return openWith3996[int](t, d, renamed[int]{codec.Int(), "mine/2"}) }, false},
		{"named, opened unnamed", codec.Int(), func(d string) error { return openWith3996[int](t, d, plain) }, false},
		{"unnamed, opened named", plain, func(d string) error { return openWith3996(t, d, codec.Int()) }, false},
		{"both unnamed", plain, func(d string) error { return openWith3996[int](t, d, plain) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(env.TempDir(), "db")
			if err := openWith3996(t, dir, tc.create); err != nil {
				t.Fatal(err)
			}
			before := tree3996(t, dir)
			err := tc.open(dir)
			if tc.ok {
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				return
			}
			var m *store.CodecMismatchError
			if !errors.As(err, &m) || !errors.Is(err, store.ErrFormat) || errors.Is(err, store.ErrCorruption) {
				t.Fatalf("open = %v, want a *store.CodecMismatchError", err)
			}
			requireSame3996(t, before, tree3996(t, dir))
		})
	}
	dir := filepath.Join(env.TempDir(), "db")
	if err := openWith3996[int](t, dir, renamed[int]{codec.Int(), strings.Repeat("x", 65)}); !errors.Is(err, store.ErrFormat) {
		t.Errorf("create with a name of 65 bytes: %v", err)
	}
}

// TestRefusalWritesNothing: an open that refuses the data files leaves a log with a torn
// tail as it is. Before, the log was opened, and cut, first.
func TestRefusalWritesNothing(t *testing.T) {
	env := testfw.Begin(t)
	dir := filepath.Join(env.TempDir(), "db")
	if err := openWith3996(t, dir, codec.Int()); err != nil {
		t.Fatal(err)
	}
	seg := wal.SegmentPath(filepath.Join(dir, "wal"), 1)
	f, err := os.OpenFile(seg, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // G304: a file of the test
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("GGWA"); err != nil { // a frame cut in its header
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	before := tree3996(t, dir)
	if err := openWith3996(t, dir, codec.String()); !errors.Is(err, store.ErrFormat) {
		t.Fatalf("open with another codec: %v", err)
	}
	requireSame3996(t, before, tree3996(t, dir))
	if err := openWith3996(t, dir, codec.Int()); err != nil {
		t.Errorf("open with the store's codec: %v", err)
	}
}

// TestDevelopmentStoreIsRefused writes the control file of a development build.
func TestDevelopmentStoreIsRefused(t *testing.T) {
	env := testfw.Begin(t)
	dir := filepath.Join(env.TempDir(), "db")
	if err := openWith3996(t, dir, codec.Int()); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 64) // control version 3
	copy(b, "GGCT")
	binary.LittleEndian.PutUint16(b[4:], 3)
	binary.LittleEndian.PutUint16(b[6:], 64)
	binary.LittleEndian.PutUint64(b[8:], 42)
	binary.LittleEndian.PutUint32(b[56:], crc32.Checksum(b[:56], crc32.MakeTable(crc32.Castagnoli)))
	if err := os.WriteFile(filepath.Join(dir, "wal.control"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	before := tree3996(t, dir)
	err := openWith3996(t, dir, codec.Int())
	var legacy *store.LegacyFormatError
	if !errors.As(err, &legacy) || legacy.ControlVersion != wal.ControlVersionDevelopment || !strings.Contains(err.Error(), "development build") || strings.Contains(err.Error(), "migrate") {
		t.Fatalf("open = %v, want a *store.LegacyFormatError about a development build", err)
	}
	requireSame3996(t, before, tree3996(t, dir))
}

// TestMixedFormatIsCorruption: one data file of a development build in a store of format
// 2.0 is a store with a foreign file, which the error names. It is not an old store.
func TestMixedFormatIsCorruption(t *testing.T) {
	testfw.Begin(t)
	dir := filepath.Join(t.TempDir(), "s")
	o, err := store.OpenPaged(dir, mixedOptions(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, pagefile.PagesDir, pagefile.FileKindDense.String())
	b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own store
	if err != nil {
		t.Fatal(err)
	}
	developmentHeader(b[:pagefile.PageSize], pagefile.FileKindDense)
	if err := os.WriteFile(path, b, 0o600); err != nil { //nolint:gosec // G703: the test's own store
		t.Fatal(err)
	}
	_, err = store.OpenPaged(dir, mixedOptions(), nil)
	if !errors.Is(err, store.ErrCorruption) || errors.Is(err, store.ErrLegacyFormat) || !strings.Contains(err.Error(), "dense.bin") {
		t.Errorf("open = %v, want corruption that names dense.bin", err)
	}
}

func mixedOptions() store.Options[string, int64] {
	return store.Options[string, int64]{Codec: codec.String(), WeightCodec: codec.Int64Weight()}
}

// developmentHeader makes page the page 0 that format 1 had: its checksum covers the whole
// page, the page number and the kind.
func developmentHeader(page []byte, k pagefile.FileKind) {
	binary.LittleEndian.PutUint16(page[36:], 1) // formatMajor
	table := crc32.MakeTable(crc32.Castagnoli)
	crc := crc32.Update(0, table, page[:8])
	crc = crc32.Update(crc, table, page[12:])
	crc = crc32.Update(crc, table, append(make([]byte, 8), byte(k)))
	binary.LittleEndian.PutUint32(page[8:], crc)
}

// TestAssembleCreatesNothing: a directory without a store stays as it was.
func TestAssembleCreatesNothing(t *testing.T) {
	testfw.Begin(t)
	dir := t.TempDir()
	if _, err := paged.Assemble(t.Context(), dir, nil); !errors.Is(err, paged.ErrNotCommitted) {
		t.Fatalf("Assemble = %v, want ErrNotCommitted", err)
	}
	if ents, err := os.ReadDir(dir); err != nil || len(ents) != 0 {
		t.Errorf("Assemble left %v (%v)", ents, err)
	}
}
