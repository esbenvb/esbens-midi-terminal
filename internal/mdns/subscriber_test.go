package mdns

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func ev(kind EventKind, name string, port int) Event {
	return Event{Kind: kind, Instance: Instance{Name: name, Port: port}}
}

func drainQueue(s *subscriber) []Event {
	var out []Event
	for {
		e, ok := s.pop()
		if !ok {
			return out
		}
		out = append(out, e)
	}
}

// While events wait for a slow consumer, those about one instance are merged, so
// a stalled consumer holds at most one event per instance.
func TestSubscriberCoalescesWhatTheConsumerHasNotSeen(t *testing.T) {
	type step struct {
		push []Event
		pop  int // how many events the consumer reads after the pushes
		want []Event
	}
	for _, tc := range []struct {
		what  string
		steps []step
	}{
		{"a newer state replaces an unread one", []step{
			{push: []Event{ev(Added, "A", 1), ev(Added, "A", 2)}, pop: 9, want: []Event{ev(Added, "A", 2)}},
		}},
		{"appeared and vanished unread: never mentioned", []step{
			{push: []Event{ev(Added, "B", 1), ev(Removed, "B", 1)}, pop: 9, want: nil},
		}},
		{"vanished after being seen: Removed is delivered", []step{
			{push: []Event{ev(Added, "C", 1)}, pop: 9, want: []Event{ev(Added, "C", 1)}},
			{push: []Event{ev(Removed, "C", 1)}, pop: 9, want: []Event{ev(Removed, "C", 1)}},
		}},
		{"seen, vanished and back, all unread: one update", []step{
			{push: []Event{ev(Added, "D", 1)}, pop: 9, want: []Event{ev(Added, "D", 1)}},
			{push: []Event{ev(Removed, "D", 1), ev(Added, "D", 2)}, pop: 9, want: []Event{ev(Added, "D", 2)}},
		}},
		{"spellings are different names (a case-only rename must not merge Removed away)", []step{
			{push: []Event{ev(Added, "Digitakt", 1)}, pop: 9, want: []Event{ev(Added, "Digitakt", 1)}},
			{push: []Event{ev(Removed, "Digitakt", 1), ev(Added, "DIGITAKT", 1)}, pop: 9, want: []Event{ev(Removed, "Digitakt", 1), ev(Added, "DIGITAKT", 1)}},
		}},
		{"a rename nobody has heard of yet is just the new name", []step{
			{push: []Event{ev(Added, "Digitakt", 1), ev(Removed, "Digitakt", 1), ev(Added, "DIGITAKT", 1)}, pop: 9, want: []Event{ev(Added, "DIGITAKT", 1)}},
		}},
		{"names that merely look alike stay apart", []step{
			{push: []Event{ev(Added, "M\xc3\xbcller", 1), ev(Added, "Mu\xcc\x88ller", 2)}, pop: 9, want: []Event{ev(Added, "M\xc3\xbcller", 1), ev(Added, "Mu\xcc\x88ller", 2)}},
		}},
		{"order of first appearance is kept", []step{
			{push: []Event{ev(Added, "X", 1), ev(Added, "Y", 1), ev(Added, "X", 2)}, pop: 9, want: []Event{ev(Added, "X", 2), ev(Added, "Y", 1)}},
		}},
	} {
		t.Run(tc.what, func(t *testing.T) {
			s := newSubscriber(context.Background())
			for i, st := range tc.steps {
				for _, e := range st.push {
					s.push(e)
				}
				got := drainQueue(s)
				if fmt.Sprint(got) != fmt.Sprint(st.want) {
					t.Errorf("step %d: delivered %v, want %v", i, got, st.want)
				}
			}
		})
	}
}

// A consumer that never reads cannot make the Browser block or grow: the run
// loop stays responsive and the queue holds one event per instance.
func TestSlowConsumerDoesNotBlockTheBrowser(t *testing.T) {
	e := newEnv(t, []Iface{ethA})
	r := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Flapper")}}
	e.net.segment[2] = []*responder{r}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := e.b.Browse(ctx) // never read until the end
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "interface", func() bool { return e.net.querierOpen(2) })

	for i := 0; i < 200; i++ {
		s := r.svcs[0]
		s.port = uint16(6000 + i)
		r.svcs[0] = s
		for _, p := range r.announce() {
			e.net.deliverB(devSrc, p)
		}
		e.advance(300 * time.Millisecond)
		if i%3 == 2 {
			e.net.segment[2] = nil
			for _, p := range r.goodbye() {
				e.net.deliverB(devSrc, p)
			}
			e.advance(1100 * time.Millisecond)
			e.net.segment[2] = []*responder{r}
		}
	}
	e.b.sync() // would hang if the run loop were stuck behind the consumer

	var sub *subscriber
	for s := range e.b.subs {
		sub = s
	}
	sub.mu.Lock()
	queued := len(sub.order)
	sub.mu.Unlock()
	if queued > 1 {
		t.Errorf("%d events queued for one instance", queued)
	}
	// The consumer finally reads. One event may already have been in flight
	// (taken from the queue, waiting for a reader), so it sees at most two, and the
	// last is the latest state.
	var got []Event
	for len(got) == 0 || len(got) < 3 {
		select {
		case e := <-ch:
			got = append(got, e)
			continue
		case <-time.After(100 * time.Millisecond):
		}
		break
	}
	if len(got) == 0 || len(got) > 2 {
		t.Fatalf("the consumer received %d events (%v), want 1 or 2", len(got), got)
	}
	if last := got[len(got)-1]; last.Kind != Added || last.Instance.Name != "Flapper" || last.Instance.Port != 6199 {
		t.Errorf("the last event is %+v, want Added with the final port 6199", last)
	}
}

// When datagrams arrive faster than the run loop takes them they are dropped and
// counted, never queued without bound.
func TestReaderDropsWhenTheRunLoopIsBehind(t *testing.T) {
	e := newEnv(t, []Iface{ethA})
	if _, err := e.b.Browse(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "interface", func() bool { return e.net.querierOpen(2) && e.net.joinedOn(2) })
	e.quiesce()

	// Hold the run loop inside a send while a flood arrives.
	gate, ready := make(chan struct{}), make(chan struct{}, 1)
	e.net.mu.Lock()
	e.net.gateA, e.net.gateReady = gate, ready
	e.net.mu.Unlock()
	// The run loop is idle, so its schedule can be read: move the clock to the
	// moment the first lane-A query is due.
	e.clock.set(e.b.eng.ifs[2].aNext)
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("the run loop never reached the gated send")
	}
	junk := mustEncode(t, message{response: true, answers: []record{{name: svcLabels, typ: typePTR, ttl: 1, ptr: instanceName("x")}}})
	const flood = 2000
	for i := 0; i < flood; i++ {
		e.net.deliverB("192.168.1.50:5353", junk)
	}
	// The reader hands packets to a channel of 256; wait for it to chew through the queue.
	waitFor(t, "the reader to finish the flood", func() bool {
		e.net.mu.Lock()
		l := e.net.listener
		e.net.mu.Unlock()
		return l.isIdle()
	})
	close(gate)
	e.net.mu.Lock()
	e.net.gateA = nil
	e.net.mu.Unlock()
	e.quiesce()
	s := e.b.Stats()
	if s.Dropped < flood-300 || s.Dropped >= flood {
		t.Errorf("dropped %d of %d, want most of them (the channel holds 256)", s.Dropped, flood)
	}
	if s.PacketsB+s.Dropped < flood {
		t.Errorf("received %d plus dropped %d, fewer than the %d sent", s.PacketsB, s.Dropped, flood)
	}
}
