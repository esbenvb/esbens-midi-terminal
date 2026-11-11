package mdns

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// Lane A exists for when multicast from the network does not reach us. It may
// back off to a poll every five minutes only while lane B demonstrably hears the
// link; our own query coming back through IP_MULTICAST_LOOP proves only the local
// stack. So inbound multicast that is dead (an access point filtering multicast
// to Wi-Fi clients, a driver that stopped delivering after a resume) with the
// loopback and the unicast replies fine must leave lane A polling every 30 s.
func TestLaneAKeepsItsShortPollWhenInboundMulticastIsDeaf(t *testing.T) {
	h := newHarness(t)
	h.deafB = true // other hosts' multicast does not arrive; our own looped-back copies and unicast do
	h.setIfaces(ethA)
	h.run(10 * time.Minute)
	if ifc := h.e.ifs[2]; !ifc.bEchoed {
		t.Fatal("setup: the loopback echo should be working")
	}
	appeared := h.now
	h.segment[2] = []*responder{{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}}
	if d := waitAdded(t, h, "Digitakt", 10*time.Minute); d > 35*time.Second {
		t.Errorf("a service that appeared was noticed after %v (since %v), want within one 30 s poll", d, appeared.Sub(epoch))
	}
	if gap := h.e.ifs[2].aGap; gap > 30*time.Second {
		t.Errorf("lane A's poll gap is %v", gap)
	}
}

// And the other direction: with other hosts' multicast arriving and our own
// query coming back, lane A backs off to five minutes. Either proof alone is not
// enough: the echo says nothing about the wire, and multicast that arrives while
// our own queries do not come back says the path out is not what it seems.
func TestLaneAPollWidensOnlyWhileLaneBHearsTheLinkBothWays(t *testing.T) {
	for _, tc := range []struct {
		name     string
		loopback bool // our own queries come back
		deaf     bool // other hosts' multicast does not arrive
		other    bool // there is another host that answers
		ceiling  time.Duration
	}{
		{"others heard and own echo", true, false, true, 5 * time.Minute},
		{"own echo only: nobody else on the link", true, false, false, 30 * time.Second},
		{"own echo only: others' multicast does not arrive", true, true, true, 30 * time.Second},
		{"others heard, own queries do not come back", false, false, true, 30 * time.Second},
		{"neither", false, true, true, 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, withTiming(func(t *timing) { t.diagAfter = time.Hour }))
			h.loopback, h.deafB = tc.loopback, tc.deaf
			if tc.other {
				h.segment[2] = []*responder{{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}}
			}
			h.setIfaces(ethA)
			h.run(2 * time.Hour)
			if gap := h.e.ifs[2].aGap; gap != tc.ceiling { // the interval to the next poll
				t.Errorf("steady-state lane A gap = %v, want %v", gap, tc.ceiling)
			}
		})
	}
}

// What counts as hearing the link: a multicast response from another host, on
// that interface, recently.
func TestOnlyAForeignMulticastResponseCountsAsHearingTheLink(t *testing.T) {
	setup := func() (*harness, *iface) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		h.run(3 * time.Second) // our own query was sent and came back
		ifc := h.e.ifs[2]
		if !ifc.bEchoed {
			t.Fatal("setup: no echo")
		}
		return h, ifc
	}
	resp := message{response: true, answers: []record{{name: svcLabels, typ: typePTR, ttl: 4500, ptr: instanceName("Digitakt")}}}
	cases := []struct {
		what string
		do   func(h *harness)
		want bool
	}{
		{"nothing", func(h *harness) {}, false},
		{"a response from another host", func(h *harness) { h.injectMsgB(devSrc, resp) }, true},
		{"a response from our own address", func(h *harness) { h.injectMsgB("192.168.1.5:5353", resp) }, false},
		{"a response from loopback", func(h *harness) { h.injectMsgB("127.0.0.1:5353", resp) }, false},
		{"a response from the wrong port", func(h *harness) { h.injectMsgB("192.168.1.50:5354", resp) }, false},
		{"a response from off-link", func(h *harness) { h.injectMsgB("10.9.9.9:5353", resp) }, false},
		{"another host's query", func(h *harness) {
			h.injectMsgB(devSrc, message{questions: []question{{name: svcLabels, typ: typePTR}}})
		}, false},
		{"a response with an RCODE", func(h *harness) {
			b := mustEncode(t, resp)
			b[3] |= 3
			h.injectB(devSrc, b)
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.what, func(t *testing.T) {
			h, ifc := setup()
			tc.do(h)
			if got := h.e.bHealthy(h.now, ifc); got != tc.want {
				t.Errorf("bHealthy = %v, want %v", got, tc.want)
			}
		})
	}
	t.Run("it is forgotten after a while", func(t *testing.T) {
		h, ifc := setup()
		h.injectMsgB(devSrc, resp)
		if !h.e.bHealthy(h.now, ifc) {
			t.Fatal("not healthy after a response")
		}
		later := h.now.Add(h.e.t.healthWindow + time.Second)
		ifc.bEchoed = true // the echo is still fine
		if h.e.bHealthy(later, ifc) {
			t.Error("still healthy a long time after the last response")
		}
	})
	t.Run("a lane-A reply is not multicast", func(t *testing.T) {
		h := newHarness(t, withLanes(true, true))
		h.setIfaces(ethA)
		h.segment[2] = nil
		h.run(3 * time.Second)
		var id uint16
		for id = range h.e.ifs[2].ids {
		}
		reply := resp
		reply.id = id
		h.injectA(2, devSrc, mustEncode(t, reply))
		if h.e.bHealthy(h.now, h.e.ifs[2]) {
			t.Error("a unicast reply proved that multicast reaches us")
		}
	})
}

// A lane-A-only record is kept for three poll intervals, and a poll whose reply
// is merely a little late must still be in time for the third: two lost polls in
// a row are survived, three are not.
func TestLaneARecordsSurviveTwoLostPollsButNotThree(t *testing.T) {
	setup := func() (*harness, *responder) {
		h := newHarness(t, withLanes(true, false))
		r := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}
		h.segment[2] = []*responder{r}
		h.setIfaces(ethA)
		h.run(5 * time.Minute)
		h.drain()
		ifc := h.e.ifs[2]
		h.run(ifc.aNext.Sub(h.now) + 10*time.Millisecond) // just after an answered poll
		return h, r
	}
	t.Run("two lost polls", func(t *testing.T) {
		h, r := setup()
		h.segment[2] = nil
		polled := 0
		start := len(h.sentOn(laneA, 2))
		for polled < 2 {
			h.run(time.Second)
			polled = len(h.sentOn(laneA, 2)) - start
		}
		h.segment[2] = []*responder{r} // the third poll is answered, a moment late
		h.run(10 * time.Minute)
		if evs := h.drain(); len(evs) != 0 {
			t.Errorf("two lost polls made the instance flap: %q", kinds(evs))
		}
	})
	t.Run("three lost polls", func(t *testing.T) {
		h, _ := setup()
		h.segment[2] = nil
		h.run(4 * time.Minute)
		if got := names(h.drain(), Removed); !slices.Equal(got, []string{"Digitakt"}) {
			t.Errorf("Removed = %q after three polls went unanswered", got)
		}
	})
}

// The poll gaps double during the first minute of a series (1, 2, 4, 8, 16, 30 s)
// and again after every restart of it (a wake, a topology change, a failed
// lookup), so a hold of three times the CURRENT gap is much shorter than the
// next three polls: two lost polls ended the record there. The hold is the sum of
// the next three gaps plus the reply window, whatever point of the ramp the last
// answered poll was on.
func TestLaneAHoldCoversTheNextThreePollsDuringTheRamp(t *testing.T) {
	polls := func(h *harness) int { return len(h.sentOn(laneA, 2)) }
	for _, from := range []time.Duration{4 * time.Second, 8 * time.Second, 20 * time.Second, 40 * time.Second} {
		t.Run(fmt.Sprintf("silent from %v", from), func(t *testing.T) {
			setup := func() (*harness, *responder) {
				h := newHarness(t, withLanes(true, false))
				r := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}
				h.segment[2] = []*responder{r}
				h.setIfaces(ethA)
				h.run(from)
				if got := names(h.drain(), Added); len(got) != 1 {
					t.Fatalf("setup: Added = %q", got)
				}
				return h, r
			}
			t.Run("two lost polls, the third answered late", func(t *testing.T) {
				h, r := setup()
				h.segment[2] = nil
				start := polls(h)
				for polls(h)-start < 2 {
					h.run(100 * time.Millisecond)
				}
				r.delay = 8 * time.Second // late, but inside the reply window
				h.segment[2] = []*responder{r}
				h.run(10 * time.Minute)
				if evs := h.drain(); len(evs) != 0 {
					t.Errorf("two lost polls %v into the series made the instance flap: %q", from, kinds(evs))
				}
			})
			t.Run("three lost polls", func(t *testing.T) {
				h, _ := setup()
				h.segment[2] = nil
				start := polls(h)
				var sent int
				for i := 0; i < 600 && len(h.h.events) == 0; i++ {
					h.run(time.Second)
					sent = polls(h) - start
				}
				if got := names(h.drain(), Removed); !slices.Equal(got, []string{"Digitakt"}) {
					t.Fatalf("Removed = %q", got)
				}
				if sent < 3 {
					t.Errorf("Removed after %d unanswered polls, the documented hold is three", sent)
				}
			})
		})
	}
}
