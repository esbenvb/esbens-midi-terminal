package mdns

import (
	"fmt"
	"testing"
	"time"
)

// manyOnOneHost announces n instances that share one host (emm.local), as the
// Mainframe does, and runs until all are reported.
func manyOnOneHost(t *testing.T, h *harness, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		s := oneService(fmt.Sprintf("Inst %02d", i))
		s.port = uint16(5004 + 2*i)
		ptr, srv, txt, addrs := s.records(0, true)
		h.injectMsgB(devSrc, message{response: true, answers: append([]record{ptr, srv, txt}, addrs...)})
	}
	h.run(10 * time.Second)
	if got := len(names(h.drain(), Added)); got != n {
		t.Fatalf("setup: %d of %d instances reported", got, n)
	}
}

// countQuestions counts the questions of a type asked on a lane in [from, to].
func countQuestions(pkts []sentPkt, lane laneID, typ rrType, from, to time.Time) (n int) {
	for _, p := range pkts {
		if p.lane != lane || p.at.Before(from) || p.at.After(to) {
			continue
		}
		for _, q := range p.msg.questions {
			if q.typ == typ {
				n++
			}
		}
	}
	return n
}

// After a stall longer than the refresh schedule (every wake from sleep of a
// couple of minutes) all four refresh points of every record have passed. They
// must collapse into one round, not four fired back to back, and the shared
// host's address must be asked for once, not once per instance; and the round
// must not leave at the very instant of the wake, when every record of every
// instance is due.
func TestRefreshRoundsMissedDuringAStallCollapseIntoOne(t *testing.T) {
	const n = 18
	h := newHarness(t, withLanes(true, true))
	h.setIfaces(ethA)
	manyOnOneHost(t, h, n)
	h.segment[2] = nil // nobody answers: nothing resets a record's refresh stage
	h.h.sent = nil
	jump := h.now.Add(5 * time.Minute) // longer than the SRV and address TTL of 120 s
	h.now = jump
	h.adv()
	h.run(2 * time.Second)
	end := jump.Add(2 * time.Second)

	for _, lane := range []laneID{laneA, laneB} {
		if got := countQuestions(h.h.sent, lane, typeSRV, jump, end); got > n {
			t.Errorf("lane %v: %d SRV questions for %d instances after the wake, want at most one round", lane, got, n)
		}
		if got := countQuestions(h.h.sent, lane, typeSRV, jump, end); got == 0 {
			t.Errorf("lane %v: nothing was refreshed after the wake", lane)
		}
		if got := countQuestions(h.h.sent, lane, typeA, jump, end); got > 1 {
			t.Errorf("lane %v: %d A questions for one shared host", lane, got)
		}
		if got := countQuestions(h.h.sent, lane, typeAAAA, jump, end); got > 1 {
			t.Errorf("lane %v: %d AAAA questions for one shared host", lane, got)
		}
	}
	var atWake int
	for _, p := range h.h.sent {
		for _, q := range p.msg.questions {
			if q.typ == typeSRV && p.at.Equal(jump) {
				atWake++
			}
		}
	}
	if atWake != 0 {
		t.Errorf("%d SRV questions left at the instant of the wake; the catch-up round must be spread over a moment", atWake)
	}
	if got := len(h.h.sent); got > 120 {
		t.Errorf("%d datagrams in two seconds after the wake", got)
	}
}

// The same without a wake: a stall shorter than the sleep threshold skips some
// refresh points, and one round makes up for them, but the refresh points that
// have not passed yet still come.
func TestPartlyMissedRefreshStagesCatchUpOnceAndTheRestStillComes(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	calm(h)
	announceWithTTL(h, 1000)
	h.run(time.Second)
	h.h.sent = nil
	start := h.now
	// 80 % and 85 % of 1000 s are past after a stall of 860 s; 90 % and 95 % are not.
	h.now = start.Add(860 * time.Second)
	h.e.last = h.now.Add(-time.Second) // not a sleep: the clock merely jumped, as under heavy load
	h.adv()
	h.run(time.Second)
	rounds := func(from, to time.Duration) (n int) {
		for _, p := range h.h.sent {
			if d := p.at.Sub(start); d >= from && d <= to && hasQuestion([]sentPkt{p}, instanceName("Digitakt"), typeSRV) {
				n++
			}
		}
		return n
	}
	if got := rounds(860*time.Second, 862*time.Second); got != 1 {
		t.Errorf("%d refresh rounds for the two missed points, want one", got)
	}
	h.run(120 * time.Second)
	if got := rounds(862*time.Second, 1000*time.Second); got < 2 {
		t.Errorf("only %d later rounds; the 90%% and 95%% points were lost", got)
	}
}

// A refresh that is answered still ends the sequence, as before.
func TestAnsweredCatchUpRoundEndsTheSequence(t *testing.T) {
	h, _ := discovered(t, withLanes(false, true))
	h.h.sent = nil
	h.now = h.now.Add(10 * time.Minute)
	h.adv()
	h.run(5 * time.Minute)
	h.noEvents() // the host answered every round, nothing changed
	for _, in := range h.e.insts {
		if in.srv == nil || in.srv.stage != 0 || !in.srv.catchUp.IsZero() {
			t.Errorf("the SRV record did not start over: %+v", in.srv)
		}
	}
}

// An emitted instance that cannot be resolved is reported Removed after a grace
// period; the machine sleeping through that grace must not end it.
func TestSleepDoesNotEndAnInstancesLostGrace(t *testing.T) {
	h, r := discovered(t, withLanes(false, true))
	h.segment[2] = nil
	_, srv, _, _ := r.svcs[0].records(0, true)
	srv.ttl = 0
	h.injectMsgB(devSrc, message{response: true, answers: []record{srv}})
	h.run(5 * time.Second) // lost since about 1.25 s, 10 s of grace
	h.noEvents()
	h.now = h.now.Add(2 * time.Hour)
	h.segment[2] = []*responder{r} // it is there, and answers once the machine is awake
	h.adv()
	h.run(time.Minute)
	for _, e := range h.drain() {
		if e.Kind == Removed {
			t.Errorf("the instance was reported gone on waking although the host answers: %+v", e)
		}
	}
	if len(h.e.insts) != 1 {
		t.Error("the instance was lost")
	}
}

// A refresh stage can fall due while the catch-up round of earlier stages waits
// for its moment (20-120 ms): the round stands for it too, or the engine would be
// left with work due at once after it had run, and send one more round a few
// milliseconds after the catch-up.
func TestStageThatFallsDueWhileACatchUpWaitsIsServedByIt(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	calm(h)
	announceWithTTL(h, 1000)
	h.run(time.Second)
	srv := &h.e.insts["digitakt"].srv.recMeta
	target := stageAt(srv, 2).Add(-10 * time.Millisecond) // stages 0 and 1 are behind, stage 2 is 10 ms away
	h.now = target
	h.e.last = target.Add(-time.Second) // not a sleep
	h.h.sent = nil
	h.adv()
	h.run(time.Second) // run() fails the test if anything is left due after an advance
	rounds := 0
	for _, p := range h.h.sent {
		if hasQuestion([]sentPkt{p}, instanceName("Digitakt"), typeSRV) {
			rounds++
		}
	}
	if rounds != 1 {
		t.Errorf("%d SRV rounds around the missed stages, want one catch-up round", rounds)
	}
}
