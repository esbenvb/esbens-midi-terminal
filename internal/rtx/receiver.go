package rtx

import "time"

// Limits of the receiving side.
const (
	// recvWindow is how many seqs from expect on can be held or missing (seq & 511
	// picks the slot), and how far behind expect a packet counts as a duplicate.
	recvWindow = 512
	// maxHeld and maxHeldBytes bound what waits behind a hole. A hole is open for
	// 600 ms at most. The router sends a dump of 35 KB/s in packets that are full
	// (512 bytes) or 10 ms old, so at most about 100 a second: 60 in that time,
	// about 21 KB, and 29 more of MIDI clock. 128 leaves room for what comes
	// bunched up after a pause of the Wi-Fi. The bytes never matter with the
	// router's packets; they bound a sender of big ones.
	maxHeld      = 128
	maxHeldBytes = 256 << 10
	// maxAsked is the most seqs under way at once, over all holes together: what
	// the router sends again for one request. Under way is missing and asked for
	// less than askEvery ago.
	maxAsked = 16
	// askEvery: a missing seq is asked for again 50, 100 and 200 ms after the
	// request before (maxRetries times).
	askEvery   = 50 * time.Millisecond
	maxRetries = 3
	// xtAskAfter: an XT has a seq asked for again when the last request is this
	// old. The router does not send a seq twice within the same time (noRepeat).
	xtAskAfter = noRepeat
	// giveUpAfter is how long a missing seq is waited for.
	giveUpAfter = 600 * time.Millisecond
)

type slotState uint8

const (
	slotEmpty slotState = iota
	slotHeld
	slotMissing
)

// rxSlot is one seq from expect to hi.
type rxSlot struct {
	state   slotState
	pkt     []byte    // held
	since   time.Time // missing: when that became known
	asked   time.Time // missing: the last request, zero for never
	retries int       // missing: requests repeated because the time was up
}

// receiver takes the RTP packets of one endpoint as the network delivers them and
// passes them on, unchanged, strictly in the order of their seqs and each at most
// once. What comes after a hole waits while the missing packets are asked for. A
// packet that does not come within giveUpAfter, or that the endpoint no longer
// has, is given up: what waited is passed on, and whoever gets it sees the jump in
// the seqs, as it would have without resend.
//
// Nothing waits while nothing is missing: the packet is passed on in the call that
// brings it, without being copied.
//
// It is pure: the time comes with every call. Not safe for concurrent use; the
// relay holds its lock around every call, and around deliver and ask.
type receiver struct {
	deliver func(b []byte) // the next packet, in order; b is only valid during the call
	ask     func(x XR)     // a request or acknowledgement for the endpoint

	have   bool
	expect uint16 // the next seq to pass on
	hi     uint16 // the highest seq known to have been sent; expect-1 when nothing is open
	// slots holds the seqs from expect to hi; every other slot is empty. Unless
	// hi is expect-1, the seq expect is missing.
	slots     [recvWindow]rxSlot
	held      int
	heldBytes int
	missing   int
	wake      time.Time // when tick has something to do, zero for nothing

	recovered uint64
	gaveUp    uint64
	dup       uint64
	asked     uint64
	worst     time.Duration
}

func newReceiver(deliver func(b []byte), ask func(x XR)) *receiver {
	return &receiver{deliver: deliver, ask: ask}
}

func (r *receiver) slot(seq uint16) *rxSlot { return &r.slots[seq%recvWindow] }

// onPacket takes the RTP packet b. The first one of the session says where it starts.
func (r *receiver) onPacket(now time.Time, b []byte) {
	seq, _, ok := RTPPeek(b)
	if !ok {
		r.deliver(b)
		return
	}
	if !r.have {
		r.have = true
		r.deliver(b)
		r.expect, r.hi = seq+1, seq
		return
	}
	d := SeqDiff(seq, r.expect)
	if d < -recvWindow || d >= recvWindow {
		// Too far away to be a late packet or a hole worth waiting for: start over
		// here. Forward, everything in between is lost.
		if d > 0 {
			r.giveUpBefore(seq)
		} else {
			r.giveUpBefore(r.hi + 1)
		}
		r.deliver(b)
		r.expect, r.hi = seq+1, seq
		r.round(now, nil)
		return
	}
	if d < 0 || r.slot(seq).state == slotHeld {
		r.dup++
		return
	}
	s := r.slot(seq)
	if s.state == slotMissing {
		r.missing--
		r.recovered++
		r.worst = max(r.worst, now.Sub(s.since))
	} else { // after hi
		r.missUpTo(now, seq-1)
		r.hi = seq
	}
	if d == 0 {
		*s = rxSlot{}
		r.deliver(b)
		r.expect++
		r.passOn()
	} else {
		*s = rxSlot{state: slotHeld, pkt: append([]byte(nil), b...)}
		r.held++
		r.heldBytes += len(b)
		for r.held > maxHeld || r.heldBytes > maxHeldBytes {
			// Full: the first hole is given up early.
			q := r.expect
			for r.slot(q).state != slotHeld {
				q++
			}
			r.giveUpBefore(q)
		}
	}
	r.round(now, nil)
}

// onXT takes a probe, or a "no longer held", from the endpoint. Every one is
// answered with at least one XR, once the first packet has arrived.
func (r *receiver) onXT(now time.Time, x XT) {
	if !r.have {
		return
	}
	if SeqDiff(x.Last, r.expect) >= 0 {
		oldest := x.Oldest
		if o := x.Last - (recvWindow - 1); SeqDiff(o, oldest) > 0 {
			oldest = o // more than the window can wait for
		}
		if SeqDiff(oldest, x.Last) > 0 {
			oldest = x.Last + 1 // nothing is held
		}
		// What the endpoint no longer has is lost for good. A hole after that
		// stays open, with its own times.
		r.giveUpBefore(oldest)
		if SeqDiff(x.Last, r.hi) > 0 {
			r.missUpTo(now, x.Last)
			r.hi = x.Last
		}
	}
	if r.round(now, &x) == 0 {
		r.request(XR{Ack: r.expect - 1, First: r.expect})
	}
}

// missUpTo marks what comes after hi, up to and including to, as missing. The
// caller moves hi.
func (r *receiver) missUpTo(now time.Time, to uint16) {
	for q := r.hi + 1; SeqDiff(to, q) >= 0; q++ {
		*r.slot(q) = rxSlot{state: slotMissing, since: now}
		r.missing++
	}
}

// passOn passes on what is held from expect on, up to the next hole.
func (r *receiver) passOn() {
	for r.held > 0 && r.slot(r.expect).state == slotHeld {
		r.passHeld()
	}
}

// passHeld passes on the held packet expect.
func (r *receiver) passHeld() {
	s := r.slot(r.expect)
	pkt := s.pkt
	*s = rxSlot{}
	r.held--
	r.heldBytes -= len(pkt)
	r.deliver(pkt)
	r.expect++
}

// giveUpBefore counts every seq before seq that has not arrived as lost, passes
// on those that have, in order, and then what is held from seq on.
func (r *receiver) giveUpBefore(seq uint16) {
	for SeqDiff(seq, r.expect) > 0 {
		s := r.slot(r.expect)
		if s.state == slotHeld {
			r.passHeld()
			continue
		}
		if s.state == slotMissing {
			r.missing--
		}
		*s = rxSlot{}
		r.gaveUp++
		r.expect++
	}
	if SeqDiff(r.expect-1, r.hi) > 0 {
		r.hi = r.expect - 1
	}
	r.passOn()
}

// round asks for every missing seq that is due, one XR for each run of them, and
// works out when the next one is. It returns the number of XRs. xt is the XT that
// is being answered, or nil.
func (r *receiver) round(now time.Time, xt *XT) (sent int) {
	r.wake = time.Time{}
	if r.missing == 0 {
		return 0
	}
	underWay := 0
	for q := r.expect; SeqDiff(q, r.hi) <= 0; q++ {
		if s := r.slot(q); s.state == slotMissing && isUnderWay(now, s) {
			underWay++
		}
	}
	var first uint16
	count := 0
	end := func() {
		if count == 0 {
			return
		}
		x := XR{Ack: r.expect - 1, First: first, Count: uint16(count)}
		if last := first + uint16(count) - 1; xt != nil && last == r.hi && last == xt.Last {
			x.Count, x.Flags = 0, XRToEnd
		}
		r.request(x)
		sent++
		count = 0
	}
	for q := r.expect; SeqDiff(q, r.hi) <= 0; q++ {
		s := r.slot(q)
		if s.state != slotMissing {
			end()
			continue
		}
		again := !s.asked.IsZero() && s.retries < maxRetries && now.Sub(s.asked) >= askEvery<<s.retries
		due := again || s.asked.IsZero() || xt != nil && now.Sub(s.asked) >= xtAskAfter
		was := isUnderWay(now, s)
		if !due || !was && underWay == maxAsked {
			end()
		} else {
			if !was {
				underWay++
			}
			if again {
				s.retries++
			}
			s.asked = now
			if count == 0 {
				first = q
			}
			count++
		}
		// The next times that matter for this seq: it is given up (tick does that,
		// also when the time has just passed), it no longer counts as under way and
		// makes room for another, it is due again. The last two do not matter once
		// they have passed: round just asked for it, or it waits for room.
		r.wakeAt(s.since.Add(giveUpAfter))
		if !s.asked.IsZero() {
			if t := s.asked.Add(askEvery); t.After(now) {
				r.wakeAt(t)
			}
			if t := s.asked.Add(askEvery << s.retries); s.retries < maxRetries && t.After(now) {
				r.wakeAt(t)
			}
		}
	}
	end()
	return sent
}

func isUnderWay(now time.Time, s *rxSlot) bool {
	return !s.asked.IsZero() && now.Sub(s.asked) < askEvery
}

// wakeAt has tick called at t, unless something comes sooner.
func (r *receiver) wakeAt(t time.Time) {
	if r.wake.IsZero() || t.Before(r.wake) {
		r.wake = t
	}
}

func (r *receiver) request(x XR) {
	r.asked++
	r.ask(x)
}

// tick does what is due at now: giving up, and asking again.
func (r *receiver) tick(now time.Time) {
	if r.missing == 0 || r.wake.IsZero() || now.Before(r.wake) {
		return
	}
	// The seq expect is missing, and a later one was never missed earlier.
	for r.missing > 0 && now.Sub(r.slot(r.expect).since) >= giveUpAfter {
		r.giveUpBefore(r.expect + 1)
	}
	r.round(now, nil)
}

// next is when tick has something to do; ok is false when nothing is missing.
func (r *receiver) next() (at time.Time, ok bool) { return r.wake, !r.wake.IsZero() }

// flush gives up what is missing and passes on what is held, and forgets where
// the session was: the next packet starts anew. For an endpoint that leaves.
func (r *receiver) flush() {
	if r.have {
		r.giveUpBefore(r.hi + 1)
	}
	r.have, r.wake = false, time.Time{}
}

// drop forgets everything held and missing, uncounted. For when there is nobody
// left to pass it on to.
func (r *receiver) drop() {
	r.slots = [recvWindow]rxSlot{}
	r.held, r.heldBytes, r.missing = 0, 0, 0
	r.have, r.wake = false, time.Time{}
}

// addTo adds what the receiving side did to st.
func (r *receiver) addTo(st *Stats) {
	st.Recovered, st.GaveUp, st.DupIn, st.Asked, st.WorstRecovery = r.recovered, r.gaveUp, r.dup, r.asked, r.worst
}
