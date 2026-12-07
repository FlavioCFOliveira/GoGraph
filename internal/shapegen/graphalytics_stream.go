package shapegen

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// graphalytics_stream.go reads an extracted Graphalytics dataset as flat
// data — its properties, its sorted vertex ids, and its weighted edge
// list — without building an lpg.Graph. Large datasets (kgs: 17.9 M edges)
// would cost several times their size as an lpg.Graph, and that loader
// drops the edge weights SSSP is defined over (rmp #3263).

// GraphalyticsDir fetches, checksum-verifies and extracts the dataset
// registered under name, as [LoadGraphalytics] does, and returns the
// directory holding its files ({name}.v, {name}.e, {name}.properties and
// the {name}-{ALG} reference outputs). cacheDir = "" resolves to
// [GraphalyticsDefaultCacheDir]. An already extracted directory is reused
// as it is; the archive is verified on every call.
//
// GraphalyticsDir is safe for concurrent use on distinct cache roots; two
// calls on one root may race on the first download.
func GraphalyticsDir(name, cacheDir string) (string, error) {
	ds, ok := GraphalyticsDatasets[name]
	if !ok {
		return "", fmt.Errorf("%w: %q", ErrGraphalyticsUnknownDataset, name)
	}
	if cacheDir == "" {
		cacheDir = GraphalyticsDefaultCacheDir()
	}
	if err := os.MkdirAll(cacheDir, 0o750); err != nil {
		return "", err
	}
	archivePath := filepath.Join(cacheDir, ds.Name+".tar.zst")
	if err := ensureGraphalyticsCached(archivePath, ds); err != nil {
		return "", err
	}
	if err := verifyGraphalyticsChecksum(archivePath, ds); err != nil {
		return "", err
	}
	root := filepath.Join(cacheDir, ds.Name)
	if err := ensureGraphalyticsExtracted(archivePath, root); err != nil {
		return "", err
	}
	return root, nil
}

// ReadGraphalyticsProperties parses dir/{name}.properties and returns its
// "graph.{name}." keys with that prefix removed (for example "directed",
// "bfs.source-vertex", "pr.num-iterations"). Comment and blank lines are
// skipped; other keys are ignored.
func ReadGraphalyticsProperties(dir, name string) (map[string]string, error) {
	path := filepath.Join(dir, name+".properties")
	f, err := os.Open(path) // #nosec G304 -- dir is the caller-owned extracted dataset.
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	prefix := "graph." + name + "."
	out := make(map[string]string)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("shapegen: %s: malformed line %q", path, line)
		}
		if key, ok := strings.CutPrefix(strings.TrimSpace(k), prefix); ok {
			out[key] = strings.TrimSpace(v)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("shapegen: scan %s: %w", path, err)
	}
	return out, nil
}

// ReadGraphalyticsVertices returns the vertex ids of dir/{name}.v in
// ascending order. A repeated id is an error.
func ReadGraphalyticsVertices(dir, name string) ([]int64, error) {
	path := filepath.Join(dir, name+".v")
	var ids []int64
	err := scanGraphalyticsLines(path, func(fields []string) error {
		id, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			return fmt.Errorf("vertex %q: %w", fields[0], err)
		}
		ids = append(ids, id)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(ids)
	for i := 1; i < len(ids); i++ {
		if ids[i] == ids[i-1] {
			return nil, fmt.Errorf("shapegen: %s: vertex %d listed twice", path, ids[i])
		}
	}
	return ids, nil
}

// ReadGraphalyticsEdges calls fn for every line of dir/{name}.e, in file
// order, with the edge's endpoints and its weight: the third column when the
// line has one, else 1 with weighted false. It stops at the first error fn
// returns.
func ReadGraphalyticsEdges(dir, name string, fn func(src, dst int64, w float64, weighted bool) error) error {
	path := filepath.Join(dir, name+".e")
	return scanGraphalyticsLines(path, func(fields []string) error {
		if len(fields) < 2 {
			return fmt.Errorf("edge %q: want at least two fields", strings.Join(fields, " "))
		}
		src, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			return fmt.Errorf("edge source %q: %w", fields[0], err)
		}
		dst, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return fmt.Errorf("edge target %q: %w", fields[1], err)
		}
		if len(fields) < 3 {
			return fn(src, dst, 1, false)
		}
		w, err := strconv.ParseFloat(fields[2], 64)
		if err != nil {
			return fmt.Errorf("edge weight %q: %w", fields[2], err)
		}
		return fn(src, dst, w, true)
	})
}

// scanGraphalyticsLines calls fn with the whitespace-separated fields of
// every non-blank line of path, prefixing any error with the path and line.
func scanGraphalyticsLines(path string, fn func(fields []string) error) error {
	f, err := os.Open(path) // #nosec G304 -- path is under the caller-owned extracted dataset.
	if err != nil {
		return fmt.Errorf("shapegen: open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	line := 0
	for sc.Scan() {
		line++
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 {
			continue
		}
		if err := fn(fields); err != nil {
			return fmt.Errorf("shapegen: %s:%d: %w", path, line, err)
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("shapegen: scan %s: %w", path, err)
	}
	return nil
}
