package portalbase

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
)

// Fetch errors.
var (
	// ErrChecksum is wrapped by a ChecksumError.
	ErrChecksum = errors.New("portalbase: checksum mismatch")
	// ErrDownload is wrapped by every failed download: a transport error, a
	// non-200 status, or a body whose length differs from the manifest.
	ErrDownload = errors.New("portalbase: download failed")
)

// ChecksumError reports a file whose sha256 differs from the manifest after a
// download. It wraps ErrChecksum. It is a plain value, safe for concurrent
// reads.
type ChecksumError struct {
	File string
	Want string
	Got  string
}

func (e *ChecksumError) Error() string {
	return fmt.Sprintf("portalbase: %s: sha256 %s, manifest %s", e.File, e.Got, e.Want)
}

// Unwrap returns ErrChecksum.
func (e *ChecksumError) Unwrap() error { return ErrChecksum }

// FetchStats reports what Fetch did.
//
// A FetchStats is a plain value, safe to copy.
type FetchStats struct {
	// Files is the number of manifest entries handled.
	Files int
	// Cached is the number of files already present with the manifest sha256.
	Cached int
	// Downloaded is the number of files downloaded.
	Downloaded int
	// Bytes is the number of bytes hashed: every cached file and every
	// downloaded file, once each.
	Bytes int64
}

// Fetch makes dir hold every file of files with its manifest sha256: a file
// that is missing, or present with another size or checksum, is downloaded
// from its URL into a temporary file of dir, verified (exact length, then
// sha256), synced and renamed into place, so a reader never sees a partial
// or unverified file. Files are handled one at a time in order; the first
// failure stops the fetch and is returned. A body longer than the manifest
// size is refused without reading more than one byte past it. No download is
// retried. ctx bounds the whole fetch.
//
// Fetch is safe for concurrent use on distinct directories; two concurrent
// fetches into one directory each write their own temporary files, and the
// last rename wins with identical, verified content.
func Fetch(ctx context.Context, client *http.Client, dir string, files []FileEntry) (FetchStats, error) {
	if client == nil {
		client = http.DefaultClient
	}
	var st FetchStats
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return st, fmt.Errorf("portalbase: fetch: %w", err)
	}
	for i := range files {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		e := &files[i]
		st.Files++
		ok, err := verifyFile(filepath.Join(dir, e.Name), e)
		if err != nil {
			return st, err
		}
		st.Bytes += e.Bytes
		if ok {
			st.Cached++
			continue
		}
		if err := download(ctx, client, dir, e); err != nil {
			return st, err
		}
		st.Downloaded++
	}
	return st, nil
}

// verifyFile reports whether path holds exactly e's bytes. A missing file is
// not an error. A file of the right size is hashed; any other size is not.
func verifyFile(path string, e *FileEntry) (bool, error) {
	f, err := os.Open(path) //nolint:gosec // G304: a manifest file name under the configured cache directory
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("portalbase: verify %s: %w", e.Name, err)
	}
	defer func() { _ = f.Close() }() // read-only: a close error loses nothing
	fi, err := f.Stat()
	if err != nil {
		return false, fmt.Errorf("portalbase: verify %s: %w", e.Name, err)
	}
	if !fi.Mode().IsRegular() || fi.Size() != e.Bytes {
		return false, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, fmt.Errorf("portalbase: verify %s: %w", e.Name, err)
	}
	return hex.EncodeToString(h.Sum(nil)) == e.SHA256, nil
}

// download fetches e into dir through a temporary file and an atomic rename.
func download(ctx context.Context, client *http.Client, dir string, e *FileEntry) (err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.URL, http.NoBody)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrDownload, e.Name, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrDownload, e.Name, err)
	}
	defer func() { _ = resp.Body.Close() }() // the body is fully consumed or abandoned on error
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: %s: HTTP status %d", ErrDownload, e.Name, resp.StatusCode)
	}
	tmp, err := os.CreateTemp(dir, "."+e.Name+".part-*")
	if err != nil {
		return fmt.Errorf("portalbase: download %s: %w", e.Name, err)
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()        // already failing: the temporary file is discarded
			_ = os.Remove(tmpName) // best effort: a leftover .part file is never read
		}
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, e.Bytes+1))
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrDownload, e.Name, err)
	}
	if n != e.Bytes {
		return fmt.Errorf("%w: %s: %d bytes, manifest %d", ErrDownload, e.Name, n, e.Bytes)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != e.SHA256 {
		return &ChecksumError{File: e.Name, Want: e.SHA256, Got: got}
	}
	if err = tmp.Sync(); err != nil {
		return fmt.Errorf("portalbase: download %s: %w", e.Name, err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("portalbase: download %s: %w", e.Name, err)
	}
	if err = os.Rename(tmpName, filepath.Join(dir, e.Name)); err != nil {
		return fmt.Errorf("portalbase: download %s: %w", e.Name, err)
	}
	return syncDir(dir)
}

// syncDir fsyncs a directory so a rename into it is durable.
func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // G304: the configured cache directory
	if err != nil {
		return fmt.Errorf("portalbase: sync %s: %w", dir, err)
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("portalbase: sync %s: %w", dir, err)
	}
	return nil
}
