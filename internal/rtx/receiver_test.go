package rtx

import (
	"bytes"
	"container/heap"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"reflect"
	"testing"
	"time"
)

const ms = time.Millisecond

// boxPkt is an RTP packet of the box with seq, a timestamp made from it and a list
// of n bytes: a SysEx segment.
func boxPkt(seq uint16, n int) []byte {
	b := binary.BigEndian.AppendUint32([]byte{0x80, 0x61, byte(seq >> 8), byte(seq)}, uint32(seq)*145)
	b = binary.BigEndian.AppendUint32(b, boxSSRC)
	b = append(b, 0x80|byte(n>>8), byte(n))
	b = append(b, 0xF7)
	for i := 1; i < n-1; i++ {
		b = append(b, byte(int(seq)*7+i)&0x7F)
	}
	return append(b, 0xF0)
}

func boxClock(seq uint16) []byte {
	b := boxPkt(seq, 2)[:12]
	return append(b, 0x01, 0xF8)
}

func seqs(from, to uint16) (s []uint16) {
	for q := from; q != to+1; q++ {
		s = append(s, q)
	}
	return s
}

// rxRig calls a receiver by hand, with a fake clock, and records what it does.
type rxRig struct {
	t     *testing.T
	t0    time.Time
	now   time.Time
	r     *receiver
	got   []uint16 // passed on since the last take
	gotAt []time.Duration
	xr    []XR
	xrAt  []time.Duration
}

func newRxRig(t *testing.T) *rxRig {
	g := &rxRig{t: t, t0: time.Unix(1000, 0)}
	g.now = g.t0
	g.r = newReceiver(func(b []byte) {
		seq, _, _ := RTPPeek(b)
		want := boxPkt(seq, 100)
		if len(b) == 14 {
			want = boxClock(seq)
		} else if len(b) > 12+2 {
			want = boxPkt(seq, len(b)-14)
		}
		if !bytes.Equal(b, want) {
			t.Errorf("seq %d was changed on the way", seq)
		}
		g.got = append(g.got, seq)
		g.gotAt = append(g.gotAt, g.now.Sub(g.t0))
	}, func(x XR) {
		g.xr = append(g.xr, x)
		g.xrAt = append(g.xrAt, g.now.Sub(g.t0))
	})
	return g
}

// pkt brings packets in, from a buffer that is used again, as a socket's is.
func (g *rxRig) pkt(ss ...uint16) {
	for _, s := range ss {
		b := boxPkt(s, 100)
		g.r.onPacket(g.now, b)
		clear(b)
	}
}

func (g *rxRig) xt(last, oldest uint16) {
	g.r.onXT(g.now, XT{SSRC: boxSSRC, Last: last, Oldest: oldest})
}

// at moves the clock to t0+to, with every tick that falls due on the way.
func (g *rxRig) at(to time.Duration) {
	g.t.Helper()
	end := g.t0.Add(to)
	for n := 0; ; n++ {
		at, ok := g.r.next()
		if !ok || at.After(end) {
			break
		}
		if n > 10000 {
			g.t.Fatal("tick does not get on")
		}
		if at.After(g.now) {
			g.now = at
		}
		g.r.tick(g.now)
	}
	g.now = end
	g.r.tick(end)
}

func (g *rxRig) wantGot(want ...uint16) {
	g.t.Helper()
	if len(g.got) != len(want) || len(want) > 0 && !reflect.DeepEqual(g.got, want) {
		g.t.Errorf("at %v: passed on %v, want %v", g.now.Sub(g.t0), g.got, want)
	}
	g.got, g.gotAt = nil, nil
}

func (g *rxRig) wantXR(want ...XR) {
	g.t.Helper()
	if len(g.xr) != len(want) || len(want) > 0 && !reflect.DeepEqual(g.xr, want) {
		g.t.Errorf("at %v: asked %+v, want %+v", g.now.Sub(g.t0), g.xr, want)
	}
	g.xr, g.xrAt = nil, nil
}

func (g *rxRig) wantStats(recovered, gaveUp, dup uint64) {
	g.t.Helper()
	var st Stats
	g.r.addTo(&st)
	if st.Recovered != recovered || st.GaveUp != gaveUp || st.DupIn != dup {
		g.t.Errorf("recovered %d, gave up %d, dup %d; want %d, %d, %d", st.Recovered, st.GaveUp, st.DupIn, recovered, gaveUp, dup)
	}
}

func (g *rxRig) wantIdle() {
	g.t.Helper()
	if at, ok := g.r.next(); ok {
		g.t.Errorf("something is still due at %v", at.Sub(g.t0))
	}
	if g.r.held != 0 || g.r.heldBytes != 0 || g.r.missing != 0 {
		g.t.Errorf("%d held (%d bytes), %d missing, want nothing", g.r.held, g.r.heldBytes, g.r.missing)
	}
	for i := range g.r.slots {
		if s := &g.r.slots[i]; s.state != slotEmpty || s.pkt != nil {
			g.t.Fatalf("slot %d is not empty", i)
		}
	}
}

// Nothing lost: every packet is passed on in the call that brings it, and nothing
// is asked for, held or waited for.
func TestReceiverNothingLost(t *testing.T) {
	g := newRxRig(t)
	for s := uint16(0); s < 2000; s++ {
		g.pkt(s)
		g.wantGot(s)
	}
	g.wantXR()
	g.wantStats(0, 0, 0)
	g.wantIdle()
	if n := testing.AllocsPerRun(100, func() {
		g.r.deliver = func([]byte) {}
		b := []byte{0x80, 0x61, byte(g.r.expect >> 8), byte(g.r.expect), 0, 0, 0, 0, 0, 0, 0, 0}
		g.r.onPacket(g.now, b)
	}); n > 2 { // the closure and b of this test
		t.Errorf("%v allocations for a packet in order", n)
	}
}

// One packet lost: asked for at once, what follows waits, and all of it goes on in
// one step when the packet comes.
func TestReceiverOneLost(t *testing.T) {
	g := newRxRig(t)
	g.pkt(0, 1, 3)
	g.wantGot(0, 1)
	g.wantXR(XR{Ack: 1, First: 2, Count: 1})
	g.at(5 * ms)
	g.pkt(4, 5)
	g.wantGot()
	g.wantXR()
	g.at(8 * ms)
	g.pkt(2)
	g.wantGot(2, 3, 4, 5)
	g.wantStats(1, 0, 0)
	if g.r.worst != 8*ms {
		t.Errorf("slowest recovery %v, want 8 ms", g.r.worst)
	}
	g.wantIdle()
	g.pkt(6)
	g.wantGot(6)
}

// The vectors 9a, 9b, 10b and 9d as one exchange: two holes, then an XT that says
// part of the first is lost for good. Only that part is given up, at once; what
// can still come keeps its place.
func TestReceiverWireDocumentExchange(t *testing.T) {
	g := newRxRig(t)
	var wire [][]byte
	ask := g.r.ask
	g.r.ask = func(x XR) { ask(x); x.SSRC = testSSRC; wire = append(wire, x.Marshal()) }
	g.pkt(0x41)
	g.pkt(0x49, 0x4A, 0x4B)
	g.pkt(0x4E)
	g.wantGot(0x41)
	g.pkt(0x4F)
	g.at(4 * ms)
	g.pkt(0x45, 0x46, 0x47, 0x48)
	g.wantGot()
	g.pkt(0x4C, 0x4D)
	x, _ := ParseXT(unhex(t, vec10b))
	g.r.onXT(g.now, x)
	g.wantGot(seqs(0x45, 0x4F)...)
	if len(wire) != 3 || !bytes.Equal(wire[0], unhex(t, vec9a)) || !bytes.Equal(wire[1], unhex(t, vec9b)) || !bytes.Equal(wire[2], unhex(t, vec9d)) {
		t.Errorf("sent % X, want 9a, 9b and 9d", wire)
	}
	g.wantStats(6, 3, 0)
	g.wantIdle()

	// The same XT while 0x46 and 0x4C are still missing: what comes before 0x46 goes
	// on, the two keep their first request's time.
	g = newRxRig(t)
	g.pkt(0x41, 0x49, 0x4A, 0x4B, 0x4D, 0x4E, 0x4F)
	g.wantXR(XR{Ack: 0x41, First: 0x42, Count: 7}, XR{Ack: 0x41, First: 0x4C, Count: 1})
	g.at(10 * ms)
	g.pkt(0x45, 0x47, 0x48)
	g.xt(0x4F, 0x45)
	g.wantGot(0x41, 0x45)
	g.wantXR(XR{Ack: 0x45, First: 0x46}) // asked for 10 ms ago: an acknowledgement only
	g.at(49 * ms)
	g.wantXR()
	g.at(50 * ms)
	g.wantXR(XR{Ack: 0x45, First: 0x46, Count: 1}, XR{Ack: 0x45, First: 0x4C, Count: 1})
	g.pkt(0x46)
	g.wantGot(seqs(0x46, 0x4B)...)
	g.pkt(0x4C)
	g.wantGot(seqs(0x4C, 0x4F)...)
	g.wantStats(5, 3, 0)
	g.wantIdle()
}

// Nobody answers: asked for at 0, 50, 150 and 350 ms, given up at 600 ms and not
// before. What waited goes on with its own seqs.
func TestReceiverGivesUpAt600ms(t *testing.T) {
	g := newRxRig(t)
	g.pkt(10, 13, 14)
	g.at(100 * ms)
	g.pkt(16) // a second hole, 100 ms later
	g.at(599 * ms)
	g.wantGot(10)
	var first, second []time.Duration
	for i, x := range g.xr {
		switch x.First {
		case 11:
			first = append(first, g.xrAt[i])
		case 15:
			second = append(second, g.xrAt[i])
		}
		if x.Ack != 10 || x.Flags != 0 || x.First == 11 && x.Count != 2 || x.First == 15 && x.Count != 1 {
			t.Errorf("XR %+v", x)
		}
	}
	if want := []time.Duration{0, 50 * ms, 150 * ms, 350 * ms}; !reflect.DeepEqual(first, want) {
		t.Errorf("first hole asked for at %v, want %v", first, want)
	}
	if want := []time.Duration{100 * ms, 150 * ms, 250 * ms, 450 * ms}; !reflect.DeepEqual(second, want) {
		t.Errorf("second hole asked for at %v, want %v", second, want)
	}
	g.at(600 * ms)
	g.wantGot(13, 14)
	g.wantStats(0, 2, 0)
	g.at(699 * ms)
	g.wantGot()
	g.at(700 * ms)
	g.wantGot(16)
	g.wantStats(0, 3, 0)
	g.wantIdle()
	g.pkt(11) // too late
	g.pkt(17)
	g.wantGot(17)
	g.wantStats(0, 3, 1)
}

// A hole whose time has run out while another packet came first is still given up.
func TestReceiverGivesUpWhenThePacketComesBeforeTheTimer(t *testing.T) {
	g := newRxRig(t)
	g.pkt(0, 2)
	g.at(599 * ms)
	g.now = g.t0.Add(601 * ms)
	g.pkt(3)
	g.at(602 * ms)
	g.wantGot(0, 2, 3)
	g.wantIdle()
}

func TestReceiverReorderAndDuplicates(t *testing.T) {
	g := newRxRig(t)
	g.pkt(0, 2, 1) // by one
	g.wantGot(0, 1, 2)
	g.wantXR(XR{Ack: 0, First: 1, Count: 1})
	g.pkt(1) // the packet that was asked for comes as well
	g.wantGot()
	g.pkt(4, 5, 6, 3) // by three
	g.wantGot(3, 4, 5, 6)
	g.pkt(8, 8, 6, 0) // a held one twice, passed ones again
	g.wantGot()
	g.pkt(7)
	g.wantGot(7, 8)
	g.wantStats(3, 0, 4)
	g.wantIdle()
}

func TestReceiverSeqWrap(t *testing.T) {
	g := newRxRig(t)
	g.pkt(65533)
	g.pkt(2, 3) // 65534 ... 1 are missing
	g.wantXR(XR{Ack: 65533, First: 65534, Count: 4})
	g.pkt(65534, 0, 1)
	g.wantGot(65533, 65534)
	g.pkt(65535)
	g.wantGot(65535, 0, 1, 2, 3)
	g.wantStats(4, 0, 0)
	g.wantIdle()

	// The same with a tail, an XT whose oldest is before the wrap, and a give-up.
	g = newRxRig(t)
	g.pkt(65534)
	g.xt(3, 65530)
	g.wantXR(XR{Ack: 65534, First: 65535, Flags: XRToEnd})
	g.pkt(2)
	g.xt(3, 1)
	g.wantGot(65534)
	g.at(600 * ms)
	g.wantGot(2)
	g.wantStats(1, 4, 0)
	g.wantIdle()
}

// An XT shows a lost tail; its answer names the end only if it asks for all of it.
func TestReceiverXTAnswers(t *testing.T) {
	g := newRxRig(t)
	g.xt(5, 0) // before the first packet: ignored
	g.wantXR()
	g.pkt(0x108)
	g.xt(0x108, 0x100) // nothing missing
	g.wantXR(XR{Ack: 0x108, First: 0x109})
	g.xt(0x110, 0x106) // vector 10a, answered with 9c
	g.wantXR(XR{Ack: 0x108, First: 0x109, Flags: XRToEnd})
	g.at(14 * ms)
	g.xt(0x110, 0x106) // on their way: an acknowledgement only
	g.wantXR(XR{Ack: 0x108, First: 0x109})
	g.at(15 * ms)
	g.xt(0x110, 0x106)
	g.wantXR(XR{Ack: 0x108, First: 0x109, Flags: XRToEnd})
	// That was no retry: those follow 50, 100 and 200 ms after the last request.
	g.at(590 * ms)
	want := []time.Duration{65 * ms, 165 * ms, 365 * ms}
	if !reflect.DeepEqual(g.xrAt, want) {
		t.Errorf("asked again at %v, want %v", g.xrAt, want)
	}
	for _, x := range g.xr {
		if x != (XR{Ack: 0x108, First: 0x109, Count: 8}) {
			t.Errorf("a retry %+v, want a count and no TO_END", x)
		}
	}
	g.xr, g.xrAt = nil, nil
	// After the retries an XT still has it asked for.
	g.xt(0x110, 0x106)
	g.wantXR(XR{Ack: 0x108, First: 0x109, Flags: XRToEnd})
	g.pkt(seqs(0x109, 0x110)...)
	g.wantGot(seqs(0x108, 0x110)...)
	g.wantStats(8, 0, 0)
	g.wantIdle()

	// A tail longer than 16: a count, and the rest as the first ones come.
	g = newRxRig(t)
	g.pkt(0)
	g.xt(20, 1)
	g.wantXR(XR{Ack: 0, First: 1, Count: 16})
	g.pkt(1, 2)
	g.wantXR(XR{Ack: 1, First: 17, Count: 1}, XR{Ack: 2, First: 18, Count: 1})

	// The endpoint holds nothing any more: all of it is lost, at once.
	g = newRxRig(t)
	g.pkt(0, 2)
	g.wantXR(XR{Ack: 0, First: 1, Count: 1})
	g.xt(5, 6)
	g.wantGot(0, 2)
	g.wantXR(XR{Ack: 5, First: 6})
	g.wantStats(0, 4, 0)
	g.wantIdle()
}

// At most 16 seqs are under way, over all holes together; the rest follow as room
// comes, at the latest when the first requests are 50 ms old.
func TestReceiverAsksForAtMost16AtOnce(t *testing.T) {
	g := newRxRig(t)
	g.pkt(0, 11) // 1-10
	g.pkt(22)    // 12-21
	g.wantXR(XR{Ack: 0, First: 1, Count: 10}, XR{Ack: 0, First: 12, Count: 6})
	g.pkt(1)
	g.wantXR(XR{Ack: 1, First: 18, Count: 1})
	g.at(20 * ms)
	g.pkt(3, 4)
	g.wantXR(XR{Ack: 1, First: 19, Count: 1}, XR{Ack: 1, First: 20, Count: 1})
	g.at(50 * ms)
	n := 0
	for _, x := range g.xr {
		n += int(x.Count)
	}
	// 14 asked for at 0 are due again and 21 never was: 2 are under way, so 14 go.
	if n != 14 || g.xr[0] != (XR{Ack: 1, First: 2, Count: 1}) {
		t.Errorf("at 50 ms: %+v, want 14 seqs from 2 on", g.xr)
	}
}

// A whole train of packets is held: full, so the first hole is given up early.
func TestReceiverOverflow(t *testing.T) {
	g := newRxRig(t)
	g.pkt(0)
	g.pkt(3)
	g.pkt(seqs(5, maxHeld+3)...) // with 3: maxHeld held, 1-2 and 4 missing
	g.wantGot(0)
	g.pkt(maxHeld + 4)
	g.wantGot(3) // the first hole only
	g.wantStats(0, 2, 0)
	if g.r.held != maxHeld || g.r.missing != 1 {
		t.Errorf("%d held, %d missing", g.r.held, g.r.missing)
	}
	g.pkt(4)
	g.wantGot(seqs(4, maxHeld+4)...)
	g.wantIdle()

	// The same by bytes.
	g = newRxRig(t)
	g.pkt(0)
	for s := uint16(2); s < 80; s++ {
		g.r.onPacket(g.now, boxPkt(s, 4000))
		if g.r.heldBytes > maxHeldBytes {
			t.Fatalf("%d bytes held", g.r.heldBytes)
		}
	}
	g.wantGot(append([]uint16{0}, seqs(2, 79)...)...)
	g.wantStats(0, 1, 0)
	g.wantIdle()
}

// Far from what is expected: start over there. A little behind is a duplicate.
func TestReceiverJumps(t *testing.T) {
	g := newRxRig(t)
	g.pkt(1000, 1002, 490) // 511 behind 1001
	g.wantGot(1000)
	g.pkt(1001 - 512)
	g.wantGot()
	g.wantStats(0, 0, 2)
	g.pkt(1001 - 513)
	g.wantGot(1002, 488)
	g.wantStats(0, 1, 2)
	g.wantIdle()
	g.pkt(489)
	g.wantGot(489)
	g.pkt(490 + 511) // the most the window takes
	g.wantGot()
	if g.r.missing != 511 {
		t.Errorf("%d missing, want 511", g.r.missing)
	}
	g.pkt(490 + 512)
	g.wantGot(1001, 1002)
	g.wantStats(0, 512, 2)
	g.wantIdle()
	// An XT far ahead: only the last 512 are waited for.
	g.xt(4000, 3990)
	if g.r.expect != 3990 || g.r.missing != 11 {
		t.Errorf("expect %d, %d missing, want 3990 and 11", g.r.expect, g.r.missing)
	}
	g.xt(6000, 3990)
	if g.r.expect != 6000-511 || g.r.missing != 512 {
		t.Errorf("expect %d, %d missing, want %d and 512", g.r.expect, g.r.missing, 6000-511)
	}
}

func TestReceiverFlushAndDrop(t *testing.T) {
	g := newRxRig(t)
	g.pkt(0, 2, 5)
	g.r.flush()
	g.wantGot(0, 2, 5)
	g.wantStats(0, 3, 0)
	g.wantIdle()
	g.pkt(700) // a new start
	g.wantGot(700)
	g.pkt(702)
	g.r.drop()
	g.wantGot()
	g.wantStats(0, 3, 0)
	g.wantIdle()
}

// ---- against the model of the box's sending side, over a network with a delay ----------

// rxSim is a box, a network and a receiver on one fake clock.
type rxSim struct {
	t      *testing.T
	t0     time.Time
	now    time.Time
	box    *boxSender
	rcv    *receiver
	events simQueue
	n      int
	down   func(b []byte, k outKind) []time.Duration // when a copy arrives, none: lost
	up     func(x XR) []time.Duration
	sent   map[uint16][]byte
	first  map[uint16]time.Duration // when a packet was sent the first time
	got    []uint16
	gotAt  map[uint16]time.Duration
	xrs    []XR
}

type simEvent struct {
	at time.Time
	n  int // those at the same time go in the order they were made
	do func()
}

type simQueue []simEvent

func (q simQueue) Len() int      { return len(q) }
func (q simQueue) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q simQueue) Less(i, j int) bool {
	return q[i].at.Before(q[j].at) || q[i].at.Equal(q[j].at) && q[i].n < q[j].n
}
func (q *simQueue) Push(e any) { *q = append(*q, e.(simEvent)) }
func (q *simQueue) Pop() any {
	o := *q
	e := o[len(o)-1]
	*q = o[:len(o)-1]
	return e
}

func newRxSim(t *testing.T, ring int, oneWay time.Duration) *rxSim {
	s := &rxSim{t: t, t0: time.Unix(1000, 0), sent: map[uint16][]byte{}, first: map[uint16]time.Duration{}, gotAt: map[uint16]time.Duration{}}
	s.now = s.t0
	s.down = func([]byte, outKind) []time.Duration { return []time.Duration{oneWay} }
	s.up = func(XR) []time.Duration { return []time.Duration{oneWay} }
	s.box = &boxSender{ssrc: boxSSRC, size: ring, out: func(b []byte, k outKind) {
		b = append([]byte(nil), b...)
		for _, d := range s.down(b, k) {
			s.after(d, func() {
				if x, ok := ParseXT(b); ok {
					s.rcv.onXT(s.now, x)
				} else {
					s.rcv.onPacket(s.now, b)
				}
			})
		}
	}}
	s.rcv = newReceiver(func(b []byte) {
		seq, _, _ := RTPPeek(b)
		if !bytes.Equal(b, s.sent[seq]) {
			t.Errorf("seq %d was changed on the way", seq)
		}
		if n := len(s.got); n > 0 && SeqDiff(seq, s.got[n-1]) <= 0 {
			t.Errorf("seq %d passed on after %d", seq, s.got[n-1])
		}
		s.got = append(s.got, seq)
		s.gotAt[seq] = s.now.Sub(s.t0)
	}, func(x XR) {
		s.xrs = append(s.xrs, x)
		for _, d := range s.up(x) {
			s.after(d, func() { s.box.onXR(s.now, x) })
		}
	})
	return s
}

func (s *rxSim) after(d time.Duration, do func()) {
	s.event(s.now.Add(d), do)
}

func (s *rxSim) event(at time.Time, do func()) {
	s.n++
	heap.Push(&s.events, simEvent{at, s.n, do})
}

// send has the box send b at t0+at.
func (s *rxSim) send(at time.Duration, b []byte) {
	seq, _, _ := RTPPeek(b)
	s.sent[seq], s.first[seq] = b, at
	s.event(s.t0.Add(at), func() { s.box.send(s.now, b) })
}

// stream sends n full packets from seq on, as a dump of 35 KB/s: one every 14.6 ms.
func (s *rxSim) stream(seq uint16, n int) (end time.Duration) {
	for i := 0; i < n; i++ {
		end = time.Duration(i) * 14600 * time.Microsecond
		s.send(end, boxPkt(seq+uint16(i), 512))
	}
	return end
}

func (s *rxSim) run(until time.Duration) {
	s.t.Helper()
	end := s.t0.Add(until)
	for steps := 0; steps < 1e6; steps++ {
		at, do := end, func() {}
		if len(s.events) > 0 && !s.events[0].at.After(at) {
			at, do = s.events[0].at, func() { heap.Pop(&s.events).(simEvent).do() }
		}
		if t, ok := s.rcv.next(); ok && t.Before(at) {
			at, do = t, func() { s.rcv.tick(s.now) }
		}
		if t, ok := s.box.next(); ok && t.Before(at) {
			at, do = t, func() { s.box.tick(s.now) }
		}
		if at.After(s.now) {
			s.now = at
		}
		if !at.Before(end) {
			return
		}
		do()
	}
	s.t.Fatal("the simulation does not get on")
}

// want checks that exactly these seqs were passed on, and what was counted.
func (s *rxSim) want(want []uint16, recovered, gaveUp uint64) {
	s.t.Helper()
	if !reflect.DeepEqual(s.got, want) {
		s.t.Errorf("passed on %v\nwant %v", s.got, want)
	}
	if s.rcv.recovered != recovered || s.rcv.gaveUp != gaveUp {
		s.t.Errorf("recovered %d, gave up %d; want %d, %d", s.rcv.recovered, s.rcv.gaveUp, recovered, gaveUp)
	}
	if s.rcv.held != 0 || s.rcv.missing != 0 {
		s.t.Errorf("%d held, %d missing at the end", s.rcv.held, s.rcv.missing)
	}
}

// lose has the first sending of these seqs lost.
func (s *rxSim) lose(lost ...uint16) {
	down := s.down
	s.down = func(b []byte, k outKind) []time.Duration {
		if seq, _, ok := RTPPeek(b); ok && k == outData {
			for _, l := range lost {
				if l == seq {
					return nil
				}
			}
		}
		return down(b, k)
	}
}

// Bursts in the middle of a download, with the box's real ring and rate and a
// round trip of 12 ms: one request brings all of it back.
func TestReceiverBurstsInADownload(t *testing.T) {
	for _, n := range []int{1, 5, 7, 8} {
		for _, start := range []uint16{20, 65520} { // the second across the wrap
			t.Run(fmt.Sprintf("%d lost from %d", n, start), func(t *testing.T) {
				s := newRxSim(t, boxRing, 6*ms)
				s.stream(start, 60)
				lost := seqs(start+12, start+11+uint16(n))
				s.lose(lost...)
				s.run(3 * time.Second)
				s.want(seqs(start, start+59), uint64(n), 0)
				if s.rcv.worst != 12*ms || s.box.noLonger != 0 {
					t.Errorf("slowest recovery %v, %d no longer held; want one round trip and none", s.rcv.worst, s.box.noLonger)
				}
				if s.xrs[0] != (XR{Ack: start + 11, First: start + 12, Count: uint16(n)}) {
					t.Errorf("first request %+v", s.xrs[0])
				}
			})
		}
	}
}

// The same with a slow network (76 ms round trip): the ring has moved on. The box
// sends what it has, and the rest is given up at once, not after 600 ms.
func TestReceiverBurstPartlyGone(t *testing.T) {
	s := newRxSim(t, boxRing, 38*ms)
	s.stream(0, 60)
	s.lose(seqs(12, 18)...)
	s.run(3 * time.Second)
	gone := s.rcv.gaveUp
	if gone == 0 || gone >= 7 {
		t.Fatalf("gave up %d of the 7, want some", gone)
	}
	s.want(append(seqs(0, 11), seqs(12+uint16(gone), 59)...), 7-gone, gone)
	if d := s.gotAt[19] - s.first[19]; d > 120*ms {
		t.Errorf("what waited went on %v after it was sent, want about two round trips at most", d)
	}
	// For the first request, and for the one after 50 ms, which the answer (76 ms)
	// has not overtaken.
	if s.box.noLonger != 2 {
		t.Errorf("%d times no longer held, want 2", s.box.noLonger)
	}
}

// The last 8 packets of a dump are lost, and nothing follows: the probe shows it.
func TestReceiverTail(t *testing.T) {
	s := newRxSim(t, boxRing, 5*ms)
	end := s.stream(0, 19)
	s.lose(seqs(11, 18)...)
	s.run(end + 5*time.Second)
	s.want(seqs(0, 18), 8, 0)
	if d := s.gotAt[18] - end; d != 35*ms { // 20 + one and a half round trips
		t.Errorf("complete %v after the last packet, want 35 ms", d)
	}
	if s.box.xts != 2 { // the one that showed it, and the one after the resends
		t.Errorf("%d probes, want 2", s.box.xts)
	}
}

func TestReceiverTwoHolesAtOnce(t *testing.T) {
	s := newRxSim(t, boxRing, 20*ms)
	s.stream(0, 40)
	s.lose(10, 11, 13)
	s.run(2 * time.Second)
	s.want(seqs(0, 39), 3, 0)
	// 14 comes 29 ms after 12, before the answer (40 ms) to the first request.
	if len(s.xrs) < 2 || s.xrs[0] != (XR{Ack: 9, First: 10, Count: 2}) || s.xrs[1] != (XR{Ack: 9, First: 13, Count: 1}) {
		t.Errorf("requests %+v", s.xrs)
	}
}

// A resend, a request or a probe is lost as well.
func TestReceiverLostAnswers(t *testing.T) {
	t.Run("resend", func(t *testing.T) {
		s := newRxSim(t, boxRing, 4*ms)
		s.stream(0, 40)
		s.lose(10)
		down, n := s.down, 0
		s.down = func(b []byte, k outKind) []time.Duration {
			if k == outResend {
				if n++; n == 1 {
					return nil
				}
			}
			return down(b, k)
		}
		s.run(2 * time.Second)
		s.want(seqs(0, 39), 1, 0)
		if s.rcv.worst != 58*ms {
			t.Errorf("took %v, want 50 ms and a round trip", s.rcv.worst)
		}
	})
	t.Run("XR", func(t *testing.T) {
		s := newRxSim(t, boxRing, 4*ms)
		s.stream(0, 40)
		s.lose(10)
		up, n := s.up, 0
		s.up = func(x XR) []time.Duration {
			if n++; n == 1 {
				return nil
			}
			return up(x)
		}
		s.run(2 * time.Second)
		s.want(seqs(0, 39), 1, 0)
		if s.rcv.worst != 58*ms {
			t.Errorf("took %v, want 50 ms and a round trip", s.rcv.worst)
		}
	})
	t.Run("XT", func(t *testing.T) {
		s := newRxSim(t, boxRing, 4*ms)
		end := s.stream(0, 10)
		s.lose(8, 9)
		down, n := s.down, 0
		s.down = func(b []byte, k outKind) []time.Duration {
			if k == outXT {
				if n++; n == 1 {
					return nil
				}
			}
			return down(b, k)
		}
		s.run(end + 2*time.Second)
		s.want(seqs(0, 9), 2, 0)
		if d := s.gotAt[9] - end; d != 72*ms { // the probe at 60 ms
			t.Errorf("complete %v after the last packet, want 72 ms", d)
		}
	})
}

// A network that loses, doubles and overtakes at random, in both directions, with
// clock between the notes. Whatever happens: every seq is passed on unchanged, in
// order and at most once, every seq that is not is counted, and nothing waits
// longer than 600 ms.
func TestReceiverRandomNetwork(t *testing.T) {
	var recovered, gaveUp, dup uint64
	for seed := uint64(1); seed <= 60; seed++ {
		rnd := rand.New(rand.NewPCG(seed, 99))
		ring := boxRing
		if seed%2 == 0 {
			ring = 64 << 10
		}
		s := newRxSim(t, ring, 0)
		left := 0
		hops := func() []time.Duration {
			if left > 0 {
				left--
				return nil
			}
			if rnd.Float64() < 0.03 {
				left = rnd.IntN(8)
				return nil
			}
			d := 2*ms + time.Duration(rnd.IntN(8000))*time.Microsecond
			if rnd.Float64() < 0.02 {
				d += 50 * ms
			}
			if rnd.Float64() < 0.02 {
				return []time.Duration{d, d + time.Duration(rnd.IntN(30))*ms}
			}
			return []time.Duration{d}
		}
		s.down = func(b []byte, k outKind) []time.Duration {
			if seq, _, ok := RTPPeek(b); ok && k == outData && (seq == 65000 || seq == 1463) {
				return []time.Duration{0} // the first packet of a session and the last come through
			}
			return hops()
		}
		s.up = func(XR) []time.Duration { return hops() }
		at := time.Duration(0)
		for i := 0; i < 2000; i++ {
			at += time.Duration(5+rnd.IntN(20)) * ms
			seq := 65000 + uint16(i)
			switch {
			case i == 1999:
				at += time.Second
				s.send(at, boxPkt(seq, 100))
			case i%3 == 0:
				s.send(at, boxClock(seq))
			default:
				s.send(at, boxPkt(seq, 512))
			}
		}
		s.run(at + 3*time.Second)
		if n := uint64(len(s.got)) + s.rcv.gaveUp; n != 2000 {
			t.Errorf("seed %d: %d passed on and %d given up, want 2000 together", seed, len(s.got), s.rcv.gaveUp)
		}
		if s.rcv.held != 0 || s.rcv.missing != 0 {
			t.Errorf("seed %d: %d held, %d missing at the end", seed, s.rcv.held, s.rcv.missing)
		}
		if s.rcv.worst > giveUpAfter {
			t.Errorf("seed %d: a recovery took %v", seed, s.rcv.worst)
		}
		recovered += s.rcv.recovered
		gaveUp += s.rcv.gaveUp
		dup += s.rcv.dup
	}
	t.Logf("recovered %d, gave up %d, dup %d", recovered, gaveUp, dup)
	if recovered < 1000 || gaveUp == 0 || dup == 0 {
		t.Errorf("recovered %d, gave up %d, dup %d: the network was too kind", recovered, gaveUp, dup)
	}
}
