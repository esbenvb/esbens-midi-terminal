package terminal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"emmterm/internal/discover"
	"emmterm/internal/rtpmidi"
)

// Tests of the second review round (findings c00 to c19).

// fakeClock is the clock of the log rate limits, which the tests move by hand.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Date(2026, 11, 11, 3, 0, 0, 0, time.UTC)} }
func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *fakeClock) advance(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// ---- a renamed endpoint (finding c05) -----------------------------------------------

// The mainframe renames an endpoint: a Removed for the old name and an Added for
// the new one, same address and port. The old session never ends by itself, so
// "keep the port while its session is up" kept the old name for ever, next to the
// new one, with two sessions to one endpoint.
func TestRenamedEndpointsOldPortGoesAfterOneGrace(t *testing.T) {
	rec, log := newRecorder()
	dd := &fakeDialer{}
	// A grace period that a descheduled loop does not outlast between the two events.
	const grace = 500 * time.Millisecond
	h := start(t, Config{Log: log, Dial: dd.dial, Grace: grace})
	oldEp, newEp := endpointFor("EB drums", 5004), endpointFor("EB drums2", 5004)
	h.fd.events <- added(oldEp)
	h.waitState("EB drums", Connected)
	oldPort := h.fb.port("EB drums")
	s0 := dd.session(t, 0)

	h.fd.events <- removed(oldEp)
	h.fd.events <- added(newEp)
	waitFor(t, "the old name's port to go", oldPort.isClosed)
	h.waitState("EB drums2", Connected)
	if !s0.isClosed() {
		t.Error("the old name's session was left open (no BY for the old peer)")
	}
	newPort := h.fb.port("EB drums2")
	if newPort == nil || newPort.isClosed() {
		t.Fatal("the new name has no open port")
	}
	if st := h.eng.Status(); len(st) != 1 || st[0].Name != "EB drums2" {
		t.Errorf("status = %+v, want only the new name", st)
	}
	if s1 := dd.session(t, 1); s1.isClosed() {
		t.Error("the new name's session was closed")
	}
	if l := rec.find("endpoint was renamed"); len(l) != 1 || l[0].attrs["name"] != "EB drums" || l[0].attrs["now"] != "EB drums2" {
		t.Errorf("rename lines: %+v", l)
	}
	// The old port goes on the rename rule, not by waiting. One tick that falls
	// between the two events (a stalled loop) is correct and says "keeping" once;
	// the rename line above is the point, and a second wait is not.
	if l := rec.find("still up; keeping its port"); len(l) > 1 {
		t.Errorf("the old port was 'kept' more than once before it went: %+v", l)
	}
	time.Sleep(2 * grace) // several grace periods: nothing more happens
	if newPort.isClosed() || len(dd.sessions) != 2 {
		t.Errorf("the new name's port closed or more sessions were made (%d)", len(dd.sessions))
	}
}

// The rename reaches us in the other order, or the new name is already there
// when the old one is removed.
func TestRenameAnnouncedBeforeTheOldNameIsRemoved(t *testing.T) {
	dd := &fakeDialer{}
	h := start(t, Config{Dial: dd.dial, Grace: 60 * time.Millisecond})
	oldEp, newEp := endpointFor("JT MINI", 5008), endpointFor("JT Mini", 5008)
	h.fd.events <- added(oldEp)
	h.waitState("JT MINI", Connected)
	oldPort := h.fb.port("JT MINI")
	h.fd.events <- added(newEp)
	h.waitState("JT Mini", Connected)

	h.fd.events <- removed(oldEp)
	waitFor(t, "the old name's port to go", oldPort.isClosed)
	settle()
	if p := h.fb.port("JT Mini"); p == nil || p.isClosed() {
		t.Error("the new name lost its port")
	}
}

// A driver that takes names to be equal regardless of case (Windows's may, it is
// not known) refuses the new spelling while the old port is open. It must get its
// port once the old one has gone, without waiting out its retry pause.
func TestCaseOnlyRenameOnACaseInsensitiveDriver(t *testing.T) {
	dd := &fakeDialer{}
	// A pause so long that only a close can end it: the retry is not on a clock.
	h := start(t, Config{Dial: dd.dial, Grace: 60 * time.Millisecond, Backoff: func(int) time.Duration { return time.Minute }})
	h.fb.fold = true
	oldEp, newEp := endpointFor("JT MINI", 5008), endpointFor("Jt Mini", 5008)
	h.fd.events <- added(oldEp)
	h.waitState("JT MINI", Connected)
	oldPort := h.fb.port("JT MINI")

	h.fd.events <- removed(oldEp)
	h.fd.events <- added(newEp)
	waitFor(t, "the new spelling's first attempt", func() bool { return h.fb.attemptsFor("Jt Mini") >= 1 })
	waitFor(t, "the old port to go", oldPort.isClosed)
	waitFor(t, "a port with the new spelling", func() bool { return len(h.fb.portsOf("Jt Mini")) == 1 })
	h.waitState("Jt Mini", Connected)
	if got := h.fb.port("Jt Mini").Name(); got != "Jt Mini" {
		t.Errorf("port named %q, want the new spelling", got)
	}
}

// Another endpoint on the same host, at another port, is not the same endpoint.
func TestAnotherEndpointOnTheSameHostDoesNotReplaceAPortKeptBySession(t *testing.T) {
	dd := &fakeDialer{}
	h := start(t, Config{Dial: dd.dial, Grace: 40 * time.Millisecond})
	a := endpointFor("A", 5008)
	h.fd.events <- added(a)
	h.waitState("A", Connected)
	p := h.fb.port("A")
	h.fd.events <- removed(a)
	h.fd.events <- added(endpointFor("Other", 5010)) // same address, other control port
	time.Sleep(300 * time.Millisecond)               // many grace periods
	if p.isClosed() {
		t.Fatal("the port of a vanished endpoint with a working session was closed because some other endpoint exists")
	}
}

// With --only, the new name may be one that is not bridged at all.
func TestRenameToANameThatIsNotAcceptedAlsoEndsTheOldPort(t *testing.T) {
	dd := &fakeDialer{}
	h := start(t, Config{
		Dial: dd.dial, Grace: 40 * time.Millisecond,
		Accept: func(ep discover.Endpoint) bool { return ep.Name == "EB drums" },
	})
	oldEp := endpointFor("EB drums", 5004)
	h.fd.events <- added(oldEp)
	h.waitState("EB drums", Connected)
	p := h.fb.port("EB drums")
	h.fd.events <- removed(oldEp)
	h.fd.events <- added(endpointFor("Drums", 5004)) // not accepted
	waitFor(t, "the old port to go", p.isClosed)
	if h.fb.port("Drums") != nil {
		t.Error("a port was made for a name that is not accepted")
	}
}

// ---- grace is counted from the end of the session (findings c00, c06) ---------------

func TestGraceIsCountedFromTheEndOfTheSession(t *testing.T) {
	rec, log := newRecorder()
	dd := &fakeDialer{}
	const grace = 400 * time.Millisecond
	h := start(t, Config{Log: log, Dial: dd.dial, Grace: grace, Backoff: func(int) time.Duration { return time.Minute }})
	ep := endpointFor("Pi", 5008)
	h.fd.events <- added(ep)
	h.waitState("Pi", Connected)
	p := h.fb.port("Pi")
	s := dd.session(t, 0)

	h.fd.events <- removed(ep)
	waitFor(t, "the first grace tick to find the session up", func() bool { return len(rec.find("still up; keeping")) == 1 })
	// The next tick is a whole grace period after that one. The session ends a
	// good way before it: a fixed-phase tick would remove the port shortly after.
	time.Sleep(grace / 2)
	ended := time.Now()
	s.end(errors.New("peer timed out"))
	waitFor(t, "the port to go", p.isClosed)
	if d := time.Since(ended); d < grace*3/4 {
		t.Errorf("the port went %v after its session ended, want about a full grace period (%v)", d, grace)
	}
}

// ---- big SysEx from a local application (finding c17) -------------------------------

func TestLargeSysExIsHandedToTheSessionInPieces(t *testing.T) {
	dd := &fakeDialer{}
	h := start(t, Config{Dial: dd.dial})
	h.fd.events <- added(endpointFor("Librarian", 1))
	h.waitState("Librarian", Connected)
	p, s := h.fb.port("Librarian"), dd.session(t, 0)

	big := sysex(100000)
	p.inject(big)
	s.mu.Lock()
	sizes, sent := append([]int(nil), s.sizes...), append([]byte(nil), s.sent...)
	s.sizes, s.sent = nil, nil
	s.mu.Unlock()
	for i, n := range sizes {
		if n > sendPiece || n == 0 {
			t.Errorf("Send call %d had %d bytes, want 1..%d: one deadline for the whole dump cuts it off on a slow link", i, n, sendPiece)
		}
	}
	if len(sizes) != (len(big)+sendPiece-1)/sendPiece {
		t.Errorf("%d Send calls for %d bytes", len(sizes), len(big))
	}
	if !bytes.Equal(sent, big) {
		t.Error("the pieces are not the message, in order")
	}

	p.inject([]byte{0x90, 60, 100})
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.sizes) != 1 || s.sizes[0] != 3 {
		t.Errorf("a short message went as %v", s.sizes)
	}
}

// The same through the real client: pieces of one SysEx arrive as one message.
//
// The size is chosen for the fake endpoint's socket, not for the engine: the
// pieces go out back to back on loopback, and the in-process endpoint reads them
// while the sender runs on, so on one or two CPUs they pile up in its receive
// buffer, and UDP does not resend what that drops. The default buffer is 208 KiB
// on Linux, and a 300000-byte dump lost datagrams there every time at GOMAXPROCS
// 1. What the engine's slicing needs is that the dump takes several pieces, three
// at least; a real link paces the sender, so a dump of any size can go to a real
// endpoint.
func TestLargeSysExInPiecesArrivesIntactThroughTheRealClient(t *testing.T) {
	r := startRemote(t, "Real", 0)
	h := start(t, Config{})
	h.fd.events <- added(endpointFor("Real", r.ctrl))
	h.waitState("Real", Connected)
	up := sysex(50000) // four pieces, 50 KB: far below any default receive buffer
	if pieces := (len(up) + sendPiece - 1) / sendPiece; pieces < 3 || len(up) > 60000 {
		t.Fatalf("%d bytes in %d pieces: the test wants three pieces or more, in less than a receive buffer; adjust it to sendPiece", len(up), pieces)
	}
	h.fb.port("Real").inject(up)
	waitFor(t, "a 50000-byte SysEx at the endpoint", func() bool { return bytes.Contains(r.received(), up) })
}

// ---- a failed send is visible (finding c17, c19) ------------------------------------

func TestFailedSendsAreCountedAndReportedWithoutFlooding(t *testing.T) {
	rec, log := newRecorder()
	clock := newFakeClock()
	dd := &fakeDialer{}
	h := start(t, Config{Log: log, Dial: dd.dial, now: clock.now})
	h.fd.events <- added(endpointFor("Pi", 1))
	h.waitState("Pi", Connected)
	p, s := h.fb.port("Pi"), dd.session(t, 0)
	s.setOnSend(func() { s.failSends(1, "write udp: i/o timeout") })

	warns := func() []logRec {
		var out []logRec
		for _, l := range rec.findPrefix("sending to the endpoint failed") {
			if l.level == slog.LevelWarn {
				out = append(out, l)
			}
		}
		return out
	}
	p.inject([]byte{0x90, 60, 100})
	if w := warns(); len(w) != 1 || w[0].attrs["failed_sends"] != "1" || !strings.Contains(w[0].attrs["err"], "i/o timeout") || w[0].attrs["name"] != "Pi" {
		t.Fatalf("first failure: %+v, want one WARN at once, with the count and the cause", w)
	}
	p.inject(sysex(40000)) // three pieces
	if w := warns(); len(w) != 1 {
		t.Errorf("%d WARN lines inside the rate limit, want 1", len(w))
	}
	if st, _ := h.status("Pi"); st.RxDropped != 4 {
		t.Errorf("RxDropped = %d, want the 4 failed sends counted", st.RxDropped)
	}
	clock.advance(sendLogEvery)
	p.inject([]byte{0x90, 61, 100})
	if w := warns(); len(w) != 2 || w[1].attrs["failed_sends"] != "4" {
		t.Errorf("after the interval: %+v, want a second WARN that stands for the 4 failures since the first", w)
	}
}

// A real client: Send has no result, so what it logs at debug level is counted.
func TestClientSessionCountsFailedWrites(t *testing.T) {
	r := startRemote(t, "Real", 0)
	e := New(Config{Log: quiet()}, newFakeDisc(), newFakeBackend()) // not debugging: the client's debug lines are discarded
	sess, err := e.cfg.Dial(context.Background(), "127.0.0.1", r.ctrl, DialOpts{}, rtpmidi.Handler{OnMIDI: func(rtpmidi.PeerInfo, []byte) {}})
	if err != nil {
		t.Fatal(err)
	}
	fc, ok := sess.(sendFailureCounter)
	if !ok {
		t.Fatal("the default session cannot report failed sends")
	}
	sess.Send([]byte{0x90, 60, 100})
	if n, _ := fc.SendFailures(); n != 0 {
		t.Fatalf("%d failures for a send that worked", n)
	}
	sess.Close()
	sess.Send([]byte{0x90, 61, 100}) // the sockets are closed: the write fails
	// At least one: the client's clock loop may fail a write of its own meanwhile.
	if n, last := fc.SendFailures(); n < 1 || last == "" {
		t.Errorf("after a failed write: %d failures, last %q; want one and its cause (did the client's message %q change?)", n, last, udpWriteFailed)
	}
}

func TestThrottleReportsTheFirstAtOnceThenOncePerInterval(t *testing.T) {
	q := throttle{every: 10 * time.Second}
	t0 := time.Unix(100, 0)
	if loud, n := q.hit(t0, 3); !loud || n != 3 {
		t.Errorf("first: loud=%v n=%d, want loud and 3", loud, n)
	}
	for i := 1; i <= 5; i++ {
		if loud, _ := q.hit(t0.Add(time.Duration(i)*time.Second), 1); loud {
			t.Errorf("hit %d inside the interval was loud", i)
		}
	}
	if loud, n := q.hit(t0.Add(10*time.Second), 2); !loud || n != 7 {
		t.Errorf("after the interval: loud=%v n=%d, want loud and 7 (5 hidden + 2)", loud, n)
	}
	q.reset()
	if loud, n := q.hit(t0.Add(11*time.Second), 1); !loud || n != 1 {
		t.Errorf("after a reset: loud=%v n=%d", loud, n)
	}
}

// ---- Note Offs the port refused (finding c01) ---------------------------------------

func TestNoteOffsThePortRefusedAreTriedAgain(t *testing.T) {
	dd := &fakeDialer{}
	h := start(t, Config{Dial: dd.dial, Backoff: func(int) time.Duration { return 700 * time.Millisecond }})
	h.fd.events <- added(endpointFor("Synth", 1))
	h.waitState("Synth", Connected)
	p, s0 := h.fb.port("Synth"), dd.session(t, 0)
	s0.deliver([]byte{0x90, 0x3c, 0x64, 0x3e, 0x64, 0x40, 0x64}) // three notes, running status
	before := p.got()

	var refuse atomic.Bool
	refuse.Store(true)
	p.mu.Lock()
	p.emitHook = func([]byte) error {
		if refuse.Load() {
			return errors.New("a transient failure")
		}
		return nil
	}
	p.mu.Unlock()
	s0.end(errors.New("the peer said BY"))
	h.waitState("Synth", Waiting)
	if got := p.got(); !bytes.Equal(got, before) {
		t.Fatalf("the port took % X although it refused", got[len(before):])
	}
	if p.isClosed() {
		t.Fatal("the port must stay for the redial")
	}

	// The port works again: the notes are still sounding, so they are switched off
	// when the next session is about to begin, not forgotten.
	refuse.Store(false)
	want := append(append([]byte(nil), before...), 0x80, 0x3c, 0, 0x80, 0x3e, 0, 0x80, 0x40, 0)
	waitFor(t, "the Note Offs that were refused", func() bool { return bytes.Equal(p.got(), want) })

	// And only once.
	s1 := dd.session(t, 1)
	s1.end(errors.New("again"))
	h.waitState("Synth", Waiting)
	settle()
	if got := p.got(); !bytes.Equal(got, want) {
		t.Errorf("Note Offs were repeated: % X", got[len(want):])
	}
}

func TestNoteOffsAfterAFailedChunkAreStillSent(t *testing.T) {
	dd := &fakeDialer{}
	h := start(t, Config{Dial: dd.dial, Backoff: func(int) time.Duration { return 700 * time.Millisecond }})
	h.fd.events <- added(endpointFor("Synth", 1))
	h.waitState("Synth", Connected)
	p, s0 := h.fb.port("Synth"), dd.session(t, 0)
	on := []byte{0x90}
	for note := byte(20); note < 60; note++ { // 40 notes: two chunks of Note Offs (32 messages each at most)
		on = append(on, note, 100)
	}
	s0.deliver(on)
	before := p.got()

	var calls atomic.Int32
	p.mu.Lock()
	p.emitHook = func([]byte) error {
		if calls.Add(1) == 1 {
			return errors.New("a transient failure") // the first chunk only
		}
		return nil
	}
	p.mu.Unlock()
	offs := func(from, to byte) []byte {
		var b []byte
		for n := from; n < to; n++ {
			b = append(b, 0x80, n, 0)
		}
		return b
	}
	s0.end(errors.New("silent"))
	h.waitState("Synth", Waiting)
	// Notes 20..51 were in the chunk that failed; 52..59 went through.
	if got, want := p.got(), append(append([]byte(nil), before...), offs(52, 60)...); !bytes.Equal(got, want) {
		t.Errorf("after the session ended the port has % X\nwant the later chunk delivered: % X", got[len(before):], want[len(before):])
	}
	want := append(append(append([]byte(nil), before...), offs(52, 60)...), offs(20, 52)...)
	waitFor(t, "the Note Offs of the chunk that failed", func() bool { return bytes.Equal(p.got(), want) })
}

// ---- creating ports, called off (finding c02) ---------------------------------------

// The backends make one port at a time, so endpoints that all appear at once queue
// for them. What is queued when Ctrl-C comes must not be made just to be closed.
func TestShutdownDoesNotStartTheCreatesThatAreStillQueued(t *testing.T) {
	dd := &fakeDialer{}
	h := start(t, Config{Dial: dd.dial})
	inCreate, release := make(chan struct{}), newGate()
	t.Cleanup(release.open)
	var once sync.Once
	h.fb.setCreateHook(func(string, int) error {
		once.Do(func() { close(inCreate) })
		release.wait() // a backend makes one port at a time: this one is in flight, and the rest wait their turn
		return nil
	})
	names := []string{"E0", "E1", "E2", "E3", "E4", "E5", "E6"}
	for _, n := range names {
		h.fd.events <- added(endpointFor(n, 1))
	}
	<-inCreate
	h.drained() // all seven are known to the engine
	h.cancel()
	waitFor(t, "the shutdown to begin", h.eng.isStopping)
	release.open()
	<-h.done
	h.done <- nil

	calls := 0
	for _, n := range names {
		calls += h.fb.attemptsFor(n)
	}
	// The one that was in flight when Ctrl-C came is made (and closed again); the
	// six queued behind it must not be: seven is what a queue that does not ask
	// "still wanted?" gives. No clock in this: nothing depends on how fast anything is.
	if calls != 1 {
		t.Errorf("%d Create calls although the interrupt came while the first was running: the ones queued behind it must not be made", calls)
	}
	for _, n := range names {
		for _, p := range h.fb.portsOf(n) {
			if !p.isClosed() {
				t.Errorf("port %s left open", n)
			}
		}
	}
}

func TestEndpointThatLeftWhileItsCreateWasQueuedGetsNoPort(t *testing.T) {
	dd := &fakeDialer{}
	h := start(t, Config{Dial: dd.dial})
	first := newGate()
	t.Cleanup(first.open)
	h.fb.setCreateHook(func(name string, _ int) error {
		if name == "First" {
			first.wait()
		}
		return nil
	})
	h.fd.events <- added(endpointFor("First", 1))
	waitFor(t, "First's Create to begin", func() bool { return h.fb.attemptsFor("First") == 1 })
	h.fd.events <- added(endpointFor("Leaves", 1))
	h.fd.events <- added(endpointFor("Stays", 1))
	h.drained() // both wait for First
	h.fd.events <- removed(endpointFor("Leaves", 1))
	h.drained() // and the engine knows that one has left, before First lets them go
	first.open()
	waitFor(t, "the port of the endpoint that stayed", func() bool { return h.fb.port("Stays") != nil })
	settle()
	if n := h.fb.attemptsFor("Leaves"); n != 0 {
		t.Errorf("Create was called %d times for an endpoint that left before its turn", n)
	}
	if len(h.eng.Status()) != 2 {
		t.Errorf("status = %+v, want First and Stays", h.eng.Status())
	}
	// It can come back, and is then made like any new name.
	h.fd.events <- added(endpointFor("Leaves", 1))
	waitFor(t, "a port when it comes back", func() bool { return h.fb.port("Leaves") != nil })
}

// ---- the shutdown warning names what is stuck (findings c03, c10) -------------------

func TestShutdownNamesPortsStuckInACreate(t *testing.T) {
	rec, log := newRecorder()
	h := start(t, Config{Log: log, Dial: (&fakeDialer{}).dial, shutdownTimeout: 300 * time.Millisecond})
	forever := newGate()
	t.Cleanup(forever.open)
	h.fb.setCreateHook(func(string, int) error { forever.wait(); return nil })
	h.fd.events <- added(endpointFor("L6 L6 MIDI I/O Port", 1))
	waitFor(t, "the Create to begin", func() bool { return h.fb.attemptsFor("L6 L6 MIDI I/O Port") == 1 })
	h.fd.events <- added(endpointFor("JT MINI", 1)) // waits behind it
	h.drained()

	h.cancel()
	select {
	case <-h.done:
		h.done <- nil
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the shutdown deadline")
	}
	w := rec.find("shutdown is taking too long")
	if len(w) != 1 || w[0].level != slog.LevelWarn {
		t.Fatalf("deadline warning: %+v", w)
	}
	if got := w[0].all["still_creating"]; len(got) != 2 || got[0] != "JT MINI" || got[1] != "L6 L6 MIDI I/O Port" {
		t.Errorf("still_creating = %q, want both names, one value each", got)
	}
	if got := w[0].all["still_closing"]; len(got) != 0 {
		t.Errorf("still_closing = %q, want none", got)
	}
}

func TestShutdownNamesPortsStuckInAClose(t *testing.T) {
	rec, log := newRecorder()
	dd := &fakeDialer{}
	// The pause before a redial is long: the sessions that end below must be seen
	// waiting, not already dialled again by the time the test looks.
	h := start(t, Config{Log: log, Dial: dd.dial, Grace: 30 * time.Millisecond, shutdownTimeout: 300 * time.Millisecond,
		Backoff: func(int) time.Duration { return time.Minute }})
	forever := newGate()
	t.Cleanup(forever.open)
	gone, kept := endpointFor("L6 L6 MIDI I/O Port", 1), endpointFor("JT MINI", 2)
	h.fd.events <- added(gone)
	h.fd.events <- added(kept)
	h.waitState(gone.Name, Connected)
	h.waitState(kept.Name, Connected)
	for _, n := range []string{gone.Name, kept.Name} {
		p := h.fb.port(n)
		p.mu.Lock()
		p.closeHook = forever.wait
		p.mu.Unlock()
	}
	dd.session(t, 0).end(nil)
	dd.session(t, 1).end(nil)
	h.waitState(gone.Name, Waiting)
	h.fd.events <- removed(gone) // its Close hangs on a goroutine of its own, detached from the record
	waitFor(t, "that Close to begin", h.fb.port(gone.Name).isClosing)

	h.cancel() // and the other one is closed by the shutdown itself
	select {
	case <-h.done:
		h.done <- nil
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the shutdown deadline")
	}
	w := rec.find("shutdown is taking too long")
	if len(w) != 1 {
		t.Fatalf("deadline warning: %+v", w)
	}
	if got := w[0].all["still_closing"]; len(got) != 2 || got[0] != "JT MINI" || got[1] != "L6 L6 MIDI I/O Port" {
		t.Errorf("still_closing = %q, want both names, one value each (one is only in a close that began earlier)", got)
	}
}

// ---- status after the endpoint is announced again (finding c04) ---------------------

func TestStatusIsNotAbsentAfterTheEndpointIsAnnouncedAgain(t *testing.T) {
	var mu sync.Mutex
	var seen []State
	dd := &fakeDialer{failN: 1 << 30}
	h := start(t, Config{
		Dial: dd.dial, Grace: time.Minute,
		Backoff:  func(int) time.Duration { return 3 * time.Second }, // the bridge sleeps through all of this
		OnStatus: func(s Status) { mu.Lock(); seen = append(seen, s.State); mu.Unlock() },
	})
	ep := endpointFor("Pi", 5008)
	h.fd.events <- added(ep)
	h.waitState("Pi", Waiting)
	h.fd.events <- removed(ep)
	h.waitState("Pi", Absent)
	h.fd.events <- added(ep)

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if st, _ := h.status("Pi"); st.State != Absent {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st, _ := h.status("Pi"); st.State != Waiting {
		t.Errorf("state = %v a second after the endpoint came back, want waiting (the redial is only pending)", st.State)
	}
	mu.Lock()
	defer mu.Unlock()
	if n := len(seen); n < 2 || seen[n-1] != Waiting || seen[n-2] != Absent {
		t.Errorf("OnStatus saw %v, want it to end ... absent, waiting", seen)
	}
}

// ---- failed connects in the log (finding c09) ---------------------------------------

func TestRepeatedFailedConnectsAreLoudOnlyOnce(t *testing.T) {
	rec, log := newRecorder()
	clock := newFakeClock()
	var n atomic.Int32
	dial := func(_ context.Context, host string, port int, _ DialOpts, _ rtpmidi.Handler) (Session, error) {
		if n.Add(1)%2 == 0 { // the text alternates, as the real client's does
			return nil, errors.New("context deadline exceeded")
		}
		return nil, fmt.Errorf("rtpmidi: no answer to invitation from %s:%d", host, port)
	}
	h := start(t, Config{Log: log, Dial: dial, now: clock.now, Backoff: func(int) time.Duration { return 5 * time.Millisecond }})
	ep := endpointFor("Dead", 5008)
	h.fd.events <- added(ep)
	waitFor(t, "twenty failed attempts", func() bool { return n.Load() >= 20 })

	count := func(level slog.Level, prefix string) int {
		c := 0
		for _, l := range rec.findPrefix(prefix) {
			if l.level == level {
				c++
			}
		}
		return c
	}
	if w, d := count(slog.LevelWarn, "cannot connect"), count(slog.LevelDebug, "cannot connect"); w != 1 || d < 15 {
		t.Errorf("%d WARN and %d DEBUG lines for 20 failed attempts, want 1 WARN and the rest at DEBUG", w, d)
	}
	if w := rec.findPrefix("cannot connect"); w[0].level != slog.LevelWarn || !strings.Contains(w[0].attrs["err"], "no answer to invitation") {
		t.Errorf("the first failure is %+v, want a WARN with the full error", w[0])
	}

	// Ten minutes on, one reminder, saying how many attempts failed.
	clock.advance(dialReminder)
	waitFor(t, "a reminder", func() bool { return count(slog.LevelWarn, "still cannot connect") == 1 })
	r := rec.findPrefix("still cannot connect")[0]
	if c, _ := strconv.Atoi(r.attrs["failed_attempts"]); c < 15 {
		t.Errorf("the reminder says %q attempts failed, want the number since the first line", r.attrs["failed_attempts"])
	}
	before := n.Load()
	waitFor(t, "more attempts", func() bool { return n.Load() >= before+10 })
	if w := count(slog.LevelWarn, "cannot connect") + count(slog.LevelWarn, "still cannot connect"); w != 2 {
		t.Errorf("%d WARN lines in all, want 2 (the first failure and one reminder)", w)
	}

	// A different place to dial is a different story: the first failure there is loud.
	moved := ep
	moved.Addrs = addrs("127.0.0.2")
	h.fd.events <- added(moved)
	waitFor(t, "a warning for the new address", func() bool {
		for _, l := range rec.findPrefix("cannot connect") {
			if l.level == slog.LevelWarn && l.attrs["host"] == "127.0.0.2" {
				return true
			}
		}
		return false
	})
}

func TestAFailedConnectAfterASuccessIsLoudAgain(t *testing.T) {
	rec, log := newRecorder()
	var n atomic.Int32
	var sess *fakeSession
	var mu sync.Mutex
	dial := func(_ context.Context, _ string, _ int, _ DialOpts, h rtpmidi.Handler) (Session, error) {
		switch n.Add(1) {
		case 4: // after three failures, one that works
			s := &fakeSession{h: h, done: make(chan struct{})}
			mu.Lock()
			sess = s
			mu.Unlock()
			return s, nil
		}
		return nil, errors.New("connection refused")
	}
	h := start(t, Config{Log: log, Dial: dial, Backoff: func(int) time.Duration { return 5 * time.Millisecond }})
	h.fd.events <- added(endpointFor("Flaky", 5008))
	h.waitState("Flaky", Connected)
	mu.Lock()
	s := sess
	mu.Unlock()
	s.end(errors.New("lost"))
	waitFor(t, "more failed attempts", func() bool { return n.Load() >= 9 })
	w := 0
	for _, l := range rec.findPrefix("cannot connect") {
		if l.level == slog.LevelWarn {
			w++
		}
	}
	if w != 2 {
		t.Errorf("%d WARN lines, want 2: the first failure of each run of failures", w)
	}
}
