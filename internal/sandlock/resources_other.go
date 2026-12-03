//go:build !linux

// This file stands in for the CPU affinity on systems without it.

package sandlock

// allowedCPUs returns nil: only Linux has affinity masks.
func allowedCPUs() []int { return nil }
