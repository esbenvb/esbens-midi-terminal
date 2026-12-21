package rtx

import (
	"encoding/binary"
	"testing"
	"time"
)

const (
	testSSRC = 0xA1B2C3D4
	boxSSRC  = 0x5E6F7081
)

// rtpNote is an RTP packet with seq that carries one Note On.
func rtpNote(seq uint16) []byte {
	b := []byte{0x80, 0xE1, 0, 0, 0, 0, 0x27, 0x10, 0xA1, 0xB2, 0xC3, 0xD4, 0x03, 0x90, 0x3C, 0x64}
	binary.BigEndian.PutUint16(b[2:], seq)
	return b
}

// rtpClock is an RTP packet with seq that carries one MIDI clock.
func rtpClock(seq uint16) []byte {
	b := []byte{0x80, 0xE1, 0, 0, 0, 0, 0x27, 0x10, 0xA1, 0xB2, 0xC3, 0xD4, 0x01, 0xF8}
	binary.BigEndian.PutUint16(b[2:], seq)
	return b
}

type sent struct {
	at   time.Duration
	kind outKind
	seq  uint16 // data and resends
	xt   XT
}

// senderRig drives a sender with a fake clock and records what it sends.
type senderRig struct {
	t0  time.Time
	now time.Time
	s   *sender
	out []sent
}

func newRig() *senderRig {
	r := &senderRig{t0: time.Unix(1000, 0)}
	r.now = r.t0
	r.s = newSender(func(b []byte, k outKind) {
		e := sent{at: r.now.Sub(r.t0), kind: k}
		if k == outXT {
			x, ok := ParseXT(b)
			if !ok {
				panic("bad XT")
			}
			e.xt = x
		} else {
			e.seq, _, _ = RTPPeek(b)
		}
		r.out = append(r.out, e)
	})
	return r
}

// advance moves the clock to t0+to, running every tick that falls due on the way.
func (r *senderRig) advance(to time.Duration) {
	end := r.t0.Add(to)
	for {
		at, ok := r.s.next()
		if !ok || at.After(end) {
			break
		}
		if at.After(r.now) {
			r.now = at
		}
		r.s.tick(r.now)
	}
	r.now = end
	r.s.tick(r.now)
}

func (r *senderRig) take() []sent { o := r.out; r.out = nil; return o }

func (r *senderRig) xr(x XR) {
	x.SSRC = boxSSRC
	r.s.onXR(r.now, x)
}

func kinds(ss []sent, k outKind) (n int) {
	for _, s := range ss {
		if s.kind == k {
			n++
		}
	}
	return n
}

func TestSenderProbeSchedule(t *testing.T) {
	r := newRig()
	r.s.send(r.now, rtpNote(100))
	r.take()
	r.advance(time.Second)
	got := r.take()
	want := []time.Duration{20, 60, 140, 300, 620}
	if len(got) != len(want) {
		t.Fatalf("%d packets after one send, want %d probes: %+v", len(got), len(want), got)
	}
	for i, g := range got {
		if g.kind != outXT || g.at != want[i]*time.Millisecond || g.xt.Last != 100 || g.xt.Oldest != 100 || g.xt.SSRC != testSSRC {
			t.Errorf("probe %d: %+v, want XT{last 100, oldest 100} at %d ms", i, g, want[i])
		}
	}
	if st := r.s.stats(); st.Probes != 5 || st.Sent != 1 {
		t.Errorf("stats %+v", st)
	}
}

// A tail lost together with the first five probes (a long drop on the network)
// is still caught: the probes go on every 640 ms until the endpoint confirms the
// last packet, 20 in all.
func TestSenderProbesUntilConfirmed(t *testing.T) {
	r := newRig()
	r.s.send(r.now, rtpNote(100))
	r.take()
	r.advance(2 * time.Second)
	got := r.take()
	want := []time.Duration{20, 60, 140, 300, 620, 1260, 1900}
	if len(got) != len(want) {
		t.Fatalf("%d probes in 2 s, want %d: %+v", len(got), len(want), got)
	}
	for i, g := range got {
		if g.kind != outXT || g.at != want[i]*time.Millisecond {
			t.Errorf("probe %d: %+v, want an XT at %d ms", i, g, want[i])
		}
	}
	r.advance(time.Minute)
	if n := len(got) + kinds(r.take(), outXT); n != maxProbes {
		t.Errorf("%d probes in all, want %d", n, maxProbes)
	}
	// An acknowledgement stops them.
	r.s.send(r.now, rtpNote(101))
	r.advance(time.Minute + 2*time.Second)
	r.xr(XR{Ack: 101, First: 102})
	r.take()
	r.advance(2 * time.Minute)
	if got := r.take(); len(got) != 0 {
		t.Errorf("probe after an acknowledgement: %+v", got)
	}
}

func TestSenderNewPacketRestartsTheProbe(t *testing.T) {
	r := newRig()
	r.s.send(r.now, rtpNote(1))
	r.advance(15 * time.Millisecond)
	r.s.send(r.now, rtpNote(2))
	r.take()
	r.advance(34 * time.Millisecond)
	if got := r.take(); len(got) != 0 {
		t.Fatalf("probe before 20 ms after the last packet: %+v", got)
	}
	r.advance(35 * time.Millisecond)
	if got := r.take(); len(got) != 1 || got[0].kind != outXT || got[0].xt.Last != 2 {
		t.Fatalf("at 35 ms: %+v, want one XT for seq 2", got)
	}
}

func TestSenderRealtimeOnlyArmsNothing(t *testing.T) {
	r := newRig()
	for i := uint16(0); i < 10; i++ {
		r.s.send(r.now, rtpClock(i))
		r.advance(time.Duration(i+1) * 10 * time.Millisecond)
	}
	r.advance(2 * time.Second)
	if n := kinds(r.take(), outXT); n != 0 {
		t.Errorf("%d probes for a clock-only stream", n)
	}
	// A note after the clock arms it, and the probe names the last seq sent.
	r.s.send(r.now, rtpNote(10))
	r.s.send(r.now, rtpClock(11))
	r.take()
	r.advance(2*time.Second + 20*time.Millisecond)
	if got := r.take(); len(got) != 1 || got[0].xt.Last != 11 || got[0].xt.Oldest != 0 {
		t.Errorf("%+v, want one XT{last 11, oldest 0}", got)
	}
}

func TestSenderAckStopsProbes(t *testing.T) {
	r := newRig()
	for i := uint16(0); i < 3; i++ {
		r.s.send(r.now, rtpNote(i))
	}
	r.advance(20 * time.Millisecond)
	if n := kinds(r.take(), outXT); n != 1 {
		t.Fatalf("%d probes at 20 ms", n)
	}
	r.xr(XR{Ack: 1, First: 2}) // not all yet
	r.advance(60 * time.Millisecond)
	if n := kinds(r.take(), outXT); n != 1 {
		t.Fatalf("%d probes at 60 ms after a partial ack, want 1", n)
	}
	r.xr(XR{Ack: 2, First: 3})
	r.advance(2 * time.Second)
	if got := r.take(); len(got) != 0 {
		t.Errorf("sent after everything was acknowledged: %+v", got)
	}
	// An acknowledgement before the first probe: none at all.
	r.s.send(r.now, rtpNote(3))
	r.xr(XR{Ack: 3, First: 4})
	r.take()
	r.advance(4 * time.Second)
	if got := r.take(); len(got) != 0 {
		t.Errorf("probe after an acknowledgement: %+v", got)
	}
}

func TestSenderServesAtMost16PerXRWithPacing(t *testing.T) {
	r := newRig()
	for i := uint16(0); i < 40; i++ {
		r.s.send(r.now, rtpNote(i))
	}
	r.take()
	r.xr(XR{Ack: 2, First: 3, Flags: XRToEnd})
	got := r.take()
	if len(got) != backToBack {
		t.Fatalf("%d sent at once, want %d back to back", len(got), backToBack)
	}
	r.advance(100 * time.Millisecond)
	got = append(got, r.take()...)
	var resent []sent
	for _, g := range got {
		if g.kind == outResend {
			resent = append(resent, g)
		}
	}
	if len(resent) != perXR {
		t.Fatalf("%d resent for one XR, want %d", len(resent), perXR)
	}
	for i, g := range resent {
		wantAt := time.Duration(0)
		if i >= backToBack {
			wantAt = time.Duration(i-backToBack+1) * pace
		}
		if g.seq != uint16(3+i) || g.at != wantAt {
			t.Errorf("resend %d: seq %d at %v, want seq %d at %v", i, g.seq, g.at, 3+i, wantAt)
		}
	}
	// A count stops where asked.
	r.advance(200 * time.Millisecond)
	r.take()
	r.xr(XR{Ack: 2, First: 30, Count: 3})
	r.advance(300 * time.Millisecond)
	var seqs []uint16
	for _, g := range r.take() {
		if g.kind == outResend {
			seqs = append(seqs, g.seq)
		}
	}
	if len(seqs) != 3 || seqs[0] != 30 || seqs[2] != 32 {
		t.Errorf("count 3 from 30: %v", seqs)
	}
	if st := r.s.stats(); st.Resent != perXR+3 || st.XR != 2 {
		t.Errorf("stats %+v", st)
	}
}

func TestSenderNoSameSeqTwiceWithin15ms(t *testing.T) {
	r := newRig()
	for i := uint16(0); i < 5; i++ {
		r.s.send(r.now, rtpNote(i))
	}
	r.take()
	r.xr(XR{Ack: 1, First: 2, Flags: XRToEnd})
	if n := kinds(r.take(), outResend); n != 3 {
		t.Fatalf("%d resent, want 3", n)
	}
	r.advance(14 * time.Millisecond)
	r.take()
	r.xr(XR{Ack: 1, First: 2, Flags: XRToEnd}) // the box's XR and the answer to a probe, say
	if n := kinds(r.take(), outResend); n != 0 {
		t.Errorf("%d resent again within 15 ms", n)
	}
	// The answer to the probe a resend arms (20 ms after it) is served: a lost
	// resend goes again at once.
	r.advance(20 * time.Millisecond)
	if n := kinds(r.take(), outXT); n != 1 {
		t.Fatalf("%d probes 20 ms after the resend, want 1", n)
	}
	r.xr(XR{Ack: 1, First: 2, Flags: XRToEnd})
	if n := kinds(r.take(), outResend); n != 3 {
		t.Errorf("%d resent in answer to the probe, want 3", n)
	}
}

func TestSenderEvictedGetsXTOldest(t *testing.T) {
	r := newRig()
	for i := 0; i < HistPackets+10; i++ {
		r.s.send(r.now, rtpNote(uint16(i)))
	}
	r.take()
	r.xr(XR{Ack: 4, First: 5, Flags: XRToEnd})
	got := r.take()
	if len(got) != 1 || got[0].kind != outXT || got[0].xt.Last != HistPackets+9 || got[0].xt.Oldest != 10 {
		t.Fatalf("%+v, want only XT{last %d, oldest 10}", got, HistPackets+9)
	}
	if st := r.s.stats(); st.Evicted != 1 || st.Resent != 0 {
		t.Errorf("stats %+v", st)
	}
	// The oldest held is still served.
	r.xr(XR{Ack: 9, First: 10, Count: 1})
	if got := r.take(); len(got) != 1 || got[0].kind != outResend || got[0].seq != 10 {
		t.Errorf("%+v, want seq 10 again", got)
	}
}

func TestSenderHistoryBoundedByBytes(t *testing.T) {
	r := newRig()
	big := make([]byte, 4096)
	copy(big, rtpNote(0))
	for i := 0; i < 300; i++ { // 1.2 MB
		binary.BigEndian.PutUint16(big[2:], uint16(i))
		r.s.send(r.now, big)
	}
	if r.s.bytes > histBytes {
		t.Errorf("history holds %d bytes, more than %d", r.s.bytes, histBytes)
	}
	if want := uint16(300 - histBytes/4096); r.s.oldest != want {
		t.Errorf("oldest %d, want %d", r.s.oldest, want)
	}
}

func TestSenderSeqWrap(t *testing.T) {
	r := newRig()
	for i := 0; i < 6; i++ {
		r.s.send(r.now, rtpNote(uint16(65533+i))) // 65533 ... 2
	}
	r.take()
	r.xr(XR{Ack: 65534, First: 65535, Flags: XRToEnd})
	r.advance(50 * time.Millisecond)
	var seqs []uint16
	for _, g := range r.take() {
		if g.kind == outResend {
			seqs = append(seqs, g.seq)
		}
	}
	want := []uint16{65535, 0, 1, 2}
	if len(seqs) != len(want) {
		t.Fatalf("resent %v, want %v", seqs, want)
	}
	for i := range want {
		if seqs[i] != want[i] {
			t.Fatalf("resent %v, want %v", seqs, want)
		}
	}
	r.xr(XR{Ack: 2, First: 3})
	r.advance(2 * time.Second)
	if n := kinds(r.take(), outXT); n != 0 {
		t.Errorf("%d probes after an ack across the wrap", n)
	}
}

func TestSenderResendArmsTheProbe(t *testing.T) {
	r := newRig()
	for i := uint16(0); i < 3; i++ {
		r.s.send(r.now, rtpNote(i))
	}
	r.advance(11 * time.Second) // all probes spent
	r.take()
	r.xr(XR{Ack: 0, First: 1, Flags: XRToEnd})
	r.take()
	r.advance(11*time.Second + 20*time.Millisecond)
	if got := r.take(); len(got) != 1 || got[0].kind != outXT {
		t.Errorf("%+v, want a probe 20 ms after the resend", got)
	}
}

func TestSenderIgnoresRequestsBeyondWhatWasSent(t *testing.T) {
	r := newRig()
	r.xr(XR{Ack: 1, First: 2, Flags: XRToEnd}) // nothing sent yet
	r.s.send(r.now, rtpNote(7))
	r.take()
	r.xr(XR{Ack: 7, First: 8, Flags: XRToEnd})
	r.xr(XR{Ack: 300, First: 301, Count: 2}) // an ack after the last seq is not believed
	if got := r.take(); len(got) != 0 {
		t.Errorf("%+v", got)
	}
	if !r.s.allAcked() || r.s.acked != 7 {
		t.Errorf("acked %d", r.s.acked)
	}
}

// A long clean clock-only stream gets no XR, so the last acknowledgement falls far
// behind the history. A lost packet after it is still sent again when asked, and
// probed for: the old acknowledgement must not wrap around the seq space and look
// newer than what is held.
func TestSenderOldAckDoesNotBlockResend(t *testing.T) {
	r := newRig()
	r.s.send(r.now, rtpNote(0))
	r.xr(XR{Ack: 0, First: 1})
	for i := 1; i <= 40000; i++ {
		r.s.send(r.now, rtpClock(uint16(i)))
	}
	r.s.send(r.now, rtpNote(40001)) // lost on the way
	r.take()
	r.xr(XR{Ack: 40000, First: 40001, Flags: XRToEnd})
	got := r.take()
	if len(got) != 1 || got[0].kind != outResend || got[0].seq != 40001 {
		t.Fatalf("%+v, want seq 40001 again", got)
	}
	// Not confirmed yet: the probe goes out.
	r.advance(20 * time.Millisecond)
	if got := r.take(); len(got) != 1 || got[0].kind != outXT || got[0].xt.Last != 40001 {
		t.Errorf("%+v, want one XT for seq 40001", got)
	}
}

// An XR that answers the probe while paced resends are still going out does not
// queue those again: every seq goes once, and the probe waits for the last of them.
func TestSenderPacedResendsNotQueuedTwice(t *testing.T) {
	r := newRig()
	for i := uint16(0); i < 32; i++ {
		r.s.send(r.now, rtpNote(i))
	}
	r.take()
	r.xr(XR{Ack: 9, First: 10, Flags: XRToEnd}) // 10 ... 25, paced until 24 ms
	r.advance(20 * time.Millisecond)
	if n := kinds(r.out, outXT); n != 0 {
		t.Errorf("%d probes while resends are still going out", n)
	}
	r.xr(XR{Ack: 21, First: 22, Flags: XRToEnd}) // 22 ... 31
	r.advance(40 * time.Millisecond)
	at := map[uint16][]time.Duration{}
	for _, g := range r.take() {
		if g.kind == outResend {
			at[g.seq] = append(at[g.seq], g.at)
		}
	}
	for seq := uint16(10); seq < 32; seq++ {
		if len(at[seq]) != 1 {
			t.Errorf("seq %d resent at %v, want once", seq, at[seq])
		}
	}
}
