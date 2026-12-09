//go:build !sandlock

// This file stands in for start_enabled.go in a build without the "sandlock"
// tag. Such a build has no cgo dependency, so it compiles and its tests run on
// a machine without libsandlock_ffi.so. It cannot start a sandbox.

package sandlock

import "io"

// Available returns ErrUnavailable: the binary was built without the tag.
func Available() error { return ErrUnavailable }

// LandlockABI returns -1: the binary was built without the tag.
func LandlockABI() int { return -1 }

// Start returns ErrUnavailable: the binary was built without the tag.
func Start(Spec, io.Writer, ...string) (Process, error) { return nil, ErrUnavailable }
