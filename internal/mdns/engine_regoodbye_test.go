package mdns

import (
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"
)

// A goodbye of a PTR record puts one question for the service's PTR records on the
// interface (see askPTR), so that a responder that still announces the name answers
// within the one-second grace and the instance stays. A lane-A reply to that
// question is not believed for what was withdrawn after the question went out (see
// withdrawn.go), so when a second goodbye for the same service arrives while the
// first one's question is still unanswered (the two NICs of a host that go down
// together, a responder that says it twice), the survivor's reply to the first
// question is discounted, and nothing would ask again: the instance would be
// reported Removed, and Added again at the next poll. After the last goodbye of
// such a burst one more question goes out.

// siblings returns a harness with one service, "Twice", announced by two NICs of a
// host (.50 and .51, one host name, one port) that were both found, with the events
// drained. The first is the one that is going to leave.
func siblings(t *testing.T, lanes [2]bool, deafB bool) (h *harness, leaver, survivor *responder) {
	t.Helper()
	h = newHarness(t, withLanes(lanes[0], lanes[1]))
	h.deafB = deafB
	mk := func(ip string) *responder {
		a := netip.MustParseAddr(ip)
		s := oneService("Twice")
		s.addrs = []netip.Addr{a}
		return &responder{p: avahiStyle, addr: a, svcs: []svc{s}}
	}
	leaver, survivor = mk("192.168.1.50"), mk("192.168.1.51")
	h.segment[2] = []*responder{leaver, survivor}
	h.setIfaces(ethA)
	h.announce(leaver)
	h.announce(survivor)
	h.run(2 * time.Minute)
	if got := names(h.drain(), Added); len(got) == 0 || got[len(got)-1] != "Twice" {
		t.Fatalf("setup: Added = %q", got)
	}
	if got := curAddrs(h, "twice"); len(got) != 2 {
		t.Fatalf("setup: addresses %v", got)
	}
	h.segment[2] = []*responder{survivor}
	return h, leaver, survivor
}

func TestSurvivorOfARepeatedGoodbyeStaysReported(t *testing.T) {
	type mode struct {
		what  string
		lanes [2]bool
		deafB bool
	}
	modes := []mode{
		// The goodbyes are handed to the engine as lane-B datagrams in both: with lane A alone
		// nothing ever hears one, so this is the part of the flow that is under test.
		{"lane A alone", [2]bool{true, false}, false},
		// Lane B hears the goodbyes but the survivor's multicast answer does not reach us
		// (multicast loss on Wi-Fi, the survivor having multicast the record a moment ago).
		{"lanes AB, the survivor's multicast answer lost", [2]bool{true, true}, true},
	}
	for _, m := range modes {
		// Each entry is the pause before the next goodbye, after a first one.
		for _, gaps := range [][]time.Duration{
			{0},                               // a goodbye and its repeat, back to back
			{0, 0},                            // three
			{500 * time.Microsecond},          // before the reply to the first question is handled
			{0, 0, 0, 0, 0, 0, 0},             // eight
			{400 * time.Millisecond},          // after it: nothing was discounted yet, the record is believed again
			{400 * time.Millisecond, 0},       // ... and that second goodbye repeated
			{0, 400 * time.Millisecond},       // a pair, then, after the question that answers it, another goodbye
			{0, 0, 300 * time.Millisecond, 0}, // a pair, then another pair
			{0, 30 * time.Millisecond, 0, 20 * time.Millisecond}, // spread over some milliseconds
		} {
			t.Run(fmt.Sprintf("%s, then goodbyes after %v", m.what, gaps), func(t *testing.T) {
				h, leaver, _ := siblings(t, m.lanes, m.deafB)
				h.goodbye(leaver)
				for _, g := range gaps {
					if g > 0 {
						h.run(g)
					}
					h.goodbye(leaver)
				}
				h.run(5 * time.Second)
				evs := h.drain()
				if slices.Contains(names(evs, Removed), "Twice") {
					t.Fatalf("the instance was reported Removed although a sibling still announces it: events %q", kinds(evs))
				}
				in := h.e.insts["twice"]
				if in == nil || in.emitted == nil {
					t.Fatalf("the instance is gone, events %q", kinds(evs))
				}
				if got := curAddrs(h, "twice"); !slices.Equal(got, []netip.Addr{netip.MustParseAddr("192.168.1.51")}) {
					t.Errorf("addresses %v, want only the survivor's", got)
				}
			})
		}
	}
}

// The extra question is debounced: however many goodbyes a burst has, one more
// question follows it on lane A, after the last one, not one for each.
func TestRepeatedGoodbyesAreFollowedByOneExtraQuestion(t *testing.T) {
	h, leaver, _ := siblings(t, [2]bool{true, true}, false)
	ifc := h.e.ifs[2]
	from, aN, bN := len(h.h.sent), ifc.aN, ifc.bN
	for i := 0; i < 8; i++ {
		h.goodbye(leaver)
	}
	last := h.now
	h.run(900 * time.Millisecond)
	var a, b []sentPkt
	for _, sp := range h.h.sent[from:] {
		if sp.idx == 2 && hasQuestion([]sentPkt{sp}, svcLabels, typePTR) {
			if sp.lane == laneA {
				a = append(a, sp)
			} else {
				b = append(b, sp)
			}
		}
	}
	// The regular polls and queries that happen to fall into the window are PTR
	// questions too; what is left is the burst's own.
	if n := len(a) - (ifc.aN - aN); n != 2 {
		t.Errorf("lane A: %d PTR questions because of the burst, want 2: the first goodbye's, and one after the last", n)
	}
	// (Lane B's answers are not discounted, so the first goodbye's question is all it needs.)
	if n := len(b) - (ifc.bN - bN); n != 1 {
		t.Errorf("lane B: %d PTR questions because of the burst, want 1: the first goodbye's", n)
	}
	if n := len(a); n > 0 && !a[n-1].at.After(last) {
		t.Errorf("the last question was sent at %v, not after the last goodbye", a[n-1].at.Sub(last))
	}
}

// The extra question changes nothing for a lone responder that really leaves, even
// if it says it twice: its instance is reported Removed when the grace of the first
// goodbye ends, no later.
func TestLoneLeaverThatSaysGoodbyeTwiceIsRemovedAfterTheGrace(t *testing.T) {
	for _, lanes := range [][2]bool{{true, true}, {true, false}} {
		t.Run(fmt.Sprintf("A=%v B=%v", lanes[0], lanes[1]), func(t *testing.T) {
			h := newHarness(t, withLanes(lanes[0], lanes[1]))
			r := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}
			h.segment[2] = []*responder{r}
			h.setIfaces(ethA)
			h.run(10 * time.Second)
			if in := h.onlyEvent(Added); in.Name != "Digitakt" {
				t.Fatalf("setup: %+v", in)
			}
			h.segment[2] = nil
			h.goodbye(r)
			h.run(200 * time.Millisecond)
			h.goodbye(r)
			h.run(799 * time.Millisecond)
			h.noEvents()
			h.run(time.Millisecond)
			if in := h.onlyEvent(Removed); in.Name != "Digitakt" {
				t.Errorf("Removed carried %+v", in)
			}
			h.run(time.Minute)
			h.noEvents()
		})
	}
}

// A goodbye repeated late in the grace (the first question has not been answered,
// the grace is about to end) is asked about at once, not a moment later: the answer
// has to arrive before the record is dropped.
func TestRepeatedGoodbyeLateInTheGraceIsAskedAboutAtOnce(t *testing.T) {
	h, leaver, survivor := siblings(t, [2]bool{true, false}, false)
	h.run(h.e.ifs[2].aNext.Sub(h.now) + time.Second) // just after a poll, so that none interferes
	if h.e.ifs[2].aNext.Sub(h.now) < 10*time.Second {
		t.Fatalf("setup: a poll is due in %v", h.e.ifs[2].aNext.Sub(h.now))
	}
	h.drain()
	// The reply to the first question is late; the next one's is not.
	survivor.delays, survivor.nth = []time.Duration{3 * time.Second, 0}, 0
	h.goodbye(leaver)
	h.run(980 * time.Millisecond)
	h.goodbye(leaver)
	h.run(5 * time.Second)
	if evs := h.drain(); slices.Contains(names(evs, Removed), "Twice") {
		t.Errorf("the instance was reported Removed although a sibling answered the question that followed the repeated goodbye: events %q", kinds(evs))
	}
}
