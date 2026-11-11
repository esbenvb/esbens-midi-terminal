//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package mdns

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

var errNotUDP = errors.New("mdns: the shared socket is not a UDP socket")

// noBuffersErr is what a join beyond a socket's limit of group memberships
// fails with on Linux (net.ipv4.igmp_max_memberships, default 20).
var noBuffersErr error = unix.ENOBUFS

// listenGroup opens the lane-B socket: UDP, bound to the multicast group address
// itself and the mDNS port, sharing that port with every other mDNS stack.
//
// Binding to the group address, not the wildcard, is the point of this function.
// A wildcard socket also receives the unicast datagrams other stacks' replies
// are addressed to, and when it was bound last (the OS then prefers it) it takes
// them from the system responder. A socket bound to 224.0.0.251:5353 receives
// only datagrams addressed to the group.
//
// The standard library cannot do this: net.ListenPacket silently rewrites a
// multicast bind address to the wildcard, so the socket is made with x/sys and
// handed to net.FilePacketConn.
func listenGroup(group netip.AddrPort) (net.PacketConn, error) {
	if !group.Addr().Is4() {
		return nil, fmt.Errorf("mdns: group %v is not an IPv4 address", group.Addr())
	}
	syscall.ForkLock.RLock()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	if err == nil {
		unix.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, err
	}
	fail := func(what string, err error) (net.PacketConn, error) {
		unix.Close(fd)
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	// SO_REUSEADDR and SO_REUSEPORT together are what let mDNSResponder, Avahi,
	// systemd-resolved and a browser all hold port 5353 at once.
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err != nil {
		return fail("SO_REUSEADDR", err)
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT, 1); err != nil {
		return fail("SO_REUSEPORT", err)
	}
	if err := multicastAllOff(fd); err != nil {
		return fail("IP_MULTICAST_ALL", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrInet4{Port: int(group.Port()), Addr: group.Addr().As4()}); err != nil {
		return fail("bind "+group.String(), err)
	}
	f := os.NewFile(uintptr(fd), "mdns-group")
	defer f.Close() // FilePacketConn duplicates the descriptor
	return net.FilePacketConn(f)
}
