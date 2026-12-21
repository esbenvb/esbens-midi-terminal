package terminal

import (
	"bytes"
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"emmterm/internal/discover"
	"emmterm/internal/rtpmidi"
)

// Tests of the third review round (findings r3-NN).

// defaultBackoff is the pacing a real engine uses: the tests of the pacing must
// not run on the short one that start gives the others.
func defaultBackoff() func(int) time.Duration {
	return New(Config{}, newFakeDisc(), newFakeBackend()).cfg.Backoff
}

// drained waits until the engine has handled every event sent so far. (It sends
// two events that mean nothing: once the loop has taken the second, it has
// finished the first and everything before.) A sleep that "gives the engine time"
// is not the same: a loop that is descheduled for longer than the sleep makes the
// test see the state before the events, and fail for a reason that is not the
// engine's.
func (h *harness) drained() {
	h.t.Helper()
	h.fd.events <- discover.Event{}
	h.fd.events <- discover.Event{}
	waitFor(h.t, "the engine to take its events", func() bool { return len(h.fd.events) == 0 })
}

// isStopping says whether the engine has begun to shut down.
func (e *Engine) isStopping() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.stopping
}

// ---- die-young ports must not kick each other (finding r3-00) -----------------------

// Every close used to make every name that was waiting out a pause try at once,
// so with two or more ports that die right after they are made, each one's close
// started the other's next Create: the 0.5 s to 10 s pause never applied and the
// pair ran as fast as Create and Close could go (thousands a second).
func TestDieYoungPortsDoNotKickEachOthersBackoff(t *testing.T) {
	for _, n := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("%d names", n), func(t *testing.T) {
			dd := &fakeDialer{}
			h := start(t, Config{Dial: dd.dial, Backoff: defaultBackoff()})
			h.fb.live = true
			h.fb.afterCreate = func(p *fakePort) { p.die(fmt.Errorf("the reader gave up")) }
			names := make([]string, n)
			for i := range names {
				names[i] = fmt.Sprintf("E%d", i)
				h.fd.events <- added(endpointFor(names[i], 5004+2*i))
			}
			for _, name := range names {
				waitFor(t, name+"'s first port", func() bool { return h.fb.attemptsFor(name) >= 1 })
			}
			time.Sleep(1500 * time.Millisecond)

			// With the pauses (0.375 s at least, then 0.75 s, then 1.5 s) a name is made
			// at most three times in 1.5 s and a bit, four with a stall in between. A
			// storm makes thousands; a slow machine makes fewer, never more.
			total := 0
			for _, name := range names {
				total += h.fb.attemptsFor(name)
			}
			if limit := 4 * n; total > limit {
				t.Errorf("%d Create calls for %d names that keep dying young in 1.5 s, want at most %d: the pauses were skipped", total, n, limit)
			}
		})
	}
}

// ---- a name that changed hands (finding r3-01) --------------------------------------

// liveSessionsPerPort counts the sessions that are still open, by the control
// port they were made to: more than one for a port is two sessions to one device.
func (d *fakeDialer) liveSessionsPerPort() map[int]int {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[int]int{}
	for i, s := range d.sessions {
		if !s.isClosed() {
			out[d.dials[i].port]++
		}
	}
	return out
}

// waitBridged waits until the engine bridges exactly the names in want, each one
// connected to the control port given, and no two open sessions go to one port.
// The end state is what counts, not the way there: a port closed and made again
// on the way (the rename rule at work) ends the same.
func waitBridged(t *testing.T, h *harness, dd *fakeDialer, want map[string]int) {
	t.Helper()
	var got []Status
	ok := func() bool {
		got = h.eng.Status()
		if len(got) != len(want) {
			return false
		}
		for _, s := range got {
			if p, ok := want[s.Name]; !ok || s.State != Connected || s.Port != p {
				return false
			}
		}
		for _, n := range dd.liveSessionsPerPort() {
			if n != 1 {
				return false
			}
		}
		return true
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	var sum []string
	for _, s := range got {
		sum = append(sum, fmt.Sprintf("%s:%v:%d", s.Name, s.State, s.Port))
	}
	t.Fatalf("bridged %v, want %v; open sessions per port %v", sum, want, dd.liveSessionsPerPort())
}

// The mainframe renames the device at :5004 to X and the one at :5005 to A (a
// swap, or a name that is reused by another device) while the old sessions are
// up. A session outlives the rename, so the port named A went on feeding the
// device now called X (and X got a second session to it), for as long as that
// session lived: the record of A moved to 5005 and the engine kept "the working
// session". Every order the events may arrive in must end with each port
// bridged to the endpoint that carries its name now.
func TestNamesThatChangeHandsAreBridgedToTheirOwnEndpoints(t *testing.T) {
	a4, b5 := endpointFor("A", 5004), endpointFor("B", 5005)
	for _, c := range []struct {
		name   string
		events []discover.Event
		want   map[string]int
	}{
		{"A renamed X, then B renamed A", []discover.Event{
			removed(a4), added(endpointFor("X", 5004)), removed(b5), added(endpointFor("A", 5005))},
			map[string]int{"A": 5005, "X": 5004}},
		{"the new name is announced first", []discover.Event{
			added(endpointFor("X", 5004)), removed(a4), removed(b5), added(endpointFor("A", 5005))},
			map[string]int{"A": 5005, "X": 5004}},
		{"A and B swap, B back first", []discover.Event{
			removed(a4), removed(b5), added(endpointFor("B", 5004)), added(endpointFor("A", 5005))},
			map[string]int{"A": 5005, "B": 5004}},
		{"A and B swap, A back first", []discover.Event{
			removed(a4), removed(b5), added(endpointFor("A", 5005)), added(endpointFor("B", 5004))},
			map[string]int{"A": 5005, "B": 5004}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dd := &fakeDialer{}
			// A grace period long enough that the old names' ports are not taken away
			// before the events have been handled; they would only be made again.
			h := start(t, Config{Dial: dd.dial, Grace: time.Second})
			h.fd.events <- added(a4)
			h.fd.events <- added(b5)
			h.waitState("A", Connected)
			h.waitState("B", Connected)
			for _, ev := range c.events {
				h.fd.events <- ev
			}
			waitBridged(t, h, dd, c.want)
		})
	}
}

// The same with --only: the name that took over the old endpoint is not bridged
// at all, and is still known to have claimed it (and may be announced after the
// record that contradicts the old session).
func TestNameTakenOverByAnEndpointThatIsNotBridgedEndsTheStaleSession(t *testing.T) {
	for _, order := range []string{"claim first", "record first"} {
		t.Run(order, func(t *testing.T) {
			dd := &fakeDialer{}
			h := start(t, Config{Dial: dd.dial, Grace: time.Second,
				Accept: func(ep discover.Endpoint) bool { return ep.Name == "A" }})
			a4 := endpointFor("A", 5004)
			h.fd.events <- added(a4)
			h.waitState("A", Connected)
			claim, record := added(endpointFor("X", 5004)), added(endpointFor("A", 5005))
			if order == "claim first" {
				h.fd.events <- claim
				h.fd.events <- record
			} else {
				h.fd.events <- record
				h.fd.events <- claim
			}
			waitBridged(t, h, dd, map[string]int{"A": 5005})
		})
	}
}

// What the user cares about: the bytes reach the endpoint that carries the name,
// through real sessions.
func TestSwappedNamesDeliverToTheRightEndpoint(t *testing.T) {
	r1, r2 := startRemote(t, "r1", 0), startRemote(t, "r2", 0)
	h := start(t, Config{Grace: time.Second})
	a, b := endpointFor("A", r1.ctrl), endpointFor("B", r2.ctrl)
	h.fd.events <- added(a)
	h.fd.events <- added(b)
	h.waitState("A", Connected)
	h.waitState("B", Connected)
	h.fd.events <- removed(a)
	h.fd.events <- added(endpointFor("X", r1.ctrl))
	h.fd.events <- removed(b)
	h.fd.events <- added(endpointFor("A", r2.ctrl))
	waitFor(t, "the ports to be bridged to their own endpoints", func() bool {
		sa, okA := h.status("A")
		sx, okX := h.status("X")
		return okA && okX && sa.State == Connected && sa.Port == r2.ctrl && sx.State == Connected && sx.Port == r1.ctrl
	})
	toA, toX := []byte{0x90, 0x3C, 0x64}, []byte{0x90, 0x3E, 0x64}
	h.fb.port("A").inject(toA)
	h.fb.port("X").inject(toX)
	waitFor(t, "the notes to arrive", func() bool {
		return bytes.Contains(r2.received(), toA) && bytes.Contains(r1.received(), toX)
	})
	if bytes.Contains(r1.received(), toA) || bytes.Contains(r2.received(), toX) {
		t.Errorf("a note went to the wrong endpoint: r1 got % X, r2 got % X", r1.received(), r2.received())
	}
}

// A move that is noticed while the session is still being dialled is "moot once
// connected" for the endpoint's own sake; not when the place it connected to now
// belongs to another name.
func TestSessionDialledToAPlaceThatChangedHandsDuringTheDialIsEnded(t *testing.T) {
	dd := &fakeDialer{}
	inDial, release := make(chan struct{}), newGate()
	t.Cleanup(release.open)
	var calls atomic.Int32
	dial := func(ctx context.Context, host string, port int, opts DialOpts, h rtpmidi.Handler) (Session, error) {
		if calls.Add(1) == 1 {
			close(inDial)
			release.wait() // the first attempt, A's, to :5004, takes its time
		}
		return dd.dial(ctx, host, port, opts, h)
	}
	h := start(t, Config{Dial: dial, Grace: time.Second})
	h.fd.events <- added(endpointFor("A", 5004))
	<-inDial
	h.fd.events <- added(endpointFor("X", 5004))
	h.fd.events <- added(endpointFor("A", 5005)) // while A dials 5004: it moved, and 5004 is X's now
	h.drained()
	release.open()
	waitBridged(t, h, dd, map[string]int{"A": 5005, "X": 5004})
}
