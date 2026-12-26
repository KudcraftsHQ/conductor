//go:build !windows

package config

import (
	"errors"
	"fmt"
	"net"
	"syscall"
)

func defaultIsPortBound(port int) bool {
	if port < 1024 {
		return false
	}
	for _, probe := range []struct {
		network string
		addr    string
	}{
		{"tcp", fmt.Sprintf(":%d", port)},
		{"tcp4", fmt.Sprintf("127.0.0.1:%d", port)},
	} {
		ln, err := net.Listen(probe.network, probe.addr)
		if err != nil {
			if errors.Is(err, syscall.EADDRINUSE) {
				return true
			}
			continue
		}
		_ = ln.Close()
	}
	return false
}
