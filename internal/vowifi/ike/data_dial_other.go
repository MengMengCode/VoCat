//go:build !linux

package ike

import (
	"errors"
	"syscall"
)

func bindToTunnel(string) func(string, string, syscall.RawConn) error {
	return func(string, string, syscall.RawConn) error {
		return errors.New("ike: data APN tunnels require Linux")
	}
}
