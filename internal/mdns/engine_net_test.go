package mdns

import (
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"
)

// An announcement that changes nothing is silent; one that changes the port, the
// TXT record or the addresses is reported again, once.
func TestReannouncement(t *testing.T) {
	h, r := discovered(t, withLanes(false, true))

	h.announce(r)
	h.run(10 * time.Second)
	h.noEvents()

	for _, tc := range []struct {
		what   string
		change func(*svc)
		check  func(Instance) bool
	}{
		{"new port", func(s *svc) { s.port = 5006 }, func(i Instance) bool { return i.Port == 5006 }},
		{"new TXT", func(s *svc) { s.txt = txtOf("emm=2") }, func(i Instance) bool { return i.TXT["emm"] == "2" && len(i.TXT) == 1 }},
		{"another address", func(s *svc) { s.addrs = append(s.addrs, netip.MustParseAddr("192.168.1.8")) }, func(i Instance) bool { return len(i.Addrs) == 2 && i.Addrs[0].String() == "192.168.1.8" }},
		{"new host name", func(s *svc) { s.host = name{"other", "local"} }, func(i Instance) bool { return i.Host == "other.local." }},
	} {
		s := r.svcs[0]
		tc.change(&s)
		r.svcs[0] = s
		h.announce(r)
		h.run(10 * time.Second)
		in := h.onlyEvent(Added)
		if !tc.check(in) {
			t.Errorf("%s: reported %+v", tc.what, in)
		}
	}
}

// One multi-homed host announcing on two links: the instance is reported once
// with both addresses, stays while either link still has it, and is Removed only
// when the last one lets go.
func TestInstanceOnTwoInterfacesIsReportedOnce(t *testing.T) {
	h := newHarness(t)
	wlan := mkIface(3, "wlan0", "10.0.0.5/24")
	mk := func(ip string) *responder {
		s := oneService("Digitakt")
		s.addrs = []netip.Addr{netip.MustParseAddr(ip)}
		return &responder{p: avahiStyle, addr: netip.MustParseAddr(ip), svcs: []svc{s}}
	}
	onEth, onWlan := mk("192.168.1.50"), mk("10.0.0.50")
	h.segment[2] = []*responder{onEth}
	h.segment[3] = []*responder{onWlan}
	h.setIfaces(ethA, wlan)
	h.run(30 * time.Second)

	in := h.onlyEvent(Added)
	if got := []string{in.Addrs[0].String(), in.Addrs[1].String()}; len(in.Addrs) != 2 || got[0] != "10.0.0.50" || got[1] != "192.168.1.50" {
		t.Errorf("addresses = %v, want both links' addresses", in.Addrs)
	}
	// Both links' queries are being made, one set per interface and lane.
	for _, idx := range []int{2, 3} {
		if len(h.sentOn(laneA, idx)) == 0 || len(h.sentOn(laneB, idx)) == 0 {
			t.Errorf("interface %d was not queried on both lanes", idx)
		}
	}

	// The Wi-Fi side says goodbye: the instance stays, minus that address.
	h.segment[3] = nil
	h.goodbye(onWlan)
	h.run(3 * time.Second)
	in = h.onlyEvent(Added)
	if len(in.Addrs) != 1 || in.Addrs[0].String() != "192.168.1.50" {
		t.Errorf("after the Wi-Fi goodbye: %v", in.Addrs)
	}
	// The wired side says goodbye as well: now it is gone, once.
	h.segment[2] = nil
	h.goodbye(onEth)
	h.run(3 * time.Second)
	if got := names(h.drain(), Removed); !slices.Equal(got, []string{"Digitakt"}) {
		t.Errorf("Removed = %q", got)
	}
}

// Two interfaces on one subnet both see the same host: still one report, and one
// goodbye (heard once on the shared socket, attributed to both) removes it.
func TestTwoInterfacesOnOneSubnet(t *testing.T) {
	h := newHarness(t)
	eth1 := mkIface(4, "eth1", "192.168.1.6/24")
	r := &responder{p: appleStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}
	h.segment[2] = []*responder{r}
	h.segment[4] = []*responder{r}
	h.setIfaces(ethA, eth1)
	h.run(20 * time.Second)
	h.onlyEvent(Added)

	h.segment[2], h.segment[4] = nil, nil
	h.goodbye(r)
	h.run(2 * time.Second)
	if got := names(h.drain(), Removed); !slices.Equal(got, []string{"Digitakt"}) {
		t.Errorf("Removed = %q", got)
	}
}

// An interface that appears gets its sockets, its group membership and a burst
// of queries (within 20-120 ms); one that disappears loses what was learned
// there.
func TestInterfacesAppearAndDisappear(t *testing.T) {
	h := newHarness(t)
	r := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}
	h.segment[2] = []*responder{r}

	// Nothing usable yet: said once, however often it is polled.
	h.setIfaces()
	h.run(time.Minute)
	if n := h.logCount("no usable network interface"); n != 1 {
		t.Errorf("the missing interface was reported %d times, want once", n)
	}
	if len(h.h.sent) != 0 {
		t.Error("queries were sent with no interface")
	}

	// The interface comes up; the next poll (within 5 s) notices.
	h.ifaces = []Iface{ethA}
	up := h.now
	h.run(6 * time.Second)
	if !h.h.queriers[2] || !h.h.joined[2] {
		t.Fatalf("not set up: queriers=%v joined=%v", h.h.queriers, h.h.joined)
	}
	if !h.logHas("a network interface is available now") {
		t.Error("no note that an interface is available")
	}
	first := h.h.sent[0].at.Sub(up)
	if first > 5*time.Second+120*time.Millisecond {
		t.Errorf("first query %v after the interface appeared, want within a poll plus 120 ms", first)
	}
	in := h.onlyEvent(Added)
	if in.Name != "Digitakt" {
		t.Fatalf("%+v", in)
	}

	// It goes away again: what was learned only there goes with it.
	h.ifaces = nil
	h.run(6 * time.Second)
	if h.h.queriers[2] || h.h.joined[2] {
		t.Errorf("sockets left open: queriers=%v joined=%v", h.h.queriers, h.h.joined)
	}
	if !slices.Equal(h.h.closedQ, []int{2}) || !slices.Equal(h.h.left, []int{2}) {
		t.Errorf("closed %v, left %v", h.h.closedQ, h.h.left)
	}
	if got := names(h.drain(), Removed); !slices.Equal(got, []string{"Digitakt"}) {
		t.Errorf("Removed = %q when the only interface went away", got)
	}
	if len(h.e.insts) != 0 || len(h.e.hosts) != 0 {
		t.Errorf("state left behind: %d instances, %d hosts", len(h.e.insts), len(h.e.hosts))
	}
}

// A change of the interface's IPv4 address rebuilds it (the lane-A socket is
// bound to the old address); a change of IPv6 addresses, which privacy
// extensions make constantly, does not.
func TestAddressChangeRebuildsTheInterfaceButIPv6ChurnDoesNot(t *testing.T) {
	h, _ := discovered(t)
	v6 := ethA
	v6.Addrs = append(slices.Clone(ethA.Addrs), netip.MustParsePrefix("fe80::1/64"), netip.MustParsePrefix("2001:db8::99/64"))
	h.ifaces = []Iface{v6}
	h.run(6 * time.Second)
	if len(h.h.closedQ) != 0 {
		t.Fatalf("an IPv6 address change rebuilt the interface")
	}
	h.noEvents()

	moved := ethA
	moved.Addrs = []netip.Prefix{netip.MustParsePrefix("192.168.1.9/24")}
	h.ifaces = []Iface{moved}
	h.h.sent = nil
	h.run(6 * time.Second)
	if !slices.Equal(h.h.closedQ, []int{2}) || !h.h.queriers[2] || !h.h.joined[2] {
		t.Fatalf("interface not rebuilt: closed=%v queriers=%v joined=%v", h.h.closedQ, h.h.queriers, h.h.joined)
	}
	if len(h.h.sent) == 0 {
		t.Error("no fresh burst of queries after the rebuild")
	}
	// What was learned on the old address was dropped (Removed) and learned again (Added).
	var kinds []EventKind
	for _, e := range h.drain() {
		kinds = append(kinds, e.Kind)
	}
	if !slices.Equal(kinds, []EventKind{Removed, Added}) {
		t.Errorf("events = %v, want Removed then Added", kinds)
	}
}

func TestWhichInterfacesAreUsable(t *testing.T) {
	up := net.FlagUp | net.FlagMulticast
	cases := []struct {
		what  string
		ifc   Iface
		usage bool
	}{
		{"ethernet", Iface{Index: 1, Name: "eth0", Flags: up | net.FlagBroadcast, Addrs: []netip.Prefix{netip.MustParsePrefix("192.168.1.5/24")}}, true},
		{"down", Iface{Index: 1, Name: "eth0", Flags: net.FlagMulticast, Addrs: []netip.Prefix{netip.MustParsePrefix("192.168.1.5/24")}}, false},
		{"no multicast", Iface{Index: 1, Name: "eth0", Flags: net.FlagUp, Addrs: []netip.Prefix{netip.MustParsePrefix("192.168.1.5/24")}}, false},
		{"loopback", Iface{Index: 1, Name: "lo", Flags: up | net.FlagLoopback, Addrs: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/8")}}, false},
		{"IPv6 only", Iface{Index: 1, Name: "eth0", Flags: up, Addrs: []netip.Prefix{netip.MustParsePrefix("fe80::1/64")}}, false},
		{"no address", Iface{Index: 1, Name: "eth0", Flags: up}, false},
		{"link-local IPv4 only (direct cable)", Iface{Index: 1, Name: "eth0", Flags: up, Addrs: []netip.Prefix{netip.MustParsePrefix("169.254.3.4/16")}}, true},
	}
	for _, c := range cases {
		if got := c.ifc.usable(); got != c.usage {
			t.Errorf("%s: usable = %v, want %v", c.what, got, c.usage)
		}
	}
	both := Iface{Flags: up, Addrs: []netip.Prefix{netip.MustParsePrefix("169.254.3.4/16"), netip.MustParsePrefix("10.1.2.3/24")}}
	if a, _ := both.bindAddr(); a != netip.MustParseAddr("10.1.2.3") {
		t.Errorf("bind address %v: a routable address must be preferred over a link-local one", a)
	}
}

// The machine slept. Nothing can be assumed: every record gets ten seconds to
// prove itself and the queries start over at once.
func TestWakeFromSleep(t *testing.T) {
	t.Run("the host is still there", func(t *testing.T) {
		h, _ := discovered(t)
		h.h.sent = nil
		h.now = h.now.Add(2 * time.Hour) // a long sleep
		h.adv()
		if !h.logHas("treating it as a wake from sleep") {
			t.Error("the gap was not noticed")
		}
		for _, in := range h.e.insts {
			for _, m := range in.seen {
				if m.expires.After(h.now.Add(10 * time.Second)) {
					t.Errorf("PTR expiry %v not capped at 10 s after the wake", m.expires.Sub(h.now))
				}
			}
		}
		h.run(30 * time.Second)
		if len(h.h.sent) == 0 || h.h.sent[0].at.Sub(h.now.Add(-30*time.Second)) > 130*time.Millisecond {
			t.Errorf("no prompt burst of queries after waking")
		}
		h.noEvents() // it answered, nothing changed
		if len(h.e.insts) != 1 {
			t.Error("the instance was lost although the host answered")
		}
	})
	t.Run("the host is gone", func(t *testing.T) {
		h, _ := discovered(t)
		h.segment[2] = nil
		h.now = h.now.Add(2 * time.Hour)
		h.adv()
		h.run(9 * time.Second)
		h.noEvents()
		h.run(2 * time.Second)
		if got := names(h.drain(), Removed); !slices.Equal(got, []string{"Digitakt"}) {
			t.Errorf("Removed = %q: after a sleep an unanswering host must go within the 10 s cap, not 75 minutes", got)
		}
	})
	t.Run("an ordinary step is not a sleep", func(t *testing.T) {
		h, _ := discovered(t)
		h.run(30 * time.Minute)
		if h.logHas("wake from sleep") {
			t.Error("a normal run was taken for a wake")
		}
	})
	t.Run("the clock set backwards counts as well", func(t *testing.T) {
		h, _ := discovered(t)
		h.now = h.now.Add(-time.Hour)
		h.adv()
		if !h.logHas("wake from sleep") {
			t.Error("a backwards jump was not noticed")
		}
	})
}
