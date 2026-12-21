package rtx

import "time"

// Limits of the sending side.
const (
	// HistPackets is how many packets the history keeps (seq & 511 picks the slot).
	HistPackets = 512
	// histBytes bounds what the history holds in all; the oldest go first.
	histBytes = 1 << 20
	// perXR is the most packets one XR has sent again.
	perXR = 16
	// backToBack resends go out at once, the rest pace apart.
	backToBack = 4
	pace       = 2 * time.Millisecond
	// noRepeat: a seq is not sent again twice within this long (the XR retry and
	// the XR that answers a probe can ask for the same range). Shorter than the
	// first probe after a resend (20 ms), or the answer to that probe would be
	// ignored on a fast network and a lost resend would wait for the next one.
	noRepeat = 15 * time.Millisecond
)

// probeAt is when the tail probes go out, counted from the last data packet that
// was not realtime only (or from the last resend): 20, 60, 140, 300 and 620 ms,
// then every probeEvery until the endpoint confirms the last packet, maxProbes in
// all (about 10 s). The endpoint cannot see a lost tail by itself, so a tail lost
// together with the first probes would otherwise wait for the next data packet.
var probeAt = [...]time.Duration{
	20 * time.Millisecond, 60 * time.Millisecond, 140 * time.Millisecond,
	300 * time.Millisecond, 620 * time.Millisecond,
}

const (
	probeEvery = 640 * time.Millisecond
	maxProbes  = 20
)

// outKind says what a packet the sender hands out is.
type outKind int

const (
	outData   outKind = iota // a data packet, the first time
	outResend                // a data packet again, asked for
	outXT                    // a probe or "no longer held"
	outXR                    // a request or acknowledgement (from the receiver)
)

// Stats counts what resend did in one session, in both directions.
type Stats struct {
	// To the endpoint (sender).
	Sent    uint64 // data packets sent to the endpoint the first time
	Resent  uint64 // data packets sent again because the endpoint asked
	Probes  uint64 // XT probes sent, when the endpoint had not confirmed the last packet
	XR      uint64 // requests and acknowledgements received from the endpoint
	Evicted uint64 // requests for a packet no longer held: the endpoint gives that up, and it is lost

	// From the endpoint (receiver).
	Recovered     uint64        // packets that were missing and came after all: sent again, or only overtaken by others
	GaveUp        uint64        // packets that did not come in time, or that the endpoint no longer had: lost
	DupIn         uint64        // packets that came again and were dropped
	Asked         uint64        // requests and acknowledgements sent to the endpoint
	WorstRecovery time.Duration // the longest a packet in Recovered was missing

	// Filled in by the relay.
	WriteFailed   uint64 // packets the relay could not write to the endpoint (resent when asked, if resend is on)
	LossDropped   uint64 // packets lost on purpose on their way to the endpoint (EMMTERM_LOSS)
	LossInDropped uint64 // and on their way from it (EMMTERM_LOSS_IN)
}

type held struct {
	seq      uint16
	pkt      []byte
	ok       bool
	queued   bool      // waiting in the queue to be sent again
	resentAt time.Time // when it was last sent again
}

// sender keeps what was sent to one endpoint and sends it again on request. It is
// pure: the time comes with every call, and packets go to out (data packets,
// resends and XT alike, to the endpoint's data port). Not safe for concurrent
// use; the relay holds its lock around every call.
type sender struct {
	out  func(b []byte, k outKind)
	ssrc uint32 // the data sender's (the Client's), learnt from its packets

	ring   [HistPackets]held
	bytes  int
	have   bool
	last   uint16 // the last seq sent
	oldest uint16 // the oldest seq held; everything from it to last is held

	acked    uint16 // everything up to this one was delivered, says the endpoint
	ackValid bool

	probeOn   bool
	probeBase time.Time
	probes    int

	queue  []uint16 // seqs to send again, in order
	burst  int      // sent back to back in the current run
	nextAt time.Time

	st Stats
}

func newSender(out func(b []byte, k outKind)) *sender { return &sender{out: out} }

// send keeps a copy of the RTP packet b and sends it.
func (s *sender) send(now time.Time, b []byte) {
	seq, ssrc, ok := RTPPeek(b)
	if !ok {
		s.out(b, outData)
		return
	}
	s.ssrc = ssrc
	if !s.have || SeqDiff(seq, s.last) != 1 {
		// The first packet, or the Client skipped seqs (it does when a write
		// fails): nothing before this one can be sent again as a run.
		s.forget()
		s.oldest = seq
	}
	sl := &s.ring[seq%HistPackets]
	if sl.ok {
		s.bytes -= len(sl.pkt)
	}
	*sl = held{seq: seq, pkt: append([]byte(nil), b...), ok: true}
	s.bytes += len(b)
	s.have, s.last = true, seq
	if SeqDiff(s.last, s.oldest) >= HistPackets {
		s.oldest = s.last - (HistPackets - 1) // its slot was just reused
	}
	for s.bytes > histBytes && s.oldest != s.last {
		o := &s.ring[s.oldest%HistPackets]
		s.bytes -= len(o.pkt)
		*o = held{}
		s.oldest++
	}
	if s.ackValid && (SeqDiff(s.acked, s.oldest-1) < 0 || SeqDiff(s.acked, s.last) > 0) {
		// What is no longer held needs no acknowledgement. Left behind (a clean
		// clock-only stream gets no XR), it would wrap around the seq space and
		// look newer than the history, and every request would be ignored.
		s.acked = s.oldest - 1
	}
	s.st.Sent++
	s.out(sl.pkt, outData)
	if !realtimeOnly(b) {
		s.arm(now)
	}
}

func (s *sender) forget() {
	for i := range s.ring {
		s.ring[i] = held{}
	}
	s.bytes = 0
	s.queue = s.queue[:0]
}

func (s *sender) arm(now time.Time) {
	s.probeOn, s.probeBase, s.probes = true, now, 0
}

// probeDue is when the next probe goes out.
func (s *sender) probeDue() time.Time {
	if s.probes < len(probeAt) {
		return s.probeBase.Add(probeAt[s.probes])
	}
	return s.probeBase.Add(probeAt[len(probeAt)-1] + time.Duration(s.probes-len(probeAt)+1)*probeEvery)
}

func (s *sender) holds(seq uint16) bool {
	if !s.have || SeqDiff(seq, s.oldest) < 0 || SeqDiff(seq, s.last) > 0 {
		return false
	}
	h := &s.ring[seq%HistPackets]
	return h.ok && h.seq == seq
}

// allAcked reports whether the endpoint confirmed everything sent.
func (s *sender) allAcked() bool {
	return s.ackValid && SeqDiff(s.acked, s.last) >= 0
}

func (s *sender) sendXT() {
	s.out(XT{SSRC: s.ssrc, Last: s.last, Oldest: s.oldest}.Marshal(), outXT)
}

// onXR takes a request or acknowledgement from the endpoint.
func (s *sender) onXR(now time.Time, x XR) {
	s.st.XR++
	if !s.have {
		return
	}
	if SeqDiff(x.Ack, s.last) <= 0 && (!s.ackValid || SeqDiff(x.Ack, s.acked) > 0) {
		s.acked, s.ackValid = x.Ack, true
	}
	if s.allAcked() {
		s.probeOn = false
	}
	if x.AckOnly() || SeqDiff(x.First, s.last) > 0 {
		return
	}
	end := s.last
	if x.Flags&XRToEnd == 0 {
		if e := x.First + x.Count - 1; SeqDiff(e, s.last) < 0 {
			end = e
		}
	}
	if len(s.queue) == 0 && !now.Before(s.nextAt) {
		s.burst = 0 // idle long enough: a new run
	}
	seq := x.First
	for n := 0; n < perXR && SeqDiff(seq, end) <= 0; n, seq = n+1, seq+1 {
		if !s.holds(seq) {
			s.st.Evicted++
			s.sendXT() // the endpoint gives up on what it cannot have
			break
		}
		h := &s.ring[seq%HistPackets]
		if h.queued || !h.resentAt.IsZero() && now.Sub(h.resentAt) < noRepeat {
			continue
		}
		h.queued = true
		s.queue = append(s.queue, seq)
	}
	s.pump(now)
}

// pump sends what is queued, as far as pacing allows now.
func (s *sender) pump(now time.Time) {
	for len(s.queue) > 0 {
		if s.burst >= backToBack && now.Before(s.nextAt) {
			return
		}
		seq := s.queue[0]
		s.queue = s.queue[1:]
		if !s.holds(seq) {
			continue // dropped from the history meanwhile
		}
		h := &s.ring[seq%HistPackets]
		h.queued = false
		if s.ackValid && SeqDiff(seq, s.acked) <= 0 {
			continue // delivered after all, meanwhile
		}
		h.resentAt = now
		s.burst++
		s.nextAt = now.Add(pace)
		s.st.Resent++
		s.out(h.pkt, outResend)
		s.arm(now) // a resend can be lost too
	}
}

// tick does what is due at now: paced resends and the probe.
func (s *sender) tick(now time.Time) {
	s.pump(now)
	if !s.probeOn || now.Before(s.probeDue()) {
		return
	}
	if s.allAcked() {
		s.probeOn = false
		return
	}
	s.sendXT()
	s.st.Probes++
	if s.probes++; s.probes == maxProbes {
		s.probeOn = false
	}
}

// next is when tick has something to do; ok is false when nothing is pending.
func (s *sender) next() (at time.Time, ok bool) {
	if len(s.queue) > 0 {
		at, ok = s.nextAt, true
	}
	if s.probeOn {
		if p := s.probeDue(); !ok || p.Before(at) {
			at, ok = p, true
		}
	}
	return at, ok
}

func (s *sender) stats() Stats { return s.st }
