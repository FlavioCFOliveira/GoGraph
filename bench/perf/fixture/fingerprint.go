package fixture

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// FileSum is one file of a store fixture: its slash-separated path relative
// to the store directory, its size and its SHA-256. The snapshot manifest's
// hash covers its JSON document with the "created_at" value blanked and
// without the CRC32C trailer: the snapshot writer stamps the wall-clock time
// there (store/snapshot/full.go), and the trailer checksums those bytes; they
// are the only bytes that differ between two builds of the same content; its
// Size is that of the hashed bytes. The copy itself is byte-for-byte.
//
// A FileSum is a plain value, safe for concurrent reads.
type FileSum struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Fingerprint identifies a fixture: Logical hashes its logical content
// (nodes, labels, properties, edges, independent of node ids, edge handles and
// insertion order), Files lists the pristine store's files (empty for a
// memory fixture), and Shards is the node-id mapper's shard count, the
// layout parameter that places node ids.
//
// A Fingerprint is plain data, safe for concurrent reads.
//
// Pending marks a pristine fixture whose logical fingerprint is not recorded
// yet: build publishes the store without it, and Fixture.Verify or Build
// records it; a verified fingerprint never carries it.
type Fingerprint struct {
	Key     string    `json:"key"`
	Logical uint64    `json:"logical,string"`
	Pending bool      `json:"logical_pending,omitempty"`
	Files   []FileSum `json:"files"`
	Shards  int       `json:"shards"`
}

// Logical returns the first 8 bytes, big-endian, of a SHA-256 over g's
// canonical content: the nodes sorted by key, each with its sorted labels and
// its properties sorted by name; then every edge (source key, target key,
// sorted types, weight bits, sorted properties) in the sorted order of those
// encodings. Every field is length-prefixed. It reads the stored state and
// must not run concurrently with writes to g.
func Logical(g *lpg.Graph[string, float64]) (uint64, error) {
	adj := g.AdjList()
	type idKey struct {
		id  graph.NodeID
		key string
	}
	var nodes []idKey
	live := g.LiveNodeFilter()
	adj.Mapper().Walk(func(id graph.NodeID, k string) bool {
		if live == nil || live(id) {
			nodes = append(nodes, idKey{id, k})
		}
		return true
	})
	slices.SortFunc(nodes, func(a, b idKey) int { return cmp.Compare(a.key, b.key) })
	keyOf := make(map[graph.NodeID]string, len(nodes))
	for _, n := range nodes {
		keyOf[n.id] = n.key
	}

	h := sha256.New()
	buf := binary.BigEndian.AppendUint64(nil, uint64(len(nodes)))
	var err error
	for _, n := range nodes {
		buf = appendStr(buf, n.key)
		buf = appendLabels(buf, g.NodeLabelsByID(n.id))
		if buf, err = appendProps(buf, g.NodePropertiesByID(n.id)); err != nil {
			return 0, fmt.Errorf("fixture: node %q: %w", n.key, err)
		}
		h.Write(buf)
		buf = buf[:0]
	}

	var edges [][]byte
	for _, n := range nodes {
		nbrs, ws, hs := adj.LoadEntryH(n.id)
		for j, d := range nbrs {
			dk, ok := keyOf[d]
			if !ok {
				continue
			}
			var labels []string
			var props map[string]lpg.PropertyValue
			if j < len(hs) && hs[j] != 0 {
				labels, props = g.EdgeLabelsByHandleID(n.id, d, hs[j]), g.EdgePropertiesByHandleID(n.id, d, hs[j])
			} else {
				labels, props = g.EdgeLabelsByID(n.id, d), g.EdgePropertiesByID(n.id, d)
			}
			e := appendStr(nil, n.key)
			e = appendStr(e, dk)
			e = appendLabels(e, labels)
			w := 0.0
			if ws != nil {
				w = ws[j]
			}
			e = binary.BigEndian.AppendUint64(e, math.Float64bits(w))
			if e, err = appendProps(e, props); err != nil {
				return 0, fmt.Errorf("fixture: edge %q->%q: %w", n.key, dk, err)
			}
			edges = append(edges, e)
		}
	}
	slices.SortFunc(edges, bytes.Compare)
	h.Write(binary.BigEndian.AppendUint64(buf, uint64(len(edges))))
	for _, e := range edges {
		h.Write(e)
	}
	return binary.BigEndian.Uint64(h.Sum(nil)[:8]), nil
}

func appendStr(b []byte, s string) []byte {
	b = binary.BigEndian.AppendUint64(b, uint64(len(s)))
	return append(b, s...)
}

func appendLabels(b []byte, labels []string) []byte {
	labels = slices.Sorted(slices.Values(labels))
	b = binary.BigEndian.AppendUint64(b, uint64(len(labels)))
	for _, l := range labels {
		b = appendStr(b, l)
	}
	return b
}

func appendProps(b []byte, props map[string]lpg.PropertyValue) ([]byte, error) {
	b = binary.BigEndian.AppendUint64(b, uint64(len(props)))
	for _, k := range slices.Sorted(maps.Keys(props)) {
		v := props[k]
		b = appendStr(b, k)
		b = append(b, byte(v.Kind()))
		switch v.Kind() {
		case lpg.PropString:
			s, _ := v.String()
			b = appendStr(b, s)
		case lpg.PropInt64:
			i, _ := v.Int64()
			b = binary.BigEndian.AppendUint64(b, uint64(i)) //nolint:gosec // G115: bit pattern
		case lpg.PropFloat64:
			f, _ := v.Float64()
			b = binary.BigEndian.AppendUint64(b, math.Float64bits(f))
		case lpg.PropBool:
			x, _ := v.Bool()
			if x {
				b = append(b, 1)
			} else {
				b = append(b, 0)
			}
		default:
			return nil, fmt.Errorf("property %q has kind %d, which fixtures do not generate", k, v.Kind())
		}
	}
	return b, nil
}

// copyTree hashes every regular file under src, sorted by path, and copies it
// to the same relative path under dst when dst is not empty. It refuses any
// entry that is neither a directory nor a regular file.
func copyTree(src, dst string) ([]FileSum, error) {
	var sums []FileSum
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			if dst != "" {
				return os.MkdirAll(filepath.Join(dst, rel), 0o750)
			}
			return nil
		case !d.Type().IsRegular():
			return fmt.Errorf("fixture: %s is not a regular file", p)
		}
		sum, err := copyFile(p, dst, rel)
		if err != nil {
			return err
		}
		sum.Name = filepath.ToSlash(rel)
		sums = append(sums, sum)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(sums, func(a, b FileSum) int { return cmp.Compare(a.Name, b.Name) })
	return sums, nil
}

func copyFile(p, dst, rel string) (sum FileSum, err error) {
	in, err := os.Open(p) //nolint:gosec // G304: path under the fixture directory
	if err != nil {
		return sum, err
	}
	defer func() {
		if cerr := in.Close(); err == nil {
			err = cerr
		}
	}()
	if path.Base(filepath.ToSlash(rel)) == manifestName {
		return copyManifest(in, dst, rel)
	}
	h := sha256.New()
	var w io.Writer = h
	var out *os.File
	if dst != "" {
		out, err = os.OpenFile(filepath.Join(dst, rel), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: path under the private directory
		if err != nil {
			return sum, err
		}
		w = io.MultiWriter(h, out)
	}
	n, err := io.Copy(w, in)
	if out != nil {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		return sum, err
	}
	return FileSum{Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

// manifestName is the snapshot manifest's file name.
const manifestName = "manifest.json"

// createdAtRe matches the manifest's creation timestamp.
var createdAtRe = regexp.MustCompile(`"created_at"\s*:\s*"[^"]*"`)

// maxManifest bounds the manifest read into memory.
const maxManifest = 1 << 20

func copyManifest(in io.Reader, dst, rel string) (FileSum, error) {
	b, err := io.ReadAll(io.LimitReader(in, maxManifest+1))
	if err != nil {
		return FileSum{}, err
	}
	if len(b) > maxManifest {
		return FileSum{}, fmt.Errorf("fixture: %s exceeds %d bytes", rel, maxManifest)
	}
	if dst != "" {
		if err := os.WriteFile(filepath.Join(dst, rel), b, 0o600); err != nil {
			return FileSum{}, err
		}
	}
	// Hash the JSON document only: the CRC32C trailer after it
	// (store/snapshot/manifest.go, appendManifestTrailer) is a function of the
	// JSON bytes, including the timestamp.
	dec := json.NewDecoder(bytes.NewReader(b))
	var doc json.RawMessage
	if err := dec.Decode(&doc); err != nil {
		return FileSum{}, fmt.Errorf("fixture: %s: %w", rel, err)
	}
	norm := createdAtRe.ReplaceAll(b[:dec.InputOffset()], []byte(`"created_at":""`))
	sum := sha256.Sum256(norm)
	return FileSum{Size: int64(len(norm)), SHA256: hex.EncodeToString(sum[:])}, nil
}
