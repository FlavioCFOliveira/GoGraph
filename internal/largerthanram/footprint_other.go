//go:build !darwin && !linux

package largerthanram

func footprint() (Memory, error) { return Memory{}, ErrFootprintUnsupported }
