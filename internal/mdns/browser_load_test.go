package mdns

import (
	"context"
	"net/netip"
	"testing"
	"time"
)

// Every datagram used to cost the run loop two full passes over the whole cache
// (advance, twice) and a third to find its next wake-up, so a stream of
// announcements at a few thousand a second kept a core busy once the cache was
// full (512 instances: 440 microseconds a datagram). The loop now takes what is
// already queued in one go and does the passes once for the batch.
func TestRunLoopTakesQueuedDatagramsInBatches(t *testing.T) {
	e := newEnv(t, []Iface{ethA})
	if _, err := e.b.Browse(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "interface", func() bool { return e.net.querierOpen(2) && e.net.joinedOn(2) })
	e.quiesce()

	// Hold the run loop inside a send while a burst arrives.
	gate, ready := make(chan struct{}), make(chan struct{}, 1)
	e.net.mu.Lock()
	e.net.gateA, e.net.gateReady = gate, ready
	e.net.mu.Unlock()
	e.clock.set(e.b.eng.ifs[2].aNext)
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("the run loop never reached the gated send")
	}
	const burst = 200 // fewer than the channel holds: none is dropped
	junk := mustEncode(t, message{response: true, answers: []record{{name: svcLabels, typ: typePTR, ttl: 1, ptr: instanceName("x")}}})
	for i := 0; i < burst; i++ {
		e.net.deliverB("192.168.1.50:5353", junk)
	}
	waitFor(t, "the reader to queue the burst", func() bool {
		e.net.mu.Lock()
		l := e.net.listener
		e.net.mu.Unlock()
		return l.isIdle() && len(e.b.events) >= burst
	})
	before := e.b.eng.advances
	close(gate)
	e.net.mu.Lock()
	e.net.gateA = nil
	e.net.mu.Unlock()
	e.quiesce() // the loop is idle again after this, so its counter can be read
	passes := e.b.eng.advances - before
	if s := e.b.Stats(); s.Dropped != 0 || s.PacketsB < burst {
		t.Fatalf("setup: %+v", s)
	}
	if passes > burst/8 {
		t.Errorf("%d advance passes for %d queued datagrams, want a handful", passes, burst)
	}
}

// A datagram the reader will drop because the run loop is behind must not cost a
// copy first.
func TestReaderDoesNotCopyADatagramItDrops(t *testing.T) {
	b, err := New(Config{Network: newFakeNet(), Interfaces: func() ([]Iface, error) { return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	for len(b.events) < cap(b.events) {
		b.events <- evSync{}
	}
	data := make([]byte, 500)
	src := netip.MustParseAddrPort("192.168.1.50:5353")
	if allocs := testing.AllocsPerRun(100, func() { b.enqueue(laneB, 0, src, data) }); allocs != 0 {
		t.Errorf("%v allocations per dropped datagram, want none", allocs)
	}
	if b.dropped.Load() < 100 {
		t.Errorf("dropped %d, want them counted", b.dropped.Load())
	}
	<-b.events // room for one: it is queued, and the copy is not the caller's buffer
	b.enqueue(laneB, 0, src, data)
	data[0] = 0xFF
	var last event
	for len(b.events) > 0 {
		last = <-b.events
	}
	if p, ok := last.(evPacket); !ok || p.data[0] == 0xFF {
		t.Errorf("the queued datagram shares the reader's buffer: %+v", last)
	}
}
