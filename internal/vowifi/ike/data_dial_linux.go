//go:build linux

package ike

import "syscall"

// bindToTunnel pins a socket to the tunnel interface, so a destination that is
// one of the host's own addresses cannot be delivered locally.
func bindToTunnel(name string) func(string, string, syscall.RawConn) error {
	return func(_, _ string, raw syscall.RawConn) error {
		var bindErr error
		if err := raw.Control(func(fd uintptr) {
			bindErr = syscall.SetsockoptString(int(fd), syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE, name)
		}); err != nil {
			return err
		}
		return bindErr
	}
}
