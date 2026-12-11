//go:build !darwin && !linux

package pagefile

import (
	"log/slog"
	"os"
)

// DefaultIOMode is the platform default for data files: Buffered on platforms
// without a supported cache-bypass primitive.
const DefaultIOMode = Buffered

// applyIOMode treats every mode as Buffered on this platform.
func applyIOMode(_ *os.File, _ IOMode, _ *slog.Logger) error { return nil }
