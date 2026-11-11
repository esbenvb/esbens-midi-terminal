//go:build windows

package mdns

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"syscall"

	"golang.org/x/sys/windows"
)

var errNotUDP = errors.New("mdns: the shared socket is not a UDP socket")

// joinsByAddr is true: Windows (like NetBSD, OpenBSD and DragonFly BSD) joins the
// group by the interface's first IPv4 address, link-local ones included (x/net's
// ipv4/sys_windows.go: IP_ADD_MEMBERSHIP; see sameBinding).
const joinsByAddr = true

// noBuffersErr is WSAENOBUFS: the stack has no room for another membership.
var noBuffersErr error = windows.WSAENOBUFS

// listenGroup opens the lane-B socket on Windows. Windows cannot bind a socket
// to a multicast group address, so it binds the wildcard on the mDNS port and
// the group is joined per interface afterwards (Microsoft's documented way).
// SO_REUSEADDR lets it share the port with the DNS Client service, Bonjour and
// browsers.
//
// Unlike on Unix, nothing keeps unicast datagrams for other stacks off this
// socket, and Microsoft documents which of several sockets sharing a port gets
// them as indeterminate. The Browser therefore never sends the QU bit and never
// replies to anything, and ignores whatever is not an on-link mDNS response.
func listenGroup(group netip.AddrPort) (net.PacketConn, error) {
	lc := net.ListenConfig{Control: func(network, address string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = windows.SetsockoptInt(windows.Handle(fd), windows.SOL_SOCKET, windows.SO_REUSEADDR, 1)
		}); err != nil {
			return err
		}
		return serr
	}}
	return lc.ListenPacket(context.Background(), "udp4", netip.AddrPortFrom(netip.IPv4Unspecified(), group.Port()).String())
}

// sendVia on Windows sends from the shared socket, which is bound to the
// wildcard and so has a source address.
func sendVia(g *groupSock, ifc Iface, b []byte, dst netip.AddrPort) error {
	return sendOnListener(g, ifc, b, dst)
}
