//go:build linux

// Command probe runs in a sandbox of the sandlock tests. It tries one action
// that the policy of the sandbox allows or denies, and reports the result.
//
// It prints "ok" and exits with 0 when the kernel permits the action. It
// prints "denied errno=<number> <text>" and exits with 1 when the action
// fails. It uses system calls directly, so the test controls the address
// family and the call that the sandbox sees.
package main

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"runtime"
	"strconv"

	"golang.org/x/sys/unix"
)

// callTimeoutSeconds limits a call that the policy lets through to a host
// that does not answer.
const callTimeoutSeconds = 3

const megabyte = 1 << 20 // 1 MiB

var errUsage = errors.New("usage: probe tcp|udp|udp-connect <address> <port> | unix <path> | signal <process ID> <number> | allocate <megabytes> | hold <token> [<file to make>]")

func main() {
	err := run(os.Args[1:])
	switch {
	case err == nil:
		fmt.Println("ok")
	case errors.Is(err, errUsage):
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	default:
		var number unix.Errno
		errors.As(err, &number)
		fmt.Printf("denied errno=%d %v\n", int(number), err)
		os.Exit(1)
	}
}

func run(arguments []string) error {
	if len(arguments) < 2 {
		return errUsage
	}
	switch arguments[0] {
	case "tcp", "udp", "udp-connect":
		if len(arguments) != 3 {
			return errUsage
		}
		address, err := netip.ParseAddr(arguments[1])
		if err != nil {
			return fmt.Errorf("%w: %w", errUsage, err)
		}
		port, err := strconv.ParseUint(arguments[2], 10, 16)
		if err != nil {
			return fmt.Errorf("%w: %w", errUsage, err)
		}
		return reach(arguments[0], address, int(port))
	case "unix":
		return connectUnix(arguments[1])
	case "signal":
		if len(arguments) != 3 {
			return errUsage
		}
		processID, errProcess := strconv.Atoi(arguments[1])
		number, errNumber := strconv.Atoi(arguments[2])
		if errProcess != nil || errNumber != nil {
			return errUsage
		}
		return unix.Kill(processID, unix.Signal(number))
	case "allocate":
		megabytes, err := strconv.Atoi(arguments[1])
		if err != nil {
			return fmt.Errorf("%w: %w", errUsage, err)
		}
		return allocate(megabytes)
	case "hold":
		// The token is in the command line, where the test finds the process.
		// The file tells a script that the process runs.
		if len(arguments) == 3 {
			if err := os.WriteFile(arguments[2], nil, 0o600); err != nil { //nolint:gosec // The test that starts the probe names the file.
				return fmt.Errorf("%w: %w", errUsage, err)
			}
		}
		for {
			_ = unix.Pause()
		}
	}
	return errUsage
}

// reach connects or sends to address. An IPv4-mapped address keeps the IPv6
// socket: that is the case the test must see.
func reach(mode string, address netip.Addr, port int) error {
	family, socketAddress := unix.AF_INET6, unix.Sockaddr(&unix.SockaddrInet6{Port: port, Addr: address.As16()})
	if address.Is4() {
		family, socketAddress = unix.AF_INET, &unix.SockaddrInet4{Port: port, Addr: address.As4()}
	}
	kind := unix.SOCK_STREAM
	if mode != "tcp" {
		kind = unix.SOCK_DGRAM
	}
	descriptor, err := unix.Socket(family, kind|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("socket: %w", err)
	}
	defer unix.Close(descriptor)
	timeout := unix.Timeval{Sec: callTimeoutSeconds}
	if err := unix.SetsockoptTimeval(descriptor, unix.SOL_SOCKET, unix.SO_SNDTIMEO, &timeout); err != nil {
		return fmt.Errorf("set timeout: %w", err)
	}
	if mode == "udp" {
		if err := unix.Sendto(descriptor, []byte("probe"), 0, socketAddress); err != nil {
			return fmt.Errorf("sendto: %w", err)
		}
		return nil
	}
	if err := unix.Connect(descriptor, socketAddress); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	if mode == "udp-connect" {
		if _, err := unix.Write(descriptor, []byte("probe")); err != nil {
			return fmt.Errorf("write: %w", err)
		}
	}
	return nil
}

// connectUnix connects to a Unix socket. A path that starts with "@" names
// an abstract socket.
func connectUnix(path string) error {
	descriptor, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("socket: %w", err)
	}
	defer unix.Close(descriptor)
	if err := unix.Connect(descriptor, &unix.SockaddrUnix{Name: path}); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	return nil
}

// allocate takes anonymous memory from the kernel and writes each page, so
// the limit sees the memory whether it counts reserved or used pages.
func allocate(megabytes int) error {
	var blocks [][]byte
	for range megabytes {
		block, err := unix.Mmap(-1, 0, megabyte, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
		if err != nil {
			return fmt.Errorf("mmap after %d MiB: %w", len(blocks), err)
		}
		for offset := 0; offset < len(block); offset += 4096 {
			block[offset] = 1
		}
		blocks = append(blocks, block)
	}
	runtime.KeepAlive(blocks)
	return nil
}
