package mdns

import (
	"fmt"
	"net/netip"
	"testing"
	"time"
)

// A host that floods the link with PTR records for names nobody backs with an SRV
// record (a broken or hostile one) must not cost the other hosts' discovery, nor
// much CPU. Each such name is asked about with back-off; what an interface asks is
// limited by a bucket; and what must be true is that the bucket is shared fairly
// and that waiting for it is cheap.

// floodRun feeds an engine, with the clock stepped the way the real run loop steps
// it (it wakes only at the engine's own deadline or when a datagram arrives), a
// Poisson stream of fresh junk names from one stranger, rate per second, and
// announces one real PTR-only device (what Avahi's 512-byte legacy reply gives for
// an endpoint whose records do not fit: its SRV, TXT and address have to be asked
// for) at announceAt. It returns how long the device took to be reported (-1: never
// in the time given) and the number of times the engine was made to run by its own
// timers, per second.
type floodResult struct {
	found      time.Duration
	passesPerS float64
	sent       int
	instances  int
}

func floodRun(t *testing.T, lanes [2]bool, rate float64, seed uint64, announceAt, total time.Duration, real string, stopWhenFound bool) floodResult {
	t.Helper()
	h := newHarness(t, withLanes(lanes[0], lanes[1]), withSeed(seed))
	h.loopback = false
	h.setIfaces(ethA)
	h.run(10 * time.Second)
	h.drain()
	rng := newSeededRand(seed + 99)
	start := h.now
	end := start.Add(total)
	announce := start.Add(announceAt)
	announced := false
	var announcedAt, foundAt time.Time
	n := 0
	junk := func() []byte {
		n++
		return mustEncode(t, message{response: true, answers: []record{{name: svcLabels, typ: typePTR, ttl: 7200, ptr: instanceName(fmt.Sprintf("Junk %06d", n))}}})
	}
	nextJunk := start.Add(time.Duration(rng.ExpFloat64() / rate * float64(time.Second)))
	sent0 := len(h.h.sent)
	var passes int
	for h.now.Before(end) {
		// The next thing that happens: the engine's own deadline, a datagram, the device's announcement.
		next := h.e.nextWake()
		if nextJunk.Before(next) {
			next = nextJunk
		}
		if !announced && announce.Before(next) {
			next = announce
		}
		if next.After(end) {
			next = end
		}
		if next.Before(h.now) {
			next = h.now
		}
		h.now = next
		switch {
		case !announced && !h.now.Before(announce):
			announced = true
			announcedAt = h.now
			h.segment[2] = []*responder{{p: omittingStyle, addr: devIP, svcs: []svc{oneService(real)}}}
			h.e.packet(h.now, laneB, 0, netip.MustParseAddrPort(devSrc), mustEncode(t, message{response: true, answers: []record{{name: svcLabels, typ: typePTR, ttl: 4500, ptr: instanceName(real)}}}))
		case !h.now.Before(nextJunk):
			h.e.packet(h.now, laneB, 0, netip.MustParseAddrPort("192.168.1.99:5353"), junk())
			nextJunk = nextJunk.Add(time.Duration(rng.ExpFloat64() / rate * float64(time.Second)))
		default:
			// A timer: what the engine does by itself. (The run loop does one pass per wake.)
			h.e.advance(h.now)
			passes++
		}
		// What the fake network delivers (the responder's answers).
		for {
			i := -1
			for k, dl := range h.inbox {
				if !dl.at.After(h.now) {
					i = k
					break
				}
			}
			if i < 0 {
				break
			}
			dl := h.inbox[i]
			h.inbox = append(h.inbox[:i], h.inbox[i+1:]...)
			h.e.packet(h.now, dl.lane, dl.idx, dl.src, dl.pkt)
		}
		for _, e := range h.drain() {
			if e.Kind == Added && e.Instance.Name == real && foundAt.IsZero() {
				foundAt = h.now
			}
		}
		if h.e.pollDue(h.now) {
			h.e.setInterfaces(h.now, h.ifaces, nil)
		}
		if stopWhenFound && !foundAt.IsZero() {
			break
		}
	}
	res := floodResult{found: -1, passesPerS: float64(passes) / h.now.Sub(start).Seconds(), sent: len(h.h.sent) - sent0, instances: len(h.e.insts)}
	if !foundAt.IsZero() {
		res.found = foundAt.Sub(announcedAt)
	}
	return res
}

// A real device that announces its PTR record alone during a flood from another
// host is asked for its records and reported within a few seconds, whatever the
// flood's random timing, on lane B alone and on both lanes.
func TestPTROnlyRealDeviceIsFoundDuringAFloodOfJunk(t *testing.T) {
	const limit = 5 * time.Second
	for _, lanes := range [][2]bool{{false, true}, {true, true}} {
		for _, rate := range []float64{20, 100} {
			t.Run(fmt.Sprintf("lanes A=%v B=%v %v/s", lanes[0], lanes[1], rate), func(t *testing.T) {
				var worst time.Duration
				seeds := uint64(8)
				if rate > 50 {
					seeds = 2
				}
				for seed := uint64(1); seed <= seeds; seed++ {
					for _, real := range []string{"AAA Real", "ZZZ Real"} { // not decided by the order of the names
						res := floodRun(t, lanes, rate, seed, 5*time.Second, 30*time.Second, real, true)
						if res.found < 0 || res.found > limit {
							t.Errorf("seed %d %q: found after %v (never: -1ns), want within %v", seed, real, res.found, limit)
						}
						worst = max(worst, res.found)
					}
				}
				t.Logf("worst time to find the device: %v", worst)
			})
		}
	}
}

// Waiting for the bucket is cheap: the engine wakes when the bucket has room, once
// for all the instances that wait, not at an offset of its own for each of them
// (which made 512 instances waiting for a token cost 3678 passes a second of the
// run loop, each a walk over every instance, 27% of a core; 4700 a second at
// 200 names a second). Round 1, which had no bucket, needed 135 at 20 a second.
// What is left is what each arriving name brings with it: its own settle time and
// the end of its 30 s without an SRV record.
func TestWaitingForTheFetchBucketIsCheap(t *testing.T) {
	for _, tc := range []struct {
		lanes [2]bool
		rate  float64
		total time.Duration
	}{{[2]bool{false, true}, 20, 25 * time.Second}, {[2]bool{true, true}, 20, 25 * time.Second}, {[2]bool{false, true}, 200, 10 * time.Second}} {
		t.Run(fmt.Sprintf("lanes A=%v B=%v %v/s", tc.lanes[0], tc.lanes[1], tc.rate), func(t *testing.T) {
			res := floodRun(t, tc.lanes, tc.rate, 3, 5*time.Second, tc.total, "AAA Real", false)
			limit := 100 + 2.5*tc.rate
			t.Logf("%.0f engine passes a second (limit %.0f), %d datagrams sent, %d instances held", res.passesPerS, limit, res.sent, res.instances)
			if res.passesPerS > limit {
				t.Errorf("%.0f passes a second for a flood of %v names/s, want at most %.0f", res.passesPerS, tc.rate, limit)
			}
			if res.found < 0 || res.found > 5*time.Second {
				t.Errorf("the real device was found after %v", res.found)
			}
		})
	}
}

// The share one host gets of the bucket must not slow a real host down that has
// all of the Mainframe's 18 endpoints to be asked about (what a PTR-only
// announcement leaves): their questions go out at once.
func TestEighteenPTROnlyEndpointsOfOneHostAreAskedAboutAtOnce(t *testing.T) {
	for _, lanes := range [][2]bool{{true, true}, {false, true}} {
		t.Run(fmt.Sprintf("lanes A=%v B=%v", lanes[0], lanes[1]), func(t *testing.T) {
			h := newHarness(t, withLanes(lanes[0], lanes[1]))
			var svcs []svc
			var ptrs []record
			for i := 0; i < 18; i++ {
				s := oneService(fmt.Sprintf("Endpoint %02d", i))
				s.port = uint16(5004 + 2*i)
				svcs = append(svcs, s)
				ptr, _, _, _ := s.records(0, true)
				ptrs = append(ptrs, ptr)
			}
			h.setIfaces(ethA)
			h.run(time.Second)
			h.drain()
			h.segment[2] = []*responder{{p: omittingStyle, addr: devIP, svcs: svcs}} // it answers questions, but volunteers nothing
			h.injectMsgB(devSrc, message{response: true, answers: ptrs})
			start := h.now
			var last time.Time
			var n int
			for h.now.Sub(start) < 5*time.Second {
				h.run(10 * time.Millisecond)
				for _, e := range h.drain() {
					if e.Kind == Added {
						n++
						last = h.now
					}
				}
			}
			if n != 18 {
				t.Fatalf("%d of 18 reported", n)
			}
			if d := last.Sub(start); d > time.Second {
				t.Errorf("the last endpoint was reported after %v, want about 0.5 s", d)
			}
		})
	}
}
