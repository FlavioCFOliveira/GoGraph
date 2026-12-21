package datasets

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/csrfile"
)

// loaderVersion is part of every cache key. Bump it whenever a change to
// this package's loaders changes the arcs a dataset produces.
const loaderVersion = 1

// cacheReads counts CSRs served from a cached csrfile; read by tests.
var cacheReads atomic.Int64

// sourceChecksum returns the checksum of d's source that keys its cache
// file, or false when d is not cached (synthetic rows).
func sourceChecksum(d *Dataset) (string, bool) {
	switch d.Source {
	case SourceGraphalytics:
		reg := shapegen.GraphalyticsDatasets[d.Name]
		return "graphalytics:" + reg.SHA256 + ":" + reg.MD5, true
	case SourceSNAP:
		return "snap:" + shapegen.SNAPDatasets[d.Name].SHA256, true
	}
	return "", false
}

// cachePath returns the cache file of d: <dir>/<name>-v<loader>-<key>.csr,
// key being the first 16 bytes of SHA-256(source checksum), hex.
func cachePath(dir string, d *Dataset, checksum string) string {
	sum := sha256.Sum256([]byte(checksum))
	return filepath.Join(dir, fmt.Sprintf("%s-v%d-%s.csr", d.Name, loaderVersion, hex.EncodeToString(sum[:16])))
}

// CSR returns the directed CSR of the dataset named name (ArcSet.CSR of its
// arcs). For a downloaded dataset (Graphalytics, SNAP) it first reads the
// parsed-CSR cache under GOGRAPH_TEST_DATASET_CACHE and, on a miss, loads
// the dataset and writes the cache file (a unique temporary name in the cache
// directory, renamed into place). A cache file that exists but cannot be
// read is an error, never silently replaced. Synthetic datasets are
// generated on every call.
func CSR(ctx context.Context, env *testfw.Env, name string) (*csr.CSR[float64], error) {
	d, err := lookup(name)
	if err != nil {
		return nil, err
	}
	checksum, cached := sourceChecksum(&d)
	var path string
	if cached {
		dir, err := cacheDir()
		if err != nil {
			return nil, err
		}
		path = cachePath(dir, &d, checksum)
		c, err := readCached(path)
		switch {
		case err == nil:
			cacheReads.Add(1)
			env.Logf("datasets: %s read from %s", name, path)
			return c, nil
		case !errors.Is(err, fs.ErrNotExist):
			return nil, fmt.Errorf("datasets: cache file %s: %w", path, err)
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	a, err := Arcs(ctx, env, name)
	if err != nil {
		return nil, err
	}
	c, err := a.CSR()
	if err != nil || !cached {
		return c, err
	}
	if err := writeCached(path, c); err != nil {
		return nil, err
	}
	env.Logf("datasets: %s cached at %s", name, path)
	return c, nil
}

// readCached reads a csrfile into a heap CSR (the mapping is closed before
// return); a missing file wraps fs.ErrNotExist.
func readCached(path string) (*csr.CSR[float64], error) {
	r, err := csrfile.Open(path)
	if err != nil {
		return nil, err
	}
	var (
		vertices []uint64
		edges    []graph.NodeID
		weights  []float64
	)
	err = r.Read(func(v []uint64, e []graph.NodeID, _ []byte) error {
		vertices, edges = slices.Clone(v), slices.Clone(e)
		if len(e) > 0 {
			w, ok := r.WeightsFloat64()
			if !ok {
				return fmt.Errorf("weights are not float64 (kind %d)", r.Header().Weight)
			}
			weights = slices.Clone(w)
		}
		return nil
	})
	if err := errors.Join(err, r.Close()); err != nil {
		return nil, err
	}
	if len(vertices) == 0 {
		return nil, errors.New("empty vertices section")
	}
	live := make([]bool, len(vertices)-1)
	for s := range live {
		for k := vertices[s]; k < vertices[s+1] && k < uint64(len(edges)); k++ {
			live[s] = true
			if uint64(edges[k]) < uint64(len(live)) {
				live[edges[k]] = true
			}
		}
	}
	return assemble(vertices, edges, weights, countTrue(live))
}

// writeCached publishes c at path atomically: csrfile.WriteToFile writes a
// unique temporary name in path's directory (it uses <name>.tmp itself, so
// a fixed name would collide between concurrent writers), then the
// temporary file is renamed onto path.
func writeCached(path string, c *csr.CSR[float64]) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.part")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := f.Close(); err != nil {
		return errors.Join(err, os.Remove(tmp))
	}
	if _, err := csrfile.WriteToFile(tmp, c); err != nil {
		return errors.Join(err, os.Remove(tmp))
	}
	if err := os.Rename(tmp, path); err != nil {
		return errors.Join(err, os.Remove(tmp))
	}
	return nil
}
