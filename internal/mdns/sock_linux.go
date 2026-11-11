//go:build linux

package mdns

import (
	"net/netip"

	"golang.org/x/sys/unix"
)

// joinsByAddr is false: Linux joins the group by interface index (x/net puts it
// into an ip_mreqn), so which address an interface lists first matters to nobody.
const joinsByAddr = false

// multicastAllOff makes the kernel deliver only the groups this socket joined
// itself. Linux's default is every group any socket on the host joined, which
// would feed this socket other applications' multicast traffic.
func multicastAllOff(fd int) error {
	return unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_MULTICAST_ALL, 0)
}

// sendVia on Linux sends from the shared socket: a socket bound to a multicast
// address can send there, because the kernel leaves its source address unset
// (inet_bind) and picks the interface's address from IP_MULTICAST_IF.
func sendVia(g *groupSock, ifc Iface, b []byte, dst netip.AddrPort) error {
	return sendOnListener(g, ifc, b, dst)
}
