package testfw

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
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
//
// The first directory of a test has that name. All others are in a second one of the kind, so a test
// that takes one in each of a thousand rounds holds two of them in os.TempDir(), whose number
// internal/tmphygiene bounds.
func (e *Env) TempDir() string {
	e.t.Helper()
	if len(e.temps) < 2 {
		e.temps = append(e.temps, e.newTemp())
	}
	e.tempCalls++
	if e.tempCalls == 1 {
		return e.temps[0]
	}
	dir := filepath.Join(e.temps[1], strconv.Itoa(e.tempCalls))
	if err := os.Mkdir(dir, 0o700); err != nil {
		e.t.Fatalf("testfw: TempDir: %v", err)
	}
	return dir
}

// newTemp creates a directory in os.TempDir().
func (e *Env) newTemp() string {
	e.t.Helper()
	dir, err := os.MkdirTemp(os.TempDir(), fmt.Sprintf("%s%s-%016X-*", tempPrefix, sanitize(e.t.Name()), e.seed))
	if err != nil {
		e.t.Fatalf("testfw: TempDir: %v", err)
	}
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
