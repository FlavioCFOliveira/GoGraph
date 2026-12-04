// Package modtree states which directories of the repository belong to this
// module's package universe, for the source scanners that walk the tree
// directly instead of asking `go list`.
//
// It owns one rule: a directory below the module root that holds its own go.mod
// is the root of a nested module, so neither it nor anything beneath it is part
// of this module. `go list ./...` already stops at such a directory; a scanner
// that walks the file system must stop there too, or it reports packages,
// types and call sites that belong to another module.
//
// It does not decide any scanner's other exclusions (testdata, generated code,
// non-public top-level trees); each scanner keeps those.
//
// # Concurrency
//
// The package holds no state, so its functions are safe for concurrent use.
package modtree

import (
	"os"
	"path/filepath"
)

// IsNestedModule reports whether dir is the root of a module nested inside the
// module rooted at root: dir is not root itself, and it holds a go.mod file. A
// scanner walking root returns [filepath.SkipDir] for such a directory.
//
// Only a go.mod that exists counts: a directory whose go.mod cannot be
// stat'ed for any other reason is left to the scanner, which reports its own
// read error rather than skipping the directory silently.
func IsNestedModule(root, dir string) bool {
	if filepath.Clean(dir) == filepath.Clean(root) {
		return false
	}
	_, err := os.Lstat(filepath.Join(dir, "go.mod"))
	return err == nil
}
