package datasets

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
)

// loadSNAP reads an available SNAP archive after verifying its SHA-256
// against shapegen.SNAPDatasets. shapegen parses SNAP only into an
// lpg.Graph; this reader keeps the same line format (header lines starting
// with '#', then "FromNodeId <whitespace> ToNodeId") and produces dense arcs
// directly: vertex ids in ascending order become 0..n-1, every arc weight 1.
func loadSNAP(ctx context.Context, d *Dataset) (_ *ArcSet, err error) {
	reg, ok := shapegen.SNAPDatasets[d.Name]
	if !ok {
		return nil, fmt.Errorf("%w: %q is not in shapegen.SNAPDatasets", ErrUnknownDataset, d.Name)
	}
	path, _ := sourcePath(d)
	f, err := os.Open(path) //nolint:gosec // G304: shapegen's cache path of a catalogue row, never caller input
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != reg.SHA256 {
		return nil, fmt.Errorf("%w: %s sha256 %s, want %s", shapegen.ErrSNAPChecksumMismatch, path, got, reg.SHA256)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("%s: gzip: %w", path, err)
	}
	defer func() { err = errors.Join(err, gz.Close()) }()
	src := make([]int64, 0, d.Edges)
	dst := make([]int64, 0, d.Edges)
	sc := bufio.NewScanner(gz)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for line := 1; sc.Scan(); line++ {
		b := sc.Bytes()
		if len(b) == 0 || b[0] == '#' {
			continue
		}
		if line%(1<<20) == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		fs := bytes.Fields(b)
		if len(fs) < 2 {
			return nil, fmt.Errorf("%s:%d: malformed line %q", path, line, b)
		}
		u, err1 := strconv.ParseInt(string(fs[0]), 10, 64)
		v, err2 := strconv.ParseInt(string(fs[1]), 10, 64)
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("%s:%d: malformed line %q", path, line, b)
		}
		src, dst = append(src, u), append(dst, v)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	ids := slices.Concat(src, dst)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	a := &ArcSet{N: len(ids), IDs: slices.Clip(ids), Directed: true,
		Src: make([]graph.NodeID, len(src)), Dst: make([]graph.NodeID, len(src)), W: make([]float64, len(src))}
	for k := range src {
		a.Src[k], _ = denseID(ids, src[k])
		a.Dst[k], _ = denseID(ids, dst[k])
		a.W[k] = 1
	}
	return a, nil
}
