package mdns

import (
	"net/netip"
	"slices"
	"testing"
	"time"
)

// RFC 6762 section 5.2: the first query of a series after 20-120 ms, the next
// one second later, and every interval at least double the one before. Lane B
// queries are plain multicast (ID 0, QU never set); lane A queries are legacy
// unicast (random non-zero ID) and carry no known answers.
func TestQueryScheduleFollowsTheRFC(t *testing.T) {
	h := newHarness(t, withTiming(func(t *timing) { t.diagAfter = time.Hour }))
	h.loopback = false // lane B unhealthy: lane A's ceiling is the short one
	h.setIfaces(ethA)
	h.run(40 * time.Minute)

	for _, lane := range []laneID{laneA, laneB} {
		qs := h.sentOn(lane, 2)
		if len(qs) < 8 {
			t.Fatalf("lane %v sent only %d queries in 40 minutes", lane, len(qs))
		}
		first := qs[0].at.Sub(epoch)
		if first < 20*time.Millisecond || first > 120*time.Millisecond {
			t.Errorf("lane %v: first query after %v, want 20-120 ms", lane, first)
		}
		var wantGap time.Duration = time.Second
		ceiling := 30 * time.Second
		if lane == laneB {
			ceiling = time.Hour
		}
		for i := 1; i < len(qs); i++ {
			if gap := qs[i].at.Sub(qs[i-1].at); gap != wantGap {
				t.Errorf("lane %v: gap before query %d = %v, want %v", lane, i+1, gap, wantGap)
				break
			}
			wantGap = min(wantGap*2, ceiling)
		}
		for _, q := range qs {
			if len(q.msg.questions) != 1 || q.msg.questions[0].typ != typePTR || !q.msg.questions[0].name.equal(svcLabels) {
				t.Errorf("lane %v: browse query asks %+v", lane, q.msg.questions)
			}
			if q.msg.questions[0].unicast {
				t.Errorf("lane %v: the QU bit is set; it must never be", lane)
			}
			if q.msg.response || len(q.msg.answers) != 0 {
				t.Errorf("lane %v: a first-time browse query is not a bare question: %+v", lane, q.msg)
			}
			if lane == laneB && q.msg.id != 0 {
				t.Errorf("lane B query has ID %d, want 0", q.msg.id)
			}
			if lane == laneA && q.msg.id == 0 {
				t.Errorf("lane A query has ID 0: a reply could not be matched")
			}
		}
	}
	ids := map[uint16]bool{}
	for _, q := range h.sentOn(laneA, 2) {
		ids[q.msg.id] = true
	}
	if len(ids) < len(h.sentOn(laneA, 2))-2 {
		t.Errorf("lane A reuses query IDs: %d distinct in %d queries", len(ids), len(h.sentOn(laneA, 2)))
	}
}

// (TestLaneAPollWidensOnlyWhileLaneBHearsTheLinkBothWays, in engine_health_test.go,
// says when lane A may back off. This file's older test of it took our own
// query coming back through the loopback for proof that multicast works, which
// proves only the local stack: that was the bug.)

// Only a byte-exact copy of the query we sent, coming from our own address, is
// our echo (it shows the local multicast path out and back works); other
// queries are not.
func TestOnlyOurOwnQueryCountsAsEcho(t *testing.T) {
	h := newHarness(t)
	h.loopback = false
	h.setIfaces(ethA)
	h.run(3 * time.Second)
	ifc := h.e.ifs[2]
	if ifc.bEchoed {
		t.Fatal("an echo without any echo")
	}
	// Another host's browse query from its own address, and an echo-lookalike from our address with other content.
	other := message{questions: []question{{name: svcLabels, typ: typePTR}}, answers: []record{{name: svcLabels, typ: typePTR, ttl: 1, ptr: instanceName("zzz")}}}
	h.injectMsgB("192.168.1.99:5353", other)
	h.injectMsgB("192.168.1.5:5353", other)
	if ifc.bEchoed {
		t.Fatal("a stranger's query was taken for our echo")
	}
	h.injectB("192.168.1.5:5353", ifc.bSent) // the real echo
	if !ifc.bEchoed {
		t.Error("our own query, echoed back from our own address, was not recognised")
	}
}

// The same bytes from another host are not our echo.
func TestAnotherHostsIdenticalQueryIsNotOurEcho(t *testing.T) {
	h := newHarness(t)
	h.loopback = false
	h.setIfaces(ethA)
	h.run(3 * time.Second)
	h.injectB("192.168.1.99:5353", h.e.ifs[2].bSent)
	if h.e.ifs[2].bEchoed {
		t.Error("identical bytes from another host were taken for our echo")
	}
}

// Known answers ride on lane B only, only for PTRs with a genuine TTL that has
// at least half left, and never on lane A (Avahi would drop the query).
func TestKnownAnswersOnLaneBOnly(t *testing.T) {
	r := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}
	h := newHarness(t)
	h.segment[2] = []*responder{r}
	h.setIfaces(ethA)
	h.run(2 * time.Minute)

	if r.legacyWithKnownAnswers != 0 {
		t.Errorf("%d legacy queries carried known answers", r.legacyWithKnownAnswers)
	}
	var withKnown int
	for _, q := range h.sentOn(laneB, 2) {
		for _, k := range q.msg.answers {
			withKnown++
			if k.typ != typePTR || !k.name.equal(svcLabels) || k.ptr[0] != "Digitakt" {
				t.Errorf("known answer %+v", k)
			}
			if k.ttl < ptrTTL/2 || k.ttl > ptrTTL {
				t.Errorf("known answer lists TTL %d, outside [%d, %d]", k.ttl, ptrTTL/2, ptrTTL)
			}
		}
	}
	if withKnown == 0 {
		t.Error("no lane B query carried the known PTR")
	}
	if r.knownAnswerQueries != withKnown {
		t.Errorf("the responder saw %d queries with known answers, the engine sent %d", r.knownAnswerQueries, withKnown)
	}
	// Because Avahi honours them, it did not answer those queries again: only
	// the first lane-B query (before anything was known) and the refreshes get PTR replies.
}

// A and B each find what they can: lane A alone finds an Avahi-style host and
// misses a multicast-only one, lane B alone finds both.
func TestEachLaneAlone(t *testing.T) {
	for _, tc := range []struct {
		lanes [2]bool
		p     personality
		found bool
	}{
		{[2]bool{true, false}, avahiStyle, true},
		{[2]bool{true, false}, appleStyle, true},
		{[2]bool{true, false}, omittingStyle, true},
		{[2]bool{true, false}, embeddedStyle, false}, // ignores legacy queries: only lane B can hear it
		{[2]bool{false, true}, avahiStyle, true},
		{[2]bool{false, true}, appleStyle, true},
		{[2]bool{false, true}, embeddedStyle, true},
		{[2]bool{false, true}, omittingStyle, true},
	} {
		t.Run(tc.p.String()+map[bool]string{true: "/laneA", false: "/laneB"}[tc.lanes[0]], func(t *testing.T) {
			h := newHarness(t, withLanes(tc.lanes[0], tc.lanes[1]))
			h.segment[2] = []*responder{{p: tc.p, addr: devIP, svcs: []svc{oneService("Digitakt")}}}
			h.setIfaces(ethA)
			h.run(10 * time.Second)
			got := names(h.drain(), Added)
			if tc.found != (len(got) == 1) {
				t.Errorf("found = %q, want found=%v", got, tc.found)
			}
			if !tc.lanes[0] && len(h.sentOn(laneA, 0)) != 0 || !tc.lanes[1] && len(h.sentOn(laneB, 0)) != 0 {
				t.Error("a disabled lane sent queries")
			}
			if tc.lanes[0] && !tc.lanes[1] && len(h.h.joined) != 0 {
				t.Error("lane A only must not join the group")
			}
		})
	}
}

// Pieces of one instance arrive in separate packets over a few hundred
// milliseconds. The consumer must hear about the instance once, complete, and
// not "192.168.1.50 first, the rest later".
func TestSettleWaitsForTheLastPieceAndReportsChangesAfter(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	s := oneService("Digitakt")
	ptr, srv, txt, addrs := s.records(0, true)
	ms := func(d int) { h.run(time.Duration(d) * time.Millisecond) }

	h.injectMsgB(devSrc, message{response: true, answers: []record{ptr}})
	ms(100)
	h.injectMsgB(devSrc, message{response: true, answers: []record{srv}})
	ms(100)
	h.injectMsgB(devSrc, message{response: true, answers: addrs})
	ms(200) // the instance has been complete for 200 ms: still inside the 250 ms settle time
	h.noEvents()
	h.injectMsgB(devSrc, message{response: true, answers: []record{txt}})
	ms(200) // the new piece restarted the wait
	h.noEvents()
	ms(60)
	in := h.onlyEvent(Added)
	if in.TXT["emm"] != "1" || in.Port != 5004 || len(in.Addrs) != 1 {
		t.Errorf("instance reported before it was complete: %+v", in)
	}

	// A change after the settle time is a new report.
	s.txt = txtOf("emm=2")
	_, _, txt2, _ := s.records(0, true)
	h.injectMsgB(devSrc, message{response: true, answers: []record{txt2}})
	h.run(time.Second)
	if in = h.onlyEvent(Added); in.TXT["emm"] != "2" {
		t.Errorf("TXT change not reported: %+v", in)
	}
}

// An instance whose TXT record has not arrived is held back for a second from
// its first sighting, so that consumers are not told it twice (without TXT, then
// with). One that never gets a TXT is reported after that second, with an empty
// TXT map, and TXT keeps being asked for.
func TestInstanceWaitsBrieflyForItsTXT(t *testing.T) {
	ptr, srv, txt, addrs := oneService("Digitakt").records(0, true)
	t.Run("TXT arrives in time", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		h.injectMsgB(devSrc, message{response: true, answers: append([]record{ptr, srv}, addrs...)})
		h.run(600 * time.Millisecond)
		h.noEvents() // complete enough to dial, but still waiting for its TXT
		h.injectMsgB(devSrc, message{response: true, answers: []record{txt}})
		h.run(time.Second)
		if in := h.onlyEvent(Added); in.TXT["emm"] != "1" {
			t.Errorf("reported without the TXT record that had arrived: %+v", in)
		}
	})
	t.Run("TXT never arrives", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		h.injectMsgB(devSrc, message{response: true, answers: append([]record{ptr, srv}, addrs...)})
		h.run(990 * time.Millisecond)
		h.noEvents()
		h.run(20 * time.Millisecond)
		in := h.onlyEvent(Added)
		if in.TXT == nil || len(in.TXT) != 0 {
			t.Errorf("TXT = %#v, want an empty non-nil map", in.TXT)
		}
		h.run(10 * time.Second)
		if !hasQuestion(h.sentOn(laneB, 2), instanceName("Digitakt"), typeTXT) {
			t.Error("no TXT query for an instance whose TXT is missing")
		}
		if hasQuestion(h.sentOn(laneB, 2), instanceName("Digitakt"), typeSRV) {
			t.Error("SRV was asked for although it was known")
		}
	})
	t.Run("an instance already reported is not held back again", func(t *testing.T) {
		h, r := discovered(t, withLanes(false, true))
		s := r.svcs[0]
		s.port = 5006
		r.svcs[0] = s
		h.announce(r)
		h.run(300 * time.Millisecond) // well under a second
		if in := h.onlyEvent(Added); in.Port != 5006 {
			t.Errorf("%+v", in)
		}
	})
}

// Addresses come out IPv4 first, then numerically, whatever order they were
// heard in; link-local IPv6 carries the interface as zone.
func TestAddressesAreSortedAndLinkLocalGetsAZone(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	s := oneService("Digitakt")
	s.addrs = []netip.Addr{
		netip.MustParseAddr("fe80::1"), netip.MustParseAddr("2001:db8::2"),
		netip.MustParseAddr("192.168.1.60"), netip.MustParseAddr("192.168.1.50"), netip.MustParseAddr("2001:db8::1"),
	}
	h.announce(&responder{addr: devIP, svcs: []svc{s}})
	h.run(time.Second)
	in := h.onlyEvent(Added)
	want := []string{"192.168.1.50", "192.168.1.60", "2001:db8::1", "2001:db8::2", "fe80::1%eth0"}
	var got []string
	for _, a := range in.Addrs {
		got = append(got, a.String())
	}
	if !slices.Equal(got, want) {
		t.Errorf("addresses = %v, want %v", got, want)
	}
}

// Records of one datagram are taken in passes, so their order does not matter: an
// address in front of the SRV that names its host, an SRV in front of the PTR
// that introduces the instance, are all used.
func TestRecordOrderInsideADatagramDoesNotMatter(t *testing.T) {
	ptr, srv, txt, addrs := oneService("Digitakt").records(0, true)
	for _, order := range [][]record{
		{addrs[0], txt, srv, ptr},
		{srv, addrs[0], ptr, txt},
		{txt, ptr, addrs[0], srv},
	} {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		h.injectMsgB(devSrc, message{response: true, answers: order})
		h.run(time.Second)
		in := h.onlyEvent(Added)
		if in.Port != 5004 || len(in.Addrs) != 1 || in.TXT["emm"] != "1" {
			t.Errorf("order %v: %+v", order, in)
		}
	}
	// The same through the sections: PTR in the answer section, the rest in the
	// additional section (Apple), or everything in the authority section.
	for _, split := range []struct{ an, ns, ar []record }{
		{an: []record{ptr}, ar: []record{srv, txt, addrs[0]}},
		{ns: []record{ptr, srv, txt, addrs[0]}},
		{ar: []record{addrs[0], srv, txt, ptr}},
	} {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		h.injectMsgB(devSrc, message{response: true, answers: split.an, authority: split.ns, additional: split.ar})
		h.run(time.Second)
		if in := h.onlyEvent(Added); in.Port != 5004 {
			t.Errorf("sections %+v: %+v", split, in)
		}
	}
}

// The first address of an instance is the one a consumer dials. A host that
// announces an address in a subnet we do not have (an alias, a VPN or bridge
// address on the same NIC, an IPv4 link-local address) must not have it sorted
// in front of the one on the link we browse just because it is numerically lower.
func TestAddressesOnTheBrowsedLinkComeFirst(t *testing.T) {
	addrs := func(strs ...string) []netip.Addr {
		var out []netip.Addr
		for _, s := range strs {
			out = append(out, netip.MustParseAddr(s))
		}
		return out
	}
	ethB := mkIface(3, "eth1", "10.60.0.5/24")
	for _, tc := range []struct {
		what   string
		ifaces []Iface
		heard  []string // the addresses the host announces, in the order they arrive
		want   []string
	}{
		{"an alias that sorts lower", []Iface{ethA}, []string{"10.50.0.2", "192.168.1.199"}, []string{"192.168.1.199", "10.50.0.2"}},
		{"the same, announced the other way round", []Iface{ethA}, []string{"192.168.1.199", "10.50.0.2"}, []string{"192.168.1.199", "10.50.0.2"}},
		{"an IPv4 link-local address", []Iface{ethA}, []string{"169.254.7.7", "192.168.1.199"}, []string{"192.168.1.199", "169.254.7.7"}},
		{"IPv6 addresses stay after the IPv4 ones", []Iface{ethA}, []string{"2001:db8::1", "10.50.0.2", "192.168.1.199", "192.168.1.60"}, []string{"192.168.1.60", "192.168.1.199", "10.50.0.2", "2001:db8::1"}},
		{"nothing of the host is on the link: numeric order", []Iface{ethA}, []string{"10.50.0.9", "10.50.0.2", "172.16.0.1"}, []string{"10.50.0.2", "10.50.0.9", "172.16.0.1"}},
		{"the interface has the alias's subnet too", []Iface{func() Iface {
			i := ethA
			i.Addrs = append(slices.Clone(i.Addrs), netip.MustParsePrefix("10.50.0.1/24"))
			return i
		}()}, []string{"192.168.1.199", "10.50.0.2"}, []string{"10.50.0.2", "192.168.1.199"}},
	} {
		t.Run(tc.what, func(t *testing.T) {
			h := newHarness(t, withLanes(false, true))
			h.setIfaces(tc.ifaces...)
			s := oneService("Digitakt")
			s.addrs = addrs(tc.heard...)
			h.announce(&responder{addr: devIP, svcs: []svc{s}})
			h.run(time.Second)
			in := h.onlyEvent(Added)
			var got []string
			for _, a := range in.Addrs {
				got = append(got, a.String())
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("addresses = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("heard on two interfaces: an address on either link counts", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA, ethB)
		s := oneService("Digitakt")
		s.addrs = addrs("10.50.0.2", "10.60.0.9", "192.168.1.199")
		h.announce(&responder{addr: devIP, svcs: []svc{s}})
		// Heard on the second interface too.
		ptr, srv, txt, a := s.records(0, true)
		h.injectMsgB("10.60.0.9:5353", message{response: true, answers: append([]record{ptr, srv, txt}, a...)})
		h.run(time.Second)
		var got Instance
		for _, e := range h.drain() {
			got = e.Instance
		}
		if want := addrs("10.60.0.9", "192.168.1.199", "10.50.0.2"); !slices.Equal(got.Addrs, want) {
			t.Errorf("addresses = %v, want %v", got.Addrs, want)
		}
	})
}
