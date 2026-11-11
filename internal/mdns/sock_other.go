//go:build !windows && !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package mdns

import (
	"errors"
	"net"
	"net/netip"
)

var errNotUDP = errors.New("mdns: the shared socket is not a UDP socket")

// joinsByAddr is false: there is no shared socket here, so no group is joined.
const joinsByAddr = false

// noBuffersErr has no counterpart here (there is no shared socket to join with).
var noBuffersErr = errors.New("mdns: no buffer space available")

// listenGroup is not implemented for this platform: the Browser then runs on
// lane A alone, which needs nothing platform-specific.
func listenGroup(netip.AddrPort) (net.PacketConn, error) {
	return nil, errors.New("mdns: a shared mDNS socket is not supported on this platform")
}

// sendVia is never reached: without a shared socket there is no lane B.
func sendVia(g *groupSock, ifc Iface, b []byte, dst netip.AddrPort) error {
	return sendOnListener(g, ifc, b, dst)
}
