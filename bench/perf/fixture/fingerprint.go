package fixture

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// FileSum is one file of a store fixture: its slash-separated path relative
// to the store directory, its size and its SHA-256. The copy is
// byte-for-byte.
//
// A FileSum is a plain value, safe for concurrent reads.
type FileSum struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Fingerprint identifies a fixture: Logical hashes its logical content
// (nodes, labels, properties, edges, independent of node ids, relationship
// ids and insertion order), Files lists the pristine store's files (empty
// for a memory fixture), and PageSize is the data-file page size, the layout
// parameter of a paged store (pagefile.PageSize).
//
// A Fingerprint is plain data, safe for concurrent reads.
//
// Pending marks a pristine fixture whose logical fingerprint is not recorded
// yet: build publishes the store without it, and Fixture.Verify or Build
// records it; a verified fingerprint never carries it.
type Fingerprint struct {
	Key      string    `json:"key"`
	Logical  uint64    `json:"logical,string"`
	Pending  bool      `json:"logical_pending,omitempty"`
	Files    []FileSum `json:"files"`
	PageSize int       `json:"page_size"`
}

// ErrNotPaged is returned by Logical for a graph that is not backed by the
// paged engine.
var ErrNotPaged = errors.New("fixture: graph is not backed by the paged engine")

// Logical returns the first 8 bytes, big-endian, of a SHA-256 over g's
// canonical content: the nodes sorted by key, each with its sorted labels and
// its properties sorted by name; then every relationship (source key, target
// key, type, weight bits, sorted properties) in the sorted order of those
// encodings. Every field is length-prefixed. g must be backed by the paged
// engine (ErrNotPaged otherwise); Logical reads it at one snapshot through
// the storage kernel's cursors (every node, every relationship, and their
// tokens, keys and properties), so it is exact under concurrent writes, which
// it does not see.
func Logical(g *lpg.Graph[string, float64]) (uint64, error) {
	pg, ok := g.Backend().(*paged.Graph[string, float64])
	if !ok {
		return 0, ErrNotPaged
	}
	ctx := context.Background()
	gv, err := pg.View(ctx)
	if err != nil {
		return 0, err
	}
	defer gv.Close()
	v, ok := gv.(*paged.ReadView[string, float64])
	if !ok {
		return 0, fmt.Errorf("fixture: paged view is %T", gv)
	}
	k, snap, tokens, keys := v.PagedKernel(), v.PagedSnapshot(), v.PagedTokens(), pg.UserKeys()
	names := map[record.TokenKind]map[uint32]string{}
	name := func(kind record.TokenKind, id uint32) (string, error) {
		m := names[kind]
		if m == nil {
			m = map[uint32]string{}
			names[kind] = m
		}
		if s, ok := m[id]; ok {
			return s, nil
		}
		s, ok, err := tokens.Resolve(ctx, kind, id)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", fmt.Errorf("fixture: unknown %s token %d", kind, id)
		}
		m[id] = s
		return s, nil
	}
	pc := k.PropertyCursor()
	defer pc.Close()
	props := func(init func(*kernel.PropertyCursor) error) (map[string]lpg.PropertyValue, error) {
		if err := init(pc); err != nil {
			return nil, err
		}
		out := map[string]lpg.PropertyValue{}
		for pc.Next() {
			key, err := name(record.TokenPropKey, pc.Key())
			if err != nil {
				return nil, err
			}
			if out[key], err = pc.Value(); err != nil {
				return nil, err
			}
		}
		return out, pc.Err()
	}

	var nodes []recNode
	keyOf := map[uint64]string{}
	nc := k.NodeCursor()
	defer nc.Close()
	var lids []uint32
	for nc.Scan(ctx, snap, 0, 0); nc.Next(); {
		id := nc.ID()
		key, ok, err := keys.KeyOf(ctx, id)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, fmt.Errorf("fixture: node %d has no user key", id)
		}
		if lids, err = nc.Labels(lids[:0]); err != nil {
			return 0, err
		}
		labels := make([]string, 0, len(lids))
		for _, l := range lids {
			s, err := name(record.TokenLabel, l)
			if err != nil {
				return 0, err
			}
			labels = append(labels, s)
		}
		p, err := props(nc.Properties)
		if err != nil {
			return 0, fmt.Errorf("fixture: node %q: %w", key, err)
		}
		keyOf[id] = key
		nodes = append(nodes, recNode{key: key, labels: labels, props: p})
	}
	if err := nc.Err(); err != nil {
		return 0, err
	}

	codec := txn.NewFloat64WeightCodec()
	var edges []recEdge
	rc := k.RelCursor()
	defer rc.Close()
	for rc.Scan(ctx, snap, 0, 0); rc.Next(); {
		src, sok := keyOf[rc.Source()]
		dst, dok := keyOf[rc.Target()]
		if !sok || !dok {
			return 0, fmt.Errorf("fixture: relationship %d joins a node the snapshot does not hold", rc.ID())
		}
		typ, err := name(record.TokenRelType, rc.Type())
		if err != nil {
			return 0, err
		}
		w := 0.0
		if wb := rc.Weight(); len(wb) > 0 {
			if w, _, err = codec.Decode(wb); err != nil {
				return 0, fmt.Errorf("fixture: relationship %d weight: %w", rc.ID(), err)
			}
		}
		p, err := props(rc.Properties)
		if err != nil {
			return 0, fmt.Errorf("fixture: relationship %d: %w", rc.ID(), err)
		}
		edges = append(edges, recEdge{src: src, dst: dst, typ: typ, weight: w, props: p})
	}
	if err := rc.Err(); err != nil {
		return 0, err
	}
	return hashContent(nodes, edges)
}

// recNode and recEdge are the canonical content Logical and
// logicalOfRecords hash.
type recNode struct {
	key    string
	labels []string
	props  map[string]lpg.PropertyValue
}

type recEdge struct {
	src, dst, typ string
	weight        float64
	props         map[string]lpg.PropertyValue
}

// logicalOfRecords returns the logical fingerprint of generated records: the
// value Logical returns for the store publish builds from them.
func logicalOfRecords(nodes []Node, edges []Edge) (uint64, error) {
	rn := make([]recNode, len(nodes))
	for i, n := range nodes {
		rn[i] = recNode{key: n.Key, labels: dedup(n.Labels), props: n.Properties}
	}
	re := make([]recEdge, len(edges))
	for i, e := range edges {
		re[i] = recEdge{src: e.Src, dst: e.Dst, typ: e.Type, weight: e.Weight, props: e.Properties}
	}
	return hashContent(rn, re)
}

// dedup returns labels without duplicates (a node holds a label once).
func dedup(labels []string) []string {
	out := slices.Clone(labels)
	slices.Sort(out)
	return slices.Compact(out)
}

// hashContent hashes nodes and edges in the canonical order Logical
// documents.
func hashContent(nodes []recNode, edges []recEdge) (uint64, error) {
	slices.SortFunc(nodes, func(a, b recNode) int { return cmp.Compare(a.key, b.key) })
	h := sha256.New()
	buf := binary.BigEndian.AppendUint64(nil, uint64(len(nodes)))
	var err error
	for _, n := range nodes {
		buf = appendStr(buf, n.key)
		buf = appendLabels(buf, n.labels)
		if buf, err = appendProps(buf, n.props); err != nil {
			return 0, fmt.Errorf("fixture: node %q: %w", n.key, err)
		}
		h.Write(buf)
		buf = buf[:0]
	}
	enc := make([][]byte, 0, len(edges))
	for _, e := range edges {
		b := appendStr(nil, e.src)
		b = appendStr(b, e.dst)
		b = appendLabels(b, []string{e.typ})
		b = binary.BigEndian.AppendUint64(b, math.Float64bits(e.weight))
		if b, err = appendProps(b, e.props); err != nil {
			return 0, fmt.Errorf("fixture: edge %q->%q: %w", e.src, e.dst, err)
		}
		enc = append(enc, b)
	}
	slices.SortFunc(enc, bytes.Compare)
	h.Write(binary.BigEndian.AppendUint64(buf, uint64(len(enc))))
	for _, e := range enc {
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
			var err error
			if b, err = appendOther(b, v); err != nil {
				return nil, fmt.Errorf("property %q: %w", k, err)
			}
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

// appendOther encodes the property kinds beyond the four scalars exactly:
// byte arrays, temporals and points by their fields (plain value structs),
// times in UTC with their offset, lists element by element.
func appendOther(b []byte, v lpg.PropertyValue) ([]byte, error) {
	if x, ok := v.Bytes(); ok {
		return appendStr(b, string(x)), nil
	}
	if x, ok := v.Temporal(); ok {
		return appendStr(b, fmt.Sprintf("%+v", x)), nil
	}
	if x, ok := v.Point(); ok {
		return appendStr(b, fmt.Sprintf("%+v", x)), nil
	}
	if x, ok := v.Time(); ok {
		_, off := x.Zone()
		return appendStr(b, x.UTC().Format(time.RFC3339Nano)+"/"+strconv.Itoa(off)), nil
	}
	if xs, ok := v.List(); ok {
		b = binary.BigEndian.AppendUint64(b, uint64(len(xs)))
		var err error
		for _, x := range xs {
			if b, err = appendProps(b, map[string]lpg.PropertyValue{"": x}); err != nil {
				return nil, err
			}
		}
		return b, nil
	}
	return nil, fmt.Errorf("kind %d has no fingerprint encoding", v.Kind())
}
