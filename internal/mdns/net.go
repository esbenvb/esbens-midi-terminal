package mdns

import (
	"net"
	"net/netip"
	"time"

	"golang.org/x/net/ipv4"
)

// Network opens the sockets of the two lanes (see the engine for what they are).
// The real implementation is NewNetwork; tests substitute an in-memory one.
type Network interface {
	// Querier opens a lane-A socket: bound to ip, an address of ifc, on an
	// ephemeral port, sending multicast out of ifc. It receives only unicast
	// datagrams addressed to it.
	Querier(ifc Iface, ip netip.Addr) (Sock, error)
	// Listener opens the shared lane-B socket: bound to the mDNS port, sharing it
	// with every other mDNS stack on the machine, with no group memberships yet.
	Listener() (GroupSock, error)
}

// Sock is a datagram socket.
type Sock interface {
	// ReadFrom blocks until a datagram arrives or the socket is closed (then the
	// error is or wraps net.ErrClosed).
	ReadFrom(b []byte) (n int, src netip.AddrPort, err error)
	WriteTo(b []byte, dst netip.AddrPort) error
	Close() error
}

// GroupSock is the shared lane-B socket.
type GroupSock interface {
	Sock
	// Join and Leave manage the membership of the mDNS group on an interface.
	Join(ifc Iface) error
	Leave(ifc Iface) error
	// SendVia sends b to dst out of ifc. x/net/ipv4 has no per-packet interface
	// selection on Windows, so the outgoing interface is set on the socket before
	// each send; only the run loop sends, so that cannot race.
	SendVia(ifc Iface, b []byte, dst netip.AddrPort) error
}

// NewNetwork returns the real Network for a multicast group and port
// (224.0.0.251:5353 outside tests).
func NewNetwork(group netip.AddrPort) Network { return systemNetwork{group} }

type systemNetwork struct{ group netip.AddrPort }

// writeTimeout bounds a send. A UDP send rarely blocks, but "rarely" is not a
// property the run loop can afford to depend on.
const writeTimeout = time.Second

// netInterface is the *net.Interface x/net wants. Only the index is needed: on
// Linux it goes into an ip_mreqn, and on the platforms that identify an
// interface by address x/net looks the addresses up by index.
func netInterface(ifc Iface) *net.Interface {
	return &net.Interface{Index: ifc.Index, Name: ifc.Name}
}

// udpSock adapts a *net.UDPConn.
type udpSock struct{ c *net.UDPConn }

func (s udpSock) ReadFrom(b []byte) (int, netip.AddrPort, error) {
	n, ap, err := s.c.ReadFromUDPAddrPort(b)
	return n, netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), err
}

func (s udpSock) WriteTo(b []byte, dst netip.AddrPort) error {
	_ = s.c.SetWriteDeadline(time.Now().Add(writeTimeout))
	_, err := s.c.WriteToUDPAddrPort(b, dst)
	return err
}

func (s udpSock) Close() error { return s.c.Close() }

func (n systemNetwork) Querier(ifc Iface, ip netip.Addr) (Sock, error) {
	pc, err := net.ListenPacket("udp4", netip.AddrPortFrom(ip, 0).String())
	if err != nil {
		return nil, err
	}
	c := pc.(*net.UDPConn)
	p := ipv4.NewPacketConn(c)
	if err := p.SetMulticastInterface(netInterface(ifc)); err != nil {
		c.Close()
		return nil, err
	}
	// TTL 255 on multicast is what RFC 6762 section 11 asks of mDNS; loopback lets
	// a responder on this very machine hear the query. Neither failing matters.
	_ = p.SetMulticastTTL(255)
	_ = p.SetMulticastLoopback(true)
	return udpSock{c}, nil
}

type groupSock struct {
	udpSock
	p     *ipv4.PacketConn
	group net.Addr
	port  uint16
}

func (n systemNetwork) Listener() (GroupSock, error) {
	pc, err := listenGroup(n.group)
	if err != nil {
		return nil, err
	}
	c, ok := pc.(*net.UDPConn)
	if !ok {
		pc.Close()
		return nil, errNotUDP
	}
	p := ipv4.NewPacketConn(c)
	// Our own queries must come back to us (that is how lane B proves multicast
	// works) and local responders must hear them.
	_ = p.SetMulticastLoopback(true)
	_ = p.SetMulticastTTL(255)
	return &groupSock{udpSock: udpSock{c}, p: p, group: &net.UDPAddr{IP: n.group.Addr().AsSlice()}, port: n.group.Port()}, nil
}

func (g *groupSock) Join(ifc Iface) error  { return g.p.JoinGroup(netInterface(ifc), g.group) }
func (g *groupSock) Leave(ifc Iface) error { return g.p.LeaveGroup(netInterface(ifc), g.group) }

// SendVia sends a lane-B query out of ifc. The query must leave from the mDNS
// port, or responders would take it for a legacy-unicast query and answer by
// unicast, which is lane A's business. How to send from that port differs by
// platform (see sendVia).
func (g *groupSock) SendVia(ifc Iface, b []byte, dst netip.AddrPort) error {
	return sendVia(g, ifc, b, dst)
}

// sendOnListener sends from the shared socket itself, out of the interface set
// on the socket just before. x/net has no per-packet interface selection on
// Windows, so the interface is a socket option; only the run loop sends, so that
// cannot race.
func sendOnListener(g *groupSock, ifc Iface, b []byte, dst netip.AddrPort) error {
	if err := g.p.SetMulticastInterface(netInterface(ifc)); err != nil {
		return err
	}
	return g.WriteTo(b, dst)
}
