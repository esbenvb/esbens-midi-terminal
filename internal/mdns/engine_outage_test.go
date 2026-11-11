package mdns

import (
	"fmt"
	"net/netip"
	"testing"
	"time"
)

// A host that fell silent for longer than its records live (a cut network core, a
// Wi-Fi access point that was off, a firewall change) is reported Removed, but
// its PTR record, believed for up to 75 minutes, stays cached, and nothing
// announces a host whose link merely recovered. It must be found again soon after
// it is back, not at the end of a fetch back-off that has grown to five minutes
// while nothing answered, or of browse queries that have decayed to an hour.
func TestHostIsFoundSoonAfterALongOutage(t *testing.T) {
	for _, outage := range []time.Duration{3 * time.Minute, 10 * time.Minute, 30 * time.Minute} {
		for _, lanes := range [][2]bool{{true, true}, {false, true}, {true, false}} {
			name := fmt.Sprintf("outage %v lanes %s%s", outage, map[bool]string{true: "A"}[lanes[0]], map[bool]string{true: "B"}[lanes[1]])
			t.Run(name, func(t *testing.T) {
				h := newHarness(t, withLanes(lanes[0], lanes[1]))
				r := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}
				other := &responder{p: avahiStyle, addr: netip.MustParseAddr("192.168.1.60"), svcs: []svc{oneService("Other")}}
				other.svcs[0].host = name_("other")
				other.svcs[0].addrs = []netip.Addr{other.addr}
				h.segment[2] = []*responder{r, other}
				h.setIfaces(ethA)
				h.run(20 * time.Minute)
				h.drain()
				h.segment[2] = nil // the path is down; the hosts are fine and say nothing
				h.run(outage)
				if got := names(h.drain(), Removed); len(got) != 2 {
					t.Fatalf("setup: Removed = %q during the outage", got)
				}
				h.segment[2] = []*responder{r, other}
				d := waitAdded(t, h, "Digitakt", 5*time.Minute)
				t.Logf("re-Added %v after the hosts were back", d)
				if d > 40*time.Second {
					t.Errorf("re-Added %v after the hosts were back, want within about 30 s", d)
				}
				if in := h.e.insts["digitakt"]; in == nil || in.lost {
					t.Errorf("the instance is still marked as lost after it was reported again: %+v", in)
				}
			})
		}
	}
}

func name_(label string) name { return name{label, "local"} }

// Only an instance that was lost is looked for every 30 s: one that was
// withdrawn is gone, and a rename (Removed, then Added) does not mark anything.
func TestOnlyALostInstanceIsLookedForOften(t *testing.T) {
	h, r := discovered(t, withLanes(false, true))
	h.segment[2] = nil
	h.goodbye(r)
	h.run(5 * time.Second)
	if got := names(h.drain(), Removed); len(got) != 1 {
		t.Fatalf("setup: Removed = %q", got)
	}
	if len(h.e.insts) != 0 {
		t.Errorf("a withdrawn instance is still held: %d", len(h.e.insts))
	}
	before := len(h.h.sent)
	h.run(30 * time.Minute)
	if n := len(h.h.sent) - before; n > 12 {
		t.Errorf("%d datagrams in 30 minutes for a host that said goodbye, want the browse queries only", n)
	}
	h2, _ := discovered(t, withLanes(false, true))
	h2.announce(&responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("DIGITAKT")}})
	h2.run(5 * time.Second)
	if got := kinds(h2.drain()); len(got) != 2 {
		t.Fatalf("setup: %q", got)
	}
	if in := h2.e.insts["digitakt"]; in == nil || in.lost {
		t.Errorf("a rename marked the instance as lost: %+v", in)
	}
}
