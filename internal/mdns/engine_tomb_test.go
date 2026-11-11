package mdns

import (
	"fmt"
	"testing"
	"time"
)

// buryKey puts a tombstone for key into the table as an unresolved instance that
// is dropped at now would.
func buryKey(e *engine, key string, now time.Time) {
	e.bury(&inst{key: key, fetchOn: true, fetchN: 2, fetchAt: now.Add(time.Second)}, now)
}

// With the instance table full, every new junk name evicts an instance and buries
// it, and with 512 tombstones that used to scan all of them: a flood of 12000
// fresh names a second then made a real announcement wait behind a queue of
// datagrams that took 3 times as long as they should (round 1: 13 us a name, then
// 33 us). Making room is a constant amount of work.
func TestBuryingAtTheTombstoneCapDoesNotScanTheTable(t *testing.T) {
	h := newHarness(t, withLanes(false, true))
	h.setIfaces(ethA)
	flood := func(round, batches int) {
		for i := 0; i < batches; i++ {
			var recs []record
			for j := 0; j < 80; j++ {
				recs = append(recs, record{name: svcLabels, typ: typePTR, ttl: 7200, ptr: instanceName(fmt.Sprintf("Flood %d-%d-%d", round, i, j))})
			}
			h.injectMsgB("192.168.1.99:5353", message{response: true, answers: recs})
		}
	}
	flood(0, 14) // 1120 names: the instance table is full and 608 instances were evicted
	if n := len(h.e.insts); n != maxInstances {
		t.Fatalf("setup: %d instances", n)
	}
	if n := len(h.e.tombs); n != maxTombstones {
		t.Fatalf("setup: %d tombstones, want the table full", n)
	}
	scans := h.e.tombScans
	const names = 20 * 80
	flood(1, 20)
	if n := len(h.e.tombs); n != maxTombstones {
		t.Errorf("%d tombstones after the flood", n)
	}
	// One entry looked at per eviction, plus the occasional sweep of stale ones.
	if per := float64(h.e.tombScans-scans) / names; per > 4 {
		t.Errorf("%.1f tombstones looked at per name buried, want a constant (about 1); a table scan would be %d", per, maxTombstones)
	}
}

// The tombstone table forgets what is expired first, then what would expire
// soonest, and a name buried again counts from the new burial.
func TestTombstoneTableEvictsExpiredThenOldest(t *testing.T) {
	newEng := func() *engine { return newHarness(t, withLanes(false, true)).e }
	t0 := epoch
	t.Run("expired entries go first, all of them", func(t *testing.T) {
		e := newEng()
		life := e.t.tombLife
		for i := 0; i < maxTombstones; i++ {
			buryKey(e, fmt.Sprintf("k%03d", i), t0.Add(time.Duration(i)*time.Second))
		}
		now := t0.Add(life + 100*time.Second) // k000..k100 have expired
		buryKey(e, "new", now)
		if want := maxTombstones - 101 + 1; len(e.tombs) != want {
			t.Errorf("%d tombstones, want %d: the expired ones are not all gone", len(e.tombs), want)
		}
		if _, ok := e.tombs["k100"]; ok {
			t.Error("an expired tombstone is still held")
		}
		if _, ok := e.tombs["k101"]; !ok {
			t.Error("a live tombstone was dropped")
		}
	})
	t.Run("then the one that expires soonest", func(t *testing.T) {
		e := newEng()
		for i := 0; i < maxTombstones; i++ {
			buryKey(e, fmt.Sprintf("k%03d", i), t0.Add(time.Duration(i)*time.Second))
		}
		buryKey(e, "new", t0.Add(maxTombstones*time.Second))
		if _, ok := e.tombs["k000"]; ok {
			t.Error("the oldest tombstone was kept")
		}
		if len(e.tombs) != maxTombstones {
			t.Errorf("%d tombstones", len(e.tombs))
		}
	})
	t.Run("a name buried again counts from the new burial", func(t *testing.T) {
		e := newEng()
		for i := 0; i < maxTombstones; i++ {
			buryKey(e, fmt.Sprintf("k%03d", i), t0.Add(time.Duration(i)*time.Second))
		}
		buryKey(e, "k000", t0.Add(600*time.Second)) // in place: no room needed
		buryKey(e, "new", t0.Add(601*time.Second))
		if _, ok := e.tombs["k000"]; !ok {
			t.Error("the name that was buried again was evicted as the oldest")
		}
		if _, ok := e.tombs["k001"]; ok {
			t.Error("the oldest tombstone was kept")
		}
	})
	t.Run("an exhumed name leaves no trace that evicts another", func(t *testing.T) {
		e := newEng()
		for i := 0; i < maxTombstones; i++ {
			buryKey(e, fmt.Sprintf("k%03d", i), t0.Add(time.Duration(i)*time.Second))
		}
		now := t0.Add(600 * time.Second)
		for i := 0; i < 10; i++ {
			e.exhume(&inst{key: fmt.Sprintf("k%03d", i), fetchAt: now}, now)
		}
		for i := 0; i < 9; i++ { // room for nine more without evicting a live one
			buryKey(e, fmt.Sprintf("n%03d", i), now.Add(time.Duration(i)*time.Second))
		}
		for i := 10; i < maxTombstones; i++ {
			if _, ok := e.tombs[fmt.Sprintf("k%03d", i)]; !ok {
				t.Fatalf("k%03d was evicted although there was room", i)
			}
		}
	})
	t.Run("the queue stays bounded when names are exhumed and buried again", func(t *testing.T) {
		e := newEng()
		now := t0
		for i := 0; i < 20000; i++ {
			now = now.Add(time.Millisecond)
			key := fmt.Sprintf("k%d", i%100)
			buryKey(e, key, now)
			if i%3 == 0 {
				e.exhume(&inst{key: key, fetchAt: now}, now)
			}
		}
		if len(e.tombQ) > 2*maxTombstones+1 {
			t.Errorf("the queue holds %d entries for %d tombstones", len(e.tombQ), len(e.tombs))
		}
	})
}
