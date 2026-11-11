package mdns

import (
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"
)

// A legacy-unicast (lane A) reply is believed as an answer to a query we sent,
// whatever the time it reaches us: the lane-A and lane-B sockets are read by
// different goroutines, so a reply generated before a service was withdrawn can
// be handled after the goodbye, or it can be up to 30 s late. Such a reply says
// the service was there when the responder wrote it, which is not news. It must
// not bring back what the goodbye took away (it held the record for the whole of
// lane A's hold: 15.5 minutes once lane B is healthy, and nothing reported the
// instance gone meanwhile).

// threeDevices is an Avahi-style host with three endpoints, as the L6 is.
func threeDevices(p personality) *responder {
	r := &responder{p: p, addr: devIP}
	for i, n := range []string{"Dev A", "Dev B", "Dev C"} {
		s := oneService(n)
		s.port = uint16(5004 + 2*i)
		r.svcs = append(r.svcs, s)
	}
	return r
}

// withdraw is the goodbye of one service: its PTR, SRV and TXT records with TTL 0,
// the host's address records left alone (other services still use them).
func withdraw(t *testing.T, r *responder, i int) []byte {
	t.Helper()
	ptr, srv, txt, _ := r.svcs[i].records(0, true)
	recs := []record{ptr, srv, txt}
	for k := range recs {
		recs[k].ttl = 0
	}
	return mustEncode(t, message{response: true, answers: recs})
}

// curAddrs is what the cache holds as the addresses of an instance now.
func curAddrs(h *harness, key string) []netip.Addr {
	in := h.e.insts[key]
	if in == nil {
		return nil
	}
	snap, ok := h.e.snapshot(in, h.now, time.Time{})
	if !ok {
		return nil
	}
	return snap.Addrs
}

// lastPTRQuestion returns the latest datagram on a lane of interface 2 after index
// from that asks for the browsed service's PTR records.
func lastPTRQuestion(t *testing.T, h *harness, lane laneID, from int) sentPkt {
	t.Helper()
	var q sentPkt
	for _, sp := range h.h.sent[from:] {
		if sp.lane == lane && sp.idx == 2 && hasQuestion([]sentPkt{sp}, svcLabels, typePTR) {
			q = sp
		}
	}
	if q.pkt == nil {
		t.Fatal("no PTR question was sent")
	}
	return q
}

// repliesTo answers a query datagram the way the responder does over legacy unicast.
func repliesTo(t *testing.T, r *responder, q sentPkt) []byte {
	t.Helper()
	reps := r.answer(q.pkt, true)
	if len(reps) != 1 {
		t.Fatalf("%d replies", len(reps))
	}
	return reps[0].pkt
}

func TestLaneAReplyThatPredatesAGoodbyeDoesNotBringTheInstanceBack(t *testing.T) {
	type variant struct {
		what   string
		lanes  [2]bool
		viaB   bool // the instances were first heard on lane B (their TTLs are genuine); else lane A alone
		uptime time.Duration
		gap    time.Duration // time between the reply's query being answered and the goodbyes being handled
	}
	var variants []variant
	for _, lanes := range [][2]bool{{true, true}, {true, false}} {
		for _, viaB := range []bool{true, false} {
			if viaB && !lanes[1] {
				continue
			}
			for _, up := range []time.Duration{20 * time.Second, 3 * time.Minute, 20 * time.Minute} {
				for _, gap := range []time.Duration{0, 50 * time.Microsecond} {
					variants = append(variants, variant{fmt.Sprintf("lanes A=%v B=%v viaB=%v up %v gap %v", lanes[0], lanes[1], viaB, up, gap), lanes, viaB, up, gap})
				}
			}
		}
	}
	for _, v := range variants {
		t.Run(v.what, func(t *testing.T) {
			h := newHarness(t, withLanes(v.lanes[0], v.lanes[1]))
			r := threeDevices(appleStyle) // (not cut at 512 bytes: the reply must list all three)
			h.segment[2] = []*responder{r}
			h.setIfaces(ethA)
			if v.viaB {
				h.announce(r)
			} else {
				h.deafB = true
			}
			h.run(v.uptime)
			if got := names(h.drain(), Added); len(got) != 3 {
				t.Fatalf("setup: Added = %q", got)
			}
			gb := [][]byte{withdraw(t, r, 0), withdraw(t, r, 1), withdraw(t, r, 2)}
			remaining := &responder{p: r.p, addr: r.addr, svcs: slices.Clone(r.svcs[1:])}
			h.segment[2] = nil // the host is going away, all of it

			// Dev A's goodbye reaches us first and makes us ask for the PTR records.
			from := len(h.h.sent)
			h.injectB(devSrc, gb[0])
			q := lastPTRQuestion(t, h, laneA, from)
			// The host answered that question (and only it) before it withdrew Dev B
			// and Dev C a moment later: the reply lists them as alive.
			reply := repliesTo(t, remaining, q)
			if m, _ := decode(reply); len(m.records()) < 6 {
				t.Fatalf("setup: the reply has %d records", len(m.records()))
			}
			// The goodbyes of Dev B and C are handled before the reply is.
			h.injectB(devSrc, gb[1])
			h.injectB(devSrc, gb[2])
			if v.gap > 0 {
				h.run(v.gap)
			}
			h.injectA(2, devSrc, reply)

			h.run(3 * time.Second)
			if got, want := names(h.drain(), Removed), []string{"Dev A", "Dev B", "Dev C"}; !slices.Equal(got, want) {
				t.Errorf("Removed = %q, want %q: the late reply revived what was withdrawn", got, want)
			}
			h.run(20 * time.Minute)
			if evs := h.drain(); len(evs) != 0 {
				t.Errorf("%d events afterwards: %v", len(evs), kinds(evs))
			}
			if n := len(h.e.insts); n != 0 {
				t.Errorf("%d instances left: %v", n, instKeys(h))
			}
		})
	}
}

func instKeys(h *harness) []string {
	var out []string
	for k := range h.e.insts {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// The same when the instance has already been deleted by the time the reply is
// handled: a reply 15 s late (the second NIC of the real Pi was up to 18 s late)
// that lists a service withdrawn meanwhile must not create it again.
func TestLateLaneAReplyDoesNotRecreateAnInstanceThatWasWithdrawn(t *testing.T) {
	for _, lanes := range [][2]bool{{true, true}, {true, false}} {
		t.Run(fmt.Sprintf("lanes A=%v B=%v", lanes[0], lanes[1]), func(t *testing.T) {
			h := newHarness(t, withLanes(lanes[0], lanes[1]))
			r := threeDevices(appleStyle)
			r.delay = 15 * time.Second
			h.segment[2] = []*responder{r}
			h.setIfaces(ethA)
			h.run(2 * time.Minute)
			if got := names(h.drain(), Added); len(got) != 3 {
				t.Fatalf("setup: Added = %q", got)
			}
			// A poll goes out; its reply, which lists everything, takes 15 s.
			ifc := h.e.ifs[2]
			h.run(ifc.aNext.Sub(h.now) + 10*time.Millisecond)
			h.run(time.Second)
			// Dev B is unplugged a second after the question was asked.
			gb := withdraw(t, r, 1)
			r.svcs = slices.Delete(slices.Clone(r.svcs), 1, 2)
			h.injectB(devSrc, gb)
			h.run(2 * time.Second)
			if got := names(h.drain(), Removed); !slices.Equal(got, []string{"Dev B"}) {
				t.Fatalf("setup: Removed = %q", got)
			}
			if h.e.insts["dev b"] != nil {
				t.Fatal("setup: the withdrawn instance is still held")
			}
			h.run(30 * time.Second) // the late reply arrives
			if got := names(h.drain(), Added); len(got) != 0 {
				t.Errorf("Added = %q: a reply older than the goodbye recreated the instance", got)
			}
			h.run(20 * time.Minute)
			if evs := h.drain(); len(evs) != 0 {
				t.Errorf("%v", kinds(evs))
			}
		})
	}
}

// What must still revive: a second responder that answers the question we put
// after the goodbye. Only replies to older questions are discounted, so the
// rescue of RFC 6762 section 10.1 works, for the instance withdrawn first and for
// ones withdrawn while the answers were on their way.
func TestAnotherResponderStillRescuesAfterTheFix(t *testing.T) {
	second := netip.MustParseAddr("192.168.1.51")
	mk := func(ip netip.Addr, labels ...string) *responder {
		r := &responder{p: appleStyle, addr: ip}
		for i, n := range labels {
			s := oneService(n)
			s.port = uint16(5004 + 2*i)
			s.addrs = []netip.Addr{ip}
			r.svcs = append(r.svcs, s)
		}
		return r
	}
	for _, lanes := range [][2]bool{{true, true}, {true, false}} {
		t.Run(fmt.Sprintf("lanes A=%v B=%v", lanes[0], lanes[1]), func(t *testing.T) {
			h := newHarness(t, withLanes(lanes[0], lanes[1]))
			first, other := mk(devIP, "Dev A", "Dev B"), mk(second, "Dev A", "Dev B")
			h.segment[2] = []*responder{first, other}
			h.setIfaces(ethA)
			if lanes[1] {
				h.announce(first)
				h.announce(other)
			}
			h.run(time.Minute)
			if got := names(h.drain(), Added); len(got) != 2 {
				t.Fatalf("setup: Added = %q", got)
			}
			gb := [][]byte{withdraw(t, first, 0), withdraw(t, first, 1)}
			h.segment[2] = []*responder{other} // the first one is gone; the other keeps answering
			from := len(h.h.sent)
			h.injectB(devSrc, gb[0]) // Dev A: asks the question Q1
			q1 := lastPTRQuestion(t, h, laneA, from)
			reply1 := repliesTo(t, other, q1) // lists Dev A and Dev B, both alive at the other host
			h.injectB(devSrc, gb[1])          // Dev B withdrawn while that answer is on its way: it asks Q2, which the harness answers
			h.injectA(2, "192.168.1.51:5353", reply1)
			h.run(3 * time.Second)
			if got := names(h.drain(), Removed); len(got) != 0 {
				t.Errorf("Removed = %q although another responder announces both", got)
			}
			if len(h.e.insts) != 2 {
				t.Errorf("%d instances held, want 2", len(h.e.insts))
			}
		})
	}
}

// A goodbye is per interface: a host on two links that withdraws a service on
// one of them has not withdrawn it on the other, and an old reply heard there
// still counts.
func TestWithdrawalOnOneInterfaceDoesNotDiscountRepliesOnAnother(t *testing.T) {
	ethB := mkIface(3, "eth1", "192.168.2.5/24")
	h := newHarness(t, withLanes(true, false))
	r1 := &responder{p: appleStyle, addr: devIP, svcs: []svc{oneService("Dev A")}}
	s2 := oneService("Dev A")
	s2.addrs = []netip.Addr{netip.MustParseAddr("192.168.2.50")}
	r2 := &responder{p: appleStyle, addr: netip.MustParseAddr("192.168.2.50"), svcs: []svc{s2}}
	h.segment[2] = []*responder{r1}
	h.segment[3] = []*responder{r2}
	h.setIfaces(ethA, ethB)
	h.run(time.Minute)
	if got := names(h.drain(), Added); len(got) == 0 {
		t.Fatal("setup: not found")
	}
	in := h.e.insts["dev a"]
	if in == nil || in.seen[2] == nil || in.seen[3] == nil {
		t.Fatalf("setup: the instance was not heard on both interfaces: %+v", in)
	}
	// A reply to a poll on interface 3 is generated; then the host's goodbye on interface 2 is handled; then the reply.
	h.run(h.e.ifs[3].aNext.Sub(h.now) + 10*time.Millisecond) // a poll on every interface goes out
	var q sentPkt
	for i := len(h.h.sent) - 1; i >= 0; i-- {
		if sp := h.h.sent[i]; sp.lane == laneA && sp.idx == 3 {
			q = sp
			break
		}
	}
	h.segment[3] = nil // nobody answers on its own any more
	reply := repliesTo(t, r2, q)
	before := in.seen[3].expires
	gb := withdraw(t, r1, 0)
	h.h.sent = nil
	h.injectB(devSrc, gb) // heard on interface 2 only
	h.run(time.Millisecond)
	h.injectA(3, "192.168.2.50:5353", reply)
	if !in.seen[3].expires.After(before) {
		t.Errorf("a lane-A reply on interface 3 was discounted because of a goodbye heard on interface 2")
	}
}

// An address that was withdrawn is not brought back by an older reply either,
// and neither is one that a cache-flush announcement replaced.
func TestOlderLaneAReplyDoesNotReviveAWithdrawnOrFlushedAddress(t *testing.T) {
	t.Run("goodbye of one NIC's address", func(t *testing.T) {
		h := newHarness(t, withLanes(true, true))
		wired, wifi := pi(0)
		h.segment[2] = []*responder{wired, wifi}
		h.setIfaces(ethA)
		h.announce(wired)
		h.announce(wifi)
		h.run(3 * time.Minute)
		in := h.drain()
		if len(in) == 0 || !slices.Equal(in[len(in)-1].Instance.Addrs, []netip.Addr{wiredIP, wifiIP}) {
			t.Fatalf("setup: %v", in)
		}
		ifc := h.e.ifs[2]
		h.run(ifc.aNext.Sub(h.now) + 10*time.Millisecond) // a poll goes out
		var q sentPkt
		for i := len(h.h.sent) - 1; i >= 0; i-- {
			if sp := h.h.sent[i]; sp.lane == laneA && sp.idx == 2 {
				q = sp
				break
			}
		}
		reply := repliesTo(t, wifi, q) // the Wi-Fi NIC's answer, written while it was still there
		h.segment[2] = []*responder{wired}
		for _, p := range wifi.goodbye() { // then it goes
			h.injectB(netip.AddrPortFrom(wifiIP, 5353).String(), p)
		}
		h.injectA(2, netip.AddrPortFrom(wifiIP, 5353).String(), reply)
		h.run(5 * time.Second)
		if got := curAddrs(h, "digitakt"); !slices.Equal(got, []netip.Addr{wiredIP}) {
			t.Errorf("addresses %v, want only the wired NIC's", got)
		}
		h.drain()
		h.run(20 * time.Minute)
		if evs := h.drain(); len(evs) != 0 {
			t.Errorf("events %v: the withdrawn address came back and was held", kinds(evs))
		}
		if got := curAddrs(h, "digitakt"); !slices.Equal(got, []netip.Addr{wiredIP}) {
			t.Errorf("addresses %v after 20 minutes, want only the wired NIC's", got)
		}
	})
	t.Run("an address replaced by a flush", func(t *testing.T) {
		h, r := discovered(t, withLanes(true, true))
		h.run(3 * time.Minute)
		h.drain()
		ifc := h.e.ifs[2]
		h.run(ifc.aNext.Sub(h.now) + 10*time.Millisecond)
		var q sentPkt
		for i := len(h.h.sent) - 1; i >= 0; i-- {
			if sp := h.h.sent[i]; sp.lane == laneA && sp.idx == 2 {
				q = sp
				break
			}
		}
		reply := repliesTo(t, r, q) // lists the old address
		h.segment[2] = nil
		h.run(5 * time.Second) // (an address heard within the last second is not flushed)
		newIP := netip.MustParseAddr("192.168.1.77")
		h.injectMsgB(devSrc, message{response: true, answers: []record{addrRec(newIP, true)}}) // the same host announces its new address, flush bit set
		h.injectA(2, devSrc, reply)
		h.run(5 * time.Second)
		if got := curAddrs(h, "digitakt"); !slices.Equal(got, []netip.Addr{newIP}) {
			t.Errorf("addresses %v, want only %v", got, newIP)
		}
	})
}

// A stranger can make as many withdrawals as it likes: what is remembered of them
// is bounded (the oldest go first), and so is what the bookkeeping holds on to.
func TestWithdrawalMemoryIsBounded(t *testing.T) {
	h := newHarness(t, withLanes(true, true))
	h.setIfaces(ethA)
	h.run(time.Second)
	for i := 0; i < 5000/80; i++ {
		var recs []record
		for j := 0; j < 80; j++ {
			recs = append(recs, record{name: svcLabels, typ: typePTR, ttl: 0, ptr: instanceName(fmt.Sprintf("Gone %d-%d", i, j))})
		}
		h.injectMsgB("192.168.1.99:5353", message{response: true, answers: recs})
	}
	if n := len(h.e.wd); n > maxWithdrawn || n == 0 {
		t.Errorf("%d withdrawals remembered, want 1..%d", n, maxWithdrawn)
	}
	if n := len(h.e.wdQ); n > maxWithdrawn {
		t.Errorf("the queue of withdrawals holds %d entries, the bound is %d", n, maxWithdrawn)
	}
	// The same name withdrawn over and over takes one place in the map, and the
	// queue still does not grow.
	for i := 0; i < 5000; i++ {
		h.injectMsgB("192.168.1.99:5353", message{response: true, answers: []record{{name: svcLabels, typ: typePTR, ttl: 0, ptr: instanceName("Same")}}})
	}
	if n := len(h.e.wdQ); n > maxWithdrawn {
		t.Errorf("the queue of withdrawals holds %d entries after one name was withdrawn 5000 times", n)
	}
}

func TestWithdrawalIsForgottenAfterTwoReplyWindows(t *testing.T) {
	h := newHarness(t, withLanes(true, true))
	h.setIfaces(ethA)
	h.run(time.Second)
	h.injectMsgB("192.168.1.99:5353", message{response: true, answers: []record{{name: svcLabels, typ: typePTR, ttl: 0, ptr: instanceName("Gone")}}})
	if len(h.e.wd) != 1 {
		t.Fatalf("%d withdrawals remembered", len(h.e.wd))
	}
	h.run(2*h.e.t.idWindow - time.Second)
	if len(h.e.wd) != 1 {
		t.Error("forgotten before two reply windows were over")
	}
	h.run(2 * time.Second)
	if len(h.e.wd) != 0 || len(h.e.wdQ) != 0 {
		t.Errorf("%d withdrawals and %d queue entries remembered after two reply windows", len(h.e.wd), len(h.e.wdQ))
	}
}

// A clock set back moves every stored instant (see stepBack): the age of a
// withdrawal is kept, so it is still forgotten on time (and not an hour late).
func TestWithdrawalAgeSurvivesAClockStepBack(t *testing.T) {
	h := newHarness(t, withLanes(true, true))
	h.setIfaces(ethA)
	h.run(time.Second)
	h.injectMsgB("192.168.1.99:5353", message{response: true, answers: []record{{name: svcLabels, typ: typePTR, ttl: 0, ptr: instanceName("Gone")}}})
	h.run(20 * time.Second)
	h.now = h.now.Add(-time.Hour)
	h.adv()
	for _, r := range h.e.wd {
		if age := h.now.Sub(r.at); age < 19*time.Second || age > 21*time.Second {
			t.Errorf("a withdrawal is %v old after the step, was 20 s", age)
		}
	}
	h.run(41 * time.Second)
	if len(h.e.wd) != 0 {
		t.Errorf("%d withdrawals remembered 61 s after they were made", len(h.e.wd))
	}
}

// Query numbers are forgotten with the query IDs (a reply can only be to a recent
// question), and a reply whose question has no number is not discounted.
func TestQuerySequenceNumbersFollowTheIDs(t *testing.T) {
	h := newHarness(t, withLanes(true, false))
	h.setIfaces(ethA)
	h.run(5 * time.Minute)
	ifc := h.e.ifs[2]
	if len(ifc.ids) == 0 {
		t.Fatal("setup: no query outstanding")
	}
	if len(ifc.idSeq) != len(ifc.ids) {
		t.Errorf("%d query IDs and %d numbers", len(ifc.ids), len(ifc.idSeq))
	}

	// With the number missing nothing is discounted: the reply is taken as it was.
	h2, r := discovered(t, withLanes(true, false))
	h2.run(time.Minute)
	var id uint16
	for id = range h2.e.ifs[2].ids {
	}
	delete(h2.e.ifs[2].idSeq, id)
	h2.injectB(devSrc, mustEncode(t, message{response: true, answers: []record{{name: svcLabels, typ: typePTR, ttl: 0, ptr: instanceName("Digitakt")}}}))
	q := message{id: id, questions: []question{{name: svcLabels, typ: typePTR}}}
	qb, _ := q.encode()
	for _, rep := range r.answer(qb, true) {
		h2.injectA(2, devSrc, rep.pkt)
	}
	if m := h2.e.insts["digitakt"].seen[2]; m.dying {
		t.Error("a reply whose question has no sequence number was discounted")
	}
}
