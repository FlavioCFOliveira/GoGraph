package portalbase

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPinnedManifest(t *testing.T) {
	t.Parallel()
	m, err := PinnedManifest()
	if err != nil {
		t.Fatal(err)
	}
	// docs/benchmarks/portalbase-dataset.md § 1.2: 92 files, 2 313 343 674 bytes.
	if len(m.Files) != 92 || m.TotalBytes() != 2313343674 {
		t.Fatalf("manifest: %d files, %d bytes", len(m.Files), m.TotalBytes())
	}
	for _, y := range allYears() {
		for _, n := range []string{contractsZip(y), contractsXLSX(y), announcementsJSON(y), announcementsXLSX(y), modificationsJSON(y), modificationsXLSX(y)} {
			if _, ok := m.Lookup(n); !ok {
				t.Errorf("manifest lacks %s", n)
			}
		}
	}
	if e, ok := m.Lookup("entidades.json"); !ok || e.Rows != 218667 || e.Dataset != "67d80b2c4750b888116940fb" {
		t.Errorf("entidades.json entry %+v", e)
	}
	small, err := manifestFiles([]int{smallYear})
	if err != nil || len(small) != 8 {
		t.Fatalf("small files: %d, %v", len(small), err)
	}
	all, err := manifestFiles(allYears())
	if err != nil || len(all) != 92 {
		t.Fatalf("all files: %d, %v", len(all), err)
	}
	if y, err := parseYears(" 2025,2012,2025"); err != nil || len(y) != 2 || y[0] != 2012 {
		t.Errorf("parseYears = %v, %v", y, err)
	}
	for _, bad := range []string{"2011", "x", "2012,,2013"} {
		if _, err := parseYears(bad); err == nil {
			t.Errorf("parseYears(%q) accepted", bad)
		}
	}
}

func TestParseManifestRejects(t *testing.T) {
	t.Parallel()
	good := "entidades.json\tid\t3\t1\t" + strings.Repeat("a", 64) + "\t" + strings.Repeat("b", 40) + "\thttps://h/x/entidades.json\n"
	if _, err := ParseManifest(good); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"fields": "entidades.json\tid\t3\n",
		"name":   strings.Replace(good, "entidades.json\t", "other.json\t", 1),
		"sha":    strings.Replace(good, strings.Repeat("a", 64), "zz", 1),
		"url":    strings.Replace(good, "/entidades.json\n", "/other.json\n", 1),
		"order":  good + good,
		"empty":  "# only a comment\n",
		"bytes":  strings.Replace(good, "\t3\t", "\t-3\t", 1),
	} {
		if _, err := ParseManifest(text); !errors.Is(err, ErrManifest) {
			t.Errorf("%s: %v, want ErrManifest", name, err)
		}
	}
}

// fetchServer serves bodies by file name and counts requests.
func fetchServer(t *testing.T, bodies map[string][]byte) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		b, ok := bodies[filepath.Base(r.URL.Path)]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b) // a failed write is the client's error to see
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func entry(srv *httptest.Server, name string, content []byte) FileEntry {
	sum := sha256.Sum256(content)
	return FileEntry{Name: name, Bytes: int64(len(content)), SHA256: hex.EncodeToString(sum[:]), URL: srv.URL + "/r/" + name}
}

func TestFetch(t *testing.T) {
	t.Parallel()
	a, b := []byte("first file body"), bytes.Repeat([]byte("x"), 70_000)
	srv, hits := fetchServer(t, map[string][]byte{"a.json": a, "b.xlsx": b})
	files := []FileEntry{entry(srv, "a.json", a), entry(srv, "b.xlsx", b)}
	dir := filepath.Join(t.TempDir(), "cache")
	ctx := context.Background()

	st, err := Fetch(ctx, srv.Client(), dir, files)
	if err != nil || st.Downloaded != 2 || st.Cached != 0 || st.Bytes != int64(len(a)+len(b)) {
		t.Fatalf("first fetch: %+v, %v", st, err)
	}
	// Everything cached: no request.
	before := hits.Load()
	if st, err = Fetch(ctx, srv.Client(), dir, files); err != nil || st.Cached != 2 || hits.Load() != before {
		t.Fatalf("cached fetch: %+v, %v, %d requests", st, err, hits.Load()-before)
	}
	// A corrupted cached file of the right size is downloaded again.
	if err := os.WriteFile(filepath.Join(dir, "a.json"), bytes.Repeat([]byte("?"), len(a)), 0o600); err != nil {
		t.Fatal(err)
	}
	if st, err = Fetch(ctx, srv.Client(), dir, files); err != nil || st.Downloaded != 1 || st.Cached != 1 {
		t.Fatalf("repair fetch: %+v, %v", st, err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "a.json")); !bytes.Equal(got, a) { //nolint:gosec // G304: the test's own directory
		t.Fatal("repaired file differs")
	}
	leftovers, _ := filepath.Glob(filepath.Join(dir, ".*part*"))
	if len(leftovers) != 0 {
		t.Fatalf("temporary files left: %v", leftovers)
	}
}

func TestFetchFailures(t *testing.T) {
	t.Parallel()
	good := []byte("good body")
	srv, _ := fetchServer(t, map[string][]byte{"bad.json": []byte("evil body"), "long.json": []byte("good body and more")})
	ctx := context.Background()
	for name, c := range map[string]struct {
		e    FileEntry
		want error
	}{
		"checksum": {entry(srv, "bad.json", good), ErrChecksum},
		"too long": {entry(srv, "long.json", good), ErrDownload},
		"missing":  {entry(srv, "none.json", good), ErrDownload},
	} {
		dir := t.TempDir()
		_, err := Fetch(ctx, srv.Client(), dir, []FileEntry{c.e})
		if !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
		if ents, _ := os.ReadDir(dir); len(ents) != 0 {
			t.Errorf("%s: directory holds %d entries after a failed fetch", name, len(ents))
		}
	}
	var ce *ChecksumError
	_, err := Fetch(ctx, srv.Client(), t.TempDir(), []FileEntry{entry(srv, "bad.json", good)})
	if !errors.As(err, &ce) || ce.File != "bad.json" {
		t.Errorf("checksum error = %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Fetch(cctx, srv.Client(), t.TempDir(), []FileEntry{entry(srv, "bad.json", good)}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled fetch: %v", err)
	}
}
