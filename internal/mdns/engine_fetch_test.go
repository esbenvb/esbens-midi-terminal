package mdns

import (
	"fmt"
	"net/netip"
	"testing"
	"time"
)

// fetchEngine returns an engine with one interface and a way to make instances
// that are waiting to be asked about, each heard on it from the given source.
func fetchEngine(t *testing.T) (*harness, func(key string, src string) *inst) {
	t.Helper()
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	h.run(time.Second)
	return h, func(key, src string) *inst {
		in := h.e.newInst(key, key, h.now)
		in.seen[2] = &recMeta{expires: h.now.Add(time.Hour)}
		if src != "" {
			in.announcers = []announcer{{netip.MustParseAddr(src), h.now.Add(time.Hour)}}
		}
		return in
	}
}

// A bucket that was never used has room (its time of emptiness is the zero time,
// which must not be taken for "a very long time ago" in a Duration), and when it
// has none, the answer is the moment it has: one gap later, not a guess.
func TestFetchRoomSaysExactlyWhenTheBucketHasRoom(t *testing.T) {
	h, mk := fetchEngine(t)
	in := mk("x", "")
	now := h.now
	for i := 0; i < h.e.t.fetchBurst; i++ {
		if at := h.e.fetchRoom(now, in); !at.IsZero() {
			t.Fatalf("round %d of %d was refused until %v", i+1, h.e.t.fetchBurst, at.Sub(now))
		}
	}
	at := h.e.fetchRoom(now, in)
	if want := now.Add(h.e.t.fetchGap); !at.Equal(want) {
		t.Fatalf("the bucket is empty: asked to wait until %v, want exactly one gap (%v)", at.Sub(now), h.e.t.fetchGap)
	}
	if at2 := h.e.fetchRoom(now, in); !at2.Equal(at) {
		t.Errorf("a second instance that has to wait is told %v, the first %v: they would wake at different times", at2.Sub(now), at.Sub(now))
	}
	now = at
	if got := h.e.fetchRoom(now, in); !got.IsZero() {
		t.Errorf("no room at the time the bucket said it would have some (%v later)", got.Sub(now))
	}
	if got := h.e.fetchRoom(now, in); !got.Equal(now.Add(h.e.t.fetchGap)) {
		t.Errorf("the token was not charged: asked to wait until %v", got.Sub(now))
	}
	// A bucket idle for an hour is full, not overflowed.
	later := now.Add(time.Hour)
	for i := 0; i < h.e.t.fetchBurst; i++ {
		if at := h.e.fetchRoom(later, in); !at.IsZero() {
			t.Fatalf("round %d after an hour was refused", i+1)
		}
	}
	if at := h.e.fetchRoom(later, in); !at.Equal(later.Add(h.e.t.fetchGap)) {
		t.Errorf("an hour later the bucket held more than its burst: %v", at.Sub(later))
	}
}

// One announcing host gets a share of the interface's bucket, and what its own
// bucket refuses costs the interface's nothing.
func TestFetchRoomIsFairBetweenAnnouncingHosts(t *testing.T) {
	h, mk := fetchEngine(t)
	flooder, real := mk("junk", "192.168.1.99"), mk("real", "192.168.1.50")
	now := h.now
	ifc := h.e.ifs[2]
	for i := 0; i < h.e.t.fetchSrcBurst; i++ {
		if at := h.e.fetchRoom(now, flooder); !at.IsZero() {
			t.Fatalf("round %d of the flooder's burst was refused", i+1)
		}
	}
	tat := ifc.fetchTAT
	at := h.e.fetchRoom(now, flooder)
	if want := now.Add(h.e.t.fetchSrcGap); !at.Equal(want) {
		t.Fatalf("the flooder is told to wait until %v, want %v (one round of its own)", at.Sub(now), h.e.t.fetchSrcGap)
	}
	if !ifc.fetchTAT.Equal(tat) {
		t.Error("a round refused for the source's sake was charged to the interface")
	}
	if got := h.e.fetchRoom(now, real); !got.IsZero() {
		t.Errorf("another host's instance has to wait %v because of the flooder", got.Sub(now))
	}
	// An instance nobody announced (a lookup made it) is only held to the interface's bucket.
	if got := h.e.fetchRoom(now, mk("looked up", "")); !got.IsZero() {
		t.Errorf("an instance with no announcer waits %v", got.Sub(now))
	}
	// At the flooder's rate it gets one round per source gap and not one per interface gap.
	rounds := 0
	for d := time.Duration(0); d < 10*time.Second; d += h.e.t.fetchGap {
		if h.e.fetchRoom(now.Add(d), flooder).IsZero() {
			rounds++
		}
	}
	if max := 10*time.Second/h.e.t.fetchSrcGap + 1; time.Duration(rounds) > max {
		t.Errorf("%d rounds in 10 s for one host, want at most %d", rounds, max)
	}
}

// The bookkeeping of sources is bounded, and starts over (not stops) when somebody
// makes up addresses to fill it.
func TestFetchSourcesAreBounded(t *testing.T) {
	h, mk := fetchEngine(t)
	now := h.now
	for i := 0; i < 3*maxFetchSources; i++ {
		src := fmt.Sprintf("10.%d.%d.%d", i>>16&255, i>>8&255, i&255)
		if at := h.e.fetchRoom(now, mk(fmt.Sprintf("k%d", i), src)); !at.IsZero() {
			t.Fatalf("round %d was refused", i)
		}
		if n := len(h.e.fetchSrc); n > maxFetchSources {
			t.Fatalf("%d sources tracked, the bound is %d", n, maxFetchSources)
		}
		now = now.Add(h.e.t.fetchGap) // (the interface's bucket never runs out)
	}
	if n := len(h.e.fetchSrc); n == 0 {
		t.Error("nothing is tracked")
	}
	// Sources whose bucket is full again are forgotten first.
	h2, mk2 := fetchEngine(t)
	at := h2.now
	for i := 0; i < maxFetchSources; i++ {
		if got := h2.e.fetchRoom(at, mk2(fmt.Sprintf("k%d", i), fmt.Sprintf("10.0.%d.%d", i>>8, i&255))); !got.IsZero() {
			t.Fatalf("round %d was refused", i)
		}
		at = at.Add(h2.e.t.fetchGap)
	}
	if n := len(h2.e.fetchSrc); n != maxFetchSources {
		t.Fatalf("setup: %d sources tracked", n)
	}
	h2.e.fetchRoom(at.Add(time.Minute), mk2("new", "10.9.9.9"))
	if n := len(h2.e.fetchSrc); n != 1 {
		t.Errorf("%d sources tracked after a minute of quiet and one new one, want only the new one", n)
	}
}

// Every instance that waits for the same bucket is due again at the same moment,
// so that the run loop wakes once for all of them.
func TestInstancesWaitingForABucketShareOneWakeTime(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	h.run(time.Second)
	// 300 junk names from one host, then several moments of more of them, each due at a phase of its own.
	for step := 0; step < 8; step++ {
		var recs []record
		for j := 0; j < 40; j++ {
			recs = append(recs, record{name: svcLabels, typ: typePTR, ttl: 7200, ptr: instanceName(fmt.Sprintf("Junk %d-%d", step, j))})
		}
		h.injectMsgB("192.168.1.99:5353", message{response: true, answers: recs})
		h.run(37 * time.Millisecond)
	}
	h.run(200 * time.Millisecond)
	wakes := map[time.Time]int{}
	for _, in := range h.e.insts {
		if in.fetchOn && in.fetchAt.After(h.now) {
			wakes[in.fetchAt]++
		}
	}
	// (Instances still on their way through their back-off have times of their own.)
	most := 0
	for _, n := range wakes {
		most = max(most, n)
	}
	if most < 100 {
		t.Errorf("at most %d instances share a wake time (%d distinct): the ones waiting for the bucket each have a phase of their own", most, len(wakes))
	}
}

// When there is not room for everybody, an instance that is known to be real
// (resolved once, lost since) is asked about before one that is only a name.
func TestFetchRoundsGoToKnownInstancesFirst(t *testing.T) {
	h, mk := fetchEngine(t)
	ifc := h.e.ifs[2]
	// A bucket with room for exactly one round.
	ifc.fetchTAT = h.now.Add(time.Duration(h.e.t.fetchBurst-1) * h.e.t.fetchGap)
	fresh, known := mk("aaa fresh", ""), mk("zzz known", "")
	known.hadSRV = true
	fresh.fetchAt, known.fetchAt = h.now, h.now
	h.e.maintain(h.now)
	if fresh.fetchN != 0 || known.fetchN != 1 {
		t.Errorf("asked: fresh %d times, known %d times; want the known one served", fresh.fetchN, known.fetchN)
	}
	if !fresh.fetchAt.Equal(h.now.Add(h.e.t.fetchGap)) {
		t.Errorf("the one that had to wait is due again %v later", fresh.fetchAt.Sub(h.now))
	}
}

// While an interface has three quarters of its query IDs outstanding nothing is
// asked about missing records; the instances that wait for that are due at the next
// whole second, all of them together.
func TestFetchWaitsForQueryIDsAtTheNextWholeSecond(t *testing.T) {
	h, mk := fetchEngine(t)
	ifc := h.e.ifs[2]
	for i := 0; i < maxOutIDs*3/4; i++ {
		ifc.ids[uint16(60000+i)] = h.now
	}
	now := h.now.Add(300 * time.Millisecond)
	a, b := h.e.fetchRoom(now, mk("a", "")), h.e.fetchRoom(now.Add(100*time.Millisecond), mk("b", "192.168.1.9"))
	for _, at := range []time.Time{a, b} {
		if at.IsZero() || !at.After(now) || at.Sub(now) > time.Second || at.Nanosecond() != 0 {
			t.Errorf("deferred to %v after %v", at.Sub(now), now)
		}
	}
	if !a.Equal(b) {
		t.Errorf("two instances are due at different times: %v and %v", a.Sub(now), b.Sub(now))
	}
}
