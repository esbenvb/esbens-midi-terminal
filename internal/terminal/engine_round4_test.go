package terminal

import (
	"testing"
	"time"

	"emmterm/internal/discover"
)

// Tests of the fourth fix round (findings engine-0, stability-*).

// endpointAt is an endpoint announced at the given addresses.
func endpointAt(name string, port int, hosts ...string) discover.Endpoint {
	return discover.Endpoint{Name: name, Host: "h.local.", Addrs: addrs(hosts...), Port: port}
}

// droppedFor reports the name the engine has asked name's bridge to give up its
// session for ("" if it never did). The bridge records it under e.mu in the very
// event that decides it, so once drained has returned the answer is final, however
// the bridge's own goroutine is scheduled: the test does not have to wait for a
// reconnect that may not come to know that none was asked for.
func (h *harness) droppedFor(name string) string {
	h.t.Helper()
	h.eng.mu.Lock()
	en := h.eng.entries[name]
	var br *bridge
	if en != nil {
		br = en.br
	}
	h.eng.mu.Unlock()
	if br == nil {
		h.t.Fatalf("%s has no bridge", name)
	}
	br.mu.Lock()
	defer br.mu.Unlock()
	return br.movedTo
}

// Two names that are announced at the same host and port are one endpoint under
// two names (an alias, or a rename in progress). When the address list of one of
// them changes so that the address its session dialled is gone from its own
// record, the other name still announces that address, but it announces the
// record's other address too: it is the same endpoint, not another device, and
// the session works. Treating it as a swap sent the port a BY and a redial per
// flap.
func TestTwoNamesForOneEndpointKeepTheirSessionsWhenOneAddressListFlaps(t *testing.T) {
	const h1, h2 = "10.0.0.1", "10.0.0.2"
	for _, flapper := range []string{"A", "B"} {
		t.Run(flapper+" flaps", func(t *testing.T) {
			dd := &fakeDialer{}
			h := start(t, Config{Dial: dd.dial, Grace: time.Second})
			h.fd.events <- added(endpointAt("A", 5004, h1, h2))
			h.fd.events <- added(endpointAt("B", 5004, h1, h2))
			h.waitState("A", Connected)
			h.waitState("B", Connected)
			for _, list := range [][]string{{h2}, {h1, h2}, {h2}, {h1}} {
				h.fd.events <- added(endpointAt(flapper, 5004, list...))
				h.drained()
				for _, n := range []string{"A", "B"} {
					if now := h.droppedFor(n); now != "" {
						t.Fatalf("after %s's list became %v: %s's session was ended because %q announces what it dialled; "+
							"that name announces the record's other address as well, so it is the same endpoint", flapper, list, n, now)
					}
				}
			}
			settle()
			if n := dd.dialCount(); n != 2 {
				t.Errorf("%d dials, want the 2 of the first connects: a working session was redialled", n)
			}
			for _, n := range []string{"A", "B"} {
				if s, _ := h.status(n); s.State != Connected || s.Connects != 1 {
					t.Errorf("%s: %+v, want its one session, still up", n, s)
				}
			}
		})
	}
}

// The other side of the same rule: when the name's record moves to an address
// that the other name does not announce, what the session dialled is another
// device's as far as this name goes (a takeover), and the session ends, as
// before.
func TestNameThatLeavesAnAliasForAnotherHostStillEndsItsSession(t *testing.T) {
	const h1, h2, h3 = "10.0.0.1", "10.0.0.2", "10.0.0.3"
	dd := &fakeDialer{}
	h := start(t, Config{Dial: dd.dial, Grace: time.Second})
	h.fd.events <- added(endpointAt("A", 5004, h1, h2))
	h.fd.events <- added(endpointAt("B", 5004, h1, h2))
	h.waitState("A", Connected)
	h.waitState("B", Connected)
	h.fd.events <- added(endpointAt("A", 5004, h3))
	h.drained()
	if now := h.droppedFor("A"); now != "B" {
		t.Fatalf("A moved to %s and B still announces the address A's session went to: dropped for %q, want \"B\"", h3, now)
	}
	waitFor(t, "A to be connected to its new address", func() bool {
		s, _ := h.status("A")
		return s.State == Connected && s.Host == h3 && s.Connects == 2
	})
	if s, _ := h.status("B"); s.State != Connected || s.Connects != 1 {
		t.Errorf("B: %+v, want its session untouched", s)
	}
}
