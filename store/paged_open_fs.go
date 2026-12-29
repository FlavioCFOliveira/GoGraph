package store

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/claimdir"
	"github.com/FlavioCFOliveira/GoGraph/internal/storefile"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// paged_open_fs.go — the filesystem seams of the paged open's format gate,
// store-size probe and creation (sprint 384 task 3640).
//
// When paged.Options.FS implements pagefile.DirFS, the gate's probes of
// pages/, pages.tmp/ and the bulk staging directory list the store
// directory through it, the default page-cache sizing reads the data files'
// sizes through it, and the creation of an empty store builds through it
// (bulk.BuildOptions.FS). When paged.Options.WALFS is set, the WAL control
// file and the legacy WAL names are probed through it and the creation's WAL
// is written through it. With neither, every probe reads the operating
// system exactly as before. A data FS without pagefile.DirFS keeps the
// operating-system probes and creation: it predates the directory surface.

// formatProbe reads the names and the WAL control file the format gate
// inspects. A nil field reads the operating system.
type formatProbe struct {
	data pagefile.DirFS
	wal  paged.WALFS
}

// probeOf returns the format probe of po (nil: the operating system).
func probeOf(po *paged.Options) formatProbe {
	var p formatProbe
	if po == nil {
		return p
	}
	if d, ok := po.FS.(pagefile.DirFS); ok {
		if _, osfs := po.FS.(*pagefile.OSFS); !osfs { // that one is the operating system
			p.data = d
		}
	}
	p.wal = po.WALFS
	return p
}

// readControl reads the WAL control file of walPath.
func (p formatProbe) readControl(walPath string) (wal.Control, bool, error) {
	if p.wal != nil {
		return wal.ReadControlFS(walLogView{fsys: p.wal}, walPath)
	}
	return wal.ReadControl(walPath)
}

// dataExists reports whether the data-side entry path exists.
func (p formatProbe) dataExists(path string) (bool, error) {
	if p.data == nil {
		return pathExists(path)
	}
	return listed(p.data.ReadDir, path)
}

// walExists reports whether the WAL-side entry path exists.
func (p formatProbe) walExists(path string) (bool, error) {
	if p.wal == nil {
		return pathExists(path)
	}
	return listed(p.wal.ReadDir, path)
}

// migrating reports whether dir holds the mark of a migration (pagefile.MigrationMark). On the
// operating system it also refuses, with an [*UnsafeFileError], a directory in which a name of the
// store stands for something of another kind: nothing has been opened there yet.
func (p formatProbe) migrating(dir string) (bool, error) {
	var names []string
	var err error
	if p.data != nil {
		names, err = p.data.ReadDir(dir)
	} else {
		names, err = claimdir.CheckKinds(dir)
		if errors.Is(err, ErrUnsafeFile) {
			return false, fmt.Errorf("store: open %q: %w", dir, err)
		}
	}
	if err != nil { // no directory, or one that the probes of the gate judge
		return false, nil //nolint:nilerr // as said above
	}
	return slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(n, pagefile.MigrationMark) }), nil
}

// logWithoutRecords reports whether the file at walPath holds no record that can be read.
func (p formatProbe) logWithoutRecords(walPath string) (bool, error) {
	var r io.ReadCloser
	var err error
	if p.wal != nil {
		r, err = walLogView{fsys: p.wal}.Open(walPath)
	} else {
		r, err = storefile.OpenFile(walPath, os.O_RDONLY)
	}
	if err != nil {
		return false, fmt.Errorf("store: probe %q: %w", walPath, err)
	}
	defer func() { _ = r.Close() }() // read only
	none, _ := claimdir.LogWithoutRecords(r)
	return none, nil
}

// listed reports whether the parent listing readDir returns holds path's
// final component; an absent parent holds nothing.
func listed(readDir func(string) ([]string, error), path string) (bool, error) {
	names, err := readDir(filepath.Dir(path))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("store: probe %q: %w", path, err)
	}
	return slices.Contains(names, filepath.Base(path)), nil
}

// walLogView is the read-only log view (wal.LogFS) of a paged.WALFS.
type walLogView struct{ fsys paged.WALFS }

// Open opens path read-only.
func (v walLogView) Open(path string) (io.ReadCloser, error) {
	return v.fsys.OpenFile(path, os.O_RDONLY)
}

// ReadDir lists the entry names of dir.
func (v walLogView) ReadDir(dir string) ([]string, error) { return v.fsys.ReadDir(dir) }

// creationFS returns the filesystems the creation of an empty store builds
// through: po.FS when it implements pagefile.DirFS (else the operating
// system), and po.WALFS.
func creationFS(po *paged.Options) (pagefile.FS, paged.WALFS) {
	if po == nil {
		return nil, nil
	}
	var data pagefile.FS
	if _, ok := po.FS.(pagefile.DirFS); ok {
		data = po.FS
	}
	return data, po.WALFS
}

// dataPageBytesFS is [dataPageBytes] read through fsys.
func dataPageBytesFS(dir string, fsys pagefile.FS) (int64, error) {
	var total int64
	for _, k := range pagefile.FileKinds() {
		path := filepath.Join(dir, pagefile.PagesDir, k.String())
		n, err := fileSize(fsys, path)
		if err != nil {
			return 0, fmt.Errorf("store: open %q: size data file: %w", dir, err)
		}
		if n > 0 {
			if total > math.MaxInt64-n {
				return math.MaxInt64, nil
			}
			total += n
		}
	}
	return total, nil
}

// fileSize returns the size of the file at path on fsys.
func fileSize(fsys pagefile.FS, path string) (int64, error) {
	f, err := fsys.OpenFile(path, os.O_RDONLY, pagefile.Buffered)
	if err != nil {
		return 0, err
	}
	fi, err := f.Stat()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}
