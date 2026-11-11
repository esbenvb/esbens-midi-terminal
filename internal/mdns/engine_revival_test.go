package mdns

import (
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"
)

// A record withdrawn by a goodbye is believed for one more second, and an
// announcement inside that second brings it back (RFC 6762 section 10.1). The
// instance must then be reported as it really is: the revival has to re-arm
// publication, because the settle timer may have fired meanwhile, found the
// instance incomplete (a dying record is not believed) and gone back to sleep.
//
// Avahi re-registering a name does exactly that: goodbye, about 750 ms of
// probing, announcement.
func TestRevivalInsideTheGraceRearmsPublication(t *testing.T) {
	for _, gap := range []time.Duration{300 * time.Millisecond, 750 * time.Millisecond, 990 * time.Millisecond} {
		t.Run(fmt.Sprintf("never reported before, gap %v", gap), func(t *testing.T) {
			h := newHarness(t, withLanes(false, true))
			h.setIfaces(ethA)
			r := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}
			h.announce(r)
			h.run(50 * time.Millisecond)
			h.goodbye(r)
			h.run(gap) // the settle time (250 ms) runs out inside the grace for these gaps
			h.announce(r)
			h.run(30 * time.Second)
			in := h.onlyEvent(Added)
			if in.Name != "Digitakt" || in.Port != 5004 || !slices.Equal(in.Addrs, []netip.Addr{devIP}) {
				t.Errorf("reported %+v", in)
			}
		})
		t.Run(fmt.Sprintf("a change is pending, gap %v", gap), func(t *testing.T) {
			h, r := discovered(t, withLanes(false, true))
			h.segment[2] = nil
			// The change (new port and TXT) is announced, and the host re-registers at once.
			s := r.svcs[0]
			s.port, s.txt = 5006, txtOf("emm=2")
			r.svcs[0] = s
			h.announce(r)
			h.run(50 * time.Millisecond)
			h.goodbye(r)
			h.run(gap)
			h.announce(r)
			h.run(30 * time.Second)
			evs := h.drain()
			if len(evs) == 0 {
				t.Fatalf("the consumer was never told: it still believes port 5004 and the old TXT")
			}
			last := evs[len(evs)-1]
			if last.Kind != Added || last.Instance.Port != 5006 || last.Instance.TXT["emm"] != "2" {
				t.Errorf("the consumer ended up with %+v (events %+v)", last, evs)
			}
		})
	}
	t.Run("address revived inside the grace is reported again", func(t *testing.T) {
		h, r := discovered(t, withLanes(false, true))
		h.segment[2] = nil
		// The host withdraws its address, which is believed for one more second
		// and not reported meanwhile (settle 250 ms), then announces it again.
		_, _, _, addrs := r.svcs[0].records(0, true)
		gone := addrs[0]
		gone.ttl = 0
		h.injectMsgB(devSrc, message{response: true, answers: []record{gone}})
		h.run(400 * time.Millisecond)
		if evs := h.drain(); len(evs) != 0 {
			// The address is not believed, so the instance is incomplete: nothing to say.
			t.Fatalf("events %+v while the only address is withdrawn", evs)
		}
		h.announce(r)
		h.run(10 * time.Second)
		if len(h.e.insts) != 1 {
			t.Fatal("the instance was lost")
		}
		// It was never reported as gone, so nothing needs repeating; but if the
		// change had been missed the consumer would hold a stale instance.
		for _, e := range h.drain() {
			if e.Kind == Removed {
				t.Errorf("a revived address was reported as a removal: %+v", e)
			}
		}
	})
}

// Randomised: whatever order changes, goodbyes and re-announcements come in, the
// consumer's picture ends up equal to the engine's (its eventual-consistency
// property), which the revival bug broke.
func TestConsumerEndsUpConsistentAfterGoodbyesAndReannouncements(t *testing.T) {
	for seed := uint64(1); seed <= 300; seed++ {
		h := newHarness(t, withLanes(false, true), withSeed(seed))
		h.setIfaces(ethA)
		rng := newSeededRand(seed)
		r := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}
		h.announce(r)
		h.run(time.Duration(rng.IntN(600)) * time.Millisecond)
		for step := 0; step < 4; step++ {
			s := r.svcs[0]
			s.port = uint16(5004 + 2*rng.IntN(4))
			s.txt = txtOf(fmt.Sprintf("n=%d", rng.IntN(3)))
			r.svcs[0] = s
			h.announce(r)
			h.run(time.Duration(rng.IntN(400)) * time.Millisecond)
			h.goodbye(r)
			h.run(time.Duration(200+rng.IntN(800)) * time.Millisecond) // inside the grace
			h.announce(r)
			h.run(time.Duration(rng.IntN(300)) * time.Millisecond)
		}
		h.run(time.Minute)
		var told *Instance
		for _, e := range h.h.events {
			switch e.Kind {
			case Added:
				in := e.Instance
				told = &in
			case Removed:
				told = nil
			}
		}
		if told == nil {
			t.Fatalf("seed %d: the consumer believes the instance is gone, but it is announced", seed)
		}
		want := r.svcs[0]
		if told.Port != int(want.port) || told.TXT["n"] == "" || fmt.Sprint(told.TXT) != fmt.Sprint(parseTXT(want.txt)) {
			t.Fatalf("seed %d: the consumer holds port %d TXT %v, the host announces port %d TXT %v",
				seed, told.Port, told.TXT, want.port, parseTXT(want.txt))
		}
	}
}

// u2: one responder's goodbye must not remove an instance that another responder
// on the same link still announces. Records are tracked per interface, not per
// responder, so a goodbye from one puts the PTR record into its one-second grace
// (RFC 6762 section 10.1); the RFC's answer is that the other responder
// refreshes the record inside that second, which only happens if somebody asks.
func TestAnotherResponderCanRescueAWithdrawnInstance(t *testing.T) {
	second := netip.MustParseAddr("192.168.1.51")
	mk := func(ip netip.Addr) *responder {
		s := oneService("Digitakt")
		s.addrs = []netip.Addr{ip}
		return &responder{p: avahiStyle, addr: ip, svcs: []svc{s}}
	}
	for _, lanes := range [][2]bool{{true, true}, {false, true}, {true, false}} {
		t.Run(fmt.Sprintf("lanes A=%v B=%v", lanes[0], lanes[1]), func(t *testing.T) {
			h := newHarness(t, withLanes(lanes[0], lanes[1]))
			first, other := mk(devIP), mk(second)
			h.segment[2] = []*responder{first, other}
			h.setIfaces(ethA)
			h.run(30 * time.Second)
			if got := names(h.drain(), Added); len(got) == 0 {
				t.Fatal("setup: not found")
			}
			// The first responder withdraws everything and falls silent; the other keeps answering.
			h.segment[2] = []*responder{other}
			h.h.sent = nil
			h.goodbye(first)
			h.run(3 * time.Second)
			if got := names(h.drain(), Removed); len(got) != 0 {
				t.Errorf("the instance was reported gone although another responder still announces it: %q", got)
			}
			if len(h.e.insts) != 1 {
				t.Fatal("the instance was dropped")
			}
			if !hasQuestion(h.h.sent, svcLabels, typePTR) {
				t.Error("nobody asked for the PTR record during the grace")
			}
		})
	}
	t.Run("a lone responder's goodbye still ends in Removed after one second", func(t *testing.T) {
		h, r := discovered(t)
		h.segment[2] = nil
		h.goodbye(r)
		h.run(999 * time.Millisecond)
		h.noEvents()
		h.run(2 * time.Millisecond)
		if got := names(h.drain(), Removed); !slices.Equal(got, []string{"Digitakt"}) {
			t.Errorf("Removed = %q", got)
		}
	})
	t.Run("a flood of goodbyes costs one question per interface and packet", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		var recs []record
		for i := 0; i < 30; i++ {
			ptr, _, _, _ := oneService(fmt.Sprintf("Inst %d", i)).records(0, true)
			h.injectMsgB(devSrc, message{response: true, answers: []record{ptr}})
			ptr.ttl = 0
			recs = append(recs, ptr)
		}
		h.h.sent = nil
		h.injectMsgB(devSrc, message{response: true, answers: recs})
		if n := len(h.sentOn(laneB, 2)); n > 1 {
			t.Errorf("one datagram of 30 goodbyes made %d queries", n)
		}
	})
}
