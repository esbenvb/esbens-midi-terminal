package mdns

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"
)

// What a lane accepts: responses from port 5353, from the link, and (on lane A)
// answering a query sent a moment ago.
func TestSourceChecks(t *testing.T) {
	s := oneService("Digitakt")
	ptr, srv, txt, addrs := s.records(0, true)
	full := message{response: true, answers: append([]record{ptr, srv, txt}, addrs...)}
	query := message{questions: []question{{name: svcLabels, typ: typePTR}}, answers: full.answers}

	t.Run("lane B", func(t *testing.T) {
		for _, tc := range []struct {
			what string
			src  string
			m    message
			ok   bool
		}{
			{"on-link response from port 5353", "192.168.1.50:5353", full, true},
			{"wrong source port", "192.168.1.50:5354", full, false},
			{"source port 53", "192.168.1.50:53", full, false},
			{"off-link source", "10.9.9.9:5353", full, false},
			{"link-local source is on-link everywhere", "169.254.7.7:5353", full, true},
			{"a query is not a response", "192.168.1.50:5353", query, false},
		} {
			h := newHarness(t, withLanes(false, true))
			h.setIfaces(ethA)
			h.injectMsgB(tc.src, tc.m)
			h.run(time.Second)
			if got := len(names(h.drain(), Added)) == 1; got != tc.ok {
				t.Errorf("%s: accepted = %v, want %v", tc.what, got, tc.ok)
			}
		}
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		h.injectMsgB("10.9.9.9:5353", full)
		h.injectMsgB("192.168.1.50:5354", full)
		if st := h.e.snapshotStats(); st.Rejected != 2 || st.PacketsB != 2 {
			t.Errorf("stats = %+v, want both datagrams counted and rejected", st)
		}
	})

	t.Run("lane A", func(t *testing.T) {
		for _, tc := range []struct {
			what      string
			idMatches bool
			src       string
			ok        bool
		}{
			{"answering the query just sent", true, devSrc, true},
			{"wrong ID", false, devSrc, false},
			{"wrong source port", true, "192.168.1.50:5300", false},
			{"off-link source", true, "10.9.9.9:5353", false},
		} {
			h := newHarness(t, withLanes(true, false))
			h.setIfaces(ethA)
			h.run(150 * time.Millisecond) // the first query is out
			var id uint16
			for id = range h.e.ifs[2].ids {
			}
			if !tc.idMatches {
				id++
			}
			reply := full
			reply.id = id
			h.injectA(2, tc.src, mustEncode(t, reply))
			h.run(time.Second)
			if got := len(names(h.drain(), Added)) == 1; got != tc.ok {
				t.Errorf("%s: accepted = %v, want %v", tc.what, got, tc.ok)
			}
		}
		// A datagram for a socket that is not there (the interface went away).
		h := newHarness(t, withLanes(true, false))
		h.setIfaces(ethA)
		h.injectA(7, devSrc, mustEncode(t, full))
		if st := h.e.snapshotStats(); st.Rejected != 1 {
			t.Errorf("a datagram for an unknown interface was not rejected: %+v", st)
		}
	})

	t.Run("lane A reply window", func(t *testing.T) {
		h := newHarness(t, withLanes(true, false))
		h.setIfaces(ethA)
		h.run(100 * time.Millisecond)
		var id uint16
		var sentAt time.Time
		for id = range h.e.ifs[2].ids {
			sentAt = h.e.ifs[2].ids[id]
		}
		reply := full
		reply.id = id
		raw := mustEncode(t, reply)
		// Just inside the window (30 s: the real Pi's second NIC answered 17.6 s late) it is still an answer to the query; just after it the ID is forgotten.
		h.run(sentAt.Add(h.e.t.idWindow - 100*time.Millisecond).Sub(h.now))
		h.e.packet(h.now, laneA, 2, netip.MustParseAddrPort(devSrc), raw)
		if st := h.e.snapshotStats(); st.Rejected != 0 {
			t.Errorf("a reply 29.9 s after its query was rejected")
		}
		h2 := newHarness(t, withLanes(true, false))
		h2.setIfaces(ethA)
		h2.run(100 * time.Millisecond)
		for id = range h2.e.ifs[2].ids {
			sentAt = h2.e.ifs[2].ids[id]
		}
		reply.id = id
		raw = mustEncode(t, reply)
		h2.run(sentAt.Add(h2.e.t.idWindow + 100*time.Millisecond).Sub(h2.now))
		h2.e.packet(h2.now, laneA, 2, netip.MustParseAddrPort(devSrc), raw)
		if st := h2.e.snapshotStats(); st.Rejected != 1 {
			t.Errorf("a reply 30.1 s after its query was accepted (rejected=%d)", st.Rejected)
		}
	})
}

func mustEncode(t testing.TB, m message) []byte {
	t.Helper()
	b, err := m.encode()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A link-local source cannot be pinned to an interface, so what it announces is
// attributed to "unknown" (0): it is found, and its goodbye is honoured.
func TestLinkLocalSourceIsFoundAndWithdrawn(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	s := oneService("Direct Cable")
	s.addrs = []netip.Addr{netip.MustParseAddr("169.254.7.7")}
	r := &responder{addr: s.addrs[0], svcs: []svc{s}}
	h.announce(r)
	h.run(time.Second)
	in := h.onlyEvent(Added)
	if in.Addrs[0].String() != "169.254.7.7" {
		t.Fatalf("%+v", in)
	}
	h.goodbye(r)
	h.run(1100 * time.Millisecond)
	if got := names(h.drain(), Removed); !slices.Equal(got, []string{"Direct Cable"}) {
		t.Errorf("Removed = %q", got)
	}
}

// What a stranger can make the cache hold.
func TestUnsolicitedAndOversizedRecordsAreNotKept(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	stranger := "192.168.1.99:5353"
	a := func(host string, ip string) record {
		return record{name: name{host, "local"}, typ: typeA, ttl: 120, addr: netip.MustParseAddr(ip)}
	}

	// Address records for hosts nobody asked about; SRV and TXT for unknown instances.
	var junk []record
	for i := 0; i < 50; i++ {
		junk = append(junk, a(fmt.Sprintf("h%d", i), "192.168.1.200"))
	}
	junk = append(junk,
		record{name: instanceName("Ghost"), typ: typeSRV, ttl: 120, port: 1, target: name{"h1", "local"}},
		record{name: instanceName("Ghost"), typ: typeTXT, ttl: 120, txt: []byte{0}})
	h.injectMsgB(stranger, message{response: true, answers: junk})
	if len(h.e.hosts) != 0 || len(h.e.insts) != 0 {
		t.Errorf("unsolicited records created state: %d hosts, %d instances", len(h.e.hosts), len(h.e.insts))
	}

	// A real instance, then a TXT record that is too large and one that is just right.
	s := oneService("Digitakt")
	ptr, srv, _, addrs := s.records(0, true)
	h.injectMsgB(stranger, message{response: true, answers: append([]record{ptr, srv}, addrs...)})
	big := record{name: instanceName("Digitakt"), typ: typeTXT, ttl: 120, txt: append([]byte{255}, make([]byte, 255)...)}
	for len(big.txt) <= maxTXT {
		big.txt = append(big.txt, 255)
		big.txt = append(big.txt, make([]byte, 255)...)
	}
	big.txt = big.txt[:maxTXT+1]
	h.injectMsgB(stranger, message{response: true, answers: []record{big}})
	if h.e.insts["digitakt"].txt != nil {
		t.Error("a TXT record of 1025 bytes was kept")
	}
	if n := h.logCount("oversized TXT"); n != 1 {
		t.Errorf("oversized TXT logged %d times, want once", n)
	}
	h.injectMsgB(stranger, message{response: true, answers: []record{big}})
	if n := h.logCount("oversized TXT"); n != 1 {
		t.Errorf("repeated oversized TXT logged %d times, want once", n)
	}
	ok := big
	ok.txt = big.txt[:maxTXT]
	h.injectMsgB(stranger, message{response: true, answers: []record{ok}})
	if h.e.insts["digitakt"].txt == nil {
		t.Error("a TXT record of exactly 1024 bytes was refused")
	}

	// Nine addresses: eight are kept.
	var many []record
	for i := 1; i <= 9; i++ {
		many = append(many, a("emm", fmt.Sprintf("192.168.1.%d", 100+i)))
	}
	h.injectMsgB(stranger, message{response: true, answers: many})
	if n := len(h.e.hosts["\x03emm\x05local"].addrs); n != maxAddrs {
		t.Errorf("%d addresses kept, want the cap of %d", n, maxAddrs)
	}
}

func TestInstanceCap(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	for i := 0; i < maxInstances+20; i++ {
		ptr := record{name: svcLabels, typ: typePTR, ttl: 4500, ptr: instanceName(fmt.Sprintf("Inst %d", i))}
		h.injectMsgB("192.168.1.99:5353", message{response: true, answers: []record{ptr}})
	}
	// Nothing was ever resolved, so the oldest made room for the newest (see
	// TestJunkCannotFillTheInstanceTable for the other side).
	if n := len(h.e.insts); n != maxInstances {
		t.Errorf("%d instances kept, want %d", n, maxInstances)
	}
	if h.e.insts["inst 0"] != nil || h.e.insts[foldString(fmt.Sprintf("Inst %d", maxInstances+19))] == nil {
		t.Error("the oldest unresolved instances were not the ones to go")
	}
	if n := h.logCount("too many service instances"); n != 0 {
		t.Errorf("the cap was announced although room could be made")
	}
}

// Instance labels that are not UTF-8 cannot become port names: skipped, loudly,
// once per name.
func TestInvalidUTF8InstancesAreSkippedWithOneWarning(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	for _, bad := range []string{"M\xfcller Synth", "M\xfcller Synth", "\xff\xfe"} {
		s := oneService(bad)
		h.announce(&responder{addr: devIP, svcs: []svc{s}})
	}
	h.announce(&responder{addr: devIP, svcs: []svc{oneService("M\xc3\xbcller Synth")}}) // the valid spelling
	h.run(time.Second)
	if got := names(h.drain(), Added); !slices.Equal(got, []string{"M\xc3\xbcller Synth"}) {
		t.Errorf("Added = %q, want only the valid one", got)
	}
	if n := h.logCount("not valid UTF-8"); n != 2 {
		t.Errorf("%d warnings for 2 distinct bad names (one repeated)", n)
	}
	if !h.logHas(`name="M\xfcller Synth"`) {
		t.Errorf("the warning does not show the escaped bytes:\n%s", h.logs.String())
	}
}

// Everything else about an announcement that cannot be right is dropped.
func TestImplausibleRecordsAreDropped(t *testing.T) {
	base := func() (record, record, record, record) {
		ptr, srv, txt, addrs := oneService("Digitakt").records(0, true)
		return ptr, srv, txt, addrs[0]
	}
	for _, tc := range []struct {
		what   string
		mutate func(ptr, srv, txt, a *record)
		src    string
		found  bool
	}{
		{"unmodified", func(_, _, _, _ *record) {}, devSrc, true},
		{"service type in other letter case", func(p, _, _, _ *record) {
			p.name = name{"_APPLE-midi", "_UDP", "Local"}
			p.ptr = name{"Digitakt", "_Apple-MIDI", "_udp", "LOCAL"}
		}, devSrc, true},
		{"PTR for another service type", func(p, _, _, _ *record) {
			p.name, p.ptr = name{"_ipp", "_tcp", "local"}, name{"Digitakt", "_ipp", "_tcp", "local"}
		}, devSrc, false},
		{"PTR whose target has an extra label", func(p, _, _, _ *record) { p.ptr = name{"a", "b", "_apple-midi", "_udp", "local"} }, devSrc, false},
		{"PTR in a class other than IN", func(p, _, _, _ *record) { p.class = 3 }, devSrc, false},
		{"address 0.0.0.0", func(_, _, _, a *record) { a.addr = netip.IPv4Unspecified() }, devSrc, false},
		{"multicast address", func(_, _, _, a *record) { a.addr = netip.MustParseAddr("224.0.0.251") }, devSrc, false},
		{"broadcast address", func(_, _, _, a *record) { a.addr = netip.MustParseAddr("255.255.255.255") }, devSrc, false},
		{"loopback address from another machine", func(_, _, _, a *record) { a.addr = netip.MustParseAddr("127.0.0.1") }, devSrc, false},
		{"IPv4-mapped IPv6 address", func(_, _, _, a *record) { a.typ, a.addr = typeAAAA, netip.MustParseAddr("::ffff:192.168.1.50") }, devSrc, false},
		{"SRV target is the root (service not offered)", func(_, s, _, _ *record) { s.target = nil }, devSrc, false},
		{"address in a class other than IN", func(_, _, _, a *record) { a.class = 3 }, devSrc, false},
		{"SRV owner with another service type", func(_, s, _, _ *record) { s.name = name{"Digitakt", "_ipp", "_tcp", "local"} }, devSrc, false},
	} {
		ptr, srv, txt, a := base()
		tc.mutate(&ptr, &srv, &txt, &a)
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		h.injectMsgB(tc.src, message{response: true, answers: []record{ptr, srv, txt, a}})
		h.run(time.Second)
		if got := len(names(h.drain(), Added)) == 1; got != tc.found {
			t.Errorf("%s: found = %v, want %v", tc.what, got, tc.found)
		}
	}

	// Only the SRV/TXT owner's letter case differs from the PTR's: still one instance, named as the PTR says.
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	ptr, srv, txt, a := base()
	srv.name, txt.name = instanceName("DIGITAKT"), instanceName("digitakt")
	h.injectMsgB(devSrc, message{response: true, answers: []record{ptr, srv, txt, a}})
	h.run(time.Second)
	if in := h.onlyEvent(Added); in.Name != "Digitakt" || in.Port != 5004 {
		t.Errorf("%+v", in)
	}
}

// TTLs are believed only up to two hours.
func TestTTLIsCapped(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	ptr, srv, txt, addrs := oneService("Digitakt").records(0, true)
	all := append([]record{ptr, srv, txt}, addrs...)
	for i := range all {
		all[i].ttl = 0xFFFFFFFF
	}
	h.injectMsgB(devSrc, message{response: true, answers: all})
	if m := h.e.insts["digitakt"].seen[2]; m.expires.Sub(h.now) != maxTTL {
		t.Errorf("expiry %v after an absurd TTL, want %v", m.expires.Sub(h.now), maxTTL)
	}
}

// A damaged datagram is counted, and the intact records before the damage are used.
func TestMalformedDatagrams(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	h.injectB(devSrc, []byte{1, 2, 3})
	h.injectB(devSrc, nil)
	good := mustEncode(t, message{response: true, answers: []record{{name: svcLabels, typ: typePTR, ttl: 4500, ptr: instanceName("Digitakt")}}})
	// Claim a second record that is not there.
	damaged := slices.Clone(good)
	damaged[7] = 2
	damaged = append(damaged, 0xC0, 0x0C, 0, 12)
	h.injectB(devSrc, damaged)
	if st := h.e.snapshotStats(); st.Malformed != 3 || st.PacketsB != 3 {
		t.Errorf("stats = %+v", st)
	}
	if h.e.insts["digitakt"] == nil {
		t.Error("the intact record in front of the damage was thrown away")
	}
}

// Whatever it is fed, the engine never leaves work due that it will not do: the
// property the run loop's timer depends on.
func TestRandomOperationsNeverLeaveWorkDue(t *testing.T) {
	for seed := uint64(1); seed <= 8; seed++ {
		h := newHarness(t, withSeed(seed))
		rng := h.e.rnd
		h.setIfaces(ethA)
		rs := []*responder{
			{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}},
			{p: omittingStyle, addr: netip.MustParseAddr("192.168.1.51"), svcs: []svc{{label: "Prophet 6.1", port: 5008, host: name{"pi", "local"}, addrs: []netip.Addr{netip.MustParseAddr("192.168.1.51")}}}},
			{p: embeddedStyle, addr: netip.MustParseAddr("192.168.1.52"), svcs: []svc{{label: "Müller", port: 5010, host: name{"es", "local"}, addrs: []netip.Addr{netip.MustParseAddr("192.168.1.52")}}}},
		}
		for step := 0; step < 300; step++ {
			r := rs[rng.IntN(len(rs))]
			switch rng.IntN(9) {
			case 0:
				h.segment[2] = append(h.segment[2][:0:0], r)
			case 1:
				h.segment[2] = nil
			case 2:
				h.announce(r)
			case 3:
				h.goodbye(r)
			case 4:
				h.ifaces = []Iface{ethA}
			case 5:
				h.ifaces = nil
			case 6:
				h.now = h.now.Add(time.Duration(rng.IntN(100)) * time.Minute)
				h.adv()
			case 7:
				h.injectB("192.168.1.99:5353", []byte{byte(rng.Uint32()), 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
			}
			h.run(time.Duration(rng.IntN(40_000)) * time.Millisecond)
		}
		// Whatever happened, a quiet network drains everything.
		h.segment[2] = nil
		h.ifaces = nil
		h.run(3 * time.Hour)
		if len(h.e.insts) != 0 || len(h.e.hosts) != 0 || len(h.e.ifs) != 0 {
			t.Errorf("seed %d: %d instances, %d hosts, %d interfaces left after the network went away", seed, len(h.e.insts), len(h.e.hosts), len(h.e.ifs))
		}
		// Subscribers' view is consistent: every Removed follows an Added for that name.
		up := map[string]bool{}
		for _, e := range h.h.events {
			switch e.Kind {
			case Added:
				up[e.Instance.Name] = true
			case Removed:
				if !up[e.Instance.Name] {
					t.Fatalf("seed %d: Removed for %q that was not reported present", seed, e.Instance.Name)
				}
				delete(up, e.Instance.Name)
			}
		}
		if len(up) != 0 {
			t.Errorf("seed %d: still reported present at the end: %v", seed, up)
		}
	}
}

// Local means the announcing packet came from one of this host's own addresses,
// and the set of own addresses follows the interface poll.
func TestLocalMeansTheSourceIsThisMachine(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	// Only the packet's source differs between the announcements: the announced
	// data stays the same, so Local alone must be enough to count as a change.
	announceFrom := func(src, _ string) Instance {
		t.Helper()
		ptr, srv, txt, addrs := oneService("Digitakt").records(0, true)
		h.injectMsgB(src, message{response: true, answers: append([]record{ptr, srv, txt}, addrs...)})
		h.run(time.Second)
		return h.onlyEvent(Added)
	}
	if in := announceFrom("192.168.1.50:5353", "192.168.1.50"); in.Local {
		t.Error("another machine's service reported as Local")
	}
	if in := announceFrom("192.168.1.5:5353", "192.168.1.5"); !in.Local {
		t.Error("a service announced from this machine's own address is not Local")
	}
	if in := announceFrom("192.168.1.9:5353", "192.168.1.9"); in.Local {
		t.Error("192.168.1.9 is not known to be ours yet")
	}
	// A tunnel (not usable for queries) with that address appears; the next poll learns it.
	tun := Iface{Index: 9, Name: "tun0", Flags: net.FlagUp, Addrs: []netip.Prefix{netip.MustParsePrefix("192.168.1.9/32")}}
	h.ifaces = []Iface{ethA, tun}
	h.run(6 * time.Second)
	h.drain()
	if in := announceFrom("192.168.1.9:5353", "192.168.1.9"); !in.Local {
		t.Error("the own-address set did not follow the interface poll")
	}
	for _, a := range []string{"127.0.0.1", "127.9.8.7", "::1"} {
		if !h.e.isOwn(netip.MustParseAddr(a)) {
			t.Errorf("%s is not recognised as this machine", a)
		}
	}
	if h.e.isOwn(netip.MustParseAddr("8.8.8.8")) {
		t.Error("a stranger is recognised as this machine")
	}
	// An IPv6 address with a zone is the same address.
	h.ifaces = []Iface{ethA, {Index: 9, Name: "tun0", Flags: net.FlagUp, Addrs: []netip.Prefix{netip.MustParsePrefix("fe80::7/64")}}}
	h.run(6 * time.Second)
	if !h.e.isOwn(netip.MustParseAddr("fe80::7%eth0")) {
		t.Error("a zoned link-local address of ours was not recognised")
	}
}

// A link-local IPv6 address means nothing without its interface: one heard from a
// source that cannot be pinned to an interface is dropped, the rest of the
// instance is kept.
func TestLinkLocalIPv6NeedsAnInterface(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	s := oneService("Direct Cable")
	s.addrs = []netip.Addr{netip.MustParseAddr("169.254.7.7"), netip.MustParseAddr("fe80::7")}
	h.announce(&responder{addr: s.addrs[0], svcs: []svc{s}})
	h.run(time.Second)
	in := h.onlyEvent(Added)
	if len(in.Addrs) != 1 || in.Addrs[0].String() != "169.254.7.7" {
		t.Errorf("addresses = %v, want only the IPv4 one", in.Addrs)
	}
}
