package mdns

import (
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"
)

var (
	wiredIP = netip.MustParseAddr("192.168.1.199")
	wifiIP  = netip.MustParseAddr("192.168.1.200")
)

func addrRec(a netip.Addr, flush bool) record {
	return record{name: name{"emm", "local"}, typ: typeA, ttl: hostTTL, flush: flush, addr: a}
}

// dualHomed brings up one instance on a host with two NICs on one subnet, the
// way the real Mainframe Pi is: each NIC multicasts its own address from its own
// address, with the cache-flush bit. Everything is drained and 30 s have passed.
func dualHomed(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	s := oneService("Digitakt")
	ptr, srv, txt, _ := s.records(0, true)
	for _, ip := range []netip.Addr{wiredIP, wifiIP} {
		h.injectMsgB(netip.AddrPortFrom(ip, 5353).String(), message{response: true, answers: []record{ptr, srv, txt, addrRec(ip, true)}})
	}
	h.run(30 * time.Second)
	in := h.onlyEvent(Added)
	if !slices.Equal(in.Addrs, []netip.Addr{wiredIP, wifiIP}) {
		t.Fatalf("setup: addresses %v", in.Addrs)
	}
	return h
}

// RFC 6762 section 10.2 lets a cache-flush announcement replace the other
// addresses of the name, which is right for one host announcing for itself. The
// two NICs of a multi-homed host on one subnet each flush the name's A records
// from their own source address, though, and the other NIC's record is not
// outdated: the address list must not flap, whatever the spacing and order of
// the two announcements.
func TestCacheFlushOfASiblingNICDoesNotDropItsAddress(t *testing.T) {
	for _, gap := range []time.Duration{300 * time.Millisecond, 900 * time.Millisecond, 1500 * time.Millisecond, 4 * time.Second} {
		for _, wiredFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("gap %v wired first %v", gap, wiredFirst), func(t *testing.T) {
				h := dualHomed(t)
				first, second := wiredIP, wifiIP
				if !wiredFirst {
					first, second = wifiIP, wiredIP
				}
				// A refresh round: both NICs answer, spaced apart.
				h.injectMsgB(netip.AddrPortFrom(first, 5353).String(), message{response: true, answers: []record{addrRec(first, true)}})
				h.run(gap)
				h.injectMsgB(netip.AddrPortFrom(second, 5353).String(), message{response: true, answers: []record{addrRec(second, true)}})
				h.run(10 * time.Second)
				h.noEvents()
				if got := len(h.e.hosts["\x03emm\x05local"].addrs); got != 2 {
					t.Errorf("%d addresses cached, want both", got)
				}
			})
		}
	}

	t.Run("one NIC's multicast is lost but it answers the verification query", func(t *testing.T) {
		h := dualHomed(t)
		// Only the Wi-Fi NIC's announcement arrives. Both NICs answer questions.
		mk := func(ip netip.Addr) *responder {
			s := oneService("Digitakt")
			s.addrs = []netip.Addr{ip}
			return &responder{p: avahiStyle, addr: ip, svcs: []svc{s}}
		}
		h.segment[2] = []*responder{mk(wiredIP), mk(wifiIP)}
		h.injectMsgB(netip.AddrPortFrom(wifiIP, 5353).String(), message{response: true, answers: []record{addrRec(wifiIP, true)}})
		h.run(30 * time.Second)
		h.noEvents()
		if !hasQuestion(h.h.sent, name{"emm", "local"}, typeA) {
			t.Error("the address that was flushed by another source was never asked for")
		}
	})
}

// A host that is renumbered without a goodbye announces its new address with the
// flush bit from the new address; the old one must still go, within a bounded
// time that the record's own deadline sets: at the end of its TTL, or, when its
// last announcement is already more than half spent, a window (30 s, long enough
// for the late answer of a slow NIC) after the flush.
func TestRenumberedHostLosesItsOldAddress(t *testing.T) {
	newIP := netip.MustParseAddr("192.168.1.51") // the old address is devIP, 192.168.1.50
	for _, tc := range []struct {
		what       string
		wait       time.Duration // how long after the setup the host is renumbered
		goneBy     time.Duration // how long after the renumbering the old address must be gone
		stayFor    time.Duration // and what must still be there
		responders []bool
	}{
		{"young record: its TTL decides", 20 * time.Second, 105 * time.Second, 0, []bool{true}}, // (without an answering host the whole instance ends with its SRV record)
		{"old record: more than half spent", 70 * time.Second, 35 * time.Second, 25 * time.Second, []bool{false, true}},
	} {
		for _, withResponder := range tc.responders {
			t.Run(fmt.Sprintf("%s, responder answers %v", tc.what, withResponder), func(t *testing.T) {
				h, r := discovered(t, withLanes(false, true))
				h.run(tc.wait - 10*time.Second) // the old address was last heard a good while ago
				h.drain()
				s := r.svcs[0]
				s.addrs = []netip.Addr{newIP}
				r.svcs[0] = s
				r.addr = newIP
				if withResponder {
					h.segment[2] = []*responder{r}
				} else {
					h.segment[2] = nil
				}
				renumbered := h.now
				h.injectMsgB(netip.AddrPortFrom(newIP, 5353).String(), message{response: true, answers: []record{addrRec(newIP, true)}})
				last := func() Instance {
					var in Instance
					for _, e := range h.drain() {
						in = e.Instance
					}
					return in
				}
				if tc.stayFor > 0 {
					h.run(tc.stayFor)
					if in := last(); in.Name != "" && !slices.Contains(in.Addrs, devIP) {
						t.Errorf("the old address was dropped %v after the flush, before the verification window was over: %v", tc.stayFor, in.Addrs)
					}
				}
				h.run(renumbered.Add(tc.goneBy).Sub(h.now))
				if in := last(); in.Name != "" && !slices.Equal(in.Addrs, []netip.Addr{newIP}) {
					t.Errorf("addresses %v, %v after the renumbering, want only %v", in.Addrs, tc.goneBy, newIP)
				}
				if got := h.e.hosts["\x03emm\x05local"].addrs; len(got) != 1 || got[newIP] == nil {
					t.Errorf("cached addresses %v, want only %v", got, newIP)
				}
			})
		}
	}
	t.Run("an address heard from the same source is still flushed at once", func(t *testing.T) {
		h, _ := discovered(t, withLanes(false, true))
		h.run(5 * time.Second)
		h.drain()
		h.injectMsgB(devSrc, message{response: true, answers: []record{addrRec(netip.MustParseAddr("192.168.1.77"), true)}})
		h.run(2 * time.Second)
		in := h.onlyEvent(Added)
		if !slices.Equal(in.Addrs, []netip.Addr{netip.MustParseAddr("192.168.1.77")}) {
			t.Errorf("addresses %v", in.Addrs)
		}
	})
}

// A stranger cannot withdraw a host's address by announcing another one with
// the flush bit: the host answers the verification query and keeps its address.
func TestForgedFlushIsAnsweredByTheRealHost(t *testing.T) {
	h, r := discovered(t, withLanes(false, true))
	h.run(20 * time.Second)
	h.drain()
	_ = r
	h.injectMsgB("192.168.1.99:5353", message{response: true, answers: []record{addrRec(netip.MustParseAddr("192.168.1.66"), true)}})
	h.run(30 * time.Second)
	for _, e := range h.drain() {
		if !slices.Contains(e.Instance.Addrs, devIP) {
			t.Errorf("the real address was dropped: %+v", e.Instance.Addrs)
		}
	}
}

// pi stands for the real Mainframe: one host, two NICs on one subnet, each
// answering for its own address from its own address. The Wi-Fi NIC answers late
// (measured on the real LAN: 0.1 s, 2.8 s, 4.5 s, 14.8 s, 17.6 s after the wired
// one, on lane A and lane B alike).
func pi(late time.Duration) (wired, wifi *responder) {
	mk := func(ip netip.Addr) *responder {
		s := oneService("Digitakt")
		s.addrs = []netip.Addr{ip}
		return &responder{p: avahiStyle, addr: ip, svcs: []svc{s}}
	}
	wired, wifi = mk(wiredIP), mk(wifiIP)
	wifi.delay = late
	return wired, wifi
}

// The address list of the dual-homed Mainframe must not flap, whatever the
// second NIC's lateness: it asks nothing of the record's own deadline, and the
// late answer to the verification question is accepted.
func TestDualHomedHostWithALateSecondNICDoesNotFlap(t *testing.T) {
	lates := []time.Duration{100 * time.Millisecond, 2800 * time.Millisecond, 4500 * time.Millisecond, 14800 * time.Millisecond, 17600 * time.Millisecond}
	for _, lanes := range [][2]bool{{true, true}, {false, true}} {
		for _, late := range lates {
			t.Run(fmt.Sprintf("lanes %v late %v", map[bool]string{true: "AB", false: "B"}[lanes[0]], late), func(t *testing.T) {
				h := newHarness(t, withLanes(lanes[0], lanes[1]))
				wired, wifi := pi(late)
				h.segment[2] = []*responder{wired, wifi}
				h.setIfaces(ethA)
				h.announce(wired)
				for _, p := range wifi.announce() { // the Wi-Fi NIC's announcement is as late as its answers
					h.deliverAt(h.now.Add(late), laneB, 0, netip.AddrPortFrom(wifiIP, 5353), p)
				}
				h.run(time.Minute)
				h.drain()
				for i := 0; i < 10; i++ {
					h.run(time.Minute)
					if evs := h.drain(); len(evs) != 0 {
						t.Fatalf("at %v: events %v: %v", h.at(), kinds(evs), evs[len(evs)-1].Instance.Addrs)
					}
				}
				if got := len(h.e.hosts["\x03emm\x05local"].addrs); got != 2 {
					t.Errorf("%d addresses cached after ten minutes, want both", got)
				}
				for id, at := range h.e.ifs[2].ids {
					if h.now.Sub(at) > h.e.t.idWindow {
						t.Errorf("query ID %d outlived the reply window", id)
					}
				}
			})
		}
	}
}

// The same with the second NIC's lateness varying from question to question, as
// it does on the real LAN: the answers to successive questions came 0.1, 2.8,
// 4.5, 14.8 and 17.6 s late, in no particular order.
func TestDualHomedHostWhoseSecondNICIsLateByVaryingAmounts(t *testing.T) {
	delays := []time.Duration{100 * time.Millisecond, 2800 * time.Millisecond, 4500 * time.Millisecond, 14800 * time.Millisecond, 17600 * time.Millisecond}
	for shift := 0; shift < len(delays); shift++ {
		for _, lanes := range [][2]bool{{true, true}, {false, true}} {
			t.Run(fmt.Sprintf("lanes %v order %d", map[bool]string{true: "AB", false: "B"}[lanes[0]], shift), func(t *testing.T) {
				h := newHarness(t, withLanes(lanes[0], lanes[1]))
				wired, wifi := pi(0)
				wifi.delays = append(slices.Clone(delays[shift:]), delays[:shift]...)
				h.segment[2] = []*responder{wired, wifi}
				h.setIfaces(ethA)
				h.announce(wired)
				h.announce(wifi)
				h.run(time.Minute)
				h.drain()
				for i := 0; i < 30; i++ {
					h.run(time.Minute)
					if evs := h.drain(); len(evs) != 0 {
						t.Fatalf("at %v: events %v: %v", h.at(), kinds(evs), evs[len(evs)-1].Instance.Addrs)
					}
				}
			})
		}
	}
}

// Late answers are accepted for 30 s: lane-A replies of the slow NIC arrived 17.6
// s after the question on the real LAN.
func TestLateLaneAReplyIsAccepted(t *testing.T) {
	h := newHarness(t, withLanes(true, false))
	_, wifi := pi(17600 * time.Millisecond)
	h.segment[2] = []*responder{wifi}
	h.setIfaces(ethA)
	h.run(time.Minute)
	if got := names(h.drain(), Added); len(got) != 1 {
		t.Errorf("Added = %q: a reply 17.6 s after its question was refused", got)
	}
	if st := h.e.snapshotStats(); st.Rejected != 0 {
		t.Errorf("%d replies rejected as not answering a recent query", st.Rejected)
	}
}

// A longer reply window must not let a busy, legitimate network run into the
// bound on outstanding lane-A query IDs, which silently stops lane A from
// sending (and a poll is what keeps lane-A records alive). The Mainframe's 18
// endpoints over ten minutes, refresh rounds included, stay well inside it.
func TestOutstandingQueryIDsStayWellBelowTheCap(t *testing.T) {
	h := newHarness(t, withLanes(true, true))
	var svcs []svc
	for i := 0; i < 18; i++ {
		s := oneService(fmt.Sprintf("Endpoint %02d", i))
		s.port = uint16(5004 + 2*i)
		svcs = append(svcs, s)
	}
	h.segment[2] = []*responder{{p: avahiStyle, addr: devIP, svcs: svcs}}
	h.setIfaces(ethA)
	most := 0
	for i := 0; i < 6000; i++ {
		h.run(100 * time.Millisecond)
		most = max(most, len(h.e.ifs[2].ids))
	}
	if got := len(names(h.drain(), Added)); got < 18 {
		t.Fatalf("setup: %d of 18 reported", got)
	}
	if most > maxOutIDs/4 {
		t.Errorf("up to %d query IDs outstanding at once, the cap is %d", most, maxOutIDs)
	}
	t.Logf("most outstanding IDs: %d (cap %d)", most, maxOutIDs)
}

// The sibling rule: a flush from another source puts an address that has not been
// heard from for a while in doubt, and cuts it to a window long enough for a slow
// NIC to answer, whichever lane last confirmed it (an address that lane A had
// confirmed used to be exempt, and kept a renumbered host's old address for up to
// 15 minutes: the old TestSiblingKeptAliveByLaneAIsNotCut asserted that); a live
// sibling answers the question the flush causes, however late, and is believed
// again.
func TestSiblingConfirmedByLaneAIsCutAndSurvivesByAnswering(t *testing.T) {
	for _, late := range []time.Duration{100 * time.Millisecond, 4500 * time.Millisecond, 17600 * time.Millisecond} {
		t.Run(fmt.Sprintf("late %v", late), func(t *testing.T) {
			h := newHarness(t, withLanes(true, true)) // lane A is what confirms the sibling
			wired, wifi := pi(late)
			h.segment[2] = []*responder{wired, wifi}
			h.setIfaces(ethA)
			h.announce(wired)
			for _, p := range wifi.announce() {
				h.deliverAt(h.now.Add(late), laneB, 0, netip.AddrPortFrom(wifiIP, 5353), p)
			}
			h.run(3 * time.Minute)
			h.drain()
			m := h.e.hosts["\x03emm\x05local"].addrs[wifiIP]
			if m == nil || !m.real {
				t.Fatal("setup: no lane-B record for the Wi-Fi address")
			}
			// Make the Wi-Fi record "more than half spent, last confirmed by lane A": its last
			// genuine announcement is old, a poll reply is not.
			m.stamp = h.now.Add(-70 * time.Second)
			m.rx = h.now.Add(-20 * time.Second)
			m.expires = h.now.Add(15 * time.Minute) // what lane A's hold had made of it
			// The wired NIC flushes (the answer to a refresh round).
			h.injectMsgB(netip.AddrPortFrom(wiredIP, 5353).String(), message{response: true, answers: []record{addrRec(wiredIP, true)}})
			if got, limit := m.expires.Sub(h.now), h.e.t.idWindow; got > limit {
				t.Errorf("the lane-A-confirmed sibling's expiry is %v away after the flush, want it cut to %v", got, limit)
			}
			// The Wi-Fi NIC answers the question within its lateness, and is believed again.
			h.run(time.Minute)
			if evs := h.drain(); len(evs) != 0 {
				t.Errorf("events %v: the live sibling was dropped", kinds(evs))
			}
			if got := curAddrs(h, "digitakt"); !slices.Equal(got, []netip.Addr{wiredIP, wifiIP}) {
				t.Errorf("addresses %v after the sibling answered", got)
			}
		})
	}
}
