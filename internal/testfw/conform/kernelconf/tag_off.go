//go:build !gograph_invariants

package kernelconf

// invariants reports whether store/kernel was built with its cursor state
// machine (the gograph_invariants build tag).
const invariants = false
