package mdns

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"
)

// A random walk over everything that can happen to the engine at once: several
// responders (one spelling the name another way, two hosts claiming one name),
// announcements and goodbyes, a sibling NIC's cache flush, junk, lookups,
// interface changes and failures of sockets and leaves, deaf multicast, clock
// jumps. Whatever the order, the engine never leaves work due (the harness checks
// that after every step), tells consumers Removed only for names it reported
// present, and drains completely when the network goes away.
func TestRandomWalkOverEverything(t *testing.T) {
	seeds := uint64(25)
	if n, err := strconv.Atoi(os.Getenv("EMMTERM_WALK_SEEDS")); err == nil && n > 0 { // a longer walk for a hunt
		seeds = uint64(n)
	}
	for seed := uint64(1); seed <= seeds; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { randomWalk(t, seed) })
	}
}

func randomWalk(t *testing.T, seed uint64) {
	h := newHarness(t, withSeed(seed))
	rng := h.e.rnd
	wlan := mkIface(3, "wlan0", "10.0.0.5/24")
	alias := ethA
	alias.Addrs = append(append([]netip.Prefix(nil), ethA.Addrs...), netip.MustParsePrefix("192.168.1.6/24"))
	moved := ethA
	moved.Addrs = []netip.Prefix{netip.MustParsePrefix("192.168.1.9/24")}
	ifsets := [][]Iface{{ethA}, {ethA, wlan}, {alias}, {moved}, {wlan}, nil}
	h.setIfaces(ethA)
	mk := func(label, host, ip string, p personality) *responder {
		s := oneService(label)
		s.host = name{host, "local"}
		s.addrs = []netip.Addr{netip.MustParseAddr(ip)}
		return &responder{p: p, addr: s.addrs[0], svcs: []svc{s}}
	}
	rs := []*responder{
		mk("Digitakt", "emm", "192.168.1.50", avahiStyle),
		mk("DIGITAKT", "emm", "192.168.1.51", appleStyle),
		mk("Digitakt", "pi2", "10.0.0.50", avahiStyle),
		mk("Prophet", "emm", "192.168.1.50", omittingStyle),
		mk("Müller", "es", "192.168.1.52", embeddedStyle),
	}
	for step := 0; step < 250; step++ {
		r := rs[rng.IntN(len(rs))]
		switch rng.IntN(17) {
		case 0:
			h.segment[2] = append(h.segment[2][:0:0], rs[rng.IntN(len(rs))])
			h.segment[3] = append(h.segment[3][:0:0], rs[rng.IntN(len(rs))])
		case 1:
			h.segment[2], h.segment[3] = nil, nil
		case 2, 3:
			h.announce(r)
		case 4:
			h.goodbye(r)
		case 5:
			h.ifaces = ifsets[rng.IntN(len(ifsets))]
		case 6: // the clock jumps: forward (a sleep) or, now and then, back
			d := time.Duration(rng.IntN(100)) * time.Minute
			if rng.IntN(4) == 0 {
				d = -d
			}
			h.now = h.now.Add(d)
			h.adv()
		case 7: // a sibling NIC's cache flush
			ip := netip.MustParseAddr(fmt.Sprintf("192.168.1.%d", 190+rng.IntN(15)))
			h.injectMsgB(netip.AddrPortFrom(ip, 5353).String(), message{response: true, answers: []record{addrRec(ip, true)}})
		case 8: // a case variant of a name
			variant := []string{"digitakt", "DIGITAKT", "Digitakt", "prophet"}[rng.IntN(4)]
			h.injectMsgB("192.168.1.99:5353", message{response: true, answers: []record{{name: svcLabels, typ: typePTR, ttl: 4500, ptr: instanceName(variant)}}})
		case 9:
			junkPTRs(h, 1+rng.IntN(100))
		case 10:
			_ = h.e.startResolve(h.now, uint64(step)+1000, []string{"Digitakt", "Prophet", "Nothing"}[rng.IntN(3)])
		case 11:
			if rng.IntN(2) == 0 {
				h.h.querierErr[2] = errors.New("cannot bind")
			} else {
				delete(h.h.querierErr, 2)
			}
		case 12:
			if rng.IntN(2) == 0 {
				h.h.leaveErr[2] = errors.New("no such interface")
			} else {
				delete(h.h.leaveErr, 2)
			}
		case 13:
			h.deafB = !h.deafB
		case 14:
			h.loopback = !h.loopback
		case 15:
			h.injectB("192.168.1.99:5353", []byte{byte(rng.Uint32()), 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
		case 16: // a lane-A reply to a question that is still outstanding, written when the responder was asked and handled now
			idx := 2 + rng.IntN(2)
			if ifc := h.e.ifs[idx]; ifc != nil && len(ifc.ids) > 0 {
				ids := make([]int, 0, len(ifc.ids))
				for id := range ifc.ids {
					ids = append(ids, int(id))
				}
				slices.Sort(ids)
				q := message{id: uint16(ids[rng.IntN(len(ids))]), questions: []question{{name: svcLabels, typ: typePTR}}}
				qb, _ := q.encode()
				for _, rep := range r.answer(qb, true) {
					h.injectA(idx, netip.AddrPortFrom(r.addr, 5353).String(), rep.pkt)
				}
			}
		}
		h.run(time.Duration(rng.IntN(40_000)) * time.Millisecond)
	}
	h.segment[2], h.segment[3] = nil, nil
	h.ifaces = nil
	clear(h.h.leaveErr)
	h.run(3 * time.Hour)
	if len(h.e.ops) != 0 {
		t.Errorf("%d lookups left", len(h.e.ops))
	}
	if len(h.e.insts) != 0 || len(h.e.hosts) != 0 || len(h.e.ifs) != 0 {
		t.Errorf("%d instances, %d hosts, %d interfaces left after the network went away", len(h.e.insts), len(h.e.hosts), len(h.e.ifs))
	}
	up := map[string]bool{}
	for _, e := range h.h.events {
		switch e.Kind {
		case Added:
			up[e.Instance.Name] = true
		case Removed:
			if !up[e.Instance.Name] {
				t.Fatalf("Removed for %q, which was not reported present", e.Instance.Name)
			}
			delete(up, e.Instance.Name)
		}
	}
	if len(up) != 0 {
		t.Errorf("still reported present at the end: %v", up)
	}
}
