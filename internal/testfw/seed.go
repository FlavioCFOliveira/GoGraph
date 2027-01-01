package testfw

import (
	"runtime"
	"strings"
)

// fmix64 is the 64-bit finaliser of MurmurHash3 (Austin Appleby, public
// domain): a bijective avalanche mix, so distinct inputs stay distinct.
func fmix64(k uint64) uint64 {
	k ^= k >> 33
	k *= 0xff51afd7ed558ccd
	k ^= k >> 33
	k *= 0xc4ceb93fe53b80cd
	k ^= k >> 33
	return k
}

// fnv64a is the 64-bit FNV-1a hash of s, identical to hash/fnv.New64a,
// computed without allocating.
func fnv64a(s string) uint64 {
	const (
		offset = 14695981039346656037
		prime  = 1099511628211
	)
	h := uint64(offset)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime
	}
	return h
}

// testSeed derives the seed of the test named name in package importPath from
// the master seed. It depends only on those three values, never on test order.
func testSeed(master uint64, importPath, name string) uint64 {
	return fmix64(master ^ fnv64a(importPath+"/"+name))
}

// iterSeed is the seed of iteration i of a test whose seed is seed.
func iterSeed(seed uint64, i int) uint64 {
	return seed ^ fmix64(uint64(i)) //nolint:gosec // G115: i is a non-negative iteration index
}

// seedFor returns the seed of test name in importPath under c: the pinned SUB
// when GOGRAPH_TEST_SEED carries one, else the derived seed.
func seedFor(c *Config, importPath, name string) uint64 {
	if c.SubPinned {
		return c.Sub
	}
	return testSeed(c.Master, importPath, name)
}

// callerImportPath returns the import path of the function skip frames above
// its caller (skip=1 is the caller's caller), "" when it cannot be resolved.
func callerImportPath(skip int) string {
	pc, _, _, ok := runtime.Caller(skip + 1)
	if !ok {
		return ""
	}
	fn := runtime.FuncForPC(pc)
	if fn == nil {
		return ""
	}
	return importPathFromFunc(fn.Name())
}

// importPathFromFunc strips the function part of a runtime function name:
// "example.com/a/pkg_test.TestX.func1" -> "example.com/a/pkg_test". The
// _test suffix of an external test package is kept, so two packages with a
// same-named test derive different seeds.
func importPathFromFunc(name string) string {
	if i := strings.IndexByte(name, '['); i >= 0 { // generic instantiation
		name = name[:i]
	}
	slash := strings.LastIndexByte(name, '/')
	if dot := strings.IndexByte(name[slash+1:], '.'); dot >= 0 {
		return name[:slash+1+dot]
	}
	return name
}

// goTestTarget turns a seed import path into the argument of go test: the
// external test package suffix is dropped and the dot escaping of the runtime
// function name ("%2e") undone.
func goTestTarget(importPath string) string {
	return strings.ReplaceAll(strings.TrimSuffix(importPath, "_test"), "%2e", ".")
}
