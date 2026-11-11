package mdns

import (
	"errors"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
)

// Instance is one discovered _apple-midi._udp service instance.
type Instance struct {
	// Name is the DNS-SD instance label, byte for byte as the announcer sent it
	// (unescaped, valid UTF-8; instances whose label is not UTF-8 are skipped). An
	// instance whose announcer changes only the letter case of its name is
	// reported as Removed under the old spelling, then Added under the new one.
	Name string
	// Host is the SRV target, as a name with a trailing dot ("emm.local.").
	Host string
	// Addrs are the host's addresses, the likeliest to be reachable first: IPv4
	// addresses that lie in a subnet of an interface the instance was heard on,
	// then other IPv4 addresses (an alias, a VPN or bridge address of the same
	// host), then IPv6 ones, each group in numeric order, so that the same set
	// always comes out in the same order. (An address in the subnet of an
	// interface can be dialled directly; that says nothing of whether the others
	// can be reached.) Link-local IPv6 addresses carry the name of the interface
	// they were heard on as zone.
	Addrs []netip.Addr
	// Port is the SRV port.
	Port int
	// TXT holds the TXT record's key/value pairs; the first of a repeated key wins.
	TXT map[string]string
	// Local is true when the packet that announced the service came from one of
	// this host's own addresses (loopback included).
	Local bool
}

// clone returns a deep copy, so that what is handed to a subscriber cannot be
// changed behind the engine's back.
func (i Instance) clone() Instance {
	i.Addrs = slices.Clone(i.Addrs)
	i.TXT = maps.Clone(i.TXT)
	return i
}

// equal reports whether two instances would be dialled identically.
func (i Instance) equal(o Instance) bool {
	return i.Name == o.Name && i.Host == o.Host && i.Port == o.Port && i.Local == o.Local &&
		slices.Equal(i.Addrs, o.Addrs) && maps.Equal(i.TXT, o.TXT)
}

// EventKind says what happened to an instance.
type EventKind int

const (
	// Added: the instance is resolved (it has a port and an address), or
	// something about it changed.
	Added EventKind = iota + 1
	// Removed: the instance is gone from every interface, or is about to be
	// reported under another spelling of its name.
	Removed
)

func (k EventKind) String() string {
	switch k {
	case Added:
		return "added"
	case Removed:
		return "removed"
	}
	return "unknown"
}

// Event is one change in the set of instances.
type Event struct {
	Kind     EventKind
	Instance Instance
}

var (
	// ErrNotFound means a fresh lookup got no answer: the instance is not on the
	// network (or at least no responder claims it).
	ErrNotFound = errors.New("mdns: service not found")
	// ErrNoInterface means there is no network interface to look on, which says
	// nothing about whether the instance exists.
	ErrNoInterface = errors.New("mdns: no usable network interface")
	// ErrClosed is returned by calls on a closed Browser.
	ErrClosed = errors.New("mdns: closed")
)

// Iface describes a network interface as the Browser needs to see it.
type Iface struct {
	Index int
	Name  string
	Flags net.Flags
	// Addrs are every address assigned to the interface, IPv4 and IPv6, each with
	// its prefix length. IPv4 ones select the interface; all of them make up the
	// set of this host's own addresses.
	Addrs []netip.Prefix
}

// usable reports whether the Browser should query on the interface: up,
// multicast-capable, not loopback, and carrying an IPv4 address. (IPv6 is not
// used for sockets in this version.)
func (i Iface) usable() bool {
	if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagMulticast == 0 || i.Flags&net.FlagLoopback != 0 {
		return false
	}
	_, ok := i.bindAddr()
	return ok
}

// bindAddr is the IPv4 address the lane-A socket binds to: the first
// non-link-local one, else the first link-local one (direct-cable gear).
func (i Iface) bindAddr() (netip.Addr, bool) {
	var ll netip.Addr
	for _, p := range i.Addrs {
		a := p.Addr()
		if !a.Is4() || a.IsUnspecified() {
			continue
		}
		if !a.IsLinkLocalUnicast() {
			return a, true
		}
		if !ll.IsValid() {
			ll = a
		}
	}
	return ll, ll.IsValid()
}

// nets returns the IPv4 prefixes of the interface, for the on-link check.
func (i Iface) nets() []netip.Prefix {
	var out []netip.Prefix
	for _, p := range i.Addrs {
		if p.Addr().Is4() && !p.Addr().IsUnspecified() {
			out = append(out, p.Masked())
		}
	}
	return out
}

// key identifies an interface's configuration as far as the Browser cares: when
// it changes, the engine looks at the interface again. It is torn down and
// brought up only if the address the lane-A socket is bound to or (on the
// platforms where the group membership is found by it: Windows, NetBSD, OpenBSD
// and DragonFly BSD) the first IPv4 address changed; any other change (an alias, a
// prefix length, where the group is joined by interface index (Linux, macOS,
// FreeBSD) a link-local address that is listed first) keeps the sockets and the
// cache.
// IPv6 addresses are left out on purpose: privacy addresses rotate and must not
// make the interface flap.
func (i Iface) key() string {
	var v4 []string
	for _, p := range i.Addrs {
		if p.Addr().Is4() {
			v4 = append(v4, p.String())
		}
	}
	slices.Sort(v4)
	k := i.Name + "|" + strconv.Itoa(i.Index)
	for _, s := range v4 {
		k += "|" + s
	}
	return k
}

// Stats is a snapshot of what a Browser has seen, for diagnostics and tests.
type Stats struct {
	// Interfaces are the names of the interfaces being queried.
	Interfaces []string
	// SharedSocket is true while the shared port-5353 socket (lane B) is open.
	SharedSocket bool
	// PacketsA and PacketsB count datagrams received on each lane.
	PacketsA, PacketsB uint64
	// PTRsA and PTRsB count PTR records for the browsed service type per lane.
	PTRsA, PTRsB uint64
	// QueriesA and QueriesB count datagrams sent on each lane.
	QueriesA, QueriesB uint64
	// Malformed counts datagrams that could not be decoded, Rejected those that
	// decoded but failed a source, ID or header check (a non-zero OPCODE or RCODE),
	// Dropped those the reader had to discard because the run loop was behind.
	Malformed, Rejected, Dropped uint64
	// Instances is the number of instances in the cache.
	Instances int
}
