package terminal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"emmterm/internal/discover"
	"emmterm/internal/rtpmidi"
)

// ---- helpers ------------------------------------------------------------------------

// recorder is a slog.Handler that keeps what was logged.
type recorder struct {
	mu   sync.Mutex
	recs []logRec
}

type logRec struct {
	level slog.Level
	msg   string
	attrs map[string]string   // the last value of each key
	all   map[string][]string // every value of each key, in order (a key may repeat)
}

func (r *recorder) Enabled(context.Context, slog.Level) bool { return true }
func (r *recorder) WithAttrs([]slog.Attr) slog.Handler       { return r }
func (r *recorder) WithGroup(string) slog.Handler            { return r }
func (r *recorder) Handle(_ context.Context, rec slog.Record) error {
	lr := logRec{level: rec.Level, msg: rec.Message, attrs: map[string]string{}, all: map[string][]string{}}
	rec.Attrs(func(a slog.Attr) bool {
		lr.attrs[a.Key] = a.Value.String()
		lr.all[a.Key] = append(lr.all[a.Key], a.Value.String())
		return true
	})
	r.mu.Lock()
	r.recs = append(r.recs, lr)
	r.mu.Unlock()
	return nil
}

// find returns the records whose message contains sub.
func (r *recorder) find(sub string) []logRec {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []logRec
	for _, l := range r.recs {
		if strings.Contains(l.msg, sub) {
			out = append(out, l)
		}
	}
	return out
}

// findPrefix returns the records whose message starts with prefix.
func (r *recorder) findPrefix(prefix string) []logRec {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []logRec
	for _, l := range r.recs {
		if strings.HasPrefix(l.msg, prefix) {
			out = append(out, l)
		}
	}
	return out
}

func newRecorder() (*recorder, *slog.Logger) {
	r := &recorder{}
	return r, slog.New(r)
}

// fakeSession is a Session the test controls.
type fakeSession struct {
	h    rtpmidi.Handler
	done chan struct{}
	once sync.Once

	mu       sync.Mutex
	err      error
	sent     []byte
	sizes    []int // the size of every Send call
	closed   bool
	failures uint64 // what SendFailures reports
	lastFail string
	onSend   func() // runs at the end of every Send (to make it fail)
}

func (s *fakeSession) Send(b []byte) {
	s.mu.Lock()
	s.sent = append(s.sent, b...)
	s.sizes = append(s.sizes, len(b))
	hook := s.onSend
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
}

func (s *fakeSession) setOnSend(fn func()) { s.mu.Lock(); s.onSend = fn; s.mu.Unlock() }

// failSends plays the part of the client giving up on n sends.
func (s *fakeSession) failSends(n uint64, why string) {
	s.mu.Lock()
	s.failures += n
	s.lastFail = why
	s.mu.Unlock()
}
func (s *fakeSession) SendFailures() (uint64, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failures, s.lastFail
}
func (s *fakeSession) Done() <-chan struct{} { return s.done }
func (s *fakeSession) Err() error            { s.mu.Lock(); defer s.mu.Unlock(); return s.err }
func (s *fakeSession) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.end(nil)
	return nil
}

// end plays the part of the session ending by itself.
func (s *fakeSession) end(err error) {
	s.once.Do(func() {
		s.mu.Lock()
		s.err = err
		s.mu.Unlock()
		close(s.done)
	})
}
func (s *fakeSession) isClosed() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.closed }

// deliver plays the part of the remote endpoint sending MIDI.
func (s *fakeSession) deliver(b []byte) { s.h.OnMIDI(rtpmidi.PeerInfo{}, append([]byte(nil), b...)) }

// fakeDialer is a DialFunc that records what it was asked and hands out fakeSessions.
type fakeDialer struct {
	mu       sync.Mutex
	dials    []dialRec
	sessions []*fakeSession
	failN    int // the first failN dials fail
}

type dialRec struct {
	host string
	port int
	at   time.Time
	opts DialOpts
}

func (d *fakeDialer) dial(_ context.Context, host string, port int, opts DialOpts, h rtpmidi.Handler) (Session, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dials = append(d.dials, dialRec{host, port, time.Now(), opts})
	if len(d.dials) <= d.failN {
		return nil, errors.New("connection refused")
	}
	s := &fakeSession{h: h, done: make(chan struct{})}
	d.sessions = append(d.sessions, s)
	return s, nil
}
func (d *fakeDialer) dialCount() int { d.mu.Lock(); defer d.mu.Unlock(); return len(d.dials) }
func (d *fakeDialer) dialAt(i int) dialRec {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dials[i]
}
func (d *fakeDialer) session(t *testing.T, i int) *fakeSession {
	t.Helper()
	var s *fakeSession
	waitFor(t, fmt.Sprintf("session %d", i), func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		if i < len(d.sessions) {
			s = d.sessions[i]
		}
		return s != nil
	})
	return s
}

func addrs(ss ...string) []netip.Addr {
	var out []netip.Addr
	for _, s := range ss {
		out = append(out, netip.MustParseAddr(s))
	}
	return out
}

func added(ep discover.Endpoint) discover.Event {
	return discover.Event{Kind: discover.Added, Endpoint: ep}
}
func removed(ep discover.Endpoint) discover.Event {
	return discover.Event{Kind: discover.Removed, Endpoint: ep}
}

// gate is a one-shot barrier for fakes that must block until the test says so.
type gate struct {
	once sync.Once
	ch   chan struct{}
}

func newGate() *gate  { return &gate{ch: make(chan struct{})} }
func (g *gate) open() { g.once.Do(func() { close(g.ch) }) }
func (g *gate) wait() { <-g.ch }

// settle gives the engine time to do something wrong.
func settle() { time.Sleep(150 * time.Millisecond) }

// ---- creating ports (findings c49, c17, c28) -----------------------------------------

func TestFailedCreateIsRetriedUntilItWorks(t *testing.T) {
	rec, log := newRecorder()
	dd := &fakeDialer{}
	h := start(t, Config{Log: log, Dial: dd.dial})
	h.fb.setCreateHook(func(name string, n int) error {
		if n <= 3 {
			return errors.New("the driver is busy")
		}
		return nil
	})
	h.fd.events <- added(endpointFor("JT MINI", 5008))

	waitFor(t, "the port after three failures", func() bool { return h.fb.port("JT MINI") != nil })
	h.waitState("JT MINI", Connected)
	if n := h.fb.attemptsFor("JT MINI"); n != 4 {
		t.Errorf("%d Create calls, want 4 (three failures, then success)", n)
	}
	if errs := rec.findPrefix("cannot create local MIDI port"); len(errs) != 1 || errs[0].level != slog.LevelError {
		t.Errorf("first failure: %+v, want exactly one ERROR line", errs)
	} else if !strings.Contains(errs[0].attrs["err"], "the driver is busy") {
		t.Errorf("the ERROR line does not carry the error: %+v", errs[0].attrs)
	}
	if d := rec.findPrefix("still cannot create"); len(d) != 2 || d[0].level != slog.LevelDebug {
		t.Errorf("repeats: %+v, want two DEBUG lines", d)
	}
	if ok := rec.find("local MIDI port created"); len(ok) != 1 || ok[0].attrs["failed_attempts"] != "3" {
		t.Errorf("success line: %+v", ok)
	}
}

func TestCreateRetriesStopWhenTheEndpointLeaves(t *testing.T) {
	h := start(t, Config{Backoff: func(int) time.Duration { return 20 * time.Millisecond }})
	h.fb.setCreateHook(func(string, int) error { return errors.New("no luck") })
	ep := endpointFor("Gone", 1)
	h.fd.events <- added(ep)
	waitFor(t, "a few attempts", func() bool { return h.fb.attemptsFor("Gone") >= 3 })

	h.fd.events <- removed(ep)
	h.drained() // the engine knows it has left; a Create already running may still end
	settle()
	n := h.fb.attemptsFor("Gone")
	settle()
	if after := h.fb.attemptsFor("Gone"); after != n {
		t.Errorf("Create kept being retried for an endpoint that is gone: %d -> %d", n, after)
	}
	if len(h.eng.Status()) != 0 || h.fb.port("Gone") != nil {
		t.Error("a bridge appeared for an endpoint that is gone")
	}
}

// The Windows case: the name stays reserved until Close has returned, and the
// endpoint comes back while that goes on.
func TestEndpointThatReturnsWhileItsPortIsBeingClosedGetsANewPort(t *testing.T) {
	dd := &fakeDialer{}
	h := start(t, Config{Dial: dd.dial, Grace: 50 * time.Millisecond, Backoff: func(int) time.Duration { return time.Minute }})
	ep := endpointFor("JT MINI", 5008)
	h.fd.events <- added(ep)
	h.waitState("JT MINI", Connected)
	first := h.fb.port("JT MINI")
	dd.session(t, 0).end(errors.New("the Pi is off")) // a working session would keep the port
	h.waitState("JT MINI", Waiting)

	release := newGate()
	first.mu.Lock()
	first.closeHook = release.wait
	first.mu.Unlock()

	h.fd.events <- removed(ep)
	waitFor(t, "the close to start", first.isClosing)

	// The Pi re-announces during the close. The loop that reads discovery must still run.
	h.fd.events <- added(ep)
	h.fd.events <- added(endpointFor("Other", 1))
	waitFor(t, "another endpoint's port while the close is stuck", func() bool { return h.fb.port("Other") != nil })
	if first.isClosed() {
		t.Fatal("the close was supposed to be stuck")
	}

	release.open()
	waitFor(t, "a new port for the returning endpoint", func() bool { return len(h.fb.portsOf("JT MINI")) == 2 })
	h.waitState("JT MINI", Connected)
	second := h.fb.port("JT MINI")
	if second == first || second.isClosed() || !first.isClosed() {
		t.Errorf("ports after the return: first closed=%v, second closed=%v", first.isClosed(), second.isClosed())
	}
	n := 0
	for i := 0; i < dd.dialCount(); i++ {
		if dd.dialAt(i).port == 5008 { // not "Other"'s
			n++
		}
	}
	if n != 2 {
		t.Errorf("%d sessions dialled for it, want 2 (one per port)", n)
	}
}

// A Create that takes long, or never returns, must not stop the loop that reads
// discovery. (The creates themselves queue up behind each other, as they do in
// every real backend, see TestShutdownDoesNotStartTheCreatesThatAreStillQueued and
// TestEndpointThatLeftWhileItsCreateWasQueuedGetsNoPort; it is the events that
// must keep flowing.)
func TestCreateNeverBlocksDiscovery(t *testing.T) {
	dd := &fakeDialer{}
	h := start(t, Config{Dial: dd.dial, Grace: 80 * time.Millisecond})
	slow := newGate()
	h.fb.setCreateHook(func(name string, _ int) error {
		if name == "Slow" {
			slow.wait()
		}
		return nil
	})
	t.Cleanup(slow.open)
	h.fd.events <- added(endpointFor("Slow", 1))
	waitFor(t, "Slow's Create to begin", func() bool { return h.fb.attemptsFor("Slow") == 1 })

	// Far more events than the channel holds: they only get through if the loop
	// that reads discovery is not stuck in Slow's Create.
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		for i := 0; i < 200; i++ {
			h.fd.events <- added(endpointFor(fmt.Sprintf("N%d", i), 1))
		}
	}()
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("discovery was blocked while a Create hung")
	}

	// Slow leaves before its Create returns: its port is made, kept for the grace
	// period as for any endpoint that went, then removed.
	h.fd.events <- removed(endpointFor("Slow", 1))
	h.drained() // the Create must not return before the engine knows that it left
	slow.open()
	waitFor(t, "Slow's port to be made and removed again", func() bool {
		p := h.fb.port("Slow")
		return p != nil && p.isClosed()
	})
	waitFor(t, "the ports of the endpoints that came meanwhile", func() bool { return h.fb.port("N199") != nil })
	waitFor(t, "Slow's record to go", func() bool {
		for _, s := range h.eng.Status() {
			if s.Name == "Slow" {
				return false
			}
		}
		return true
	})
}

// What discovery says while a port is being created is not lost: the endpoint
// may have moved, or gone and come back, by the time Create returns.
func TestSightingsDuringACreateAreNotLost(t *testing.T) {
	dd := &fakeDialer{}
	h := start(t, Config{Dial: dd.dial, Grace: 50 * time.Millisecond})
	inCreate, hold := make(chan struct{}), newGate()
	var once sync.Once
	h.fb.setCreateHook(func(string, int) error {
		once.Do(func() { close(inCreate) })
		hold.wait()
		return nil
	})
	t.Cleanup(hold.open)
	h.fd.events <- added(endpointFor("Busy", 1111))
	<-inCreate
	h.fd.events <- removed(endpointFor("Busy", 1111))
	h.fd.events <- added(endpointFor("Busy", 2222)) // back, at another port
	h.fd.events <- added(endpointFor("Busy", 2222)) // and once more
	h.drained()                                     // the engine has seen them all before the Create returns
	hold.open()

	waitFor(t, "a session", func() bool { return dd.dialCount() >= 1 })
	if d := dd.dialAt(0); d.port != 2222 {
		t.Errorf("dialled port %d, want the latest sighting, 2222", d.port)
	}
	time.Sleep(200 * time.Millisecond) // several grace periods: it is present, so the port stays
	if p := h.fb.port("Busy"); p == nil || p.isClosed() || h.fb.createdCount() != 1 {
		t.Errorf("the port was lost or made twice (created %d)", h.fb.createdCount())
	}
}

// Added and the grace timer racing at the grace boundary: whichever wins, an
// endpoint that was last seen present must end up with an open port.
func TestAddedRacingTheGraceTimerNeverLosesThePort(t *testing.T) {
	dd := &fakeDialer{failN: 1 << 30} // never connects, so only the grace timer decides
	h := start(t, Config{Dial: dd.dial, Grace: 3 * time.Millisecond, Backoff: func(int) time.Duration { return time.Minute }})
	// A close that takes a moment widens the window in which an Added can arrive.
	h.fb.afterCreate = func(p *fakePort) {
		p.mu.Lock()
		p.closeHook = func() { time.Sleep(time.Millisecond) }
		p.mu.Unlock()
	}
	ep := endpointFor("Edge", 1)
	h.fd.events <- added(ep)
	h.waitState("Edge", Waiting)
	rnd := rand.New(rand.NewSource(1))
	for i := 0; i < 200; i++ {
		h.fd.events <- removed(ep)
		time.Sleep(time.Duration(rnd.Intn(5000)) * time.Microsecond)
		h.fd.events <- added(ep)
		time.Sleep(time.Duration(rnd.Intn(3000)) * time.Microsecond)
	}
	waitFor(t, "an open port for the endpoint that is present", func() bool {
		_, ok := h.status("Edge")
		p := h.fb.port("Edge")
		return ok && p != nil && !p.isClosed()
	})
	settle()
	open := 0
	for _, p := range h.fb.portsOf("Edge") {
		if !p.isClosed() {
			open++
		}
	}
	if open != 1 {
		t.Errorf("%d open ports for one endpoint, want 1", open)
	}
	if _, ok := h.status("Edge"); !ok {
		t.Error("the endpoint is present but has no bridge")
	}
}

// ---- Create errors in the log (finding c52) ------------------------------------------

func TestSameCreateErrorIsLoggedInFullOnce(t *testing.T) {
	rec, log := newRecorder()
	h := start(t, Config{Log: log, Backoff: func(int) time.Duration { return 10 * time.Millisecond }})
	h.fb.setCreateHook(func(name string, _ int) error {
		return fmt.Errorf("vport: creating %q: the teVirtualMIDI driver is not installed or not running", name)
	})
	names := []string{"A", "B", "C", "D"}
	for _, n := range names {
		h.fd.events <- added(endpointFor(n, 1))
	}
	waitFor(t, "every name to be retried", func() bool {
		for _, n := range names {
			if h.fb.attemptsFor(n) < 3 {
				return false
			}
		}
		return true
	})
	full := 0
	for _, l := range rec.findPrefix("cannot create local MIDI port") {
		if l.level != slog.LevelError {
			t.Errorf("failure logged at %v, want ERROR: %+v", l.level, l)
		}
		if strings.Contains(l.msg, "same error as for") {
			if l.attrs["other"] == "" || l.attrs["err"] != "" {
				t.Errorf("short line should name the first endpoint and carry no error: %+v", l)
			}
			continue
		}
		full++
		if !strings.Contains(l.attrs["err"], "driver is not installed") {
			t.Errorf("the full line lacks the error: %+v", l)
		}
	}
	if full != 1 {
		t.Errorf("%d full error lines for %d endpoints with the same error, want 1", full, len(names))
	}
	if short := len(rec.find("same error as for")); short != len(names)-1 {
		t.Errorf("%d short lines, want %d", short, len(names)-1)
	}
}

func TestDifferentCreateErrorsAreEachLoggedInFull(t *testing.T) {
	rec, log := newRecorder()
	h := start(t, Config{Log: log, Backoff: func(int) time.Duration { return time.Minute }})
	h.fb.setCreateHook(func(name string, _ int) error { return errors.New("failure of " + name) })
	h.fd.events <- added(endpointFor("A", 1))
	h.fd.events <- added(endpointFor("B", 1))
	waitFor(t, "both attempts", func() bool { return h.fb.attemptsFor("A") == 1 && h.fb.attemptsFor("B") == 1 })
	waitFor(t, "both lines", func() bool { return len(rec.findPrefix("cannot create local MIDI port")) == 2 })
	for _, l := range rec.findPrefix("cannot create local MIDI port") {
		if l.attrs["err"] == "" {
			t.Errorf("a different error was logged without its text: %+v", l)
		}
	}
}

// ---- ports that die (findings u0, u1) ------------------------------------------------

func TestPortThatDiesIsClosedAndCreatedAgain(t *testing.T) {
	rec, log := newRecorder()
	dd := &fakeDialer{}
	h := start(t, Config{Log: log, Dial: dd.dial})
	h.fb.live = true
	h.fd.events <- added(endpointFor("JT MINI", 5008))
	h.waitState("JT MINI", Connected)
	first := h.fb.port("JT MINI")
	sess0 := dd.session(t, 0)

	first.die(errors.New("the driver was unloaded"))

	waitFor(t, "a second port", func() bool { return len(h.fb.portsOf("JT MINI")) == 2 })
	waitFor(t, "the dead port to be closed", first.isClosed)
	waitFor(t, "a session through the new port", func() bool {
		st, _ := h.status("JT MINI")
		return st.State == Connected && st.Connects == 1 && dd.dialCount() == 2
	})
	if !sess0.isClosed() {
		t.Error("the session of the dead port was left open")
	}
	second := h.fb.port("JT MINI")
	if second == first || second.isClosed() {
		t.Error("the new port is missing or closed")
	}
	if w := rec.find("the local MIDI port died"); len(w) != 1 || w[0].level != slog.LevelWarn ||
		!strings.Contains(w[0].attrs["err"], "driver was unloaded") {
		t.Errorf("WARN about the dead port: %+v", w)
	}
	// Quiet afterwards: no duplicates, no further churn.
	settle()
	if n := len(h.fb.portsOf("JT MINI")); n != 2 {
		t.Errorf("%d ports made, want 2", n)
	}

	// The new port is wired up: what a local app sends reaches the endpoint.
	second.inject([]byte{0xC0, 7})
	waitFor(t, "traffic through the new port", func() bool {
		s := dd.session(t, 1)
		s.mu.Lock()
		defer s.mu.Unlock()
		return bytes.Equal(s.sent, []byte{0xC0, 7})
	})
}

func TestPortThatKeepsDyingYoungIsNotRecreatedInATightLoop(t *testing.T) {
	dd := &fakeDialer{}
	h := start(t, Config{Dial: dd.dial, Backoff: func(int) time.Duration { return 100 * time.Millisecond }})
	h.fb.live = true
	h.fb.afterCreate = func(p *fakePort) { p.die(errors.New("dead on arrival")) }
	h.fd.events <- added(endpointFor("Doomed", 1))
	waitFor(t, "a few ports", func() bool { return h.fb.createdCount() >= 3 })
	n0, from := h.fb.createdCount(), time.Now()
	time.Sleep(700 * time.Millisecond)
	// With a pause of 75 to 125 ms (the jitter) a port is made at most once every
	// 75 ms; a tight loop makes thousands. A slow machine makes fewer, and a sleep
	// that took longer is allowed the ports of the extra time.
	n := h.fb.createdCount() - n0
	if limit := int(time.Since(from)/(75*time.Millisecond)) + 2; n > limit {
		t.Errorf("%d ports in %v with a 100 ms pause, want at most %d", n, time.Since(from), limit)
	}
	open := 0
	for _, p := range h.fb.portsOf("Doomed") {
		if !p.isClosed() {
			open++
		}
	}
	if open > 1 {
		t.Errorf("%d ports open at once for one name", open)
	}
}

func TestPortDyingAfterTheEndpointLeftIsNotRecreated(t *testing.T) {
	dd := &fakeDialer{}
	h := start(t, Config{Dial: dd.dial, Grace: time.Minute})
	h.fb.live = true
	ep := endpointFor("Fading", 1)
	h.fd.events <- added(ep)
	h.waitState("Fading", Connected)
	p := h.fb.port("Fading")
	h.fd.events <- removed(ep) // the session keeps the port for now
	settle()
	p.die(errors.New("gone"))
	waitFor(t, "the dead port to be closed", p.isClosed)
	settle()
	if h.fb.createdCount() != 1 || len(h.eng.Status()) != 0 {
		t.Errorf("a port was recreated for an endpoint that is gone (created %d)", h.fb.createdCount())
	}
}

// ---- notes (finding c5) --------------------------------------------------------------

// A session as the engine sees it from a fake Dial, with some notes held.
func playHeldNotes(t *testing.T, s *fakeSession) []byte {
	t.Helper()
	s.deliver([]byte{0x90, 60, 100})                // on
	s.deliver([]byte{0x92, 64, 100, 62, 100})       // two on, the second by running status
	s.deliver([]byte{0x93, 0xF8, 65, 100})          // a realtime byte inside the message
	s.deliver([]byte{0xF0, 0x7E, 0x40, 0x7F, 0xF7}) // SysEx data that looks like notes
	s.deliver([]byte{0x91, 70, 100, 70, 0})         // on, then off as velocity 0
	s.deliver([]byte{0x90, 61, 100, 0x80, 61, 0})   // on and off
	return []byte{0x80, 60, 0, 0x82, 62, 0, 0x82, 64, 0, 0x83, 65, 0}
}

func TestHeldNotesAreSwitchedOffWhenTheSessionEnds(t *testing.T) {
	for _, why := range []string{"the peer said BY", "the peer went silent"} {
		t.Run(why, func(t *testing.T) {
			dd := &fakeDialer{}
			h := start(t, Config{Dial: dd.dial, Backoff: func(int) time.Duration { return time.Minute }})
			h.fd.events <- added(endpointFor("Synth", 1))
			h.waitState("Synth", Connected)
			p := h.fb.port("Synth")
			s := dd.session(t, 0)
			offs := playHeldNotes(t, s)
			before := p.got()

			s.end(errors.New(why))
			h.waitState("Synth", Waiting)
			if got := p.got(); !bytes.Equal(got, append(before, offs...)) {
				t.Errorf("after the session ended the port got % X\nwant what it had plus % X", got[len(before):], offs)
			}
			// Nothing is held any more: a later end must not repeat them.
			if p.isClosed() {
				t.Error("the port must stay while the endpoint is only unreachable")
			}
		})
	}
}

func TestHeldNotesAreSwitchedOffBeforeThePortGoes(t *testing.T) {
	for _, how := range []string{"shutdown", "endpoint removed"} {
		t.Run(how, func(t *testing.T) {
			dd := &fakeDialer{}
			h := start(t, Config{Dial: dd.dial, Grace: 40 * time.Millisecond, Backoff: func(int) time.Duration { return time.Minute }})
			ep := endpointFor("Synth", 1)
			h.fd.events <- added(ep)
			h.waitState("Synth", Connected)
			p := h.fb.port("Synth")
			s := dd.session(t, 0)
			offs := playHeldNotes(t, s)
			before := p.got()
			var atClose []byte
			p.mu.Lock()
			p.closeHook = func() { atClose = p.got() } // what the port had when Close began
			p.mu.Unlock()

			if how == "shutdown" {
				h.cancel()
				<-h.done
				h.done <- nil
			} else {
				s.end(nil) // else the session would keep the port (see TestPortStaysWhileTheSessionIsUp)
				h.waitState("Synth", Waiting)
				h.fd.events <- removed(ep)
				waitFor(t, "the port to go", p.isClosed)
			}
			if !p.isClosed() {
				t.Fatal("the port is still there")
			}
			want := append(before, offs...)
			if !bytes.Equal(atClose, want) {
				t.Errorf("when Close began the port had % X, want the held notes switched off first: + % X", atClose[len(before):], offs)
			}
			if got := p.got(); !bytes.Equal(got, want) {
				t.Errorf("the port got % X in total, want % X", got, want)
			}
		})
	}
}

func TestHeldNotesAreSwitchedOffBeforeARedial(t *testing.T) {
	dd := &fakeDialer{}
	h := start(t, Config{Dial: dd.dial})
	h.fd.events <- added(endpointFor("Synth", 1))
	h.waitState("Synth", Connected)
	p := h.fb.port("Synth")
	s0 := dd.session(t, 0)
	s0.deliver([]byte{0x90, 60, 100})
	s0.end(errors.New("silent"))

	s1 := dd.session(t, 1) // redialled
	waitFor(t, "the second session", func() bool { st, _ := h.status("Synth"); return st.Connects == 2 })
	s1.deliver([]byte{0x90, 61, 100})
	want := []byte{0x90, 60, 100, 0x80, 60, 0, 0x90, 61, 100}
	waitFor(t, "the notes", func() bool { return bytes.Equal(p.got(), want) })
}

func TestNothingFromAnEndedSessionReachesThePortAfterItsRelease(t *testing.T) {
	dd := &fakeDialer{}
	h := start(t, Config{Dial: dd.dial, Backoff: func(int) time.Duration { return time.Minute }})
	h.fd.events <- added(endpointFor("Synth", 1))
	h.waitState("Synth", Connected)
	p := h.fb.port("Synth")
	s := dd.session(t, 0)
	s.deliver([]byte{0x90, 60, 100})
	s.end(errors.New("gone"))
	h.waitState("Synth", Waiting)
	want := p.got()
	s.deliver([]byte{0x90, 99, 100}) // a straggler from the session's delivery goroutine
	if got := p.got(); !bytes.Equal(got, want) {
		t.Errorf("a late delivery reached the port: % X", got[len(want):])
	}
}

// The same through the real client: what the review reproduced.
func TestHeldNoteIsSwitchedOffWhenTheEndpointSaysBye(t *testing.T) {
	r := startRemote(t, "Bye", 0)
	h := start(t, Config{Backoff: func(int) time.Duration { return time.Minute }})
	h.fd.events <- added(endpointFor("Bye", r.ctrl))
	h.waitState("Bye", Connected)
	p := h.fb.port("Bye")
	waitFor(t, "the endpoint to list us as a peer", func() bool { return len(r.srv.Peers()) == 1 })

	r.srv.Send([]byte{0x90, 60, 100})
	waitFor(t, "the note", func() bool { return bytes.Equal(p.got(), []byte{0x90, 60, 100}) })
	r.srv.Close() // BY
	waitFor(t, "the Note Off", func() bool { return bytes.Equal(p.got(), []byte{0x90, 60, 100, 0x80, 60, 0}) })
}

// ---- grace and addresses (findings c48, c51) -----------------------------------------

func TestPortStaysWhileTheSessionIsUp(t *testing.T) {
	rec, log := newRecorder()
	r := startRemote(t, "Quiet", 0)
	h := start(t, Config{Log: log, Grace: 60 * time.Millisecond})
	ep := endpointFor("Quiet", r.ctrl)
	h.fd.events <- added(ep)
	h.waitState("Quiet", Connected)
	p := h.fb.port("Quiet")

	// Discovery loses the endpoint (a purged cache, a flaky multicast path) but
	// the session works.
	h.fd.events <- removed(ep)
	waitFor(t, "the grace period to find the session up", func() bool { return len(rec.find("still up; keeping its port")) >= 1 })
	time.Sleep(400 * time.Millisecond) // many grace periods
	if p.isClosed() {
		t.Fatal("the port was closed under a working session")
	}
	if st, _ := h.status("Quiet"); st.State != Connected {
		t.Errorf("state = %v, want connected", st.State)
	}
	if n := len(rec.find("still up; keeping its port")); n != 1 {
		t.Errorf("%d INFO lines about keeping the port, want 1", n)
	}
	p.inject([]byte{0xC0, 3})
	waitFor(t, "traffic on the kept port", func() bool { return bytes.Contains(r.received(), []byte{0xC0, 3}) })

	// It returns: nothing was disturbed, and a later absence is announced afresh.
	h.fd.events <- added(ep)
	h.fd.events <- removed(ep)
	waitFor(t, "the second absence to be announced", func() bool { return len(rec.find("still up; keeping its port")) >= 2 })
	time.Sleep(200 * time.Millisecond)
	if p.isClosed() {
		t.Fatal("the port was closed under a working session, second time")
	}
	if n := len(rec.find("still up; keeping its port")); n != 2 {
		t.Errorf("%d INFO lines after a second absence, want 2", n)
	}

	// The session ends while the endpoint is still gone: now the port goes.
	r.srv.Close()
	waitFor(t, "the port to go once the session is gone", p.isClosed)
}

func TestAddressSetFlappingDoesNotMoveAnEstablishedEndpoint(t *testing.T) {
	rec, log := newRecorder()
	dd := &fakeDialer{}
	// A long pause: only the end of a working session can start the next attempt,
	// and a leftover "moved" token would cut the pause short.
	h := start(t, Config{Log: log, Dial: dd.dial, Backoff: func(int) time.Duration { return 600 * time.Millisecond }})
	mk := func(a ...string) discover.Endpoint {
		ep := endpointFor("Pi", 5008)
		ep.Addrs = addrs(a...)
		return ep
	}
	h.fd.events <- added(mk("192.168.1.199", "192.168.1.200"))
	h.waitState("Pi", Connected)
	if d := dd.dialAt(0); d.host != "192.168.1.199" {
		t.Fatalf("dialled %s", d.host)
	}
	s0 := dd.session(t, 0)

	h.fd.events <- added(mk("192.168.1.200"))                             // the cache-flush shrink: .199 vanishes
	h.fd.events <- added(mk("192.168.1.199", "192.168.1.200"))            // and returns
	h.fd.events <- added(mk("192.168.1.200", "192.168.1.199"))            // reordered
	h.fd.events <- added(mk("192.168.1.200", "192.168.1.199", "fd00::1")) // grown
	time.Sleep(200 * time.Millisecond)

	if n := len(rec.find("endpoint moved")); n != 0 {
		t.Errorf("%d 'endpoint moved' lines for address noise", n)
	}
	if st, _ := h.status("Pi"); st.State != Connected || st.Connects != 1 || st.Host != "192.168.1.199" {
		t.Errorf("status = %+v, want still connected to .199", st)
	}
	if s0.isClosed() {
		t.Error("the working session was dropped")
	}

	// When the session does end, the pause is served in full. (The clock starts
	// before the session ends, so that a test goroutine that is descheduled can
	// only make the pause look longer.)
	lost := time.Now()
	s0.end(errors.New("lost"))
	h.waitState("Pi", Waiting)
	dd.session(t, 1)
	if d := dd.dialAt(1).at.Sub(lost); d < 450*time.Millisecond {
		t.Errorf("redialled %v after the loss, want the 600 ms pause (a stale kick token skipped it)", d)
	}
}

func TestEndpointMovesWhileDownOnlyWhenItsAddressIsGone(t *testing.T) {
	rec, log := newRecorder()
	dd := &fakeDialer{failN: 1000}
	h := start(t, Config{Log: log, Dial: dd.dial, Backoff: func(int) time.Duration { return time.Minute }})
	mk := func(a ...string) discover.Endpoint {
		ep := endpointFor("Pi", 5008)
		ep.Addrs = addrs(a...)
		return ep
	}
	h.fd.events <- added(mk("192.168.1.199", "192.168.1.200"))
	h.waitState("Pi", Waiting)
	if dd.dialCount() != 1 {
		t.Fatalf("%d dials", dd.dialCount())
	}

	// Reordered: .199 is still there, nothing moved, the pause stands.
	h.fd.events <- added(mk("192.168.1.200", "192.168.1.199"))
	settle()
	if dd.dialCount() != 1 || len(rec.find("endpoint moved")) != 0 {
		t.Errorf("a reordered address list was taken for a move (%d dials)", dd.dialCount())
	}

	// .199 gone: now it moved, and the pause is cut short.
	h.fd.events <- added(mk("192.168.1.201"))
	waitFor(t, "the redial at the new address", func() bool { return dd.dialCount() == 2 })
	if d := dd.dialAt(1); d.host != "192.168.1.201" {
		t.Errorf("redialled %s, want .201", d.host)
	}
	if n := len(rec.find("endpoint moved")); n != 1 {
		t.Errorf("%d 'endpoint moved' lines, want 1", n)
	}
}

// ---- shutdown (findings c25, c53) ----------------------------------------------------

func TestShutdownClosesPortsConcurrently(t *testing.T) {
	dd := &fakeDialer{}
	h := start(t, Config{Dial: dd.dial})
	const n, each = 6, 300 * time.Millisecond
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("P%d", i)
		h.fd.events <- added(endpointFor(name, 1))
		waitFor(t, name, func() bool { return h.fb.port(name) != nil })
		p := h.fb.port(name)
		p.mu.Lock()
		p.closeHook = func() { time.Sleep(each) }
		p.mu.Unlock()
	}
	for i := 0; i < n; i++ {
		h.waitState(fmt.Sprintf("P%d", i), Connected)
	}
	began := time.Now()
	h.cancel()
	<-h.done
	h.done <- nil
	if took := time.Since(began); took > 3*each {
		t.Errorf("shutdown took %v for %d ports that take %v each to close: one after another?", took, n, each)
	}
	for i := 0; i < n; i++ {
		if !h.fb.port(fmt.Sprintf("P%d", i)).isClosed() {
			t.Errorf("port P%d was not closed", i)
		}
	}
}

func TestShutdownGivesUpOnAPortThatNeverCloses(t *testing.T) {
	rec, log := newRecorder()
	dd := &fakeDialer{}
	h := start(t, Config{Log: log, Dial: dd.dial, shutdownTimeout: 300 * time.Millisecond})
	for _, n := range []string{"Stuck", "Fine"} {
		h.fd.events <- added(endpointFor(n, 1))
		h.waitState(n, Connected)
	}
	forever := newGate()
	t.Cleanup(forever.open)
	stuck := h.fb.port("Stuck")
	stuck.mu.Lock()
	stuck.closeHook = forever.wait
	stuck.mu.Unlock()

	began := time.Now()
	h.cancel()
	select {
	case <-h.done:
		h.done <- nil
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return although the shutdown deadline had passed")
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("shutdown took %v with a 300 ms deadline", took)
	}
	if !h.fb.port("Fine").isClosed() {
		t.Error("the other port was not closed")
	}
	w := rec.find("shutdown is taking too long")
	if len(w) != 1 || w[0].level != slog.LevelWarn || !strings.Contains(w[0].attrs["still_closing"], "Stuck") {
		t.Errorf("deadline warning: %+v", w)
	}
}

func TestShutdownWhileACreateIsInFlightClosesTheNewPort(t *testing.T) {
	h := start(t, Config{})
	slow := newGate()
	t.Cleanup(slow.open)
	var inCreate sync.WaitGroup
	inCreate.Add(1)
	var once sync.Once
	h.fb.setCreateHook(func(string, int) error {
		once.Do(inCreate.Done)
		slow.wait()
		return nil
	})
	h.fd.events <- added(endpointFor("Late", 1))
	inCreate.Wait()
	h.cancel()
	time.Sleep(50 * time.Millisecond)
	slow.open()
	<-h.done
	h.done <- nil
	if p := h.fb.port("Late"); p == nil || !p.isClosed() {
		t.Error("a port created during shutdown was left open")
	}
}

// ---- pacing ---------------------------------------------------------------------------

func TestDefaultBackoffDoublesFromHalfASecondToTenSeconds(t *testing.T) {
	e := New(Config{}, newFakeDisc(), newFakeBackend())
	want := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 10 * time.Second, 10 * time.Second}
	for i, w := range want {
		if got := e.cfg.Backoff(i + 1); got != w {
			t.Errorf("Backoff(%d) = %v, want %v", i+1, got, w)
		}
	}
}

func TestJitterSpreadsByAQuarterEitherWay(t *testing.T) {
	const d = 8 * time.Second
	lo, hi := d, d
	for i := 0; i < 2000; i++ {
		j := jitter(d)
		lo, hi = min(lo, j), max(hi, j)
	}
	if lo < 6*time.Second || hi > 10*time.Second {
		t.Errorf("jitter(8s) ranged %v..%v, want within 6s..10s", lo, hi)
	}
	if hi-lo < time.Second {
		t.Errorf("jitter(8s) ranged only %v..%v: not spreading", lo, hi)
	}
	if jitter(0) != 0 || jitter(1) != 1 {
		t.Error("tiny durations must pass through")
	}
}
