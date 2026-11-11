//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package mdns

import (
	"fmt"
	"net/netip"

	"golang.org/x/sys/unix"
)

// multicastAllOff does nothing: the BSDs only deliver the groups a socket joined
// itself, and have no option to change that.
func multicastAllOff(int) error { return nil }

// sendVia on the BSDs and macOS cannot send from the shared socket: a socket
// bound to a multicast address has no source address to send from, and every
// send fails with EADDRNOTAVAIL (observed on macOS, also with IP_PKTINFO). Yet
// the query must leave from the mDNS port.
//
// So each query is sent from a socket made for the occasion: bound to the
// interface's own address on the shared port, sent from, closed. It is not kept
// because BSD prefers the more specific bind: a long-lived socket on
// <address>:5353 would be handed the unicast datagrams aimed there, taking them
// from the system's responder. For the microseconds one exists the exposure is
// one datagram at worst, and it happens at most once a second.
func sendVia(g *groupSock, ifc Iface, b []byte, dst netip.AddrPort) error {
	ip, ok := ifc.bindAddr()
	if !ok {
		return fmt.Errorf("interface %s has no IPv4 address", ifc.Name)
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	for _, opt := range []int{unix.SO_REUSEADDR, unix.SO_REUSEPORT} {
		if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, opt, 1); err != nil {
			return err
		}
	}
	if err := unix.Bind(fd, &unix.SockaddrInet4{Port: int(g.port), Addr: ip.As4()}); err != nil {
		return fmt.Errorf("bind %v:%d: %w", ip, g.port, err)
	}
	if err := unix.SetsockoptInet4Addr(fd, unix.IPPROTO_IP, unix.IP_MULTICAST_IF, ip.As4()); err != nil {
		return err
	}
	// TTL 255 as RFC 6762 asks; loopback so that our own listener (the health
	// check) and local responders hear the query. Neither matters enough to fail.
	_ = unix.SetsockoptByte(fd, unix.IPPROTO_IP, unix.IP_MULTICAST_TTL, 255)
	_ = unix.SetsockoptByte(fd, unix.IPPROTO_IP, unix.IP_MULTICAST_LOOP, 1)
	return unix.Sendto(fd, b, 0, &unix.SockaddrInet4{Port: int(dst.Port()), Addr: dst.Addr().As4()})
}
