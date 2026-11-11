package mdns

import (
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"
)

// junkPTRs sends datagrams of PTR records for n distinct instance names, long
// TTL, from a stranger: names nobody ever backs with an SRV record.
func junkPTRs(h *harness, n int) {
	const perPacket = 80
	for i := 0; i < n; i += perPacket {
		var recs []record
		for j := i; j < i+perPacket && j < n; j++ {
			recs = append(recs, record{name: svcLabels, typ: typePTR, ttl: 7200, ptr: instanceName(fmt.Sprintf("Junk %04d", j))})
		}
		h.injectMsgB("192.168.1.99:5353", message{response: true, answers: recs})
	}
}

// The instance table is bounded, and what fills it must not blind discovery:
// announcements nobody ever resolves are the first to make room, and do not
// outlive a short while without an SRV record.
func TestJunkCannotFillTheInstanceTable(t *testing.T) {
	t.Run("a real device is still found", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		junkPTRs(h, 7*80) // 560 > 512, TTL two hours
		if n := len(h.e.insts); n != maxInstances {
			t.Fatalf("setup: %d instances held", n)
		}
		r := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Real Device")}}
		h.announce(r)
		h.run(30 * time.Second)
		var found bool
		for _, e := range h.drain() {
			if e.Kind == Added && e.Instance.Name == "Real Device" {
				found = true
			}
		}
		if !found {
			t.Error("the real device announced after the flood was never reported")
		}
		if n := len(h.e.insts); n > maxInstances {
			t.Errorf("%d instances held, the cap is %d", n, maxInstances)
		}
	})
	t.Run("unresolved announcements do not live for their TTL", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		junkPTRs(h, 200)
		h.run(10 * time.Second)
		if len(h.e.insts) == 0 {
			t.Fatal("dropped before it had a chance to be resolved")
		}
		h.run(2 * time.Minute)
		if n := len(h.e.insts); n != 0 {
			t.Errorf("%d junk instances still held two minutes later, with an SRV query unanswered all along", n)
		}
		h.noEvents()
	})
	t.Run("what the flood costs the network is bounded", func(t *testing.T) {
		h := newHarness(t, withLanes(true, true))
		h.setIfaces(ethA)
		h.h.sent = nil
		junkPTRs(h, 76) // one datagram's worth
		h.run(10 * time.Minute)
		// Before: 1330 queries in five minutes (each junk name asked for with
		// back-off up to five minutes, on both lanes).
		fetches := 0
		for _, p := range h.h.sent {
			for _, q := range p.msg.questions {
				if q.typ == typeSRV {
					fetches++
				}
			}
		}
		if limit := 76 * 2 * 6; fetches > limit {
			t.Errorf("%d SRV questions for 76 junk names, want at most %d", fetches, limit)
		}
	})
	t.Run("an instance that is resolved is never evicted by junk", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		manyOnOneHost(t, h, maxInstances)
		junkPTRs(h, 400)
		h.run(30 * time.Second)
		h.noEvents()
		if n := len(h.e.insts); n != maxInstances {
			t.Errorf("%d instances held", n)
		}
		for i := 0; i < maxInstances; i++ {
			if in := h.e.insts[foldString(fmt.Sprintf("Inst %02d", i))]; in == nil || in.emitted == nil {
				t.Fatalf("resolved instance %d was evicted", i)
			}
		}
		if n := h.logCount("too many service instances"); n != 1 {
			t.Errorf("the cap was announced %d times, want once", n)
		}
		// An instance already known still gets updates when the table is full.
		ptr := record{name: svcLabels, typ: typePTR, ttl: 0, ptr: instanceName("Inst 03")}
		h.injectMsgB(devSrc, message{response: true, answers: []record{ptr}})
		if m := h.e.insts["inst 03"].seen[2]; m == nil || !m.dying {
			t.Error("a goodbye for a known instance was ignored when the table was full")
		}
	})
	t.Run("an instance being looked up is not evicted", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		resolveNow(t, h, 1, "Looked Up")
		junkPTRs(h, 7*80)
		if h.e.insts["looked up"] == nil {
			t.Error("the instance a lookup waits for was evicted")
		}
	})
}

// RFC 6762 sections 18.3 and 18.11: a message with a non-zero OPCODE or RCODE is
// silently ignored.
func TestMessagesWithOpcodeOrRcodeAreIgnored(t *testing.T) {
	ptr, srv, txt, addrs := oneService("Digitakt").records(0, true)
	good := mustEncode(t, message{response: true, answers: append([]record{ptr, srv, txt}, addrs...)})
	with := func(opcode, rcode byte) []byte {
		b := append([]byte(nil), good...)
		b[2] |= opcode << 3
		b[3] |= rcode
		return b
	}
	for _, tc := range []struct {
		what   string
		opcode byte
		rcode  byte
		ok     bool
	}{
		{"zero", 0, 0, true},
		{"RCODE 1", 0, 1, false}, {"RCODE 2", 0, 2, false}, {"RCODE 3", 0, 3, false}, {"RCODE 5", 0, 5, false},
		{"OPCODE 1", 1, 0, false}, {"OPCODE 2", 2, 0, false}, {"OPCODE 4", 4, 0, false}, {"OPCODE 5", 5, 0, false},
		{"both", 4, 3, false},
	} {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		h.injectB(devSrc, with(tc.opcode, tc.rcode))
		h.run(time.Second)
		if got := len(names(h.drain(), Added)) == 1; got != tc.ok {
			t.Errorf("%s: accepted = %v, want %v", tc.what, got, tc.ok)
		}
		if st := h.e.snapshotStats(); !tc.ok && (st.Rejected != 1 || st.Malformed != 0) {
			t.Errorf("%s: stats %+v, want it counted as rejected, not malformed", tc.what, st)
		}
	}
	// On lane A as well.
	h := newHarness(t, withLanes(true, false))
	h.setIfaces(ethA)
	h.run(150 * time.Millisecond)
	var id uint16
	for id = range h.e.ifs[2].ids {
	}
	b := with(0, 3)
	b[0], b[1] = byte(id>>8), byte(id)
	h.injectA(2, devSrc, b)
	h.run(time.Second)
	h.noEvents()
	// A looped-back copy of our own query with a non-zero OPCODE is not an echo.
	h2 := newHarness(t, withLanes(false, true))
	h2.loopback = false
	h2.setIfaces(ethA)
	h2.run(time.Second)
	own := append([]byte(nil), h2.e.ifs[2].bSent...)
	own[2] |= 4 << 3
	h2.e.packet(h2.now, laneB, 0, netip.MustParseAddrPort("192.168.1.5:5353"), own)
	if h2.e.ifs[2].bEchoed {
		t.Error("a query with a non-zero OPCODE was taken for our echo")
	}
}

// junkBatch is one datagram's worth (76) of PTR records for the same names each
// time, long TTL, from a stranger.
func junkBatch(n int) []record {
	var recs []record
	for j := 0; j < n; j++ {
		recs = append(recs, record{name: svcLabels, typ: typePTR, ttl: 7200, ptr: instanceName(fmt.Sprintf("Junk %06d", j))})
	}
	return recs
}

// srvQuestionsFor counts the SRV questions for one instance name sent between from
// and to, on both lanes.
func srvQuestionsFor(pkts []sentPkt, label string, from, to time.Time) (n int) {
	for _, p := range pkts {
		if p.at.Before(from) || p.at.After(to) {
			continue
		}
		for _, q := range p.msg.questions {
			if q.typ == typeSRV && q.name.equal(instanceName(label)) {
				n++
			}
		}
	}
	return n
}

// An unresolved instance is dropped after 30 s (and the oldest is evicted at the
// cap), but the next PTR for the name must not start the whole series of
// questions over: the same 76 names announced again every 31 s, 45 bytes a
// second of attacker traffic, made every client send 23 query datagrams a
// second, 500 times the datagrams it received. The back-off (RFC 6762 section
// 5.2) goes on where it stopped.
func TestRepeatedJunkIsAskedAboutWithBackOff(t *testing.T) {
	h := newHarness(t, withLanes(true, true))
	h.setIfaces(ethA)
	h.run(10 * time.Second)
	batch := junkBatch(76)
	var mark time.Time
	markIdx := 0
	for tm := time.Duration(0); tm < 15*time.Minute; tm += 31 * time.Second {
		if tm >= 10*time.Minute && mark.IsZero() {
			mark, markIdx = h.now, len(h.h.sent)
		}
		h.injectMsgB("192.168.1.99:5353", message{response: true, answers: batch})
		h.run(31 * time.Second)
	}
	rate := float64(len(h.h.sent)-markIdx) / h.now.Sub(mark).Seconds()
	t.Logf("steady state: %.2f query datagrams/s (before: 23.0, the browse queries alone are about 0.1)", rate)
	if rate > 1.0 {
		t.Errorf("%.2f query datagrams a second in steady state for a 45 B/s trickle of junk", rate)
	}
	if n := len(h.e.tombs); n > maxTombstones {
		t.Errorf("%d tombstones", n)
	}
}

func TestNameDroppedUnresolvedResumesItsBackOff(t *testing.T) {
	ptrOnly := func(label string) message {
		return message{response: true, answers: []record{{name: svcLabels, typ: typePTR, ttl: 4500, ptr: instanceName(label)}}}
	}
	t.Run("the series does not start over", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		h.injectMsgB("192.168.1.99:5353", ptrOnly("Junk"))
		h.run(40 * time.Second)
		first := srvQuestionsFor(h.h.sent, "Junk", epoch, h.now)
		if first < 4 {
			t.Fatalf("setup: only %d questions in the first series", first)
		}
		if len(h.e.insts) != 0 {
			t.Fatal("setup: the instance was not dropped")
		}
		again := h.now
		h.injectMsgB("192.168.1.99:5353", ptrOnly("Junk"))
		h.run(20 * time.Second)
		if n := srvQuestionsFor(h.h.sent, "Junk", again, h.now); n > 1 {
			t.Errorf("%d questions in the 20 s after the name came back, want the back-off to go on (at most one)", n)
		}
	})
	t.Run("a device that announces its SRV record along with the PTR is found at once", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		h.injectMsgB("192.168.1.99:5353", ptrOnly("Digitakt")) // somebody poisons the name
		h.run(40 * time.Second)
		h.drain()
		h.announce(&responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}})
		h.run(time.Second)
		if got := names(h.drain(), Added); len(got) != 1 {
			t.Errorf("Added = %q, the real device was not found within a second", got)
		}
	})
	t.Run("a tombstone is forgotten after ten minutes", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		h.injectMsgB("192.168.1.99:5353", ptrOnly("Junk"))
		h.run(40 * time.Second)
		h.run(11 * time.Minute)
		again := h.now
		h.injectMsgB("192.168.1.99:5353", ptrOnly("Junk"))
		h.run(2 * time.Second)
		if n := srvQuestionsFor(h.h.sent, "Junk", again, h.now); n < 2 {
			t.Errorf("%d questions in the first 2 s of a name unheard of for 11 minutes, want a fresh series", n)
		}
	})
	t.Run("the table is bounded", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		for i := 0; i < 5; i++ {
			junkPTRs(h, 400) // 400 fresh names each time (the same ones: junkPTRs counts from 0)
			h.run(40 * time.Second)
		}
		for i := 0; i < 3*maxTombstones/80; i++ {
			var recs []record
			for j := 0; j < 80; j++ {
				recs = append(recs, record{name: svcLabels, typ: typePTR, ttl: 7200, ptr: instanceName(fmt.Sprintf("Flood %d-%d", i, j))})
			}
			h.injectMsgB("192.168.1.99:5353", message{response: true, answers: recs})
			h.run(40 * time.Second)
		}
		if n := len(h.e.tombs); n > maxTombstones || n == 0 {
			t.Errorf("%d tombstones, want 1..%d", n, maxTombstones)
		}
	})
	t.Run("an evicted instance leaves one too", func(t *testing.T) {
		h := newHarness(t, withLanes(false, true))
		h.setIfaces(ethA)
		junkPTRs(h, maxInstances)
		h.run(5 * time.Second)
		junkPTRs(h, maxInstances+10) // 10 new names push out the oldest
		if len(h.e.tombs) == 0 {
			t.Error("nothing remembers the instances that were evicted")
		}
	})
}

// Fresh names are not helped by a per-name memory: a flood of different junk
// names each gets its first questions. What is bounded is what an interface sends
// about missing records, per second.
func TestFetchQuestionsAreRateLimitedPerInterface(t *testing.T) {
	h := newHarness(t, withLanes(true, true))
	h.setIfaces(ethA)
	h.run(10 * time.Second)
	start := h.now
	idx := len(h.h.sent)
	n := 0
	for i := 0; i < 400; i++ { // 20 datagrams a second of 76 fresh names for 20 s
		var recs []record
		for j := 0; j < 76; j++ {
			n++
			recs = append(recs, record{name: svcLabels, typ: typePTR, ttl: 7200, ptr: instanceName(fmt.Sprintf("Junk %06d", n))})
		}
		h.injectMsgB("192.168.1.99:5353", message{response: true, answers: recs})
		h.run(50 * time.Millisecond)
	}
	sent := len(h.h.sent) - idx
	secs := h.now.Sub(start).Seconds()
	// One round of questions is a datagram per lane (and an address round another).
	limit := 2*(h.e.t.fetchBurst+int(secs*float64(time.Second)/float64(h.e.t.fetchGap))) + 60
	t.Logf("%d datagrams in %.0f s (%.0f/s); limit %d; before: 30325 on lane B alone", sent, secs, float64(sent)/secs, limit)
	if sent > limit {
		t.Errorf("%d query datagrams in %.0f s from a flood of fresh names, want at most %d", sent, secs, limit)
	}
	// Real devices must not wait: they announce SRV and addresses with the PTR.
	h.announce(&responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Real Device")}})
	h.run(2 * time.Second)
	if got := names(h.drain(), Added); !slices.Contains(got, "Real Device") {
		t.Errorf("Added = %q: a real device announced during the flood was not reported", got)
	}
}

// Polls and refresh questions need query IDs, of which an interface has at most
// maxOutIDs outstanding (a reply is believed only for 30 s after its question):
// questions about missing records, which a stranger can cause, leave a quarter of
// them alone.
func TestFetchQuestionsLeaveQueryIDsForPolls(t *testing.T) {
	h := newHarness(t, withLanes(true, false))
	h.setIfaces(ethA)
	h.run(time.Second)
	ifc := h.e.ifs[2]
	for i := 0; i < maxOutIDs*3/4; i++ { // outstanding, and to lapse 10 s from now
		ifc.ids[uint16(60000+i)] = h.now.Add(-20 * time.Second)
	}
	start := h.now
	h.injectMsgB("192.168.1.99:5353", message{response: true, answers: []record{{name: svcLabels, typ: typePTR, ttl: 4500, ptr: instanceName("Junk")}}})
	h.run(9 * time.Second)
	if n := srvQuestionsFor(h.h.sent, "Junk", start, h.now); n != 0 {
		t.Errorf("%d questions about a missing record while three quarters of the query IDs were outstanding", n)
	}
	h.run(15 * time.Second)
	if n := srvQuestionsFor(h.h.sent, "Junk", start, h.now); n == 0 {
		t.Error("the questions never came, although the IDs lapsed")
	}
	// The polls were not held up meanwhile.
	if len(h.sentOn(laneA, 2)) < 4 {
		t.Errorf("%d polls in 25 s", len(h.sentOn(laneA, 2)))
	}
}
