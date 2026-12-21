package paged

import "github.com/FlavioCFOliveira/GoGraph/store/pagefile"

// NoSyncWALFSForTest returns the in-memory mode's WAL filesystem, for the
// seam conformance suite (internal/testfw/conform/fsconf).
func NoSyncWALFSForTest() WALFS { return noSyncWALFS{} }

// NoSyncDataFSForTest returns the in-memory mode's data-file filesystem, for
// the seam conformance suite.
func NoSyncDataFSForTest() pagefile.FS { return noSyncDataFS{inner: pagefile.NewOSFS(nil)} }
