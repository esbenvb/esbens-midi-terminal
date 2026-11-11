package mdns

import (
	"bytes"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// epoch is the fake clock's starting point.
var epoch = time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)

// mkIface builds an interface description: up, multicast, with the given
// addresses ("192.168.1.5/24").
func mkIface(idx int, name string, addrs ...string) Iface {
	ifc := Iface{Index: idx, Name: name, Flags: net.FlagUp | net.FlagMulticast | net.FlagBroadcast}
	for _, a := range addrs {
		ifc.Addrs = append(ifc.Addrs, netip.MustParsePrefix(a))
	}
	return ifc
}

// delivery is a datagram waiting to be handed to the engine.
type delivery struct {
	at   time.Time
	lane laneID
	idx  int
	src  netip.AddrPort
	pkt  []byte
}

type sentPkt struct {
	lane laneID
	idx  int
	pkt  []byte
	msg  message
	at   time.Time
}

// fakeHost records everything the engine asks of its host and plays the network:
// responders attached to an interface's segment hear its queries and answer.
type fakeHost struct {
	h *harness

	listenErr  error
	querierErr map[int]error
	joinErr    map[int]error
	leaveErr   map[int]error // a leave that fails leaves the membership behind
	sendErr    error

	listenerCalls   int
	listenerCloses  int
	querierFailures int
	listener        bool
	queriers        map[int]bool
	joined          map[int]bool
	closedQ, left   []int

	sent     []sentPkt
	events   []Event
	resolves map[uint64]resolveResult
}

func (f *fakeHost) openListener() error {
	f.listenerCalls++
	if f.listenErr != nil {
		return f.listenErr
	}
	f.listener = true
	return nil
}

func (f *fakeHost) openQuerier(ifc Iface, _ netip.Addr) error {
	if err := f.querierErr[ifc.Index]; err != nil {
		f.querierFailures++
		return err
	}
	f.queriers[ifc.Index] = true
	return nil
}

func (f *fakeHost) closeQuerier(idx int) {
	delete(f.queriers, idx)
	f.closedQ = append(f.closedQ, idx)
}

func (f *fakeHost) join(ifc Iface) error {
	if err := f.joinErr[ifc.Index]; err != nil {
		return err
	}
	if f.joined[ifc.Index] {
		return errors.New("fake: a membership for the group already exists on the interface") // as on every real stack
	}
	f.joined[ifc.Index] = true
	return nil
}

func (f *fakeHost) leave(ifc Iface) error {
	f.left = append(f.left, ifc.Index)
	if err := f.leaveErr[ifc.Index]; err != nil {
		return err
	}
	delete(f.joined, ifc.Index)
	return nil
}

func (f *fakeHost) closeListener() {
	f.listenerCloses++
	f.listener = false
	clear(f.joined)
}

func (f *fakeHost) record(lane laneID, idx int, pkt []byte) message {
	m, err := decode(pkt)
	if err != nil {
		f.h.t.Fatalf("the engine sent an undecodable datagram: %v", err)
	}
	f.sent = append(f.sent, sentPkt{lane: lane, idx: idx, pkt: pkt, msg: m, at: f.h.now})
	return m
}

func (f *fakeHost) sendA(idx int, pkt []byte) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	f.record(laneA, idx, pkt)
	for _, r := range f.h.segment[idx] {
		reps := r.answer(pkt, true)
		if len(reps) == 0 {
			continue
		}
		late := r.lateness()
		for _, rep := range reps {
			if !rep.multicast {
				f.h.deliverAt(f.h.now.Add(time.Millisecond+late), laneA, idx, netip.AddrPortFrom(r.addr, 5353), rep.pkt)
			}
		}
	}
	return nil
}

func (f *fakeHost) sendB(idx int, pkt []byte) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	f.record(laneB, idx, pkt)
	if f.h.loopback {
		if ifc := f.h.e.ifs[idx]; ifc != nil {
			f.h.deliverAt(f.h.now, laneB, 0, netip.AddrPortFrom(ifc.bind, 5353), pkt)
		}
	}
	for _, r := range f.h.segment[idx] {
		reps := r.answer(pkt, false)
		if len(reps) == 0 {
			continue
		}
		late := r.lateness()
		for _, rep := range reps {
			if f.h.deafB {
				continue // the responder heard us and answered; the answer never reaches us
			}
			f.h.deliverAt(f.h.now.Add(time.Millisecond+late), laneB, 0, netip.AddrPortFrom(r.addr, 5353), rep.pkt)
		}
	}
	return nil
}

func (f *fakeHost) emit(ev Event) { f.events = append(f.events, ev) }

func (f *fakeHost) resolved(id uint64, in Instance, err error) {
	f.resolves[id] = resolveResult{in, err}
}

// harness drives an engine with a fake clock the way the real run loop does:
// it always advances to the engine's own next deadline, never past it.
type harness struct {
	t   *testing.T
	e   *engine
	h   *fakeHost
	now time.Time

	// ifaces is what the fake interface enumeration returns at the next poll.
	ifaces   []Iface
	segment  map[int][]*responder // responders on each interface's link
	loopback bool                 // multicast queries come back to the sender
	deafB    bool                 // other hosts' multicast replies never reach us (our own looped-back queries and unicast replies do)
	inbox    []delivery

	logs *syncBuffer
}

// syncBuffer is a log sink that is safe to read while tests run.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// newLogger returns a logger writing "LEVEL message key=value ..." lines to a
// buffer, at debug level.
func newTestLogger() (*slog.Logger, *syncBuffer) {
	buf := &syncBuffer{}
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{
		Level: slog.LevelDebug,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	})), buf
}

// engineOption adjusts an engine under test.
type engineOption func(*engineConfig)

func withLanes(a, b bool) engineOption {
	return func(c *engineConfig) { c.laneA, c.laneB = a, b }
}

func withSeed(seed uint64) engineOption {
	return func(c *engineConfig) { c.rnd = rand.New(rand.NewPCG(seed, seed*7919)) }
}

func withTiming(f func(*timing)) engineOption { return func(c *engineConfig) { f(&c.t) } }

func newHarness(t *testing.T, opts ...engineOption) *harness {
	t.Helper()
	log, logs := newTestLogger()
	h := &harness{t: t, now: epoch, segment: map[int][]*responder{}, loopback: true, logs: logs}
	h.h = &fakeHost{
		h: h, queriers: map[int]bool{}, joined: map[int]bool{}, resolves: map[uint64]resolveResult{},
		querierErr: map[int]error{}, joinErr: map[int]error{}, leaveErr: map[int]error{},
	}
	cfg := engineConfig{
		group: netip.MustParseAddrPort("224.0.0.251:5353"), laneA: true, laneB: true,
		log: log, rnd: rand.New(rand.NewPCG(1, 2)), h: h.h, t: defaultTiming(),
	}
	for _, o := range opts {
		o(&cfg)
	}
	h.e = newEngine(cfg)
	h.e.start(h.now)
	h.adv()
	return h
}

// adv lets the engine do what is due at the current time, including the
// interface poll the real run loop would start, which here is answered at once
// from h.ifaces.
func (h *harness) adv() {
	h.e.advance(h.now)
	if h.e.pollDue(h.now) {
		h.e.setInterfaces(h.now, h.ifaces, nil)
		h.e.advance(h.now)
	}
}

func (h *harness) deliverAt(at time.Time, lane laneID, idx int, src netip.AddrPort, pkt []byte) {
	h.inbox = append(h.inbox, delivery{at: at, lane: lane, idx: idx, src: src, pkt: pkt})
}

// setIfaces applies an interface enumeration and lets the engine react.
func (h *harness) setIfaces(list ...Iface) {
	h.t.Helper()
	h.ifaces = list
	h.e.setInterfaces(h.now, list, nil)
	h.adv()
}

// inject hands a datagram to the engine at the current time, as lane B or as
// lane A on interface idx, and lets the engine react.
func (h *harness) injectB(src string, pkt []byte) {
	h.t.Helper()
	h.e.packet(h.now, laneB, 0, netip.MustParseAddrPort(src), pkt)
	h.adv()
}

func (h *harness) injectA(idx int, src string, pkt []byte) {
	h.t.Helper()
	h.e.packet(h.now, laneA, idx, netip.MustParseAddrPort(src), pkt)
	h.adv()
}

// run advances the fake clock by d, stepping through every deadline and every
// scheduled delivery in order.
func (h *harness) run(d time.Duration) {
	h.t.Helper()
	target := h.now.Add(d)
	for steps := 0; ; steps++ {
		if steps > 200000 {
			h.t.Fatalf("run made no progress at %v", h.now.Sub(epoch))
		}
		next := h.e.nextWake()
		for _, dl := range h.inbox {
			if dl.at.Before(next) {
				next = dl.at
			}
		}
		if next.After(target) {
			next = target
		}
		if next.Before(h.now) {
			next = h.now
		}
		h.now = next
		h.adv()
		// Deliver what is due, in order, then let the engine react to each.
		for {
			i := slices.IndexFunc(h.inbox, func(dl delivery) bool { return !dl.at.After(h.now) })
			if i < 0 {
				break
			}
			dl := h.inbox[i]
			h.inbox = slices.Delete(h.inbox, i, i+1)
			h.e.packet(h.now, dl.lane, dl.idx, dl.src, dl.pkt)
			h.adv()
		}
		// The property the real run loop's timer relies on: once the engine has
		// done what is due, nothing is due. (If it were, the timer would be set
		// to zero and the loop would spin.)
		if nw := h.e.nextWake(); !nw.After(h.now) {
			h.t.Fatalf("after advance(%v) the engine still has work due at %v", h.now.Sub(epoch), nw.Sub(epoch))
		}
		if h.now.Equal(target) {
			return
		}
	}
}

// at reports the fake time since the epoch.
func (h *harness) at() time.Duration { return h.now.Sub(epoch) }

// drain returns the events emitted since the last call.
func (h *harness) drain() []Event {
	ev := h.h.events
	h.h.events = nil
	return ev
}

// added returns the names of Added events, removed those of Removed events.
func names(evs []Event, kind EventKind) []string {
	var out []string
	for _, e := range evs {
		if e.Kind == kind {
			out = append(out, e.Instance.Name)
		}
	}
	return out
}

// sentOn returns the datagrams sent on a lane, optionally restricted to one
// interface (idx 0 means all).
func (h *harness) sentOn(lane laneID, idx int) []sentPkt {
	var out []sentPkt
	for _, s := range h.h.sent {
		if s.lane == lane && (idx == 0 || s.idx == idx) {
			out = append(out, s)
		}
	}
	return out
}

// hasQuestion reports whether any datagram in the list asks for typ of name.
func hasQuestion(pkts []sentPkt, n name, typ rrType) bool {
	for _, p := range pkts {
		for _, q := range p.msg.questions {
			if q.typ == typ && q.name.equal(n) {
				return true
			}
		}
	}
	return false
}

// logHas reports whether the captured log contains s.
func (h *harness) logHas(s string) bool { return strings.Contains(h.logs.String(), s) }

// logCount counts occurrences of s in the captured log.
func (h *harness) logCount(s string) int { return strings.Count(h.logs.String(), s) }

// injectMsgB encodes m and delivers it as a lane-B datagram from src.
func (h *harness) injectMsgB(src string, m message) {
	h.t.Helper()
	b, err := m.encode()
	if err != nil {
		h.t.Fatal(err)
	}
	h.injectB(src, b)
}

// announce delivers a responder's unsolicited announcements on lane B.
func (h *harness) announce(r *responder) {
	h.t.Helper()
	for _, p := range r.announce() {
		h.injectB(netip.AddrPortFrom(r.addr, 5353).String(), p)
	}
}

// goodbye delivers a responder's goodbye packets on lane B.
func (h *harness) goodbye(r *responder) {
	h.t.Helper()
	for _, p := range r.goodbye() {
		h.injectB(netip.AddrPortFrom(r.addr, 5353).String(), p)
	}
}

// onlyEvent fails unless exactly one event of the given kind was emitted since
// the last drain, and returns it.
func (h *harness) onlyEvent(kind EventKind) Instance {
	h.t.Helper()
	evs := h.drain()
	if len(evs) != 1 || evs[0].Kind != kind {
		h.t.Fatalf("at %v: events = %+v, want exactly one %v", h.at(), evs, kind)
	}
	return evs[0].Instance
}

// noEvents fails if anything was emitted since the last drain.
func (h *harness) noEvents() {
	h.t.Helper()
	if evs := h.drain(); len(evs) != 0 {
		h.t.Fatalf("at %v: unexpected events %+v", h.at(), evs)
	}
}

// newSeededRand is a deterministic random source.
func newSeededRand(seed uint64) *rand.Rand { return rand.New(rand.NewPCG(seed, seed*7919)) }
