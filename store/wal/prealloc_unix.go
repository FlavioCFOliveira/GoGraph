//go:build linux || darwin

package wal

import "os"

// control runs fn on the descriptor of f, which stays open meanwhile.
func control(f *os.File, fn func(fd int)) error {
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	return c.Control(func(fd uintptr) { fn(int(fd)) })
}
