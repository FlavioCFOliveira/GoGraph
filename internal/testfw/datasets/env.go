package datasets

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Environment variables read by the package, on every call.
const (
	// EnvMode selects the availability mode: offline, fetch or require.
	EnvMode = "GOGRAPH_TEST_DATASETS"
	// EnvCache is the directory of the parsed-CSR cache.
	EnvCache = "GOGRAPH_TEST_DATASET_CACHE"
)

// Sentinel errors.
var (
	// ErrUnknownDataset is returned for a name that is not in the catalogue.
	ErrUnknownDataset = errors.New("datasets: unknown dataset")
	// ErrNotCached is returned when a downloadable dataset is not on disk
	// and the mode does not allow downloading it.
	ErrNotCached = errors.New("datasets: dataset not cached")
	// ErrMode is returned for an unparsable GOGRAPH_TEST_DATASETS value.
	ErrMode = errors.New("datasets: invalid " + EnvMode)
	// ErrMismatch is wrapped by every failed Graphalytics comparison and by
	// every malformed reference output.
	ErrMismatch = errors.New("datasets: result differs from the Graphalytics reference")
	// ErrUnsupported is returned when a Graphalytics algorithm cannot be
	// compared on a dataset because GoGraph's kernel and the specification
	// define it differently there (isolated vertices for PageRank, a
	// self-loop in a directed dataset for CDLP, a directed or non-simple
	// dataset for LCC).
	ErrUnsupported = errors.New("datasets: comparison not defined on this dataset")
)

// Mode is the availability mode of downloadable datasets.
type Mode string

// The availability modes.
const (
	// ModeOffline skips a test whose dataset is not on disk (the default).
	ModeOffline Mode = "offline"
	// ModeFetch downloads a missing dataset.
	ModeFetch Mode = "fetch"
	// ModeRequire fails a test whose dataset is not on disk.
	ModeRequire Mode = "require"
)

// currentMode reads GOGRAPH_TEST_DATASETS; empty selects ModeOffline.
func currentMode() (Mode, error) {
	switch v := os.Getenv(EnvMode); Mode(v) {
	case "", ModeOffline:
		return ModeOffline, nil
	case ModeFetch, ModeRequire:
		return Mode(v), nil
	default:
		return "", fmt.Errorf("%w: %q is not offline, fetch or require", ErrMode, v)
	}
}

// cacheDir returns the parsed-CSR cache directory: GOGRAPH_TEST_DATASET_CACHE,
// else os.UserCacheDir()/gograph-testfw-datasets.
func cacheDir() (string, error) {
	if d := os.Getenv(EnvCache); d != "" {
		return d, nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("datasets: %s is not set and the user cache directory is unknown: %w", EnvCache, err)
	}
	return filepath.Join(base, "gograph-testfw-datasets"), nil
}
