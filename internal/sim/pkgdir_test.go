package sim

import (
	"path/filepath"
	"runtime"
)

// simPackageDir returns the absolute directory of this package's source,
// resolved from this file's own location rather than from the working
// directory. Tests that read a source file or a testdata fixture join their
// path onto it, so the compiled test binary measures its subject from any
// launch directory instead of failing for an unrelated reason when it is not
// run from the package directory (rmp #2578).
func simPackageDir() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		panic("sim: runtime.Caller could not locate pkgdir_test.go")
	}
	return filepath.Dir(file)
}
