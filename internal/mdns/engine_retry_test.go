package mdns

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

// A lane that could not be set up on an interface is tried again on the
// interface poll, with back-off, instead of staying dead until the process
// restarts or the interface's addresses change. The usual cause is transient: on
// Windows an address is listed by the interface enumeration before it can be
// bound (duplicate address detection), which is just the state at login, after
// a resume and after a Wi-Fi reconnect.
func TestFailedLanesAreRetried(t *testing.T) {
	t.Run("query socket", func(t *testing.T) {
		h := newHarness(t, withLanes(true, false))
		h.h.querierErr[2] = errors.New("bind: cannot assign requested address")
		h.segment[2] = []*responder{{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}}
		h.setIfaces(ethA)
		h.run(12 * time.Second)
		if len(h.drain()) != 0 {
			t.Fatal("found without a query socket")
		}
		delete(h.h.querierErr, 2) // the address became bindable; its set did not change
		h.run(30 * time.Second)
		if got := names(h.drain(), Added); !slices.Equal(got, []string{"Digitakt"}) {
			t.Fatalf("Added = %q: the lane was never set up again", got)
		}
		if n := h.logCount("cannot open a query socket"); n != 1 {
			t.Errorf("the failure was logged %d times, want once", n)
		}
		if !h.logHas("lanes=A") {
			t.Errorf("the recovery was not logged:\n%s", h.logs.String())
		}
		if st := h.e.snapshotStats(); len(st.Interfaces) != 1 {
			t.Errorf("%+v", st)
		}
	})
	t.Run("group membership", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.h.joinErr[2] = errors.New("setsockopt: cannot assign requested address")
		h.segment[2] = []*responder{{p: embeddedStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}}
		h.setIfaces(ethA)
		h.run(12 * time.Second)
		if len(h.sentOn(laneB, 2)) != 0 {
			t.Fatal("queries on an interface that is not joined")
		}
		delete(h.h.joinErr, 2)
		h.run(30 * time.Second)
		if got := names(h.drain(), Added); !slices.Equal(got, []string{"Digitakt"}) {
			t.Fatalf("Added = %q: the group was never joined again", got)
		}
		if n := h.logCount("cannot join the mDNS group"); n != 1 {
			t.Errorf("the failure was logged %d times, want once", n)
		}
	})
	t.Run("one lane of two", func(t *testing.T) {
		h := newHarness(t)
		h.h.joinErr[2] = errors.New("denied")
		h.segment[2] = []*responder{{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}}
		h.setIfaces(ethA)
		h.run(12 * time.Second)
		h.drain()
		delete(h.h.joinErr, 2)
		h.h.sent = nil
		h.run(30 * time.Second)
		if len(h.sentOn(laneB, 2)) == 0 || len(h.sentOn(laneA, 2)) == 0 {
			t.Errorf("after the recovery lane A sent %d, lane B %d", len(h.sentOn(laneA, 2)), len(h.sentOn(laneB, 2)))
		}
	})
	t.Run("both lanes, and a lookup meanwhile", func(t *testing.T) {
		h := newHarness(t)
		h.h.querierErr[2] = errors.New("denied")
		h.h.joinErr[2] = errors.New("denied")
		h.setIfaces(ethA)
		// Nowhere to ask: that is not the same as "no answer".
		if err := h.e.startResolve(h.now, 1, "Digitakt"); !errors.Is(err, ErrNoInterface) {
			t.Errorf("a lookup on an interface with no working lane: %v, want ErrNoInterface", err)
		}
		delete(h.h.querierErr, 2)
		delete(h.h.joinErr, 2)
		h.run(10 * time.Second)
		if err := h.e.startResolve(h.now, 2, "Digitakt"); err != nil {
			t.Errorf("after the recovery: %v", err)
		}
	})
	t.Run("a lookup in flight when the last lane fails to exist", func(t *testing.T) {
		h := newHarness(t)
		h.setIfaces(ethA)
		resolveNow(t, h, 1, "Nobody")
		// The interface is re-addressed, and now nothing can be opened on it.
		h.h.querierErr[2] = errors.New("denied")
		h.h.joinErr[2] = errors.New("denied")
		moved := ethA
		moved.Addrs = mkIface(2, "eth0", "192.168.1.9/24").Addrs
		h.setIfaces(moved)
		h.run(10 * time.Second)
		if res, _ := h.result(1); !errors.Is(res.err, ErrNoInterface) {
			t.Errorf("err = %v, want ErrNoInterface", res.err)
		}
	})
}

// Retries back off: a lane that stays unavailable is tried now and then, not on
// every poll for ever, and said once.
func TestLaneRetriesBackOff(t *testing.T) {
	h := newHarness(t)
	h.h.querierErr[2] = errors.New("denied")
	h.setIfaces(ethA)
	before := h.h.querierFailures
	h.run(10 * time.Minute)
	calls := h.h.querierFailures - before
	if calls < 3 || calls > 14 {
		t.Errorf("%d retries in ten minutes, want a handful", calls)
	}
	if n := h.logCount("cannot open a query socket"); n != 1 {
		t.Errorf("logged %d times, want once", n)
	}
	// A different error is news.
	h.h.querierErr[2] = errors.New("operation not permitted")
	h.run(2 * time.Minute)
	if n := h.logCount("cannot open a query socket"); n != 2 {
		t.Errorf("a different error was logged %d times in all, want twice", n)
	}
}

// Linux lets one socket hold 20 group memberships (net.ipv4.igmp_max_memberships)
// and answers the next join with ENOBUFS. The warning must say that, not just
// "no buffer space available".
func TestJoinFailureAtTheMembershipLimitIsExplained(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	h.h.joinErr[2] = fmt.Errorf("setsockopt: %w", noBuffersErr)
	h.setIfaces(ethA)
	h.run(time.Minute)
	if !h.logHas("igmp_max_memberships") {
		t.Errorf("the warning does not name the limit:\n%s", h.logs.String())
	}
	if n := h.logCount("igmp_max_memberships"); n != 1 {
		t.Errorf("said %d times, want once", n)
	}
	// Another error is not blamed on it.
	h2 := newHarness(t, withLanes(false, true))
	h2.h.joinErr[2] = errors.New("operation not permitted")
	h2.setIfaces(ethA)
	if h2.logHas("igmp_max_memberships") {
		t.Error("an unrelated failure was explained as the membership limit")
	}
}

// c38: when a membership cannot be dropped (on Windows, because the adapter has
// lost the IPv4 address its group is found by), it may still exist, and joining
// the group again on that interface would be refused for good. The shared socket
// is then recreated: closing it drops every membership.
func TestSharedSocketIsRecreatedWhenALeaveFails(t *testing.T) {
	t.Run("an interface re-addressed after losing its address", func(t *testing.T) {
		h, _ := discovered(t)
		h.h.leaveErr[2] = errors.New("no such interface")
		moved := ethA
		moved.Addrs = mkIface(2, "eth0", "192.168.1.9/24").Addrs
		h.ifaces = []Iface{moved}
		h.run(12 * time.Second)
		if h.h.listenerCloses != 1 {
			t.Errorf("the shared socket was recreated %d times, want once", h.h.listenerCloses)
		}
		if !h.h.joined[2] || !h.h.listener {
			t.Errorf("not joined again: joined=%v listener=%v", h.h.joined, h.h.listener)
		}
		h.h.sent = nil
		h.run(time.Minute)
		if len(h.sentOn(laneB, 2)) == 0 {
			t.Error("lane B is dead on the interface")
		}
	})
	t.Run("the other interfaces are joined again", func(t *testing.T) {
		h := newHarness(t)
		wlan := mkIface(3, "wlan0", "10.0.0.5/24")
		h.setIfaces(ethA, wlan)
		h.run(5 * time.Second)
		h.h.leaveErr[2] = errors.New("no such interface")
		h.ifaces = []Iface{wlan}
		h.h.sent = nil
		h.run(12 * time.Second)
		if h.h.listenerCloses != 1 || !h.h.joined[3] || h.h.joined[2] {
			t.Errorf("closes=%d joined=%v", h.h.listenerCloses, h.h.joined)
		}
		if len(h.sentOn(laneB, 3)) == 0 {
			t.Error("lane B stopped on the interface that stayed")
		}
	})
	t.Run("a leave that works leaves the socket alone", func(t *testing.T) {
		h, _ := discovered(t)
		moved := ethA
		moved.Addrs = mkIface(2, "eth0", "192.168.1.9/24").Addrs
		h.ifaces = []Iface{moved}
		h.run(12 * time.Second)
		if h.h.listenerCloses != 0 {
			t.Error("the shared socket was recreated for nothing")
		}
	})
	t.Run("the shared socket cannot be reopened", func(t *testing.T) {
		h, _ := discovered(t)
		h.h.leaveErr[2] = errors.New("no such interface")
		h.h.listenErr = errors.New("address already in use")
		h.ifaces = nil
		h.run(12 * time.Second)
		if h.e.snapshotStats().SharedSocket {
			t.Error("claims a shared socket")
		}
		// It is retried like any failed shared socket, and the interface that comes back joins.
		h.h.listenErr = nil
		h.ifaces = []Iface{ethA}
		h.run(2 * time.Minute)
		if !h.h.joined[2] {
			t.Errorf("never joined again: %v", h.h.joined)
		}
	})
}
