//go:build !linux && !darwin

package memlimit

// physicalMemory reports no reading: the installed RAM is read only on
// linux and darwin.
func physicalMemory() (int64, bool) { return 0, false }
