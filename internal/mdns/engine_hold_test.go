package mdns

import (
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"
)

// How long a record that lane A keeps alive is believed, and what that means for
// hosts that fall silent or move. A lane-A reply carries a TTL of at most 10 s, so
// it only says "alive now": the record is held for the next three polls and the
// reply window. While lane B is healthy the polls are five minutes apart, so that
// is 15.5 minutes. The hold is what keeps a host that answers only the polls (a
// phone that multicasts once at start) from lapsing between two of them, whatever
// its genuine TTLs said (see TestHostThatAnswersOnlyThePollsDoesNotFlap); the
// price is that a host that dies without a goodbye right after answering one of
// the polls is believed for up to that long. Usually it is not: lane B's refresh
// questions renew the record with its genuine TTL and replace the hold.

var laneMixes = []struct {
	name  string
	lanes [2]bool
}{{"lanes AB", [2]bool{true, true}}, {"lane B", [2]bool{false, true}}, {"lane A", [2]bool{true, false}}}

// The documented bounds (doc.go, Known limits).
var (
	// longHold is lane A's whole hold once lane B is healthy: three five-minute polls
	// and the reply window. (An instance whose SRV record lapses is reported Removed
	// after the 10 s grace of one that cannot be resolved; the test allows half a
	// minute over the hold for that and the run loop's reap.)
	longHold = 3*defaultTiming().aMaxHealthy + defaultTiming().idWindow
	// shortBound is what a host that is only on one lane, or that moves, is allowed:
	// two minutes and a half.
	shortBound = 2*time.Minute + 30*time.Second
)

// renumberedAfter returns how long after a host moved from 192.168.1.50 to .51
// (announcing the new address with the flush bit, saying nothing of the old) the
// instance's addresses were [.51] alone, for a move that happens after it has been
// up for up. The host appears on the link after appear (which sets the phase of
// lane B's refreshes against lane A's polls). -1 when the old address stayed.
func renumberedAfter(t *testing.T, lanes [2]bool, appear, up time.Duration, seed uint64) time.Duration {
	t.Helper()
	newIP := netip.MustParseAddr("192.168.1.51")
	h := newHarness(t, withLanes(lanes[0], lanes[1]), withSeed(seed))
	r := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Real Device")}}
	h.setIfaces(ethA)
	h.run(appear)
	h.segment[2] = []*responder{r}
	if lanes[1] && appear > 0 {
		h.announce(r)
	}
	h.run(up - appear)
	h.drain()
	s := r.svcs[0]
	s.addrs = []netip.Addr{newIP}
	r.svcs[0] = s
	r.addr = newIP
	moved := h.now
	if lanes[1] {
		h.announce(r) // from the new address, flush bit set, no goodbye for the old
	}
	for step := 0; step < 1200; step++ {
		h.run(time.Second)
		if got := curAddrs(h, "real device"); slices.Equal(got, []netip.Addr{newIP}) {
			return h.now.Sub(moved)
		}
	}
	return -1
}

// A renumbered host's old address leaves within two minutes and a half on every
// lane mix, however long ago a lane-A reply last held it: the hold of lane A (up to
// 15.5 minutes) must not keep it.
func TestRenumberedHostLosesItsOldAddressWithinMinutesOnEveryLaneMix(t *testing.T) {
	for _, mix := range laneMixes {
		for _, up := range []time.Duration{3 * time.Minute, 20 * time.Minute} {
			t.Run(fmt.Sprintf("%s up %v", mix.name, up), func(t *testing.T) {
				var worst, worstAt time.Duration
				for _, appear := range []time.Duration{0, 37 * time.Second, 71 * time.Second} {
					for d := up; d < up+6*time.Minute; d += 17 * time.Second {
						got := renumberedAfter(t, mix.lanes, appear, d, 7)
						if got < 0 {
							t.Fatalf("host appeared at %v, moved after %v: the old address was never dropped", appear, d)
						}
						if got > worst {
							worst, worstAt = got, d
						}
					}
				}
				t.Logf("worst time to Addrs=[new only]: %v (moved after %v up)", worst, worstAt)
				// Lane A alone has no flush to go by (nothing announces): its own hold, about 2 minutes.
				if worst > shortBound {
					t.Errorf("the old address was still listed %v after the move (up %v), want at most %v", worst, worstAt, shortBound)
				}
			})
		}
	}
}

// deathAfter returns how long after a host fell silent (no goodbye) its instance
// was reported Removed, having been up for up.
func deathAfter(t *testing.T, lanes [2]bool, up time.Duration, seed uint64) time.Duration {
	t.Helper()
	h := newHarness(t, withLanes(lanes[0], lanes[1]), withSeed(seed))
	r := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Real Device")}}
	h.segment[2] = []*responder{r}
	h.setIfaces(ethA)
	h.run(up)
	h.drain()
	h.segment[2] = nil
	died := h.now
	for step := 0; step < 1500; step++ {
		h.run(time.Second)
		for _, e := range h.drain() {
			if e.Kind == Removed {
				return h.now.Sub(died)
			}
		}
	}
	return -1
}

// The bounds on a host that falls silent without a goodbye (doc.go, Known limits):
// with one lane up (lane A alone, or lane B alone) it is reported Removed within
// two minutes and a half. With both lanes up it is reported Removed within the
// hold of lane A, 15.5 minutes, when it died right after answering one of the
// five-minute polls and lane B had not renewed its records since; usually, when
// lane B's refresh questions renewed them after the last poll, within two minutes.
func TestSilentlyDepartedHostIsRemovedWithinTheDocumentedBoundsOnEveryLaneMix(t *testing.T) {
	for _, mix := range laneMixes {
		t.Run(mix.name, func(t *testing.T) {
			// Whatever the polls' phase: five-minute polls, and lane B's refreshes, which
			// come every 96-114 s for a 120 s record.
			up := 20 * time.Minute
			var worst, worstAt time.Duration
			quick, phases := 0, 0
			for d := up; d < up+5*time.Minute+30*time.Second; d += 7 * time.Second {
				got := deathAfter(t, mix.lanes, d, 5)
				if got < 0 {
					t.Fatalf("died after %v up: never reported Removed", d)
				}
				phases++
				if got <= shortBound {
					quick++
				}
				if got > worst {
					worst, worstAt = got, d
				}
			}
			t.Logf("worst time to Removed: %v (died after %v up); within %v in %d of %d phases", worst, worstAt, shortBound, quick, phases)
			limit := shortBound
			if mix.lanes == [2]bool{true, true} {
				limit = longHold + 30*time.Second
				// What the hold costs must stay the exception: the lane-B refreshes renew a
				// record that lane A extended, so only a death between the last poll and the
				// next renewal is noticed late (at most a third of the phases: the renewals
				// come every 100 s or so, the polls every 300 s).
				if quick*2 < phases {
					t.Errorf("only %d of %d phases were reported within %v: the hold of lane A is no longer replaced by lane B's renewals", quick, phases, shortBound)
				}
			}
			if worst > limit {
				t.Errorf("Removed %v after the host fell silent (up %v), want at most %v", worst, worstAt, limit)
			}
		})
	}
}

// A record that only lane A knows (the host never multicasts, or its multicast does
// not reach us) has no genuine TTL to go by, so lane A's reply holds it for the
// next three polls and the reply window: 15.5 minutes while lane B is healthy.
func TestRecordsKnownOnlyFromLaneAKeepTheLongHold(t *testing.T) {
	h := newHarness(t, withLanes(true, true))
	h.deafB = true // the device's multicast never arrives; another host's is injected below
	r := &responder{p: appleStyle, addr: devIP, svcs: []svc{oneService("Quiet Device")}}
	h.segment[2] = []*responder{r}
	h.setIfaces(ethA)
	foreign := mustEncode(t, message{response: true, answers: []record{{name: svcLabels, typ: typePTR, ttl: 4500, ptr: instanceName("Other")}}})
	for h.at() < 25*time.Minute {
		h.injectB("192.168.1.60:5353", foreign) // what keeps lane B healthy
		h.run(time.Minute)
	}
	ifc := h.e.ifs[2]
	if !h.e.bHealthy(h.now, ifc) || ifc.aGap != h.e.t.aMaxHealthy {
		t.Fatalf("setup: lane B healthy %v, poll gap %v", h.e.bHealthy(h.now, ifc), ifc.aGap)
	}
	in := h.e.insts["quiet device"]
	if in == nil || in.srv == nil {
		t.Fatal("setup: not found")
	}
	if in.seen[2].real || in.srv.real {
		t.Fatal("setup: the device was heard on lane B")
	}
	// Just after a poll was answered, the record is held for the three polls to come and the reply window.
	h.run(ifc.aNext.Sub(h.now) + 100*time.Millisecond)
	if got, want := in.srv.expires.Sub(h.now), 3*h.e.t.aMaxHealthy+h.e.t.idWindow-100*time.Millisecond; got < want-2*time.Second {
		t.Errorf("a record known only from lane A is held for %v after the poll, want %v", got, want)
	}
}

// A host that announced itself on multicast (so its records have a genuine TTL) but
// then stops answering multicast questions, while it answers the polls: a phone in
// Wi-Fi power save (on the real LAN an iPhone's Network MIDI session came and went
// every few minutes when lane A's extension was cut short for every record that
// had been heard on lane B). Its records must not lapse between two polls, at the
// end of their genuine TTL or after a later announcement, however long it goes on.
//
// The host is a Pi that multicasts every piEvery (so lane B is healthy and the
// polls are five minutes apart) and a phone that announces itself at the given
// times, and then answers the polls only. The phone is found by the first poll.
// No event may follow the first half minute, and the phone's records must be there
// all along.
func pollOnlyPhoneRun(t *testing.T, piEvery time.Duration, phoneAnnounces []time.Duration, horizon time.Duration) (lapses []string, events []string) {
	t.Helper()
	h := newHarness(t, withLanes(true, true))
	pi := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Pi Device")}} // keeps lane B healthy
	phoneIP := netip.MustParseAddr("192.168.1.182")
	ps := oneService("iPhone")
	ps.host = name{"phone", "local"}
	ps.addrs = []netip.Addr{phoneIP}
	phone := &responder{p: appleStyle, addr: phoneIP, svcs: []svc{ps}, noMulticast: true, browseOnly: true}
	h.segment[2] = []*responder{pi, phone}
	h.setIfaces(ethA)
	h.announce(pi)
	nextPhone := slices.Clone(phoneAnnounces)
	nextPi := piEvery
	for h.at() < horizon {
		for len(nextPhone) > 0 && h.at() >= nextPhone[0] {
			h.announce(phone)
			nextPhone = nextPhone[1:]
		}
		if h.at() >= nextPi {
			h.announce(pi)
			nextPi += piEvery
		}
		h.run(time.Second)
		if h.at() == 30*time.Second {
			if got := names(h.drain(), Added); len(got) != 2 {
				t.Fatalf("setup: Added = %q", got)
			}
		}
		if h.at() < 30*time.Second {
			continue
		}
		in := h.e.insts["iphone"]
		switch {
		case in == nil:
			lapses = append(lapses, fmt.Sprintf("the instance was dropped at %v", h.at()))
		case in.srv == nil || h.e.hosts[in.srv.tkey] == nil || len(h.e.hosts[in.srv.tkey].addrs) == 0:
			lapses = append(lapses, fmt.Sprintf("its SRV record or address lapsed at %v", h.at()))
		}
		if len(lapses) > 3 {
			break
		}
	}
	for _, e := range h.drain() {
		events = append(events, fmt.Sprintf("%v %s", e.Kind, e.Instance.Name))
	}
	return lapses, events
}

func TestHostThatAnswersOnlyThePollsDoesNotFlap(t *testing.T) {
	// 100 minutes: past the 75 minutes of the genuine PTR TTL.
	lapses, events := pollOnlyPhoneRun(t, 20*time.Second, []time.Duration{0}, 100*time.Minute)
	if len(lapses) > 0 {
		t.Errorf("%d lapses, the first: %s", len(lapses), lapses[0])
	}
	if len(events) != 0 {
		t.Errorf("events %v for a host that answers every poll", events)
	}
}

// The same with the neighbours and the announcements the real LAN has: a Pi that
// multicasts every 5 seconds to every 5 minutes, a phone that announces itself once
// at the start, after 7 or 45 seconds, or after 3 minutes (the polls are then
// minutes apart and its SRV and address records have a genuine TTL that runs out
// before the next poll), or at the start and after 3 minutes.
func TestPollOnlyHostDoesNotFlapWhateverItsNeighboursAndAnnouncements(t *testing.T) {
	for _, piEvery := range []time.Duration{5 * time.Second, 20 * time.Second, time.Minute, 5 * time.Minute} {
		for _, ann := range [][]time.Duration{{0}, {7 * time.Second}, {45 * time.Second}, {3 * time.Minute}, {0, 3 * time.Minute}} {
			t.Run(fmt.Sprintf("Pi every %v phone at %v", piEvery, ann), func(t *testing.T) {
				lapses, events := pollOnlyPhoneRun(t, piEvery, ann, 95*time.Minute)
				if len(lapses) > 0 {
					t.Errorf("%d lapses, the first: %s", len(lapses), lapses[0])
				}
				if len(events) != 0 {
					t.Errorf("events %v for a host that answers every poll", events)
				}
			})
		}
	}
}
