package testfw

import (
	"fmt"
	"os"
)

// tempPrefix starts every directory [Env.TempDir] creates. It is listed in
// internal/tmphygiene's ownedTempPrefixes.
const tempPrefix = "gograph-testfw-"

// maxSanitized bounds the test-name part of a temporary directory name.
const maxSanitized = 64

// TempDir creates a new directory under os.TempDir() named
// gograph-testfw-<test name>-<seed hex>-<random>, with permissions 0700. At
// test end the directory is removed when the test passed and
// GOGRAPH_TEST_LEAVE_TEMP is not 1; otherwise it is kept and its path logged
// as "KEPT: <path>", so a failing test's files remain for inspection.
func (e *Env) TempDir() string {
	e.t.Helper()
	dir, err := os.MkdirTemp(os.TempDir(), fmt.Sprintf("%s%s-%016X-*", tempPrefix, sanitize(e.t.Name()), e.seed))
	if err != nil {
		e.t.Fatalf("testfw: TempDir: %v", err)
	}
	e.temps = append(e.temps, dir)
	return dir
}

// cleanTemps removes or keeps the temporary directories.
func (e *Env) cleanTemps() {
	keep := e.t.Failed() || e.cfg.LeaveTemp
	for _, dir := range e.temps {
		if keep {
			e.t.Logf("KEPT: %s", dir)
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			e.t.Errorf("testfw: removing temporary directory: %v", err)
		}
	}
}

// sanitize maps a test name to a file-name fragment: [A-Za-z0-9._-] are kept,
// every other byte becomes '_', and the result is truncated to 64 bytes.
func sanitize(name string) string {
	b := []byte(name[:min(len(name), maxSanitized)])
	for i, c := range b {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '.', c == '_', c == '-':
		default:
			b[i] = '_'
		}
	}
	return string(b)
}
