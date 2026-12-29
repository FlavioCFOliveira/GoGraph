package snapshot

import (
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// validateIndexName rejects any index name that, when joined with the
// snapshot's indexes/ directory, could escape that directory. Index
// names originate from the (attacker-controlled) manifest of an
// untrusted snapshot, so an entry such as "../../../../tmp/pwned" or an
// absolute path would otherwise let [LoadIndexes] read — and
// the snapshot writer write — an arbitrary file outside idxDir.
//
// A legitimate index name is a single, slash-free path element (the name
// it was registered under with [index.Manager.CreateIndex]). The guard
// therefore rejects "", ".", and "..", and accepts only names that:
//   - equal their own [filepath.Base] (no directory component),
//   - satisfy [fs.ValidPath] (rules out leading/trailing slashes and any
//     ".." element; note [fs.ValidPath] alone still accepts "."),
//   - contain no path separator ('/' or '\\', the latter for Windows),
//   - contain no ".." substring, and
//   - are not absolute.
//
// A rejection surfaces as [ErrManifestCorrupted] so callers classify it
// alongside any other manifest/disk disagreement.
func validateIndexName(name string) error {
	if name == "" ||
		name == "." ||
		name == ".." ||
		name != filepath.Base(name) ||
		!fs.ValidPath(name) ||
		strings.ContainsAny(name, `/\`) ||
		strings.Contains(name, "..") ||
		filepath.IsAbs(name) {
		return fmt.Errorf("%w: illegal index name %q", ErrManifestCorrupted, name)
	}
	return nil
}

// IndexesDir is the conventional sub-directory inside a v2 snapshot
// that holds one [index.Serializer]-encoded file per registered
// secondary index. The file name is <indexName>.bin; the manifest
// records the size and CRC32C of every entry under [Manifest.Indexes].
const IndexesDir = "indexes"

// IndexFileEntry pairs an index file's logical name (the name it was
// registered under with [index.Manager.CreateIndex]) with its
// on-disk size and CRC32C. It is the secondary-index analogue of
// [FileEntry] and travels in [Manifest.Indexes].
type IndexFileEntry struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	CRC32C uint32 `json:"crc32c"`
}

// IndexReadback is the raw byte payload of one secondary index file returned by
// [LoadSnapshotFull], or a nil Bytes when the file was missing or its CRC32C did
// not match the manifest. The snapshot loader does not interpret the bytes.
//
// It is NOT deserialised by store/recovery. Recovery classifies each readback
// into a per-payload reason code and reports it (store/recovery.IndexPayload);
// the Cypher engine, which owns the index bindings and knows which concrete
// implementation each name belongs to, is what calls
// [index.Serializer.Deserialize] — and only for a payload recovery certified
// usable. See the "Recovery semantics" section of docs/persistence.md.
type IndexReadback struct {
	Name  string
	Bytes []byte
}

// LoadIndexes reads every entry in entries from dir/IndexesDir and
// returns the raw bytes for each. Files whose on-disk CRC32C does
// not match the manifest record surface a metric warning via
// `store.snapshot.indexes.corrupted` and are reported with
// [IndexReadback.Bytes] == nil; the caller treats nil bytes as
// "rebuild from LPG" rather than as a fatal error.
//
// A missing indexes/ directory is not an error: it simply means the
// snapshot does not carry persisted indexes (forward compat with
// snapshots produced before this format extension).
func LoadIndexes(dir string, entries []IndexFileEntry) ([]IndexReadback, error) {
	return loadIndexesWith(osBackend{}, dir, entries)
}

// loadIndexesWith is the filesystem-seam implementation behind
// [LoadIndexes]: every filesystem read routes through fsys, so the OS
// backend reproduces the historical behaviour exactly while a test can
// supply an in-memory disk.
func loadIndexesWith(fsys fileSystem, dir string, entries []IndexFileEntry) ([]IndexReadback, error) {
	defer metrics.Time("store.snapshot.LoadIndexes").Stop()
	if len(entries) == 0 {
		return nil, nil
	}
	idxDir := filepath.Join(dir, IndexesDir)
	if _, err := fsys.Stat(idxDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Manifest references indexes but the directory is gone.
			// Treat every entry as corrupted (rebuild path).
			out := make([]IndexReadback, 0, len(entries))
			for _, e := range entries {
				metrics.IncCounter("store.snapshot.indexes.corrupted", 1)
				out = append(out, IndexReadback{Name: e.Name})
			}
			return out, nil
		}
		metrics.IncCounter("store.snapshot.LoadIndexes.errors", 1)
		return nil, err
	}
	out := make([]IndexReadback, 0, len(entries))
	for _, e := range entries {
		// e.Name comes from the (attacker-controlled) manifest. A name
		// that escapes idxDir is a security event, not benign corruption,
		// so fail-stop with a typed error rather than degrading to the
		// rebuild path — that guarantees we read NOTHING outside idxDir.
		if err := validateIndexName(e.Name); err != nil {
			metrics.IncCounter("store.snapshot.LoadIndexes.errors", 1)
			return nil, err
		}
		filename := filepath.Join(idxDir, e.Name+".bin")
		buf, err := readIndexFile(fsys, filename, e.Size)
		if err != nil {
			metrics.IncCounter("store.snapshot.indexes.corrupted", 1)
			out = append(out, IndexReadback{Name: e.Name})
			continue
		}
		if got := crc32.Checksum(buf, castagnoli); got != e.CRC32C {
			metrics.IncCounter("store.snapshot.indexes.corrupted", 1)
			out = append(out, IndexReadback{Name: e.Name})
			continue
		}
		out = append(out, IndexReadback{Name: e.Name, Bytes: buf})
	}
	return out, nil
}

// readIndexFile reads an index component file, opening it via
// [openSnapshotComponent] so an indexes/<name>.bin that is a symlink in
// an untrusted snapshot directory is rejected (O_NOFOLLOW) rather than
// dereferenced. It is the symlink-safe replacement for os.ReadFile on the
// snapshot read path.
//
// The read is bounded to the manifest-declared size, matching every sibling
// verified reader (see boundedComponentReader). Without the bound, a tampered
// store directory whose manifest declares a tiny size for an indexes/<name>.bin
// that is actually multi-gigabyte on disk would drive an unbounded io.ReadAll
// and out-of-memory the process on open, before any CRC check (CWE-770 /
// CWE-789). The manifest size cannot inflate the read: io.ReadAll grows to the
// bytes actually read, so a lying (small) size truncates to size — the CRC then
// fails and the caller degrades to the safe rebuild path — while a lying
// (large) size is capped by the real file's EOF. A non-positive size falls back
// to an unbounded read (boundedComponentReader), preserving legacy behaviour for
// size-less manifests; callers pass the manifest entry's Size.
func readIndexFile(fsys fileSystem, path string, size int64) ([]byte, error) {
	f, err := fsys.OpenComponent(path)
	if err != nil {
		return nil, err
	}
	// best-effort: read-only file, close err is non-actionable for callers.
	defer func() { _ = f.Close() }()
	return io.ReadAll(boundedComponentReader(f, size))
}
