package mdns

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// If the shared port-5353 socket cannot be had (another stack holds it
// exclusively), the engine says so once, carries on with lane A alone, and tries
// again every so often.
func TestSharedSocketUnavailableDegradesToLaneA(t *testing.T) {
	h := newHarnessWithListenError(t, errors.New("bind: address already in use"))
	r := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}
	h.segment[2] = []*responder{r}
	h.setIfaces(ethA)
	h.run(30 * time.Second)

	if got := names(h.drain(), Added); len(got) != 1 {
		t.Fatalf("lane A alone did not find the service: %q", got)
	}
	if len(h.sentOn(laneB, 0)) != 0 || len(h.h.joined) != 0 {
		t.Error("lane B was used although its socket is unavailable")
	}
	if n := h.logCount("cannot open the shared mDNS socket"); n != 1 {
		t.Errorf("the failure was logged %d times, want once:\n%s", n, h.logs.String())
	}
	if !h.logHas("address already in use") || !h.logHas("legacy-unicast") {
		t.Error("the warning does not say why or what happens instead")
	}
	if h.e.snapshotStats().SharedSocket {
		t.Error("stats claim a shared socket")
	}

	// A minute after each failure it tries again, quietly.
	calls := h.h.listenerCalls
	h.run(2 * time.Minute)
	if h.h.listenerCalls-calls < 2 {
		t.Errorf("only %d retries in two minutes", h.h.listenerCalls-calls)
	}
	if n := h.logCount("cannot open the shared mDNS socket"); n != 1 {
		t.Errorf("retries logged the failure again (%d lines)", n)
	}

	// The holder lets go: the socket opens, interfaces join, lane B starts.
	h.h.listenErr = nil
	h.run(time.Minute + time.Second)
	if !h.h.listener || !h.h.joined[2] || len(h.sentOn(laneB, 2)) == 0 {
		t.Errorf("lane B did not start once the socket was available: listener=%v joined=%v sent=%d", h.h.listener, h.h.joined, len(h.sentOn(laneB, 2)))
	}
	if !h.logHas("shared mDNS socket is available now") {
		t.Error("recovery was not announced")
	}
}

// newHarnessWithListenError builds a harness whose shared socket fails from the start.
func newHarnessWithListenError(t *testing.T, err error) *harness {
	t.Helper()
	return newHarness(t, func(c *engineConfig) {
		c.h.(*fakeHost).listenErr = err
	})
}

// A failed query socket or group join on one interface costs that lane there and
// nothing else, and is reported once.
func TestPerInterfaceLaneFailures(t *testing.T) {
	t.Run("join fails", func(t *testing.T) {
		h := newHarness(t)
		h.h.joinErr[2] = errors.New("no space left (igmp_max_memberships?)")
		h.segment[2] = []*responder{{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}}
		h.setIfaces(ethA)
		h.run(time.Minute)
		if len(names(h.drain(), Added)) != 1 {
			t.Error("lane A should still have found the service")
		}
		if len(h.sentOn(laneB, 2)) != 0 {
			t.Error("lane B queries went out on an interface that could not join")
		}
		if n := h.logCount("cannot join the mDNS group"); n != 1 {
			t.Errorf("join failure logged %d times, want once", n)
		}
	})
	t.Run("query socket fails", func(t *testing.T) {
		h := newHarness(t)
		h.h.querierErr[2] = errors.New("permission denied")
		h.segment[2] = []*responder{{p: embeddedStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}}
		h.setIfaces(ethA)
		h.run(time.Minute)
		if len(names(h.drain(), Added)) != 1 {
			t.Error("lane B should still have found the service")
		}
		if len(h.sentOn(laneA, 0)) != 0 {
			t.Error("lane A queries went out without a socket")
		}
		if n := h.logCount("cannot open a query socket"); n != 1 {
			t.Errorf("logged %d times, want once", n)
		}
	})
	t.Run("both fail", func(t *testing.T) {
		h := newHarness(t)
		h.h.querierErr[2] = errors.New("denied")
		h.h.joinErr[2] = errors.New("denied")
		h.setIfaces(ethA)
		h.run(time.Minute)
		if !h.logHas("neither query lane works") {
			t.Error("an interface that cannot be queried at all was not called out")
		}
		if len(h.h.sent) != 0 {
			t.Error("queries sent with no working lane")
		}
	})
	t.Run("send fails", func(t *testing.T) {
		h := newHarness(t)
		h.h.sendErr = errors.New("network is unreachable")
		h.setIfaces(ethA)
		h.run(time.Minute)
		if n := h.logCount("cannot send a query"); n != 2 { // once per lane
			t.Errorf("send failure logged %d times, want once per lane", n)
		}
	})
}

// An interface that stays silent is remarked on once, with what to check;
// one that hears its own multicast is not.
func TestSilentInterfaceIsRemarkedOnceWithAdvice(t *testing.T) {
	h := newHarness(t)
	h.loopback = false
	h.setIfaces(ethA)
	h.run(time.Minute)
	if n := h.logCount("nothing has been heard"); n != 1 {
		t.Fatalf("remarked %d times, want once:\n%s", n, h.logs.String())
	}
	if !h.logHas("firewall") || !h.logHas("5353") {
		t.Error("the remark does not tell what to check")
	}

	h2 := newHarness(t)
	h2.setIfaces(ethA) // loopback on: our own query comes back
	h2.run(time.Minute)
	if h2.logHas("nothing has been heard") {
		t.Error("remarked on an interface where multicast demonstrably works")
	}
}

// An interface list that cannot be had is reported once, and does not disturb
// what is running.
func TestInterfaceEnumerationFailure(t *testing.T) {
	h, _ := discovered(t)
	h.e.setInterfaces(h.now, nil, errors.New("netlink: operation not permitted"))
	h.e.setInterfaces(h.now, nil, errors.New("netlink: operation not permitted"))
	if n := h.logCount("cannot list network interfaces"); n != 1 {
		t.Errorf("logged %d times, want once", n)
	}
	if len(h.e.ifs) != 1 {
		t.Error("a failed enumeration took the interfaces down")
	}
}

// Every query the engine ever sends is one a responder can answer: names fit, the
// QU bit is clear, nothing is oversized.
func TestQueriesAreWellFormed(t *testing.T) {
	h := newHarness(t)
	r := &responder{p: omittingStyle, addr: devIP, svcs: []svc{oneService("Elektron Digitakt")}}
	h.segment[2] = []*responder{r}
	h.setIfaces(ethA)
	h.run(10 * time.Minute)
	for _, q := range h.h.sent {
		if len(q.pkt) > maxQuery {
			t.Errorf("a query of %d bytes", len(q.pkt))
		}
		for _, qq := range q.msg.questions {
			if qq.unicast {
				t.Errorf("QU set: %+v", qq)
			}
		}
		if q.msg.response {
			t.Error("a query with the response bit")
		}
	}
	if !slices.ContainsFunc(h.h.sent, func(q sentPkt) bool { return hasQuestion([]sentPkt{q}, instanceName("Elektron Digitakt"), typeSRV) }) {
		t.Error("never asked for the SRV record")
	}
}

// Known answers that would not fit one packet are dropped, never the questions.
func TestKnownAnswersAreTrimmedToOnePacket(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	for i := 0; i < 60; i++ {
		// 60 long instance names, each with a genuine TTL, as lane B would learn them.
		s := oneService(fmt.Sprintf("Instance %02d %s", i, strings.Repeat("x", 40)))
		ptr, _, _, _ := s.records(0, true)
		h.injectMsgB(devSrc, message{response: true, answers: []record{ptr}})
	}
	q := h.e.browseQuery(h.now, h.e.ifs[2], laneB)
	b, err := q.encode()
	if err != nil || len(b) > maxQuery {
		t.Fatalf("query of %d bytes (%v)", len(b), err)
	}
	if len(q.answers) == 0 || len(q.answers) >= 60 {
		t.Errorf("%d known answers in a 1400 byte query, want some but not all", len(q.answers))
	}
	if len(q.questions) != 1 {
		t.Error("the question was lost")
	}
}
