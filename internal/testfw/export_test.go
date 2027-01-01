package testfw

// Test-only access to internals for the external test package.

// ImportPathOf returns the import path Begin derived for e.
func ImportPathOf(e *Env) string { return e.importPath }

// SeedForPath returns the seed e's test would get in package path.
func SeedForPath(e *Env, path string) uint64 { return testSeed(e.cfg.Master, path, e.t.Name()) }

// IterSeed exposes iterSeed.
var IterSeed = iterSeed
