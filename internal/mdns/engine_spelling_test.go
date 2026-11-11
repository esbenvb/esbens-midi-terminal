package mdns

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"
)

// kinds renders events as "removed:Name" / "added:Name" for comparison.
func kinds(evs []Event) []string {
	var out []string
	for _, e := range evs {
		out = append(out, e.Kind.String()+":"+e.Instance.Name)
	}
	return out
}

// An instance is identified by its ASCII-casefolded label, but its Name is the
// spelling its announcer uses, which consumers (the terminal engine keys its
// bridges and virtual ports on it) treat as the identity. A case-only rename is
// therefore a different endpoint to them: Removed for the old spelling must come
// before Added for the new, whatever the timing of the goodbye and the new
// announcement (inside the one-second grace the instance is never deleted).
func TestCaseOnlyRenameIsRemovedThenAdded(t *testing.T) {
	for _, gap := range []time.Duration{200 * time.Millisecond, 800 * time.Millisecond, 3 * time.Second} {
		t.Run(fmt.Sprintf("gap %v", gap), func(t *testing.T) {
			h := newHarness(t, withLanes(false, true))
			h.setIfaces(ethA)
			old := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("FM1 Community")}}
			renamed := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("FM1 community")}}
			h.announce(old)
			h.run(5 * time.Second)
			if got := kinds(h.drain()); !slices.Equal(got, []string{"added:FM1 Community"}) {
				t.Fatalf("setup: %q", got)
			}
			h.goodbye(old)
			h.run(gap)
			h.announce(renamed)
			h.run(10 * time.Second)
			if got, want := kinds(h.drain()), []string{"removed:FM1 Community", "added:FM1 community"}; !slices.Equal(got, want) {
				t.Errorf("events %q, want %q", got, want)
			}
			h.segment[2] = nil
			h.goodbye(renamed)
			h.run(2 * time.Second)
			if got, want := kinds(h.drain()), []string{"removed:FM1 community"}; !slices.Equal(got, want) {
				t.Errorf("after the goodbye: %q, want %q", got, want)
			}
		})
	}

	t.Run("the same host renames without a goodbye", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		h.announce(&responder{addr: devIP, svcs: []svc{oneService("FM1 Community")}})
		h.run(5 * time.Second)
		h.drain()
		h.announce(&responder{addr: devIP, svcs: []svc{oneService("FM1 community")}})
		h.run(5 * time.Second)
		if got, want := kinds(h.drain()), []string{"removed:FM1 Community", "added:FM1 community"}; !slices.Equal(got, want) {
			t.Errorf("events %q, want %q", got, want)
		}
	})
}

// Another host announcing a case variant of a name does not rename the
// instance, and cannot make it flip between spellings: the spelling first seen
// stands while its announcer is there.
func TestCaseVariantFromAnotherHostDoesNotRenameTheInstance(t *testing.T) {
	h, r := discovered(t, withLanes(false, true))
	stranger := "192.168.1.99:5353"
	variant := record{name: svcLabels, typ: typePTR, ttl: 4500, ptr: instanceName("DIGITAKT")}
	for i := 0; i < 5; i++ {
		h.injectMsgB(stranger, message{response: true, answers: []record{variant}})
		h.run(2 * time.Second)
		h.announce(r)
		h.run(2 * time.Second)
	}
	h.noEvents()
	if in := h.e.insts["digitakt"]; in == nil || in.label != "Digitakt" {
		t.Fatalf("the instance is spelled %+v", in)
	}
	// And a goodbye later names the spelling consumers were told.
	h.segment[2] = nil
	h.goodbye(r)
	h.run(2 * time.Second)
	if got, want := kinds(h.drain()), []string{"removed:Digitakt"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
}

// The protection must not be got round by announcing the current spelling first
// (which made the stranger an "announcer" that could rename), or by a goodbye of
// the name together with the variant (which made every PTR record "withdrawn"):
// the real host still announces the name, and what it announces stands.
func TestCaseVariantProtectionCannotBeGotRoundByAStranger(t *testing.T) {
	stranger := "192.168.1.99:5353"
	exact := record{name: svcLabels, typ: typePTR, ttl: 4500, ptr: instanceName("Digitakt")}
	goodbye := record{name: svcLabels, typ: typePTR, ttl: 0, ptr: instanceName("Digitakt")}
	variant := record{name: svcLabels, typ: typePTR, ttl: 4500, ptr: instanceName("DIGITAKT")}
	for _, tc := range []struct {
		what string
		do   func(h *harness)
	}{
		{"exact spelling, then the variant", func(h *harness) {
			h.injectMsgB(stranger, message{response: true, answers: []record{exact}})
			h.run(time.Second)
			h.injectMsgB(stranger, message{response: true, answers: []record{variant}})
		}},
		{"goodbye and variant in one datagram", func(h *harness) {
			h.injectMsgB(stranger, message{response: true, answers: []record{goodbye, variant}})
		}},
		{"goodbye, then the variant inside the grace", func(h *harness) {
			h.injectMsgB(stranger, message{response: true, answers: []record{goodbye}})
			h.run(100 * time.Millisecond)
			h.injectMsgB(stranger, message{response: true, answers: []record{variant}})
		}},
		{"exact spelling, then goodbye and variant", func(h *harness) {
			h.injectMsgB(stranger, message{response: true, answers: []record{exact}})
			h.run(time.Second)
			h.injectMsgB(stranger, message{response: true, answers: []record{goodbye, variant}})
		}},
	} {
		t.Run(tc.what, func(t *testing.T) {
			h, r := discovered(t, withLanes(false, true))
			tc.do(h)
			h.run(3 * time.Second)
			for i := 0; i < 3; i++ { // the real host re-announces its own spelling
				h.announce(r)
				h.run(5 * time.Second)
			}
			h.run(100 * time.Minute) // the PTR records of the stranger would outlive the real ones
			if evs := h.drain(); len(evs) != 0 {
				t.Errorf("events %q: the instance changed its name or went away", kinds(evs))
			}
			if in := h.e.insts["digitakt"]; in == nil || in.label != "Digitakt" {
				t.Errorf("the instance is spelled %+v", in)
			}
		})
	}

	t.Run("another host takes the name only when the first is gone", func(t *testing.T) {
		h, r := discovered(t, withLanes(false, true))
		h.segment[2] = nil
		h.goodbye(r)
		h.run(300 * time.Millisecond)
		h.injectMsgB(stranger, message{response: true, answers: []record{variant}})
		h.run(15 * time.Second)
		if got, want := kinds(h.drain()), []string{"removed:Digitakt"}; !slices.Equal(got, want) {
			t.Errorf("events %q, want %q (the variant carries no SRV record, so nothing can be reported under it)", got, want)
		}
		if in := h.e.insts["digitakt"]; in == nil || in.label != "DIGITAKT" {
			t.Errorf("after the goodbye of the only announcer the new spelling is taken: %+v", in)
		}
	})
}

// The same stranger cannot make the engine log a line per variant.
func TestHostilePeerCannotFloodTheLog(t *testing.T) {
	h, _ := discovered(t, withLanes(false, true))
	base := h.logCount("keeping the first spelling")
	warnedBefore := len(h.e.warned)
	for d := 0; d < 40; d++ {
		var recs []record
		for i := 0; i < 76; i++ {
			b := []byte("digitakt")
			v := d*76 + i
			for j := range b {
				if v>>uint(j)&1 == 1 {
					b[j] = b[j] - 'a' + 'A'
				}
			}
			if string(b) == "Digitakt" {
				continue
			}
			recs = append(recs, record{name: svcLabels, typ: typePTR, ttl: 4500, ptr: instanceName(string(b))})
		}
		h.injectMsgB("192.168.1.99:5353", message{response: true, answers: recs})
		h.run(50 * time.Millisecond)
	}
	if n := h.logCount("keeping the first spelling") - base; n > 10 {
		t.Errorf("%d log lines for 40 datagrams of case variants of one name", n)
	}
	if len(h.e.warned) != warnedBefore {
		t.Errorf("%d once-only keys, there were %d: the stranger's variants are in the set that holds the diagnostics", len(h.e.warned), warnedBefore)
	}
	if len(h.e.peerWarned) > maxPeerWarned {
		t.Errorf("%d keys of peer-chosen messages remembered, the bound is %d", len(h.e.peerWarned), maxPeerWarned)
	}
}

// Another host leaving that announces the same instance name must not take the
// first host's TXT record with it: a goodbye matches the record it names.
func TestTXTGoodbyeOfAnotherHostDoesNotWithdrawOurs(t *testing.T) {
	for _, p := range []personality{avahiStyle, embeddedStyle} {
		t.Run(p.String(), func(t *testing.T) {
			h := newHarness(t, withLanes(true, true))
			wlan := mkIface(3, "wlan0", "10.0.0.5/24")
			mk := func(host, ip string) *responder {
				s := oneService("Digitakt")
				s.host = name{host, "local"}
				s.txt = txtOf("emm=" + host[len(host)-1:])
				s.addrs = []netip.Addr{netip.MustParseAddr(ip)}
				return &responder{p: p, addr: s.addrs[0], svcs: []svc{s}}
			}
			pi1, pi2 := mk("pi1", "192.168.1.50"), mk("pi2", "10.0.0.50")
			h.segment[2], h.segment[3] = []*responder{pi1}, []*responder{pi2}
			h.setIfaces(ethA, wlan)
			h.announce(pi1)
			h.announce(pi2)
			h.run(30 * time.Second)
			h.drain()
			h.segment[3] = nil
			for _, pk := range pi2.goodbye() {
				h.injectB("10.0.0.50:5353", pk)
			}
			h.run(30 * time.Second)
			if evs := h.drain(); len(evs) != 0 {
				t.Errorf("events %+v: the first host's TXT flapped", evs)
			}
			if in := h.e.insts["digitakt"]; in.txt == nil || in.txt.dying {
				t.Error("the cached TXT record was withdrawn by another host's goodbye")
			}
		})
	}
}

// Two hosts on two links announcing one instance name with different SRV records
// do not make the reported host flip with every reply order: the first stays
// while it is alive; the other takes over when it goes.
func TestSameNameOnTwoLinksKeepsTheFirstHost(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	wlan := mkIface(3, "wlan0", "10.0.0.5/24")
	mk := func(host, ip string) *responder {
		s := oneService("Digitakt")
		s.host = name{host, "local"}
		s.txt = txtOf("emm=" + host[len(host)-1:]) // each host has its own TXT record
		s.addrs = []netip.Addr{netip.MustParseAddr(ip)}
		return &responder{p: avahiStyle, addr: s.addrs[0], svcs: []svc{s}}
	}
	pi1, pi2 := mk("pi1", "192.168.1.50"), mk("pi2", "10.0.0.50")
	h.segment[2], h.segment[3] = []*responder{pi1}, []*responder{pi2}
	h.setIfaces(ethA, wlan)
	h.announce(pi1)
	h.run(300 * time.Millisecond)
	h.announce(pi2)
	h.run(5 * time.Second)
	if got := h.onlyEvent(Added); got.Host != "pi1.local." || got.TXT["emm"] != "1" {
		t.Fatalf("setup: %+v", got)
	}
	// Hour after hour the two refresh in either order.
	for i := 0; i < 8; i++ {
		h.run(10 * time.Minute)
		if i%2 == 0 {
			h.announce(pi2)
			h.announce(pi1)
		} else {
			h.announce(pi1)
			h.announce(pi2)
		}
		h.run(2 * time.Second)
	}
	h.noEvents()

	// The first host withdraws: the second is next.
	h.segment[2] = nil
	h.goodbye(pi1)
	h.run(30 * time.Second)
	evs := h.drain()
	if len(evs) == 0 || evs[len(evs)-1].Kind != Added || evs[len(evs)-1].Instance.Host != "pi2.local." || evs[len(evs)-1].Instance.TXT["emm"] != "2" {
		t.Errorf("events %+v, want pi2 to take over, with its own TXT", evs)
	}
	for _, e := range evs {
		if e.Kind == Removed {
			t.Errorf("the instance was reported gone although pi2 announces it: %+v", e)
		}
	}
}

// A goodbye for a SRV record the cache does not hold (another host's) is not a
// goodbye of the cached one (RFC 6762 section 10.1: records match on rdata).
func TestGoodbyeOfAnotherHostsSRVDoesNotWithdrawOurs(t *testing.T) {
	h, _ := discovered(t, withLanes(false, true))
	other := record{name: instanceName("Digitakt"), typ: typeSRV, ttl: 0, port: 5004, target: name{"pi2", "local"}}
	h.injectMsgB("192.168.1.99:5353", message{response: true, answers: []record{other}})
	h.run(30 * time.Second)
	h.noEvents()
	if in := h.e.insts["digitakt"]; in.srv == nil || in.srv.dying {
		t.Error("the cached SRV record was withdrawn by another host's goodbye")
	}
}

// Through the real run loop: the consumer's stream carries both events, in order.
func TestBrowserDeliversARenameAsRemovedThenAdded(t *testing.T) {
	e := newEnv(t, []Iface{ethA})
	old := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("FM1 Community")}}
	renamed := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("FM1 community")}}
	e.net.segment[2] = []*responder{old}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := e.b.Browse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c := collect(ch)
	waitFor(t, "interface", func() bool { return e.net.querierOpen(2) && e.net.joinedOn(2) })
	e.advance(5 * time.Second)
	if ev := c.wait(t, 1); ev[0].Kind != Added || ev[0].Instance.Name != "FM1 Community" {
		t.Fatalf("%+v", ev)
	}
	e.net.segment[2] = []*responder{renamed}
	for _, p := range old.goodbye() {
		e.net.deliverB(devSrc, p)
	}
	e.advance(500 * time.Millisecond)
	for _, p := range renamed.announce() {
		e.net.deliverB(devSrc, p)
	}
	e.advance(5 * time.Second)
	ev := c.wait(t, 2)
	if got, want := kinds(ev), []string{"removed:FM1 Community", "added:FM1 community"}; !slices.Equal(got, want) {
		t.Errorf("the consumer was told %q, want %q", got, want)
	}
}

// A goodbye on one link of a host that is on two is a goodbye on that link: the
// SRV and TXT records it announced on the other link stand, and the instance is
// not reported with its TXT missing for a second.
func TestGoodbyeOnOneLinkLeavesWhatWasHeardOnTheOther(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	wlan := mkIface(3, "wlan0", "10.0.0.5/24")
	s := oneService("Digitakt")
	s.addrs = []netip.Addr{devIP, netip.MustParseAddr("10.0.0.50")}
	r := &responder{p: avahiStyle, addr: devIP, svcs: []svc{s}}
	h.segment[2], h.segment[3] = []*responder{r}, []*responder{r}
	h.setIfaces(ethA, wlan)
	h.announce(r)                                // heard on eth0
	h.injectB("10.0.0.50:5353", r.announce()[0]) // and on wlan0
	h.run(10 * time.Second)
	h.drain()
	in := h.e.insts["digitakt"]
	if len(in.srv.ifs) != 2 || len(in.txt.ifs) != 2 {
		t.Fatalf("setup: SRV on %v, TXT on %v", in.srv.ifs, in.txt.ifs)
	}
	h.segment[3] = nil
	h.injectB("10.0.0.50:5353", r.goodbye()[0])
	h.run(100 * time.Millisecond)
	if in.srv == nil || in.srv.dying || in.txt == nil || in.txt.dying {
		t.Error("a goodbye on one link withdrew the SRV or TXT record heard on both")
	}
	h.run(30 * time.Second)
	for _, e := range h.drain() {
		if len(e.Instance.TXT) == 0 {
			t.Errorf("the TXT record was dropped for a goodbye on the other link: %+v", e)
		}
	}
	// The goodbye on the last link withdraws them.
	h.segment[2] = nil
	h.injectB(devSrc, r.goodbye()[0])
	h.run(5 * time.Second)
	if got := names(h.drain(), Removed); !slices.Equal(got, []string{"Digitakt"}) {
		t.Errorf("Removed = %q after the goodbye on the last link", got)
	}
}

// An address record for the SRV host's name is taken from any on-link source, so a
// stranger can make itself look like a NIC of the host with one datagram. That
// must not buy it the right to rename: the first spelling stands while the real
// host announces it, whoever else claims to be the same host.
func TestCaseVariantFromAStrangerWithAnAddressRecordDoesNotRename(t *testing.T) {
	stranger := "192.168.1.99:5353"
	strangerIP := netip.MustParseAddr("192.168.1.99")
	variant := record{name: svcLabels, typ: typePTR, ttl: 4500, ptr: instanceName("DIGITAKT")}
	for _, lanes := range [][2]bool{{false, true}, {true, true}} {
		t.Run(fmt.Sprintf("lanes A=%v B=%v", lanes[0], lanes[1]), func(t *testing.T) {
			h, r := discovered(t, withLanes(lanes[0], lanes[1]))
			h.announce(r)
			h.run(2 * time.Minute)
			h.drain()
			// An address record for the host's name from the stranger's own address: taken
			// (any host may say where a name is), and the instance lists the address.
			h.injectMsgB(stranger, message{response: true, answers: []record{{name: name{"emm", "local"}, typ: typeA, ttl: hostTTL, addr: strangerIP}}})
			h.run(time.Second)
			for i := 0; i < 5; i++ {
				h.injectMsgB(stranger, message{response: true, answers: []record{variant}})
				h.run(2 * time.Second)
				h.announce(r) // the real host announces its own spelling
				h.run(2 * time.Second)
			}
			for _, e := range h.drain() {
				if e.Kind == Removed || e.Instance.Name != "Digitakt" {
					t.Errorf("event %s: the stranger made the instance change its name", kinds([]Event{e}))
				}
			}
			if in := h.e.insts["digitakt"]; in == nil || in.label != "Digitakt" {
				t.Errorf("the instance is spelled %+v", in)
			}
		})
	}
}

// piLabelled is the Mainframe's two NICs announcing one service.
func piLabelled(label string) (wired, wifi *responder) {
	mk := func(ip netip.Addr) *responder {
		s := oneService(label)
		s.addrs = []netip.Addr{ip}
		return &responder{p: avahiStyle, addr: ip, svcs: []svc{s}}
	}
	return mk(wiredIP), mk(wifiIP)
}

// A host with two NICs renames its service. Avahi and mDNSResponder say goodbye
// for the old name on every interface and announce the new one two or three times
// (Avahi: on both NICs, the second NIC up to 18 s after the first on the real
// LAN): with the goodbyes in, the new spelling is taken once the last NIC has
// withdrawn the old one, and the consumer sees one Removed and one Added.
func TestDualNICRenameWithGoodbyesIsOneRemovedAndAdded(t *testing.T) {
	for _, lanes := range [][2]bool{{false, true}, {true, true}} {
		for _, late := range []time.Duration{0, 2800 * time.Millisecond, 17600 * time.Millisecond} {
			for _, gap := range []time.Duration{0, 300 * time.Millisecond, 900 * time.Millisecond} {
				t.Run(fmt.Sprintf("lanes A=%v B=%v wifi %v late, %v between goodbye and announcement", lanes[0], lanes[1], late, gap), func(t *testing.T) {
					h := newHarness(t, withLanes(lanes[0], lanes[1]))
					oldWired, oldWifi := piLabelled("FM1 Community")
					newWired, newWifi := piLabelled("FM1 community")
					h.segment[2] = []*responder{oldWired, oldWifi}
					h.setIfaces(ethA)
					h.announce(oldWired)
					h.announce(oldWifi)
					h.run(time.Minute)
					h.drain()
					// The renamed host answers questions under its new name from now on.
					h.segment[2] = []*responder{newWired, newWifi}
					// Both NICs say goodbye; the Wi-Fi NIC, late, says everything late.
					send := func(r *responder, pkts [][]byte, at time.Duration) {
						for _, p := range pkts {
							h.deliverAt(h.now.Add(at), laneB, 0, netip.AddrPortFrom(r.addr, 5353), p)
						}
					}
					send(oldWired, oldWired.goodbye(), 0)
					send(oldWifi, oldWifi.goodbye(), late)
					for i := 0; i < 3; i++ { // announced three times, a second apart
						at := gap + time.Duration(i)*time.Second
						send(newWired, newWired.announce(), at)
						send(newWifi, newWifi.announce(), at+late)
					}
					h.run(time.Minute)
					want := []string{"removed:FM1 Community", "added:FM1 community"}
					var got []string
					for _, e := range h.drain() {
						if e.Kind == Removed || e.Instance.Name != "FM1 Community" { // (an address list that changed on the way is no business of this test)
							got = append(got, e.Kind.String()+":"+e.Instance.Name)
						}
					}
					// Added events of the old name (addresses changing meanwhile) may sit between.
					got = slices.DeleteFunc(got, func(s string) bool { return s == "added:FM1 Community" })
					if !slices.Equal(got, want) {
						t.Errorf("events %q, want %q", got, want)
					}
					if in := h.e.insts["fm1 community"]; in == nil || in.label != "FM1 community" {
						t.Errorf("the instance is spelled %+v", in)
					}
				})
			}
		}
	}
}

// What the rule cannot do: a stranger and a NIC look alike (see respell), so a
// spelling is refused for as long as another source that is still one of the
// host's addresses announces the old one. When one NIC renames without a goodbye
// and the other is just as silent, each is refused for the other's sake until
// the old announcements lapse (the PTR's TTL: 75 minutes); the old record is not
// refreshed meanwhile (the answers carry the new spelling, which is ignored), so
// it ends at its TTL, and the new spelling appears with the next announcement.
func TestDualNICRenameWithoutAnyGoodbyeWaitsForTheOldNameToLapse(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	oldWired, oldWifi := piLabelled("FM1 Community")
	newWired, newWifi := piLabelled("FM1 community")
	h.segment[2] = []*responder{oldWired, oldWifi}
	h.setIfaces(ethA)
	h.announce(oldWired)
	h.announce(oldWifi)
	h.run(time.Minute)
	h.drain()
	h.segment[2] = []*responder{newWired, newWifi}
	h.announce(newWired)
	h.announce(newWifi)
	h.run(50 * time.Minute)
	for _, e := range h.drain() {
		if e.Kind == Removed || e.Instance.Name != "FM1 Community" {
			t.Fatalf("event %s inside the old announcements' lifetime", kinds([]Event{e}))
		}
	}
	h.run(40 * time.Minute) // past the 75 minutes
	h.announce(newWired)
	h.announce(newWifi)
	h.run(time.Minute)
	var got []string
	for _, e := range h.drain() {
		got = append(got, e.Kind.String()+":"+e.Instance.Name)
	}
	if !slices.Contains(got, "added:FM1 community") {
		t.Errorf("events %q: the new spelling was never taken after the old one lapsed", got)
	}
}

// One NIC that is gone (the Wi-Fi was switched off, the host was renumbered) must
// not hold the old spelling for 75 minutes: when the host's addresses are known
// and it is no longer one of them, its announcement does not count. Its address
// record lapses after two minutes.
func TestAnnouncerThatIsNoLongerAnAddressOfTheHostDoesNotBlockARename(t *testing.T) {
	t.Run("a NIC that went away", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		oldWired, oldWifi := piLabelled("FM1 Community")
		newWired, _ := piLabelled("FM1 community")
		h.segment[2] = []*responder{oldWired, oldWifi}
		h.setIfaces(ethA)
		h.announce(oldWired)
		h.announce(oldWifi)
		h.run(time.Minute)
		h.drain()
		h.segment[2] = []*responder{oldWired} // the Wi-Fi NIC is gone, without a word
		h.run(5 * time.Minute)
		h.drain()
		// The wired NIC renames the service (goodbye for the old name, then the new one).
		h.segment[2] = []*responder{newWired}
		h.goodbye(oldWired)
		h.run(300 * time.Millisecond)
		h.announce(newWired)
		h.run(10 * time.Second)
		if got, want := kinds(h.drain()), []string{"removed:FM1 Community", "added:FM1 community"}; !slices.Equal(got, want) {
			t.Errorf("events %q, want %q", got, want)
		}
	})
	t.Run("a host that came back at another address and is renamed", func(t *testing.T) {
		for _, lanes := range [][2]bool{{false, true}, {true, true}} {
			t.Run(fmt.Sprintf("lanes A=%v B=%v", lanes[0], lanes[1]), func(t *testing.T) {
				h := newHarness(t, withLanes(lanes[0], lanes[1]), withSeed(2))
				old := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Op-1")}}
				h.segment[2] = []*responder{old}
				h.setIfaces(ethA)
				h.announce(old)
				h.run(3 * time.Minute)
				h.drain()
				// A power loss; the host comes back at another address and announces the same service.
				newIP := netip.MustParseAddr("192.168.1.51")
				s := oneService("Op-1")
				s.addrs = []netip.Addr{newIP}
				nr := &responder{p: avahiStyle, addr: newIP, svcs: []svc{s}}
				h.segment[2] = []*responder{nr}
				h.announce(nr)
				h.run(5 * time.Minute)
				h.drain()
				// The endpoint's name changes by letter case only (no goodbye: the process was killed).
				s.label = "OP-1"
				nr.svcs[0] = s
				h.announce(nr)
				var got time.Duration = -1
				renamed := h.now
				for m := 0; m < 20 && got < 0; m++ {
					h.run(15 * time.Second)
					for _, e := range h.drain() {
						if e.Kind == Added && e.Instance.Name == "OP-1" {
							got = h.now.Sub(renamed)
						}
					}
				}
				if got < 0 || got > 15*time.Second {
					t.Errorf("reported as OP-1 after %v (spelled %q), want at once: the old address is gone", got, h.e.insts["op-1"].label)
				}
			})
		}
	})
}

// Everything the engine stored moves with a clock that was set back, announcers'
// expiries included, and a wake from sleep gives every announcer the same ten
// seconds as every record: an announcement that lapsed meanwhile, or that was good
// for another hour, must not decide who may rename the service.
func TestAnnouncersFollowTheClockAndTheWake(t *testing.T) {
	setup := func(t *testing.T) *harness {
		h := newHarness(t, withLanes(false, true))
		wired, wifi := piLabelled("FM1 Community")
		h.segment[2] = []*responder{wired, wifi}
		h.setIfaces(ethA)
		h.announce(wired)
		h.announce(wifi)
		h.run(time.Minute)
		h.drain()
		if n := len(h.e.insts["fm1 community"].announcers); n != 2 {
			t.Fatalf("setup: %d announcers", n)
		}
		return h
	}
	t.Run("clock set back", func(t *testing.T) {
		// A step back is a wake as well (see wake): after the instants have been moved
		// with the clock, every announcer has the wake's ten seconds. (Left alone they
		// lay an hour further ahead than they were, and held the spelling that long.)
		h := setup(t)
		in := h.e.insts["fm1 community"]
		h.now = h.now.Add(-time.Hour)
		h.adv()
		for _, a := range in.announcers {
			if got := a.until.Sub(h.now); got < 0 || got > h.e.t.wakeCap {
				t.Errorf("after the step back an announcement lapses %v ahead, want 0..%v like every record", got, h.e.t.wakeCap)
			}
		}
	})
	t.Run("stepBack alone keeps the intervals", func(t *testing.T) {
		h := setup(t)
		in := h.e.insts["fm1 community"]
		before := in.announcers[0].until.Sub(h.now)
		h.e.stepBack(-time.Hour)
		if got := in.announcers[0].until.Sub(h.now.Add(-time.Hour)); got != before {
			t.Errorf("an announcement lapses %v ahead after the instants were moved, %v before", got, before)
		}
	})
	t.Run("wake from sleep", func(t *testing.T) {
		h := setup(t)
		in := h.e.insts["fm1 community"]
		h.now = h.now.Add(3 * time.Hour) // asleep: the announcements are long over
		h.adv()
		for _, a := range in.announcers {
			if got := a.until.Sub(h.now); got < 0 || got > h.e.t.wakeCap {
				t.Errorf("after the wake an announcement lapses %v ahead, want 0..%v like every record", got, h.e.t.wakeCap)
			}
		}
	})
	t.Run("wake after a short sleep cuts what was good for an hour", func(t *testing.T) {
		h := setup(t)
		in := h.e.insts["fm1 community"]
		h.now = h.now.Add(time.Minute)
		h.adv()
		for _, a := range in.announcers {
			if got := a.until.Sub(h.now); got > h.e.t.wakeCap {
				t.Errorf("after the wake an announcement is good for another %v", got)
			}
		}
	})
}

// The list of sources that announce an instance holds four. A full list gives up
// one that has lapsed or that is no longer an address of the host, and otherwise
// does not grow (a stranger cannot push the real sources out, and the real ones
// cannot be crowded out by it).
func TestAnnouncerListIsBoundedAndGivesUpDeadWeight(t *testing.T) {
	setup := func(hostAddrs ...string) (*harness, *inst) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		s := oneService("Digitakt")
		s.addrs = nil
		for _, a := range hostAddrs {
			s.addrs = append(s.addrs, netip.MustParseAddr(a))
		}
		h.announce(&responder{p: avahiStyle, addr: devIP, svcs: []svc{s}})
		h.run(time.Second)
		in := h.e.insts["digitakt"]
		if in == nil || in.srv == nil {
			t.Fatal("setup: not found")
		}
		in.announcers = nil
		return h, in
	}
	src := func(last int) netip.Addr { return netip.MustParseAddr("192.168.1." + fmt.Sprint(last)) }
	t.Run("a full list does not grow", func(t *testing.T) {
		h, in := setup("192.168.1.50", "192.168.1.51", "192.168.1.52", "192.168.1.53") // four NICs
		until := h.now.Add(time.Hour)
		for i := 0; i < maxAnnouncers; i++ {
			h.e.noteAnnouncer(in, src(50+i), until, h.now)
		}
		h.e.noteAnnouncer(in, src(99), until, h.now)
		if len(in.announcers) != maxAnnouncers {
			t.Errorf("%d announcers, want at most %d", len(in.announcers), maxAnnouncers)
		}
		for _, a := range in.announcers {
			if a.src == src(99) {
				t.Error("a source was added to a list of live announcers that is full")
			}
		}
	})
	t.Run("an announcement that lapsed makes room", func(t *testing.T) {
		h, in := setup("192.168.1.50", "192.168.1.51", "192.168.1.52", "192.168.1.53")
		h.e.noteAnnouncer(in, src(50), h.now.Add(time.Hour), h.now)
		h.e.noteAnnouncer(in, src(51), h.now.Add(-time.Second), h.now) // lapsed
		h.e.noteAnnouncer(in, src(52), h.now.Add(time.Hour), h.now)
		h.e.noteAnnouncer(in, src(53), h.now.Add(time.Hour), h.now)
		h.e.noteAnnouncer(in, src(99), h.now.Add(time.Hour), h.now)
		if !slices.ContainsFunc(in.announcers, func(a announcer) bool { return a.src == src(99) }) || len(in.announcers) != maxAnnouncers {
			t.Errorf("announcers %v", in.announcers)
		}
	})
	t.Run("a source that is no longer an address of the host makes room", func(t *testing.T) {
		h, in := setup("192.168.1.50")
		until := h.now.Add(time.Hour)
		for i := 0; i < maxAnnouncers; i++ { // only .50 is an address of the host
			h.e.noteAnnouncer(in, src(50+i), until, h.now)
		}
		h.e.noteAnnouncer(in, src(99), until, h.now)
		if !slices.ContainsFunc(in.announcers, func(a announcer) bool { return a.src == src(99) }) {
			t.Errorf("announcers %v: a source that is not the host's was kept in front of a new one", in.announcers)
		}
		if !slices.ContainsFunc(in.announcers, func(a announcer) bool { return a.src == src(50) }) {
			t.Errorf("announcers %v: the host's own source was given up", in.announcers)
		}
	})
}
