package terminal

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"emmterm/internal/discover"
	"emmterm/internal/rtpmidi"
	"emmterm/internal/rtx"
)

// ---- packet resend with the box (internal/rtx) ---------------------------------------

func withTXT(ep discover.Endpoint, txt map[string]string) discover.Endpoint {
	ep.TXT = txt
	return ep
}

// Resend is offered to an endpoint that announces emx=1, and only to that one,
// unless it is switched off.
func TestResendIsOfferedToEndpointsWithTheTXTKey(t *testing.T) {
	for _, c := range []struct {
		name     string
		txt      map[string]string
		noResend bool
		want     bool
	}{
		{"box", map[string]string{"emx": "1"}, false, true},
		{"box, switched off", map[string]string{"emx": "1"}, true, false},
		{"no TXT", nil, false, false},
		{"other value", map[string]string{"emx": "2"}, false, false},
		{"other keys", map[string]string{"emm": "1"}, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dd := &fakeDialer{}
			h := start(t, Config{Dial: dd.dial, NoResend: c.noResend})
			h.fd.events <- added(withTXT(endpointFor("Pi", 5004), c.txt))
			h.waitState("Pi", Connected)
			if got := dd.dialAt(0).opts.Resend; got != c.want {
				t.Errorf("DialOpts.Resend = %v, want %v", got, c.want)
			}
		})
	}
}

// fakeResendSession is a fakeSession that runs through the resend relay.
type fakeResendSession struct {
	*fakeSession
	mu sync.Mutex
	on bool // both directions
	st rtx.Stats
}

func (s *fakeResendSession) ResendOn() bool         { s.mu.Lock(); defer s.mu.Unlock(); return s.on }
func (s *fakeResendSession) ResendInOn() bool       { return s.ResendOn() }
func (s *fakeResendSession) ResendStats() rtx.Stats { s.mu.Lock(); defer s.mu.Unlock(); return s.st }
func (s *fakeResendSession) add(resent, evicted uint64) {
	s.mu.Lock()
	s.st.Resent += resent
	s.st.Evicted += evicted
	s.mu.Unlock()
}
func (s *fakeResendSession) addIn(recovered, gaveUp uint64, worst time.Duration) {
	s.mu.Lock()
	s.st.Recovered += recovered
	s.st.GaveUp += gaveUp
	s.st.WorstRecovery = worst
	s.mu.Unlock()
}

// The session line says whether resend is on; the counters reach Status; what
// was sent again and what was lost after all are logged, at most once per
// interval each, with the count.
func TestResendCountersReachStatusAndTheLog(t *testing.T) {
	rec, log := newRecorder()
	clock := newFakeClock()
	dd := &fakeDialer{}
	var rs *fakeResendSession
	var mu sync.Mutex
	dial := func(ctx context.Context, host string, port int, opts DialOpts, h rtpmidi.Handler) (Session, error) {
		s, err := dd.dial(ctx, host, port, opts, h)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		rs = &fakeResendSession{fakeSession: s.(*fakeSession), on: true}
		return rs, nil
	}
	h := start(t, Config{Log: log, Dial: dial, now: clock.now, statsEvery: 5 * time.Millisecond})
	h.fd.events <- added(withTXT(endpointFor("Pi", 5004), map[string]string{"emx": "1"}))
	h.waitState("Pi", Connected)
	waitFor(t, "the session line", func() bool { return len(rec.findPrefix("session established")) > 0 })
	if l := rec.findPrefix("session established"); len(l) != 1 || l[0].attrs["resend"] != "on" || l[0].attrs["resend_in"] != "on" {
		t.Fatalf("%+v, want one line with resend=on and resend_in=on", l)
	}
	mu.Lock()
	s := rs
	mu.Unlock()

	lines := func(prefix string, level slog.Level) []logRec {
		var out []logRec
		for _, l := range rec.findPrefix(prefix) {
			if l.level == level {
				out = append(out, l)
			}
		}
		return out
	}
	const resentMsg, lostMsg = "the network lost packets on their way to the endpoint; they were sent again", "the network lost packets on their way to the endpoint, and they"

	s.add(3, 0)
	waitFor(t, "the first resend line", func() bool { return len(lines(resentMsg, slog.LevelInfo)) == 1 })
	if l := lines(resentMsg, slog.LevelInfo)[0]; l.attrs["resent"] != "3" || l.attrs["name"] != "Pi" {
		t.Errorf("%+v", l)
	}
	if st, _ := h.status("Pi"); !st.ResendOn || st.Resend.Resent != 3 {
		t.Errorf("Status: on %v, %+v", st.ResendOn, st.Resend)
	}
	s.add(5, 1)
	waitFor(t, "the first lost line", func() bool { return len(lines(lostMsg, slog.LevelWarn)) == 1 })
	settle()
	if n := len(lines(resentMsg, slog.LevelInfo)); n != 1 {
		t.Errorf("%d resend lines inside the interval, want 1", n)
	}
	clock.advance(sendLogEvery)
	s.add(1, 0)
	waitFor(t, "the second resend line", func() bool { return len(lines(resentMsg, slog.LevelInfo)) == 2 })
	if l := lines(resentMsg, slog.LevelInfo)[1]; l.attrs["resent"] != "6" {
		t.Errorf("second line %+v, want the 6 since the first", l)
	}
	if st, _ := h.status("Pi"); st.Resend.Resent != 9 || st.Resend.Evicted != 1 {
		t.Errorf("Status %+v", st.Resend)
	}

	// The other direction, with intervals of its own.
	const recoveredMsg, gaveUpMsg = "the network lost packets on their way from the endpoint; they were recovered", "the network lost packets on their way from the endpoint, and they"
	s.addIn(7, 0, 12*time.Millisecond)
	waitFor(t, "the first recovered line", func() bool { return len(lines(recoveredMsg, slog.LevelInfo)) == 1 })
	if l := lines(recoveredMsg, slog.LevelInfo)[0]; l.attrs["recovered"] != "7" || l.attrs["slowest"] != "12ms" || l.attrs["name"] != "Pi" {
		t.Errorf("%+v", l)
	}
	s.addIn(2, 3, 70*time.Millisecond)
	waitFor(t, "the first gave-up line", func() bool { return len(lines(gaveUpMsg, slog.LevelWarn)) == 1 })
	if l := lines(gaveUpMsg, slog.LevelWarn)[0]; l.attrs["gave_up"] != "3" {
		t.Errorf("%+v", l)
	}
	settle()
	if n := len(lines(recoveredMsg, slog.LevelInfo)); n != 1 {
		t.Errorf("%d recovered lines inside the interval, want 1", n)
	}
	clock.advance(sendLogEvery)
	s.addIn(1, 0, 70*time.Millisecond)
	waitFor(t, "the second recovered line", func() bool { return len(lines(recoveredMsg, slog.LevelInfo)) == 2 })
	if l := lines(recoveredMsg, slog.LevelInfo)[1]; l.attrs["recovered"] != "3" {
		t.Errorf("second line %+v, want the 3 since the first", l)
	}
	if st, _ := h.status("Pi"); !st.ResendInOn || st.Resend.Recovered != 10 || st.Resend.GaveUp != 3 || st.Resend.WorstRecovery != 70*time.Millisecond {
		t.Errorf("Status: in %v, %+v", st.ResendInOn, st.Resend)
	}
}

// The default Dial with resend, to an endpoint that does not have it (an
// unchanged rtpmidi.Server): the session works as without, through the relay,
// and says resend is off; its BY reaches the endpoint.
func TestDefaultDialThroughTheRelayToAnEndpointWithoutResend(t *testing.T) {
	r := startRemote(t, "Real", 0)
	e := New(Config{Log: quiet()}, newFakeDisc(), newFakeBackend())
	got := make(chan []byte, 8)
	sess, err := e.cfg.Dial(context.Background(), "127.0.0.1", r.ctrl, DialOpts{Resend: true},
		rtpmidi.Handler{OnMIDI: func(_ rtpmidi.PeerInfo, d []byte) { got <- append([]byte(nil), d...) }})
	if err != nil {
		t.Fatal(err)
	}
	rs, ok := sess.(resender)
	if !ok {
		t.Fatal("the session is not the relay's")
	}
	if rs.ResendOn() || rs.ResendInOn() {
		t.Error("resend on with an endpoint that does not have it")
	}
	if _, ok := sess.(sendFailureCounter); !ok {
		t.Error("the session cannot report failed sends")
	}
	sess.Send([]byte{0x90, 60, 100})
	waitFor(t, "the note at the endpoint", func() bool { return len(r.received()) >= 3 })
	r.srv.Send([]byte{0xB0, 7, 1})
	select {
	case d := <-got:
		if len(d) != 3 || d[0] != 0xB0 {
			t.Errorf("got % X", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing from the endpoint")
	}
	sess.Close()
	waitFor(t, "the endpoint to see the BY", func() bool { return len(r.srv.Peers()) == 0 })
	if st := rs.ResendStats(); st != (rtx.Stats{}) {
		t.Errorf("a pass-through counted %+v", st)
	}
}
