package rtx

import "time"

// boxSender is the box's sending side as the wire document has it (section 13):
// one ring of bytes, XR answered in one go with at most 16 packets and one XT
// after them if some are gone, and five probes. Pure, like the sender.
type boxSender struct {
	out  func(b []byte, k outKind)
	ssrc uint32
	size int // of the ring, in bytes

	recs  []boxRec
	used  int
	have  bool
	last  uint16
	acked uint16

	probeOn   bool
	probeBase time.Time
	probes    int

	resent, xts, noLonger int
}

type boxRec struct {
	seq      uint16
	pkt      []byte
	cost     int
	resentAt time.Time
}

// boxRing is EMM_RTX_BYTES.
const boxRing = 6144

// send takes the next RTP packet. Seqs run on by one.
func (s *boxSender) send(now time.Time, b []byte) {
	seq, _, _ := RTPPeek(b)
	if !s.have {
		s.have, s.acked = true, seq-1
	}
	s.last = seq
	if SeqDiff(s.last, s.acked) > 8192 {
		s.acked = s.last - 8192
	}
	cost := 12 + len(b) - 13 // the list, without the RTP and section headers
	if len(b) > 12 && b[12]&0x80 != 0 {
		cost--
	}
	s.recs = append(s.recs, boxRec{seq: seq, pkt: append([]byte(nil), b...), cost: cost})
	for s.used += cost; s.used > s.size; s.recs = s.recs[1:] {
		s.used -= s.recs[0].cost
	}
	if !realtimeOnly(b) {
		s.probeOn, s.probeBase, s.probes = true, now, 0
	}
	s.out(b, outData)
}

func (s *boxSender) oldest() uint16 {
	o := s.last + 1
	if len(s.recs) > 0 {
		o = s.recs[0].seq
	}
	if SeqDiff(s.acked+1, o) > 0 {
		o = s.acked + 1
	}
	return o
}

func (s *boxSender) sendXT() {
	s.out(XT{SSRC: s.ssrc, Last: s.last, Oldest: s.oldest()}.Marshal(), outXT)
}

func (s *boxSender) onXR(now time.Time, x XR) {
	if !s.have {
		return
	}
	if SeqDiff(x.Ack, s.acked) > 0 && SeqDiff(x.Ack, s.last) <= 0 {
		s.acked = x.Ack
	}
	if x.AckOnly() {
		return
	}
	from, to := x.First, s.last
	if SeqDiff(s.acked+1, from) > 0 {
		from = s.acked + 1
	}
	if x.Flags&XRToEnd == 0 {
		if e := x.First + min(x.Count, 512) - 1; SeqDiff(e, to) < 0 {
			to = e
		}
	}
	if SeqDiff(from, to) > 0 {
		return
	}
	gone := SeqDiff(from, s.oldest()) < 0
	if gone {
		from = s.oldest()
	}
	n := 0
	for i := range s.recs {
		r := &s.recs[i]
		if SeqDiff(r.seq, from) < 0 || SeqDiff(r.seq, to) > 0 || n == 16 ||
			!r.resentAt.IsZero() && now.Sub(r.resentAt) < 15*time.Millisecond {
			continue
		}
		r.resentAt = now
		n++
		s.resent++
		s.out(r.pkt, outResend)
		s.probeOn, s.probeBase, s.probes = true, now, 0
	}
	if gone {
		s.noLonger++
		s.sendXT()
	}
}

func (s *boxSender) tick(now time.Time) {
	at, ok := s.next()
	if !ok || now.Before(at) {
		return
	}
	if SeqDiff(s.acked, s.last) < 0 {
		s.xts++
		s.sendXT()
	}
	if s.probes++; s.probes == len(probeAt) {
		s.probeOn = false
	}
}

func (s *boxSender) next() (time.Time, bool) {
	if !s.probeOn {
		return time.Time{}, false
	}
	return s.probeBase.Add(probeAt[s.probes]), true
}
