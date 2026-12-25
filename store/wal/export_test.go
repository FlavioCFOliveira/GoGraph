package wal

// OSWALFSForTest returns the production WAL filesystem backend over the os
// package, for the filesystem conformance suite (internal/testfw/conform/fsconf)
// run from the external test package. Test-only; no production API.
func OSWALFSForTest() osWALFS { return osWALFS{} }

// NoFollowForTest reports that the backend's OpenFile refuses a symlinked
// final path component, which it does on every platform (internal/storefile).
const NoFollowForTest = true
