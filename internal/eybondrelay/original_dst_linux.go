//go:build linux

package eybondrelay

import (
	"encoding/binary"
	"fmt"
	"net"
	"syscall"
	"unsafe"
)

const soOriginalDst = 80 // Linux <linux/netfilter_ipv4.h> SO_ORIGINAL_DST

// OriginalDst queries Linux netfilter conntrack (SO_ORIGINAL_DST) on an
// accepted TCP connection to recover the pre-DNAT IPv4 destination.
// Returns ("", 0, err) if the connection is not DNAT'd or not IPv4.
func OriginalDst(conn net.Conn) (string, int, error) {
	tc, ok := conn.(*net.TCPConn)
	if !ok {
		return "", 0, fmt.Errorf("not a TCPConn")
	}
	rawConn, err := tc.SyscallConn()
	if err != nil {
		return "", 0, err
	}
	var (
		sa      syscall.RawSockaddrInet4
		saLen   = uint32(unsafe.Sizeof(sa))
		sockErr error
	)
	ctrlErr := rawConn.Control(func(fd uintptr) {
		_, _, errno := syscall.Syscall6(
			syscall.SYS_GETSOCKOPT,
			fd,
			uintptr(syscall.SOL_IP),
			uintptr(soOriginalDst),
			uintptr(unsafe.Pointer(&sa)),
			uintptr(unsafe.Pointer(&saLen)),
			0,
		)
		if errno != 0 {
			sockErr = errno
		}
	})
	if ctrlErr != nil {
		return "", 0, ctrlErr
	}
	if sockErr != nil {
		return "", 0, sockErr
	}
	if sa.Family != syscall.AF_INET {
		return "", 0, fmt.Errorf("unexpected family %d", sa.Family)
	}
	// sa.Port is stored in network byte order (big-endian) in RawSockaddrInet4.
	var portBytes [2]byte
	rawBytes := (*[16]byte)(unsafe.Pointer(&sa))
	portBytes[0] = rawBytes[2]
	portBytes[1] = rawBytes[3]
	port := int(binary.BigEndian.Uint16(portBytes[:]))
	ip := net.IPv4(sa.Addr[0], sa.Addr[1], sa.Addr[2], sa.Addr[3]).String()
	return ip, port, nil
}
