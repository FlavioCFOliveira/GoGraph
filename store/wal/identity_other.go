//go:build !darwin && !linux

package wal

import "os"

// osIdentity gives no identity on this platform: the birth time is not read here.
func osIdentity(path string) (FileIdentity, uint64, error) {
	_, err := os.Lstat(path)
	return FileIdentity{}, 1, err
}
