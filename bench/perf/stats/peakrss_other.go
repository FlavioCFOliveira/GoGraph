//go:build !unix

package stats

import "os"

// PeakRSS returns 0 and false: this platform exposes no ru_maxrss through
// os.ProcessState.
//
// PeakRSS is safe for concurrent use.
func PeakRSS(_ *os.ProcessState) (int64, bool) { return 0, false }
