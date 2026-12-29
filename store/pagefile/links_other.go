//go:build !unix

package pagefile

import "io/fs"

// linksOf is not known on this platform.
func linksOf(fs.FileInfo) uint64 { return 1 }
