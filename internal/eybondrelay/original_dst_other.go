//go:build !linux

package eybondrelay

import (
	"fmt"
	"net"
)

// OriginalDst is only supported on Linux (netfilter SO_ORIGINAL_DST).
// Callers fall back to Config.CloudFallback when it returns an error.
func OriginalDst(conn net.Conn) (string, int, error) {
	return "", 0, fmt.Errorf("SO_ORIGINAL_DST not supported on this OS")
}
