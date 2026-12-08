package portalbase

import (
	"bufio"
	_ "embed"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// manifestTSV is the pinned snapshot manifest, committed with the package.
//
//go:embed manifest.tsv
var manifestTSV string

// ErrManifest is wrapped by every malformed-manifest error.
var ErrManifest = errors.New("portalbase: invalid manifest")

// FileEntry is one published resource of the pinned snapshot.
//
// A FileEntry is a plain value, safe for concurrent reads.
type FileEntry struct {
	// Name is the resource file name, for example "contratos2012.zip".
	Name string
	// Dataset is the dados.gov.pt dataset id that publishes the resource.
	Dataset string
	// Bytes is the exact size of the resource.
	Bytes int64
	// Rows is the number of JSON array elements, or of xlsx data rows.
	Rows int64
	// SHA256 is the lower-case hex sha256 of the resource bytes.
	SHA256 string
	// SHA1 is the checksum the dados.gov.pt API publishes.
	SHA1 string
	// URL is the pinned download URL.
	URL string
}

// Manifest is the list of resources of one snapshot, in file-name order.
//
// A Manifest is immutable after LoadManifest and safe for concurrent reads.
type Manifest struct {
	Files []FileEntry
}

var (
	manifestNameRe = regexp.MustCompile(`^(?:(?:anuncios|contratos|modcontra|modcontrats)20[0-9]{2}\.(?:json|xlsx|zip)|entidades\.(?:json|xlsx))$`)
	hexRe          = regexp.MustCompile(`^[0-9a-f]+$`)
)

// PinnedManifest parses the embedded manifest of the 2026-12-06 snapshot.
func PinnedManifest() (Manifest, error) { return ParseManifest(manifestTSV) }

// ParseManifest parses a tab-separated manifest: one resource per line
// (file, dataset id, bytes, rows, sha256, sha1, URL); blank lines and lines
// starting with '#' are ignored. File names must be unique, sorted and of a
// Portal BASE resource; checksums are lower-case hex of the right length.
func ParseManifest(text string) (Manifest, error) {
	var m Manifest
	sc := bufio.NewScanner(strings.NewReader(text))
	line := 0
	for sc.Scan() {
		line++
		s := sc.Text()
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		f := strings.Split(s, "\t")
		if len(f) != 7 {
			return Manifest{}, fmt.Errorf("%w: line %d: %d fields, want 7", ErrManifest, line, len(f))
		}
		bytes, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil || bytes <= 0 {
			return Manifest{}, fmt.Errorf("%w: line %d: bytes %q", ErrManifest, line, f[2])
		}
		rows, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil || rows < 0 {
			return Manifest{}, fmt.Errorf("%w: line %d: rows %q", ErrManifest, line, f[3])
		}
		e := FileEntry{Name: f[0], Dataset: f[1], Bytes: bytes, Rows: rows, SHA256: f[4], SHA1: f[5], URL: f[6]}
		switch {
		case !manifestNameRe.MatchString(e.Name):
			return Manifest{}, fmt.Errorf("%w: line %d: file name %q", ErrManifest, line, e.Name)
		case len(e.SHA256) != 64 || !hexRe.MatchString(e.SHA256):
			return Manifest{}, fmt.Errorf("%w: line %d: sha256 %q", ErrManifest, line, e.SHA256)
		case len(e.SHA1) != 40 || !hexRe.MatchString(e.SHA1):
			return Manifest{}, fmt.Errorf("%w: line %d: sha1 %q", ErrManifest, line, e.SHA1)
		case !strings.HasPrefix(e.URL, "https://") && !strings.HasPrefix(e.URL, "http://"):
			return Manifest{}, fmt.Errorf("%w: line %d: URL %q", ErrManifest, line, e.URL)
		case !strings.HasSuffix(e.URL, "/"+e.Name):
			return Manifest{}, fmt.Errorf("%w: line %d: URL %q does not name %s", ErrManifest, line, e.URL, e.Name)
		}
		if n := len(m.Files); n > 0 && m.Files[n-1].Name >= e.Name {
			return Manifest{}, fmt.Errorf("%w: line %d: %s is not after %s", ErrManifest, line, e.Name, m.Files[n-1].Name)
		}
		m.Files = append(m.Files, e)
	}
	if err := sc.Err(); err != nil {
		return Manifest{}, fmt.Errorf("%w: %w", ErrManifest, err)
	}
	if len(m.Files) == 0 {
		return Manifest{}, fmt.Errorf("%w: no resource", ErrManifest)
	}
	return m, nil
}

// Lookup returns the entry of a file name.
func (m Manifest) Lookup(name string) (FileEntry, bool) {
	for _, e := range m.Files {
		if e.Name == name {
			return e, true
		}
	}
	return FileEntry{}, false
}

// TotalBytes returns the sum of the resource sizes.
func (m Manifest) TotalBytes() int64 {
	var n int64
	for _, e := range m.Files {
		n += e.Bytes
	}
	return n
}
