//go:build !linux && !darwin

package wal

import (
	"errors"
	"os"
)

// osPreallocate is not available on this system.
func osPreallocate(*os.File, int64, int64) error { return errors.ErrUnsupported }
