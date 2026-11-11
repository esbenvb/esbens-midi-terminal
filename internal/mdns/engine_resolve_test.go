package mdns

import (
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"
)

// resolveNow starts a lookup and returns its id.
func resolveNow(t *testing.T, h *harness, id uint64, label string) {
	t.Helper()
	if err := h.e.startResolve(h.now, id, label); err != nil {
		t.Fatalf("startResolve(%q): %v", label, err)
	}
	h.adv()
}

func (h *harness) result(id uint64) (resolveResult, bool) {
	r, ok := h.h.resolves[id]
	return r, ok
}

// Resolve ignores the cache: it asks on every interface and lane, with no known
// answers (so no responder may stay quiet), and answers only from what it heard
// after it began.
func TestResolveIsAFreshLookup(t *testing.T) {
	h, r := discovered(t)
	h.run(time.Minute)
	h.h.sent = nil
	begin := h.now
	resolveNow(t, h, 1, "Digitakt")
	h.run(2 * time.Second)

	res, ok := h.result(1)
	if !ok || res.err != nil {
		t.Fatalf("result = %+v, %v", res, ok)
	}
	if res.in.Name != "Digitakt" || res.in.Port != 5004 || !slices.Equal(res.in.Addrs, []netip.Addr{devIP}) || res.in.TXT["emm"] != "1" {
		t.Errorf("resolved %+v", res.in)
	}
	for _, lane := range []laneID{laneA, laneB} {
		qs := h.sentOn(lane, 2)
		if len(qs) == 0 || !hasQuestion(qs, instanceName("Digitakt"), typeSRV) || !hasQuestion(qs, instanceName("Digitakt"), typeTXT) {
			t.Errorf("lane %v: no SRV+TXT query", lane)
		}
		for _, q := range qs {
			if len(q.msg.answers) != 0 {
				t.Errorf("lane %v: a lookup carries known answers %+v", lane, q.msg.answers)
			}
		}
	}
	if !hasQuestion(h.h.sent, name{"emm", "local"}, typeA) {
		t.Error("the host's address was not asked for although the cache had the SRV")
	}
	if h.h.resolves[1].in.Addrs == nil || r.queries[0] == 0 {
		t.Error("the responder never saw a legacy query")
	}
	// It completes once the settle time has passed after the last fresh record.
	if got := h.e.ops; len(got) != 0 {
		t.Errorf("%d lookups still open", len(got))
	}
	_ = begin
	if in := h.e.insts["digitakt"]; in.refs != 0 {
		t.Errorf("refs = %d after completion", in.refs)
	}
}

func TestResolveTimingAndSettle(t *testing.T) {
	h, _ := discovered(t)
	h.run(time.Minute)
	resolveNow(t, h, 1, "Digitakt")
	// The reply arrives 1 ms later; the lookup waits resolveSettle (150 ms) for the stragglers.
	h.run(100 * time.Millisecond)
	if _, done := h.result(1); done {
		t.Fatal("completed before the settle time")
	}
	h.run(100 * time.Millisecond)
	if _, done := h.result(1); !done {
		t.Fatal("did not complete after the settle time")
	}
}

// Resolve reports what the host says now, not the stale address in the cache.
func TestResolveSeesAnAddressChange(t *testing.T) {
	h, r := discovered(t)
	h.run(time.Minute)
	moved := netip.MustParseAddr("192.168.1.77")
	s := r.svcs[0]
	s.addrs = []netip.Addr{moved}
	r.svcs[0] = s
	resolveNow(t, h, 1, "Digitakt")
	h.run(3 * time.Second)
	res, _ := h.result(1)
	if res.err != nil || !slices.Equal(res.in.Addrs, []netip.Addr{moved}) {
		t.Errorf("resolved %+v, %v; want only the new address (the cached one is stale)", res.in.Addrs, res.err)
	}
	// And browsing hears about it too, since both feed the same cache.
	var last Instance
	for _, e := range h.drain() {
		last = e.Instance
	}
	if !slices.Contains(last.Addrs, moved) {
		t.Errorf("the browse side never learned of the new address: %+v", last)
	}
}

// An instance nobody ever browsed can be resolved by name alone.
func TestResolveNeedsNoPriorSighting(t *testing.T) {
	for _, p := range []personality{avahiStyle, appleStyle, embeddedStyle, omittingStyle} {
		h := newHarness(t)
		h.segment[2] = []*responder{{p: p, addr: devIP, svcs: []svc{oneService("Prophet 6.1")}}}
		h.setIfaces(ethA)
		resolveNow(t, h, 1, "Prophet 6.1")
		h.run(3 * time.Second)
		res, ok := h.result(1)
		if !ok || res.err != nil || res.in.Name != "Prophet 6.1" || res.in.Port != 5004 {
			t.Errorf("%v: %+v %v", p, res, ok)
		}
	}
}

// Case-insensitive on lookup (as DNS is), verbatim on the answer.
func TestResolveMatchesCaseInsensitivelyButReportsTheAnnouncedName(t *testing.T) {
	h, _ := discovered(t)
	resolveNow(t, h, 1, "DIGITAKT")
	h.run(3 * time.Second)
	res, _ := h.result(1)
	if res.err != nil || res.in.Name != "Digitakt" {
		t.Errorf("%+v %v", res.in.Name, res.err)
	}
}

func TestResolveOfAnAbsentInstance(t *testing.T) {
	t.Run("not cached", func(t *testing.T) {
		h := newHarness(t)
		h.setIfaces(ethA)
		resolveNow(t, h, 1, "No Such Thing")
		h.run(10 * time.Second)
		res, ok := h.result(1)
		if !ok || !errors.Is(res.err, ErrNotFound) {
			t.Fatalf("result = %+v, %v; want ErrNotFound", res, ok)
		}
		if !strings.Contains(res.err.Error(), "No Such Thing") {
			t.Errorf("the error does not name the instance: %v", res.err)
		}
		// Asked at 0, 1 s and 3 s on each lane, then gave up at 5 s.
		var at []time.Duration
		for _, q := range h.sentOn(laneA, 2) {
			if hasQuestion([]sentPkt{q}, instanceName("No Such Thing"), typeSRV) {
				at = append(at, q.at.Sub(epoch))
			}
		}
		if len(at) != 3 || at[1]-at[0] != time.Second || at[2]-at[1] != 2*time.Second {
			t.Errorf("SRV queries at %v, want three, 1 s then 2 s apart", at)
		}
		if len(h.e.insts) != 0 {
			t.Error("the failed lookup left an instance behind")
		}
		h.noEvents()
	})
	t.Run("cached, then gone", func(t *testing.T) {
		h, _ := discovered(t)
		h.segment[2] = nil // it died without a goodbye
		resolveNow(t, h, 1, "Digitakt")
		h.run(6 * time.Second)
		res, _ := h.result(1)
		if !errors.Is(res.err, ErrNotFound) {
			t.Fatalf("err = %v", res.err)
		}
		// The failed lookup is authoritative: browsers hear Removed at once, not in 75 minutes.
		if got := names(h.drain(), Removed); !slices.Equal(got, []string{"Digitakt"}) {
			t.Errorf("Removed = %q", got)
		}
		if len(h.e.insts) != 0 {
			t.Error("the instance is still cached")
		}
	})
	t.Run("host never answers for its address", func(t *testing.T) {
		h := newHarness(t)
		s := oneService("Digitakt")
		h.segment[2] = []*responder{{p: omittingStyle, addr: devIP, svcs: []svc{s}}}
		h.setIfaces(ethA)
		h.run(3 * time.Second)
		h.drain()
		s.addrs = nil // the host stops having addresses
		h.segment[2][0].svcs[0] = s
		h.h.sent = nil
		resolveNow(t, h, 1, "Digitakt")
		h.run(10 * time.Second)
		res, _ := h.result(1)
		if !errors.Is(res.err, ErrNotFound) || !strings.Contains(res.err.Error(), "no address") {
			t.Errorf("err = %v, want ErrNotFound about the address", res.err)
		}
	})
}

func TestResolveValidatesTheNameAndTheNetwork(t *testing.T) {
	h := newHarness(t)
	h.setIfaces(ethA)
	for _, bad := range []string{"", strings.Repeat("x", 64), "M\xfcller"} {
		err := h.e.startResolve(h.now, 1, bad)
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("startResolve(%q) = %v, want ErrNotFound", bad, err)
		}
	}
	if err := h.e.startResolve(h.now, 1, strings.Repeat("x", 63)); err != nil {
		t.Errorf("a 63-byte name was refused: %v", err)
	}
	for i := uint64(10); len(h.e.ops) < maxResolves; i++ {
		_ = h.e.startResolve(h.now, i, "n"+string(rune('a'+i%26))+strings.Repeat("y", int(i)))
	}
	if err := h.e.startResolve(h.now, 999, "one too many"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("the lookup cap gave %v", err)
	}

	h2 := newHarness(t)
	if err := h2.e.startResolve(h2.now, 1, "x"); !errors.Is(err, ErrNoInterface) {
		t.Errorf("without an interface: %v", err)
	}
	// An interface that vanishes while a lookup waits: the lookup says so rather than "not found".
	h3 := newHarness(t)
	h3.setIfaces(ethA)
	resolveNow(t, h3, 1, "x")
	h3.setIfaces()
	h3.run(10 * time.Second)
	if res, _ := h3.result(1); !errors.Is(res.err, ErrNoInterface) || errors.Is(res.err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNoInterface (which does not mean the service is gone)", res.err)
	}
}

func TestResolveCancelAndClose(t *testing.T) {
	h, _ := discovered(t)
	h.segment[2] = nil
	resolveNow(t, h, 1, "Digitakt")
	resolveNow(t, h, 2, "Other")
	h.e.cancelResolve(1)
	if len(h.e.ops) != 1 || h.e.insts["digitakt"].refs != 0 {
		t.Errorf("cancel left state: %d ops, refs=%d", len(h.e.ops), h.e.insts["digitakt"].refs)
	}
	h.run(time.Second)
	h.e.failAll(ErrClosed)
	if res, _ := h.result(2); !errors.Is(res.err, ErrClosed) {
		t.Errorf("err = %v, want ErrClosed", res.err)
	}
	if _, ok := h.result(1); ok {
		t.Error("a cancelled lookup was answered")
	}
	if len(h.e.ops) != 0 {
		t.Error("lookups left after failAll")
	}
	h.e.cancelResolve(77) // unknown ids are ignored
}

// waitAdded runs the clock in one-second steps until an Added event for name
// appears and returns how long that took, or fails after limit.
func waitAdded(t *testing.T, h *harness, name string, limit time.Duration) time.Duration {
	t.Helper()
	start := h.now
	for h.now.Sub(start) < limit {
		h.run(time.Second)
		for _, e := range h.drain() {
			if e.Kind == Added && e.Instance.Name == name {
				return h.now.Sub(start)
			}
		}
	}
	t.Fatalf("%q was not reported again within %v of the failed lookup", name, limit)
	return 0
}

// A failed Resolve is authoritative (the instance is purged and subscribers hear
// Removed), but the host may merely have been unreachable. Nothing announces a
// host that is fine again, so the browse series must start over, or the endpoint
// stays absent until the next scheduled PTR query: minutes on lane A, up to an
// hour on lane B.
func TestFailedResolveRestartsBrowsing(t *testing.T) {
	for _, lanes := range [][2]bool{{true, true}, {true, false}, {false, true}} {
		t.Run(map[bool]string{true: "A", false: ""}[lanes[0]]+map[bool]string{true: "B", false: ""}[lanes[1]], func(t *testing.T) {
			h, r := discovered(t, withLanes(lanes[0], lanes[1]))
			h.run(time.Hour) // the browse queries have backed off for an hour of uptime
			h.drain()
			h.segment[2] = nil // the path is dead; the host is fine and says nothing
			resolveNow(t, h, 1, "Digitakt")
			h.run(6 * time.Second)
			if res, _ := h.result(1); !errors.Is(res.err, ErrNotFound) {
				t.Fatalf("err = %v", res.err)
			}
			if got := names(h.drain(), Removed); !slices.Equal(got, []string{"Digitakt"}) {
				t.Fatalf("Removed = %q: the purge itself is documented behaviour", got)
			}
			h.segment[2] = []*responder{r} // the path is back, one second after the purge
			if d := waitAdded(t, h, "Digitakt", time.Minute); d > 10*time.Second {
				t.Errorf("the endpoint came back after %v, want seconds", d)
			}
		})
	}
}

// One purge restarts the series once, however many lookups failed together, and
// a lookup for something that was never announced restarts nothing.
func TestPurgeRestartsBrowsingOnceAndOnlyForAnnouncedInstances(t *testing.T) {
	h, _ := discovered(t)
	h.run(time.Hour)
	h.segment[2] = nil
	h.h.sent = nil
	resolveNow(t, h, 1, "Digitakt")
	resolveNow(t, h, 2, "DIGITAKT") // the same instance, asked twice
	h.run(5*time.Second + 10*time.Millisecond)
	purgedAt := h.now
	h.h.sent = nil
	h.run(150 * time.Millisecond) // the restarted series' first query is due within 20-120 ms, the next a second later
	for _, lane := range []laneID{laneA, laneB} {
		n := 0
		for _, q := range h.sentOn(lane, 2) {
			if hasQuestion([]sentPkt{q}, svcLabels, typePTR) && q.at.After(purgedAt) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("lane %v: %d PTR queries right after the purge, want 1", lane, n)
		}
	}

	h2, _ := discovered(t)
	h2.run(time.Hour)
	h2.segment[2] = nil
	resolveNow(t, h2, 1, "Never Announced")
	h2.run(5*time.Second + 10*time.Millisecond)
	h2.h.sent = nil
	h2.run(2 * time.Second)
	for _, q := range h2.h.sent {
		if hasQuestion([]sentPkt{q}, svcLabels, typePTR) {
			t.Errorf("a failed lookup of an unannounced name restarted the browse series: %+v", q.msg.questions)
		}
	}
}

// A lookup that fails while the instance is still being held for another lookup
// leaves the entry in a state where the next PTR sighting is not delayed by the
// old fetch back-off.
func TestPurgedInstanceIsFetchedWithoutTheOldBackoff(t *testing.T) {
	h, r := discovered(t, withLanes(false, true))
	h.run(time.Hour)
	h.segment[2] = nil
	resolveNow(t, h, 1, "Digitakt")
	resolveNow(t, h, 2, "Digitakt")
	h.run(4 * time.Second)
	h.e.cancelResolve(2) // goes away before the first fails, but one is still waiting
	resolveNow(t, h, 3, "Digitakt")
	h.run(6 * time.Second)
	h.drain()
	h.segment[2] = []*responder{r}
	if d := waitAdded(t, h, "Digitakt", time.Minute); d > 10*time.Second {
		t.Errorf("came back after %v", d)
	}
}
