//go:build windows

package config

import (
	"fmt"
	"net"
)

func defaultIsPortBound(port int) bool {
	if port < 1024 {
		return false
	}
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return true
	}
	_ = ln.Close()
	return false
}
