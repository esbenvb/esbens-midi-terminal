package mdns

import (
	"net"
	"net/netip"
	"runtime"
	"sync"
	"testing"
	"time"
)

// fakeClock is a clock that moves only when a test says so. Its timers fire when
// the clock reaches their deadline.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers map[*fakeTimer]struct{}
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: epoch, timers: map[*fakeTimer]struct{}{}}
}

type fakeTimer struct {
	c      *fakeClock
	ch     chan time.Time
	at     time.Time
	active bool
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) NewTimer(d time.Duration) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{c: c, ch: make(chan time.Time, 1), at: c.now.Add(d), active: true}
	c.timers[t] = struct{}{}
	return t
}

func (t *fakeTimer) C() <-chan time.Time { return t.ch }

func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.active
	t.active = false
	return was
}

func (t *fakeTimer) Reset(d time.Duration) bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.active
	t.at, t.active = t.c.now.Add(d), true
	return was
}

// set moves the clock to to and fires the timers that are due.
func (c *fakeClock) set(to time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = to
	for t := range c.timers {
		if t.active && !t.at.After(to) {
			t.active = false
			select {
			case t.ch <- to:
			default:
			}
		}
	}
}

// nextDeadline is the earliest armed timer.
func (c *fakeClock) nextDeadline() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var next time.Time
	found := false
	for t := range c.timers {
		if t.active && (!found || t.at.Before(next)) {
			next, found = t.at, true
		}
	}
	return next, found
}

// fakePkt is a datagram queued for a socket's reader.
type fakePkt struct {
	data []byte
	src  netip.AddrPort
}

// fakeSock is an in-memory socket whose reader blocks until a packet is pushed
// or the socket is closed.
type fakeSock struct {
	n   *fakeNet
	idx int // the interface for a lane-A socket, 0 for the listener

	mu      sync.Mutex
	cond    *sync.Cond
	q       []fakePkt
	closed  bool
	waiting bool // the reader is blocked in ReadFrom with nothing queued
}

func newFakeSock(n *fakeNet, idx int) *fakeSock {
	s := &fakeSock{n: n, idx: idx}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *fakeSock) push(p fakePkt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.q = append(s.q, p)
	s.n.activity.Add(1)
	s.cond.Broadcast()
}

func (s *fakeSock) ReadFrom(buf []byte) (int, netip.AddrPort, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		if s.closed {
			return 0, netip.AddrPort{}, net.ErrClosed
		}
		if len(s.q) > 0 {
			p := s.q[0]
			s.q = s.q[1:]
			s.waiting = false
			return copy(buf, p.data), p.src, nil
		}
		s.waiting = true
		s.cond.Wait()
	}
}

func (s *fakeSock) isIdle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed || (len(s.q) == 0 && s.waiting)
}

func (s *fakeSock) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *fakeSock) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.cond.Broadcast()
	return nil
}

// WriteTo is a lane-A send: the datagram goes to the responders on the
// interface's link, and their unicast replies come back to this socket.
func (s *fakeSock) WriteTo(b []byte, dst netip.AddrPort) error {
	return s.n.sendA(s, b)
}

// fakeGroup is the shared lane-B socket.
type fakeGroup struct {
	*fakeSock
	mu     sync.Mutex
	joined map[int]bool
}

func (g *fakeGroup) Join(ifc Iface) error {
	if err := g.n.joinErr[ifc.Index]; err != nil {
		return err
	}
	g.mu.Lock()
	g.joined[ifc.Index] = true
	g.mu.Unlock()
	return nil
}

func (g *fakeGroup) Leave(ifc Iface) error {
	g.mu.Lock()
	delete(g.joined, ifc.Index)
	g.mu.Unlock()
	return nil
}

func (g *fakeGroup) isJoined(idx int) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.joined[idx]
}

func (g *fakeGroup) SendVia(ifc Iface, b []byte, dst netip.AddrPort) error {
	return g.n.sendB(ifc, b)
}

func (g *fakeGroup) WriteTo(b []byte, dst netip.AddrPort) error {
	panic("lane B sends through SendVia")
}

// fakeNet is an in-memory Network. Responders attached to an interface's link
// answer the queries sent on it.
type fakeNet struct {
	mu        sync.Mutex
	group     netip.AddrPort
	segment   map[int][]*responder
	loopback  bool
	listenErr error
	joinErr   map[int]error

	queriers map[int]*fakeSock
	listener *fakeGroup
	all      []*fakeSock
	binds    map[int]netip.Addr

	sent      []sentPkt
	activity  counter
	gateA     chan struct{} // when set, lane-A sends block until it is closed
	gateReady chan struct{}
}

type counter struct {
	mu sync.Mutex
	n  int
}

func (c *counter) Add(d int) { c.mu.Lock(); c.n += d; c.mu.Unlock() }
func (c *counter) Get() int  { c.mu.Lock(); defer c.mu.Unlock(); return c.n }

func newFakeNet() *fakeNet {
	return &fakeNet{
		group:    netip.MustParseAddrPort("224.0.0.251:5353"),
		segment:  map[int][]*responder{},
		loopback: true,
		joinErr:  map[int]error{},
		queriers: map[int]*fakeSock{},
		binds:    map[int]netip.Addr{},
	}
}

func (n *fakeNet) Querier(ifc Iface, ip netip.Addr) (Sock, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	s := newFakeSock(n, ifc.Index)
	n.queriers[ifc.Index] = s
	n.binds[ifc.Index] = ip
	n.all = append(n.all, s)
	return s, nil
}

func (n *fakeNet) Listener() (GroupSock, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.listenErr != nil {
		return nil, n.listenErr
	}
	g := &fakeGroup{fakeSock: newFakeSock(n, 0), joined: map[int]bool{}}
	n.listener = g
	n.all = append(n.all, g.fakeSock)
	return g, nil
}

func (n *fakeNet) record(lane laneID, idx int, b []byte) {
	m, err := decode(b)
	if err != nil {
		panic("the Browser sent an undecodable datagram: " + err.Error())
	}
	n.mu.Lock()
	n.sent = append(n.sent, sentPkt{lane: lane, idx: idx, pkt: b, msg: m})
	n.mu.Unlock()
	n.activity.Add(1)
}

func (n *fakeNet) responders(idx int) []*responder {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]*responder(nil), n.segment[idx]...)
}

func (n *fakeNet) sendA(s *fakeSock, b []byte) error {
	n.mu.Lock()
	gate, ready := n.gateA, n.gateReady
	n.mu.Unlock()
	if gate != nil {
		select {
		case ready <- struct{}{}:
		default:
		}
		<-gate
	}
	n.record(laneA, s.idx, b)
	for _, r := range n.responders(s.idx) {
		for _, rep := range r.answer(b, true) {
			if !rep.multicast {
				s.push(fakePkt{rep.pkt, netip.AddrPortFrom(r.addr, 5353)})
			}
		}
	}
	return nil
}

func (n *fakeNet) sendB(ifc Iface, b []byte) error {
	n.record(laneB, ifc.Index, b)
	n.mu.Lock()
	l, loop := n.listener, n.loopback
	n.mu.Unlock()
	if l == nil || !l.isJoined(ifc.Index) {
		return nil
	}
	if loop {
		bind, _ := ifc.bindAddr()
		l.push(fakePkt{append([]byte(nil), b...), netip.AddrPortFrom(bind, 5353)})
	}
	for _, r := range n.responders(ifc.Index) {
		for _, rep := range r.answer(b, false) {
			l.push(fakePkt{rep.pkt, netip.AddrPortFrom(r.addr, 5353)})
		}
	}
	return nil
}

// deliverB hands the listener a multicast datagram as if some host had sent it.
func (n *fakeNet) deliverB(src string, pkt []byte) {
	n.mu.Lock()
	l := n.listener
	n.mu.Unlock()
	l.push(fakePkt{pkt, netip.MustParseAddrPort(src)})
}

func (n *fakeNet) idle() bool {
	n.mu.Lock()
	socks := append([]*fakeSock(nil), n.all...)
	n.mu.Unlock()
	for _, s := range socks {
		if !s.isIdle() {
			return false
		}
	}
	return true
}

func (n *fakeNet) openSockets() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	open := 0
	for _, s := range n.all {
		if !s.isClosed() {
			open++
		}
	}
	return open
}

func (n *fakeNet) hasListener() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.listener != nil
}

func (n *fakeNet) querierOpen(idx int) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	s := n.queriers[idx]
	return s != nil && !s.isClosed()
}

func (n *fakeNet) joinedOn(idx int) bool {
	n.mu.Lock()
	l := n.listener
	n.mu.Unlock()
	return l != nil && l.isJoined(idx)
}

// waitFor polls until cond holds, failing the test after five real seconds.
func waitFor(t testing.TB, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		runtime.Gosched()
		time.Sleep(100 * time.Microsecond)
	}
}

// env is a Browser wired to a fake clock and a fake network.
type env struct {
	t     *testing.T
	b     *Browser
	clock *fakeClock
	net   *fakeNet
	logs  *syncBuffer

	pollMu sync.Mutex
	ifaces []Iface
}

type envOption func(*Config)

func newEnv(t *testing.T, ifaces []Iface, opts ...envOption) *env {
	t.Helper()
	log, logs := newTestLogger()
	e := &env{t: t, clock: newFakeClock(), net: newFakeNet(), logs: logs, ifaces: ifaces}
	cfg := Config{
		Log: log, Network: e.net, Clock: e.clock, Group: e.net.group,
		Interfaces: func() ([]Iface, error) {
			e.pollMu.Lock()
			defer e.pollMu.Unlock()
			return append([]Iface(nil), e.ifaces...), nil
		},
	}
	cfg.Rand = newSeededRand(1)
	for _, o := range opts {
		o(&cfg)
	}
	b, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.b = b
	t.Cleanup(func() { closeWithin(t, b, 5*time.Second) })
	return e
}

func (e *env) setIfaces(list ...Iface) {
	e.pollMu.Lock()
	e.ifaces = list
	e.pollMu.Unlock()
}

// quiesce returns when nothing is in flight: every reader is waiting for the
// next datagram, the run loop has caught up, and nothing new was sent or
// received while checking.
func (e *env) quiesce() {
	e.t.Helper()
	for {
		before := e.net.activity.Get()
		waitFor(e.t, "readers to go idle", e.net.idle)
		e.b.sync()
		if e.net.idle() && e.net.activity.Get() == before {
			return
		}
	}
}

// advance moves the fake clock forward by d, one armed timer at a time, letting
// everything settle in between.
func (e *env) advance(d time.Duration) {
	e.t.Helper()
	target := e.clock.Now().Add(d)
	for {
		e.quiesce()
		next, ok := e.clock.nextDeadline()
		if !ok || next.After(target) {
			next = target
		}
		if next.Before(e.clock.Now()) {
			next = e.clock.Now()
		}
		e.clock.set(next)
		if next.Equal(target) {
			e.quiesce()
			return
		}
	}
}
