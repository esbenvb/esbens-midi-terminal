package mdns

import (
	"net/netip"
	"slices"
	"testing"
	"time"
)

// discovered returns a harness with one service already found through an
// Avahi-style responder on eth0, all events drained, the clock at 10 s.
func discovered(t *testing.T, opts ...engineOption) (*harness, *responder) {
	t.Helper()
	h := newHarness(t, opts...)
	r := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}
	h.segment[2] = []*responder{r}
	h.setIfaces(ethA)
	h.run(10 * time.Second)
	if in := h.onlyEvent(Added); in.Name != "Digitakt" {
		t.Fatalf("setup: %+v", in)
	}
	return h, r
}

// RFC 6762 section 10.1: a goodbye (TTL 0) does not remove the record at once;
// it is kept for one second, and an announcement inside that second cancels it.
func TestGoodbyeHasOneSecondGrace(t *testing.T) {
	t.Run("removed after exactly one second", func(t *testing.T) {
		h, r := discovered(t)
		h.segment[2] = nil // the host is shutting down: it will not answer queries
		h.goodbye(r)
		h.run(999 * time.Millisecond)
		h.noEvents()
		h.run(time.Millisecond)
		if in := h.onlyEvent(Removed); in.Name != "Digitakt" || in.Port != 5004 {
			t.Errorf("Removed carried %+v, want what was last reported", in)
		}
		h.run(time.Minute)
		h.noEvents() // once
		if len(h.e.insts) != 0 || len(h.e.hosts) != 0 {
			t.Errorf("state left behind: %d instances, %d hosts", len(h.e.insts), len(h.e.hosts))
		}
	})
	t.Run("an announcement inside the second cancels it", func(t *testing.T) {
		h, r := discovered(t)
		h.goodbye(r)
		h.run(500 * time.Millisecond)
		h.announce(r)
		h.run(time.Minute)
		h.noEvents()
		if len(h.e.insts) != 1 {
			t.Error("the instance was dropped")
		}
	})
	t.Run("goodbye of an unknown instance is ignored", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		h.goodbye(&responder{addr: devIP, svcs: []svc{oneService("Nobody")}})
		h.run(5 * time.Second)
		h.noEvents()
		if len(h.e.insts) != 0 {
			t.Error("a goodbye created an instance")
		}
	})
}

// The withdrawn address is not reported while it lingers for its second.
func TestWithdrawnAddressIsNotReportedWhileItLingers(t *testing.T) {
	h, r := discovered(t, withLanes(false, true))
	// A second address appears, then the first is withdrawn.
	s := r.svcs[0]
	s.addrs = []netip.Addr{devIP, netip.MustParseAddr("192.168.1.51")}
	r.svcs[0] = s
	h.announce(r)
	h.run(time.Second)
	if in := h.onlyEvent(Added); len(in.Addrs) != 2 {
		t.Fatalf("second address not reported: %+v", in)
	}
	_, _, _, addrs := s.records(0, true)
	gone := addrs[0]
	gone.ttl = 0
	h.injectMsgB(devSrc, message{response: true, answers: []record{gone}})
	h.run(300 * time.Millisecond) // well inside the 1 s grace
	in := h.onlyEvent(Added)
	if !slices.Equal(in.Addrs, []netip.Addr{netip.MustParseAddr("192.168.1.51")}) {
		t.Errorf("addresses after the withdrawal = %v", in.Addrs)
	}
}

// RFC 6762 section 10.2: an announcement with the cache-flush bit replaces the
// others of its name and type, except those received in the last second.
func TestCacheFlush(t *testing.T) {
	newAddr := netip.MustParseAddr("192.168.1.77")
	flushOf := func(a netip.Addr, flush bool) message {
		return message{response: true, answers: []record{{name: name{"emm", "local"}, typ: typeA, ttl: hostTTL, flush: flush, addr: a}}}
	}

	t.Run("replaces an older address", func(t *testing.T) {
		h, _ := discovered(t, withLanes(false, true))
		h.run(5 * time.Second)
		h.injectMsgB(devSrc, flushOf(newAddr, true))
		h.run(2 * time.Second)
		in := h.onlyEvent(Added)
		if !slices.Equal(in.Addrs, []netip.Addr{newAddr}) {
			t.Errorf("addresses = %v, want only the new one", in.Addrs)
		}
	})
	t.Run("without the bit the old address is kept", func(t *testing.T) {
		h, _ := discovered(t, withLanes(false, true))
		h.run(5 * time.Second)
		h.injectMsgB(devSrc, flushOf(newAddr, false))
		h.run(2 * time.Second)
		in := h.onlyEvent(Added)
		if !slices.Equal(in.Addrs, []netip.Addr{devIP, newAddr}) {
			t.Errorf("addresses = %v, want both", in.Addrs)
		}
	})
	t.Run("records received in the last second survive", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		s := oneService("Digitakt")
		ptr, srv, txt, addrs := s.records(0, true)
		h.injectMsgB(devSrc, message{response: true, answers: append([]record{ptr, srv, txt}, addrs...)})
		h.run(400 * time.Millisecond)
		h.injectMsgB(devSrc, flushOf(newAddr, true)) // 400 ms after the first: inside the same batch window
		h.run(3 * time.Second)
		in := h.drain()
		last := in[len(in)-1].Instance
		if !slices.Equal(last.Addrs, []netip.Addr{devIP, newAddr}) {
			t.Errorf("addresses = %v, want both (the old one is under a second old)", last.Addrs)
		}
	})
	t.Run("flush on one interface leaves the other interface's address alone", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		wlan := mkIface(3, "wlan0", "10.0.0.5/24")
		h.setIfaces(ethA, wlan)
		s := oneService("Digitakt")
		s.addrs = []netip.Addr{devIP, netip.MustParseAddr("10.0.0.50")}
		ptr, srv, txt, addrs := s.records(0, true)
		h.injectMsgB(devSrc, message{response: true, answers: []record{ptr, srv, txt, addrs[0]}})
		h.injectMsgB("10.0.0.50:5353", message{response: true, answers: []record{ptr, srv, txt, addrs[1]}})
		h.run(10 * time.Second)
		h.drain()
		// The wired link re-announces its own address (flush bit): the Wi-Fi address must stay.
		h.injectMsgB(devSrc, message{response: true, answers: []record{addrs[0]}})
		h.run(3 * time.Second)
		for _, e := range h.drain() {
			if len(e.Instance.Addrs) != 2 {
				t.Errorf("a flush on eth0 dropped an address learned on wlan0: %v", e.Instance.Addrs)
			}
		}
	})
}

// Records run out. With nobody answering, everything announced with a short TTL
// disappears when the TTL does, and the instance is reported Removed.
func TestRecordsExpire(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	s := oneService("Digitakt")
	ptr, srv, txt, addrs := s.records(0, true)
	for _, rr := range []*record{&ptr, &srv, &txt, &addrs[0]} {
		rr.ttl = 30
	}
	h.injectMsgB(devSrc, message{response: true, answers: append([]record{ptr, srv, txt}, addrs...)})
	h.run(29 * time.Second)
	if names(h.drain(), Removed) != nil {
		t.Fatal("removed before its TTL ran out")
	}
	h.run(time.Second + time.Millisecond)
	if got := names(h.drain(), Removed); !slices.Equal(got, []string{"Digitakt"}) {
		t.Errorf("Removed = %q at the end of the TTL", got)
	}
}

// A host whose address record expires (the PTR is long-lived) while its
// responder has gone quiet is reported Removed after the grace period, since an
// instance without an address cannot be dialled.
func TestAddressExpiryRemovesAfterGrace(t *testing.T) {
	h, r := discovered(t, withLanes(false, true))
	h.segment[2] = nil // the host stops answering queries
	var exp time.Time
	for _, m := range h.e.hosts["\x03emm\x05local"].addrs {
		exp = m.expires
	}
	if exp.IsZero() {
		t.Fatal("setup: no address record")
	}
	h.run(exp.Sub(h.now) - time.Millisecond)
	h.noEvents() // still believed
	h.run(time.Millisecond + 9*time.Second + 900*time.Millisecond)
	h.noEvents() // the PTR (75 min) is still believed; the grace period is running
	h.run(200 * time.Millisecond)
	if got := names(h.drain(), Removed); !slices.Equal(got, []string{"Digitakt"}) {
		t.Errorf("Removed = %q, want Digitakt once the address was gone for 10 s", got)
	}
	// And when the host comes back it is reported again.
	h.announce(r)
	h.run(time.Second)
	if in := h.onlyEvent(Added); in.Name != "Digitakt" {
		t.Errorf("%+v", in)
	}
}

// The instance recovers on its own if the missing record is answered in time.
func TestLostInstanceRecoversWithoutAFlap(t *testing.T) {
	h, _ := discovered(t, withLanes(false, true))
	// The SRV record is withdrawn; the host still answers queries for it.
	s := oneService("Digitakt")
	_, srv, _, _ := s.records(0, true)
	srv.ttl = 0
	h.injectMsgB(devSrc, message{response: true, answers: []record{srv}})
	h.run(30 * time.Second)
	// Avahi-style responder answers SRV queries from then on, so it was refetched and nothing flapped.
	for _, e := range h.drain() {
		if e.Kind == Removed {
			t.Errorf("instance flapped: %+v", e)
		}
	}
	if !hasQuestion(h.sentOn(laneB, 2), instanceName("Digitakt"), typeSRV) {
		t.Error("the vanished SRV record was never asked for")
	}
}

// announceWithTTL delivers a full announcement of Digitakt with every record
// at the given TTL.
func announceWithTTL(h *harness, ttl uint32) {
	s := oneService("Digitakt")
	ptr, srv, txt, addrs := s.records(0, true)
	all := append([]record{ptr, srv, txt}, addrs...)
	for i := range all {
		all[i].ttl = ttl
	}
	h.injectMsgB(devSrc, message{response: true, answers: all})
}

// calm lets the scheduled browse queries back off for a while and then pushes
// the next one far away, so that after it only refresh queries appear.
func calm(h *harness) {
	h.run(10 * time.Minute)
	h.e.ifs[2].bNext = h.now.Add(1000 * time.Hour)
	h.h.sent = nil
}

// RFC 6762 section 5.2: records with a genuine TTL are re-queried at 80, 85, 90
// and 95 percent of it. An answer ends the sequence; silence ends in expiry.
func TestRefreshAt80Percent(t *testing.T) {
	t.Run("silence: four refreshes then expiry", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		calm(h)
		announceWithTTL(h, 1000)
		start := h.now
		h.run(1010 * time.Second)
		var refreshes []time.Duration
		for _, q := range h.h.sent {
			if hasQuestion([]sentPkt{q}, svcLabels, typePTR) {
				refreshes = append(refreshes, q.at.Sub(start))
				if len(q.msg.answers) != 0 {
					t.Errorf("a refresh query lists known answers although its PTR is under half-life: %+v", q.msg.answers)
				}
			}
		}
		if len(refreshes) != 4 {
			t.Fatalf("PTR refresh queries at %v, want four", refreshes)
		}
		for i, frac := range []float64{0.80, 0.85, 0.90, 0.95} {
			lo := time.Duration(frac * 1000 * float64(time.Second))
			hi := lo + 20*time.Second // up to 2% of the TTL as jitter
			if refreshes[i] < lo || refreshes[i] > hi {
				t.Errorf("refresh %d at %v, want within [%v, %v]", i+1, refreshes[i], lo, hi)
			}
		}
		if !hasQuestion(h.sentOn(laneB, 2), instanceName("Digitakt"), typeSRV) || !hasQuestion(h.sentOn(laneB, 2), name{"emm", "local"}, typeA) {
			t.Error("SRV and A records were not refreshed")
		}
		if got := names(h.drain(), Removed); !slices.Equal(got, []string{"Digitakt"}) {
			t.Errorf("Removed = %q after the TTL ran out unanswered", got)
		}
	})
	t.Run("an answer restarts the cycle", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		calm(h)
		announceWithTTL(h, 1000)
		h.run(1100 * time.Millisecond)
		h.drain()
		h.run(850 * time.Second) // past the first refresh point
		if !hasQuestion(h.h.sent, svcLabels, typePTR) {
			t.Fatal("no refresh at 80%")
		}
		h.h.sent = nil
		announceWithTTL(h, 1000) // the host answers
		h.run(700 * time.Second)
		if hasQuestion(h.h.sent, svcLabels, typePTR) {
			t.Error("refreshed again although the records had just been renewed")
		}
		h.noEvents()
	})
}

// Lane-A replies carry a TTL of at most 10 s whatever the announcer said, so a
// record known only from there is held for three poll intervals instead: the
// next poll confirms it, and a host that dies silently is gone after three
// missed polls (the third poll's reply may still take up to the reply window to
// arrive, so the hold is three intervals plus that window).
func TestLaneARecordsAreHeldForThreePolls(t *testing.T) {
	h := newHarness(t, withLanes(true, false))
	r := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}
	h.segment[2] = []*responder{r}
	h.setIfaces(ethA)
	h.run(5 * time.Minute) // the poll gap has reached its 30 s ceiling
	if got := names(h.drain(), Added); len(got) != 1 {
		t.Fatalf("setup: Added = %q, the 10 s TTL must not have made it flap", got)
	}
	ifc := h.e.ifs[2]
	if ifc.aGap != 30*time.Second {
		t.Fatalf("poll gap = %v", ifc.aGap)
	}

	// Let one more poll be answered, then the host dies.
	h.run(ifc.aNext.Sub(h.now) + 10*time.Millisecond)
	h.segment[2] = nil
	m := h.e.insts["digitakt"].seen[2]
	polled := ifc.aNext.Add(-ifc.aGap)
	// The reply arrived 1 ms after the poll (the fake network's latency).
	if got, want := m.expires.Sub(polled), 3*30*time.Second+h.e.t.idWindow+time.Millisecond; got != want {
		t.Errorf("hold after the last answered poll = %v, want 3 x 30 s plus the reply window (%v)", got, want)
	}
	if m.real {
		t.Error("a lane-A TTL was taken for a genuine one")
	}
	h.run(m.expires.Sub(h.now) - time.Millisecond)
	h.noEvents() // far longer than the 10 s the reply claimed
	h.run(2 * time.Millisecond)
	if got := names(h.drain(), Removed); !slices.Equal(got, []string{"Digitakt"}) {
		t.Errorf("Removed = %q once three polls went unanswered", got)
	}
}

// A genuine TTL learned on lane B is not cut short by a lane-A confirmation.
func TestLaneAConfirmationDoesNotShortenAGenuineTTL(t *testing.T) {
	h, r := discovered(t)
	m := h.e.insts["digitakt"].seen[2]
	if !m.real {
		t.Fatal("setup: the lane B reply should have given a genuine TTL")
	}
	want := m.expires
	// A legacy reply with its 10 s cap arrives, answering a poll we really sent.
	h.segment[2] = nil
	h.run(time.Minute)
	var id uint16
	for id = range h.e.ifs[2].ids {
	}
	q := message{id: id, questions: []question{{name: svcLabels, typ: typePTR}}}
	qb, _ := q.encode()
	for _, rep := range r.answer(qb, true) {
		h.injectA(2, devSrc, rep.pkt)
	}
	if !m.expires.Equal(want) {
		t.Errorf("expiry moved from %v to %v: a capped TTL changed a genuine one", want, m.expires)
	}
}
