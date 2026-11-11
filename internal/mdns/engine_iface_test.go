package mdns

import (
	"net/netip"
	"slices"
	"testing"
	"time"
)

// Only what the sockets depend on makes an interface be rebuilt: its name, the
// address the lane-A socket is bound to and (where the group membership is found
// by it: Windows, NetBSD, OpenBSD, DragonFly BSD) the first IPv4 address. Adding or removing some other address of the
// interface (an alias, a secondary address), or changing a prefix length, leaves
// the sockets as they are and tells consumers nothing about the hosts that are
// still reachable, instead of reporting every instance Removed and then Added
// again a second later.
func TestOtherAddressChangesDoNotRebuildTheInterface(t *testing.T) {
	with := func(addrs ...string) Iface {
		ifc := ethA
		ifc.Addrs = nil
		for _, a := range addrs {
			ifc.Addrs = append(ifc.Addrs, netip.MustParsePrefix(a))
		}
		return ifc
	}
	for _, tc := range []struct {
		what    string
		to      Iface
		rebuild bool
	}{
		{"a secondary address in the same subnet", with("192.168.1.5/24", "192.168.1.6/24"), false},
		{"a secondary address in another subnet", with("192.168.1.5/24", "10.9.0.1/24"), false},
		{"an IPv6 address", with("192.168.1.5/24", "fe80::1/64"), false},
		{"the primary address is replaced", with("192.168.1.9/24"), true},
		{"the primary address's subnet gets wider", with("192.168.1.5/16"), false},
		{"the primary address's subnet gets narrower", with("192.168.1.5/25"), false},
		{"a new first address", with("192.168.7.7/24", "192.168.1.5/24"), true},
		// The group is joined by interface index on Linux, macOS and FreeBSD, by the
		// first listed IPv4 address (link-local ones included) on Windows, NetBSD,
		// OpenBSD and DragonFly BSD: only there is a link-local address that the
		// system lists first (avahi-autoipd, NetworkManager's link-local method) a
		// reason to join again.
		{"a link-local address that is listed first", with("169.254.9.9/16", "192.168.1.5/24"), joinsByAddr},
	} {
		t.Run(tc.what, func(t *testing.T) {
			h, _ := discovered(t)
			h.h.sent = nil
			h.ifaces = []Iface{tc.to}
			h.run(12 * time.Second)
			rebuilt := len(h.h.closedQ) != 0
			if rebuilt != tc.rebuild {
				t.Errorf("rebuilt = %v, want %v", rebuilt, tc.rebuild)
			}
			evs := kinds(h.drain())
			if tc.rebuild {
				if !slices.Equal(evs, []string{"removed:Digitakt", "added:Digitakt"}) {
					t.Errorf("events %q", evs)
				}
				return
			}
			if len(evs) != 0 {
				t.Errorf("events %q for a change nothing depended on", evs)
			}
			if len(h.h.left) != 0 || !h.h.queriers[2] || !h.h.joined[2] {
				t.Errorf("sockets were disturbed: left=%v queriers=%v joined=%v", h.h.left, h.h.queriers, h.h.joined)
			}
			if h.e.ifs[2].key != tc.to.key() {
				t.Error("the interface's identity was not updated, so every poll would look at it again")
			}
		})
	}

	t.Run("a subnet that arrives is attributed", func(t *testing.T) {
		h, _ := discovered(t, withLanes(false, true))
		h.ifaces = []Iface{with("192.168.1.5/24", "10.9.0.1/24")}
		h.run(6 * time.Second)
		s := oneService("Other")
		s.addrs = []netip.Addr{netip.MustParseAddr("10.9.0.50")}
		ptr, srv, txt, addrs := s.records(0, true)
		h.injectMsgB("10.9.0.50:5353", message{response: true, answers: append([]record{ptr, srv, txt}, addrs...)})
		h.run(5 * time.Second)
		if got := names(h.drain(), Added); !slices.Contains(got, "Other") {
			t.Errorf("a host in the new subnet was not accepted: %q", got)
		}
	})
	t.Run("a subnet that goes takes its hosts with it", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		two := ethA
		two.Addrs = []netip.Prefix{netip.MustParsePrefix("192.168.1.5/24"), netip.MustParsePrefix("10.9.0.1/24")}
		h.setIfaces(two)
		s := oneService("Other")
		s.addrs = []netip.Addr{netip.MustParseAddr("10.9.0.50")}
		ptr, srv, txt, addrs := s.records(0, true)
		h.injectMsgB("10.9.0.50:5353", message{response: true, answers: append([]record{ptr, srv, txt}, addrs...)})
		h.run(5 * time.Second)
		h.drain()
		h.ifaces = []Iface{ethA}
		h.run(20 * time.Second) // the next poll, then the grace of an instance that cannot be resolved
		if got := names(h.drain(), Removed); !slices.Equal(got, []string{"Other"}) {
			t.Errorf("Removed = %q: a host that was only reachable through a subnet the interface left is gone", got)
		}
	})
}

// An alias in another subnet that comes and goes (a VPN, Docker, Windows
// connection sharing) must not take down what the interface learned in the
// subnet that stays: its sockets are bound to the primary address, which did not
// change. Only what was heard from the subnet that went is forgotten.
func TestVanishedSecondarySubnetKeepsTheRest(t *testing.T) {
	alias := ethA
	alias.Addrs = []netip.Prefix{netip.MustParsePrefix("192.168.1.5/24"), netip.MustParsePrefix("10.9.5.1/24")}
	other := func(h *harness) {
		s := oneService("Alias Host")
		s.host = name{"alias", "local"}
		s.addrs = []netip.Addr{netip.MustParseAddr("10.9.5.50")}
		ptr, srv, txt, addrs := s.records(0, true)
		h.injectMsgB("10.9.5.50:5353", message{response: true, answers: append([]record{ptr, srv, txt}, addrs...)})
	}
	for _, lanes := range [][2]bool{{true, true}, {false, true}} {
		t.Run(map[bool]string{true: "AB", false: "B"}[lanes[0]], func(t *testing.T) {
			h, _ := discovered(t, withLanes(lanes[0], lanes[1]))
			h.ifaces = []Iface{alias}
			h.run(6 * time.Second)
			other(h)
			h.run(5 * time.Second)
			if got := names(h.drain(), Added); !slices.Equal(got, []string{"Alias Host"}) {
				t.Fatalf("setup: Added = %q", got)
			}
			h.h.sent = nil
			h.ifaces = []Iface{ethA}
			h.run(20 * time.Second)
			if got := kinds(h.drain()); !slices.Equal(got, []string{"removed:Alias Host"}) {
				t.Errorf("events %q after the alias went: only the host that lived in its subnet is gone", got)
			}
			if len(h.h.closedQ) != 0 || len(h.h.left) != 0 || !h.h.queriers[2] && lanes[0] || !h.h.joined[2] {
				t.Errorf("the interface was torn down: closed=%v left=%v queriers=%v joined=%v", h.h.closedQ, h.h.left, h.h.queriers, h.h.joined)
			}
			if h.e.insts["digitakt"] == nil || h.e.insts["digitakt"].emitted == nil {
				t.Error("the instance in the subnet that stayed lost its state")
			}
			// Nothing was re-queried because of it (a rebuilt interface asks at once).
			h.run(2 * time.Minute)
			h.noEvents()
			if h.logHas("no longer querying") {
				t.Error("the interface was reported gone")
			}
		})
	}
	t.Run("a narrower prefix drops only the hosts outside it", func(t *testing.T) {
		h, _ := discovered(t, withLanes(false, true)) // Digitakt at .50
		s := oneService("Upper")
		s.host = name{"upper", "local"}
		s.addrs = []netip.Addr{netip.MustParseAddr("192.168.1.200")}
		ptr, srv, txt, addrs := s.records(0, true)
		h.injectMsgB("192.168.1.200:5353", message{response: true, answers: append([]record{ptr, srv, txt}, addrs...)})
		h.run(5 * time.Second)
		h.drain()
		narrow := ethA
		narrow.Addrs = []netip.Prefix{netip.MustParsePrefix("192.168.1.5/25")}
		h.ifaces = []Iface{narrow}
		h.run(20 * time.Second)
		if got := kinds(h.drain()); !slices.Equal(got, []string{"removed:Upper"}) {
			t.Errorf("events %q", got)
		}
		if len(h.h.closedQ) != 0 {
			t.Error("the interface was torn down")
		}
	})
	t.Run("a host with addresses in both subnets keeps the one that stays", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(alias)
		s := oneService("Both")
		s.addrs = []netip.Addr{devIP, netip.MustParseAddr("10.9.5.50")}
		ptr, srv, txt, addrs := s.records(0, true)
		h.injectMsgB("10.9.5.50:5353", message{response: true, answers: append([]record{ptr, srv, txt}, addrs...)})
		h.run(5 * time.Second)
		if in := h.onlyEvent(Added); len(in.Addrs) != 2 {
			t.Fatalf("setup: %+v", in)
		}
		h.ifaces = []Iface{ethA}
		h.run(12 * time.Second)
		if got := h.drain(); len(got) != 1 || got[0].Kind != Added || !slices.Equal(got[0].Instance.Addrs, []netip.Addr{devIP}) {
			t.Errorf("events %+v: want the same instance again with only the address that stayed", got)
		}
	})
}

// The same both ways, with the engine and for both kinds of platform: a link-local
// address next to the real one comes and goes, and where the group is joined by
// index (Linux, macOS, FreeBSD) no instance is reported Removed and Added for it.
// (This one follows the constant of the platform it runs on, and says that the
// engine does what the constant says; that the constant is right is the business
// of sock_join_test.go.)
func TestLinkLocalAddressNextToTheRealOneRebuildsOnlyWhereTheGroupIsJoinedByAddress(t *testing.T) {
	real := mkIface(2, "eth0", "10.94.0.1/24")
	withLL := mkIface(2, "eth0", "169.254.9.9/16", "10.94.0.1/24") // the kernel lists link-local addresses first
	cur := &iface{Iface: real, bind: netip.MustParseAddr("10.94.0.1")}
	if b, _ := withLL.bindAddr(); b != cur.bind {
		t.Fatalf("setup: the bind address changed to %v", b)
	}
	for _, byAddr := range []bool{false, true} {
		want := !byAddr // where the group is joined by index, the first address is of no concern
		if got := cur.sameBindingBy(withLL, byAddr); got != want {
			t.Errorf("joined by address %v: a link-local address added first, same binding = %v, want %v", byAddr, got, want)
		}
		back := &iface{Iface: withLL, bind: netip.MustParseAddr("10.94.0.1")}
		if got := back.sameBindingBy(real, byAddr); got != want {
			t.Errorf("joined by address %v: the link-local address removed, same binding = %v, want %v", byAddr, got, want)
		}
		// A replaced bind address or another name always rebuilds.
		other := mkIface(2, "eth0", "10.94.0.9/24")
		if cur.sameBindingBy(other, byAddr) {
			t.Errorf("joined by address %v: a new bind address kept the sockets", byAddr)
		}
	}
	if got := cur.sameBinding(withLL); got != !joinsByAddr {
		t.Errorf("on this platform (joinsByAddr = %v) same binding = %v", joinsByAddr, got)
	}

	// With the engine.
	for _, add := range []bool{true, false} {
		h := newHarness(t, withLanes(true, true))
		start, to := real, withLL
		if !add {
			start, to = withLL, real
		}
		r := &responder{p: avahiStyle, addr: netip.MustParseAddr("10.94.0.50"), svcs: []svc{oneService("Digitakt")}}
		r.svcs[0].addrs = []netip.Addr{r.addr}
		h.segment[2] = []*responder{r}
		h.setIfaces(start)
		h.run(10 * time.Second)
		h.drain()
		h.ifaces = []Iface{to}
		h.run(12 * time.Second)
		got := kinds(h.drain())
		if joinsByAddr {
			if !slices.Equal(got, []string{"removed:Digitakt", "added:Digitakt"}) {
				t.Errorf("link-local added=%v: events %q, want the interface rebuilt where the group is joined by address", add, got)
			}
		} else if len(got) != 0 {
			t.Errorf("link-local added=%v: events %q: an address that the group membership does not depend on rebuilt the interface", add, got)
		}
	}
}
