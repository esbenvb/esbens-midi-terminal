package mdns

import (
	"errors"
	"slices"
	"testing"
	"time"
)

// The clock set back (a wrong RTC corrected by NTP, a VM resumed from an old
// snapshot) is treated as a wake: records get ten seconds to prove themselves
// and the queries start over. Whatever else was scheduled or timestamped in what
// is now the future must not keep waiting for the clock to catch up. All of
// these take an hour to happen, or never, without the fix.

// A lane that could not be set up is retried once the clock is back, not only
// after the time it had been waiting for plus the size of the step.
func TestFailedLaneIsRetriedAfterTheClockWasSetBack(t *testing.T) {
	t.Run("lane A", func(t *testing.T) {
		h := newHarness(t, withLanes(true, false))
		h.h.querierErr[2] = errors.New("bind: cannot assign requested address")
		h.segment[2] = []*responder{{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}}
		h.setIfaces(ethA)
		h.run(100 * time.Second) // the retries have backed off to about a minute
		delete(h.h.querierErr, 2)
		h.now = h.now.Add(-time.Hour)
		h.adv()
		h.run(3 * time.Minute)
		if got := names(h.drain(), Added); !slices.Equal(got, []string{"Digitakt"}) {
			t.Errorf("Added = %q: the lane was not tried again within 3 minutes of the step", got)
		}
		if n := h.e.ifs[2].retryN; n != 0 {
			t.Errorf("retryN = %d after the lane came up", n)
		}
	})
	t.Run("the shared socket", func(t *testing.T) {
		h := newHarnessWithListenError(t, errors.New("address already in use"))
		h.segment[2] = []*responder{{p: embeddedStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}}
		h.setIfaces(ethA)
		h.run(30 * time.Second)
		if h.h.listener {
			t.Fatal("setup: the socket opened")
		}
		h.h.listenErr = nil
		h.now = h.now.Add(-time.Hour)
		h.adv()
		h.run(3 * time.Minute)
		if got := names(h.drain(), Added); !slices.Equal(got, []string{"Digitakt"}) {
			t.Errorf("Added = %q: the shared socket was not tried again within 3 minutes of the step", got)
		}
	})
}

// A record of multicast that arrived stays a proof for five minutes, counted from
// when it arrived. After the clock was set back it must not stay one for an hour,
// or lane A, the only lane working once inbound multicast goes deaf, polls every
// five minutes.
func TestLaneBHealthDoesNotOutliveAClockStepBack(t *testing.T) {
	h := newHarness(t, withTiming(func(t *timing) { t.diagAfter = time.Hour }))
	h.segment[2] = []*responder{{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}}
	h.setIfaces(ethA)
	h.run(2 * time.Minute)
	if !h.e.bHealthy(h.now, h.e.ifs[2]) {
		t.Fatal("setup: the link should count as heard both ways")
	}
	age := h.now.Sub(h.e.ifs[2].bForeign)
	h.now = h.now.Add(-time.Hour)
	h.adv()
	if got := h.now.Sub(h.e.ifs[2].bForeign); got < 0 || got > age+time.Second {
		t.Errorf("the last foreign multicast is %v old after the step, it was %v before", got, age)
	}
	h.deafB = true // inbound multicast stops
	h.run(30 * time.Minute)
	ifc := h.e.ifs[2]
	if h.e.bHealthy(h.now, ifc) {
		t.Errorf("still healthy 30 minutes after the last multicast heard (bForeign %v ahead)", ifc.bForeign.Sub(h.now))
	}
	if ifc.aGap > h.e.t.aMax {
		t.Errorf("lane A polls every %v although nothing has been heard for 30 minutes", ifc.aGap)
	}
}

// Everything else that was stamped before the step: a query ID outstanding, a
// fetch that was backed off, a publication that was settling, an instance's first
// sighting, a lookup's deadline.
func TestClockStepBackDoesNotStrandScheduledWork(t *testing.T) {
	step := func(h *harness) {
		h.now = h.now.Add(-time.Hour)
		h.adv()
	}
	t.Run("a pending publication", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		h.announce(&responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}})
		h.run(100 * time.Millisecond) // settling: 250 ms
		step(h)
		h.run(3 * time.Second)
		if got := names(h.drain(), Added); !slices.Equal(got, []string{"Digitakt"}) {
			t.Errorf("Added = %q within 3 s of the step", got)
		}
	})
	t.Run("a backed-off fetch", func(t *testing.T) {
		h, r := discovered(t, withLanes(false, true))
		r.p = ptrOnlyStyle      // the PTR record is still answered, the rest is not
		h.run(15 * time.Minute) // the SRV record expired long ago; asking for it has backed off
		before := len(h.h.sent)
		step(h)
		h.run(10 * time.Minute)
		var asked bool
		for _, p := range h.h.sent[before:] {
			for _, q := range p.msg.questions {
				asked = asked || q.typ == typeSRV
			}
		}
		if !asked {
			t.Error("the instance's missing records were not asked for in the ten minutes after the step")
		}
	})
	t.Run("an instance waiting for its TXT record", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		ptr, srv, _, addrs := oneService("Digitakt").records(0, true)
		h.injectMsgB(devSrc, message{response: true, answers: append([]record{ptr, srv}, addrs...)})
		h.run(300 * time.Millisecond) // held back for its TXT record, up to a second from the first sighting
		step(h)
		h.run(5 * time.Second)
		if got := names(h.drain(), Added); !slices.Equal(got, []string{"Digitakt"}) {
			t.Errorf("Added = %q within 5 s of the step", got)
		}
	})
	t.Run("outstanding query IDs", func(t *testing.T) {
		h := newHarness(t, withLanes(true, false))
		h.setIfaces(ethA)
		h.run(40 * time.Second)
		step(h)
		h.run(time.Minute)
		for id, at := range h.e.ifs[2].ids {
			if at.After(h.now) {
				t.Errorf("query ID %d is stamped %v in the future and would stay for that long", id, at.Sub(h.now))
			}
		}
	})
	t.Run("a question due after a repeated goodbye", func(t *testing.T) {
		h, leaver, _ := siblings(t, [2]bool{true, false}, false)
		h.goodbye(leaver)
		h.goodbye(leaver) // the question that follows it is due a moment from now
		if h.e.ifs[2].reaskAt.IsZero() {
			t.Fatal("setup: no question is due")
		}
		step(h)
		h.run(3 * time.Second)
		if r := h.e.ifs[2].reaskAt; !r.IsZero() {
			t.Errorf("a question due %v from now is still pending after the step", r.Sub(h.now))
		}
	})
	t.Run("a lookup in flight", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		resolveNow(t, h, 1, "Nobody")
		step(h)
		h.run(10 * time.Second)
		res, ok := h.result(1)
		if !ok || !errors.Is(res.err, ErrNotFound) {
			t.Errorf("the lookup was not ended 10 s after the step: %+v, done %v", res, ok)
		}
	})
}
