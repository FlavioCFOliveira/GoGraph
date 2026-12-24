package datasets

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/portalbase"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
)

// portalBaseFetchTimeout bounds one Portal BASE fetch (92 files, ~1.6 GB).
const portalBaseFetchTimeout = 2 * time.Hour

// sourcePath returns the on-disk artefact whose presence makes d available
// without a download, and whether d needs one at all (synthetic rows do not).
func sourcePath(d *Dataset) (string, bool) {
	switch d.Source {
	case SourceGraphalytics:
		return filepath.Join(shapegen.GraphalyticsDefaultCacheDir(), d.Name+".tar.zst"), true
	case SourceSNAP:
		return filepath.Join(shapegen.SNAPDefaultCacheDir(), d.Name+".txt.gz"), true
	case SourcePortalBase:
		if d.gen == "large" {
			return portalbase.DefaultCache, true
		}
	}
	return "", false
}

// available reports whether d can be loaded without a download.
func available(d *Dataset) (bool, error) {
	path, downloadable := sourcePath(d)
	if !downloadable {
		return true, nil
	}
	if d.Source == SourcePortalBase {
		m, err := portalbase.PinnedManifest()
		if err != nil {
			return false, err
		}
		for _, f := range m.Files {
			if ok, err := regularFile(filepath.Join(path, f.Name), f.Bytes); !ok || err != nil {
				return false, err
			}
		}
		return true, nil
	}
	return regularFile(path, -1)
}

// regularFile reports whether path is a regular file of size bytes (any size
// when size < 0); a missing path is (false, nil).
func regularFile(path string, size int64) (bool, error) {
	st, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	}
	return st.Mode().IsRegular() && (size < 0 || st.Size() == size), nil
}

// ensure makes d loadable under mode: nil when it is on disk (or synthetic),
// a download in ModeFetch, else an error wrapping ErrNotCached that names
// the missing path and the variable to set.
func ensure(ctx context.Context, d *Dataset, mode Mode) error {
	ok, err := available(d)
	if err != nil || ok {
		return err
	}
	path, _ := sourcePath(d)
	if mode != ModeFetch {
		return fmt.Errorf("%w: dataset %s not cached at %s; set %s=%s", ErrNotCached, d.Name, path, EnvMode, ModeFetch)
	}
	switch d.Source {
	case SourceGraphalytics:
		_, err = shapegen.GraphalyticsDir(d.Name, "")
	case SourceSNAP:
		// shapegen exports no download-only entry point: LoadSNAP downloads,
		// verifies and parses; the parsed graph is discarded.
		_, err = shapegen.LoadSNAP(d.Name, "")
	case SourcePortalBase:
		var m portalbase.Manifest
		if m, err = portalbase.PinnedManifest(); err == nil {
			fctx, cancel := context.WithTimeout(ctx, portalBaseFetchTimeout)
			defer cancel()
			_, err = portalbase.Fetch(fctx, &http.Client{Timeout: portalBaseFetchTimeout}, path, m.Files)
		}
	}
	if err != nil {
		return fmt.Errorf("datasets: fetch %s: %w", d.Name, err)
	}
	return nil
}
