package mdns

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultGroup is the mDNS multicast group and port.
var DefaultGroup = netip.MustParseAddrPort("224.0.0.251:5353")

// Config configures a Browser. The zero value is a working configuration for
// the real network; every field exists to make something injectable.
type Config struct {
	// Log receives diagnostics; nil means slog.Default().
	Log *slog.Logger
	// Group is the multicast group and port, 224.0.0.251:5353 by default. Tests
	// use another port: 5353 belongs to the system's own mDNS responder.
	Group netip.AddrPort
	// DisableLaneA and DisableLaneB turn one of the two transports off, to see
	// what each finds on its own.
	DisableLaneA, DisableLaneB bool
	// Network opens the sockets; nil means the real ones for Group.
	Network Network
	// Interfaces lists the network interfaces; nil means SystemInterfaces.
	Interfaces func() ([]Iface, error)
	// Clock is the time source; nil means the system clock.
	Clock Clock
	// Rand supplies the randomness (query IDs, jitter); nil means a generator
	// seeded from the system.
	Rand *rand.Rand
	// ResolveTimeout bounds one Resolve; zero means 5 s.
	ResolveTimeout time.Duration
}

// Browser finds _apple-midi._udp service instances on the local network.
//
// One goroutine, the run loop, owns all state: the cache, the schedules, the
// sockets. Everything else (readers, the interface poller, callers) talks to it
// through one channel, so there are no locks around the state and, given a fake
// clock and fake sockets, behaviour is deterministic.
type Browser struct {
	log    *slog.Logger
	clock  Clock
	netw   Network
	listIf func() ([]Iface, error)
	group  netip.AddrPort
	eng    *engine

	events chan event
	quit   chan struct{} // closed by Close
	done   chan struct{} // closed when the run loop has returned
	ready  chan struct{} // closed when the first interface enumeration has been applied

	mu      sync.Mutex // guards closed, started and the WaitGroup's Add
	closed  bool
	started bool
	wg      sync.WaitGroup // readers, the interface poller, subscriber pumps

	nextID  atomic.Uint64
	dropped atomic.Uint64

	// Owned by the run loop.
	queriers map[int]Sock
	listener GroupSock
	joined   map[int]Iface
	subs     map[*subscriber]struct{}
	pending  map[uint64]chan resolveResult
	polling  bool
	isReady  bool
	ack      chan struct{} // a pending sync, acknowledged once the loop has re-armed its timer
}

type resolveResult struct {
	in  Instance
	err error
}

// New creates a Browser. It opens nothing: sockets are opened, and the network
// watched, once the first Browse or Resolve call starts the run loop.
func New(cfg Config) (*Browser, error) {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if !cfg.Group.IsValid() {
		cfg.Group = DefaultGroup
	}
	if !cfg.Group.Addr().Is4() {
		return nil, errors.New("mdns: the group must be an IPv4 address")
	}
	if cfg.Network == nil {
		if !cfg.Group.Addr().IsMulticast() {
			return nil, errors.New("mdns: the group must be a multicast address")
		}
		cfg.Network = NewNetwork(cfg.Group)
	}
	if cfg.Interfaces == nil {
		cfg.Interfaces = SystemInterfaces
	}
	if cfg.Clock == nil {
		cfg.Clock = systemClock{}
	}
	if cfg.Rand == nil {
		cfg.Rand = newRand()
	}
	t := defaultTiming()
	if cfg.ResolveTimeout > 0 {
		t.resolveTimeout = cfg.ResolveTimeout
	}
	b := &Browser{
		log: cfg.Log, clock: cfg.Clock, netw: cfg.Network, listIf: cfg.Interfaces, group: cfg.Group,
		events: make(chan event, 256), quit: make(chan struct{}), done: make(chan struct{}), ready: make(chan struct{}),
		queriers: map[int]Sock{}, joined: map[int]Iface{}, subs: map[*subscriber]struct{}{},
		pending: map[uint64]chan resolveResult{},
	}
	b.eng = newEngine(engineConfig{
		group: cfg.Group, laneA: !cfg.DisableLaneA, laneB: !cfg.DisableLaneB,
		log: cfg.Log, rnd: cfg.Rand, h: b, t: t,
	})
	return b, nil
}

// ---- the public calls ------------------------------------------------------------

// Browse starts watching the network and returns the stream of changes. It first
// reports every instance already known (as Added), then every change, until ctx
// ends, when the channel is closed. An instance is reported only once it has a
// port and an address, and once however many interfaces it is visible on. A
// consumer that reads slowly never blocks the Browser: events about one
// instance are coalesced while they wait.
func (b *Browser) Browse(ctx context.Context) (<-chan Event, error) {
	if err := b.begin(true); err != nil {
		return nil, err
	}
	sub := newSubscriber(ctx)
	if !b.send(evSubscribe{sub}) {
		b.wg.Done()
		return nil, ErrClosed
	}
	go func() {
		defer b.wg.Done()
		sub.pump(b)
	}()
	return sub.out, nil
}

// Resolve looks the named instance up again, right now, ignoring the cache, and
// returns what it finds. The error wraps ErrNotFound when nobody answers for the
// name, and ErrNoInterface when there was nowhere to ask. The name is matched
// case-insensitively (ASCII only) but reported as the announcer spells it.
func (b *Browser) Resolve(ctx context.Context, name string) (Instance, error) {
	if err := b.begin(false); err != nil {
		return Instance{}, err
	}
	// Until the interfaces have been listed there is nowhere to ask, which would
	// read as "no interface" rather than as the lookup it is.
	select {
	case <-b.ready:
	case <-ctx.Done():
		return Instance{}, ctx.Err()
	case <-b.quit:
		return Instance{}, ErrClosed
	}
	id := b.nextID.Add(1)
	ch := make(chan resolveResult, 1)
	if !b.send(evResolve{id: id, label: name, ch: ch}) {
		return Instance{}, ErrClosed
	}
	select {
	case r := <-ch:
		return r.in, r.err
	case <-ctx.Done():
		b.send(evCancel{id})
		return Instance{}, ctx.Err()
	case <-b.quit:
		return Instance{}, ErrClosed
	}
}

// Stats returns a snapshot of what the Browser has seen.
func (b *Browser) Stats() Stats {
	ch := make(chan Stats, 1)
	if !b.send(evStats{ch}) {
		return Stats{}
	}
	select {
	case s := <-ch:
		s.Dropped += b.dropped.Load()
		return s
	case <-b.quit:
		return Stats{}
	}
}

// Close stops the Browser: sockets are closed, calls in flight fail with
// ErrClosed, event channels are closed, and every goroutine has ended when it
// returns. It is safe to call more than once.
func (b *Browser) Close() error {
	b.mu.Lock()
	first := !b.closed
	b.closed = true
	started := b.started
	b.mu.Unlock()
	if first {
		close(b.quit)
	}
	if started {
		<-b.done
	}
	b.wg.Wait()
	return nil
}

// begin starts the run loop on first use. With reserve it also takes one
// WaitGroup slot for a goroutine the caller is about to start, so that Close
// cannot miss it.
func (b *Browser) begin(reserve bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return ErrClosed
	}
	if !b.started {
		b.started = true
		go b.run()
	}
	if reserve {
		b.wg.Add(1)
	}
	return nil
}

// ---- events into the run loop ----------------------------------------------------

type event interface{}

type (
	evPacket struct {
		lane laneID
		idx  int
		src  netip.AddrPort
		data []byte
	}
	evIfaces struct {
		list []Iface
		err  error
	}
	evSubscribe   struct{ sub *subscriber }
	evUnsubscribe struct{ sub *subscriber }
	evResolve     struct {
		id    uint64
		label string
		ch    chan resolveResult
	}
	evCancel struct{ id uint64 }
	evStats  struct{ ch chan Stats }
	evSync   struct{ ch chan struct{} }
)

// send delivers a control event to the run loop, or reports that the Browser is
// closed.
func (b *Browser) send(ev event) bool {
	select {
	case b.events <- ev:
		return true
	case <-b.quit:
		return false
	}
}

// sync returns once the run loop has handled everything sent before it, advanced
// to the current time and re-armed its timer. Tests use it as a barrier.
func (b *Browser) sync() {
	ch := make(chan struct{})
	if b.send(evSync{ch}) {
		select {
		case <-ch:
		case <-b.quit:
		}
	}
}

// ---- the run loop ----------------------------------------------------------------

// maxBatch bounds how many queued events the run loop handles between two passes
// of timer work.
const maxBatch = 64

func (b *Browser) run() {
	defer close(b.done)
	timer := b.clock.NewTimer(time.Hour)
	defer timer.Stop()
	b.eng.start(b.clock.Now())
	for {
		now := b.clock.Now()
		b.eng.advance(now)
		if b.eng.pollDue(now) && !b.polling {
			b.startPoll()
		}
		if !timer.Stop() {
			select {
			case <-timer.C():
			default:
			}
		}
		timer.Reset(max(b.eng.nextWake().Sub(now), time.Millisecond))
		if b.ack != nil {
			close(b.ack)
			b.ack = nil
		}

		select {
		case ev := <-b.events:
			// Time passed while blocked: do what came due before handling it.
			now = b.clock.Now()
			b.eng.advance(now)
			b.handle(now, ev)
			// Take what is already queued too before the next pass over the cache
			// (advance and nextWake each walk every instance and host): under a
			// stream of datagrams that makes the cost per datagram a fraction of
			// a pass instead of three. A bounded batch, so timers still run.
			for i := 1; i < maxBatch; i++ {
				select {
				case ev = <-b.events:
					b.handle(now, ev)
					continue
				default:
				}
				break
			}
		case <-timer.C():
		case <-b.quit:
			b.shutdown()
			return
		}
	}
}

func (b *Browser) handle(now time.Time, ev event) {
	switch ev := ev.(type) {
	case evPacket:
		b.eng.packet(now, ev.lane, ev.idx, ev.src, ev.data)
	case evIfaces:
		b.polling = false
		b.eng.setInterfaces(now, ev.list, ev.err)
		if !b.isReady {
			b.isReady = true
			close(b.ready)
		}
	case evSubscribe:
		b.subs[ev.sub] = struct{}{}
		for _, in := range b.eng.emittedInstances() {
			ev.sub.push(Event{Kind: Added, Instance: in.clone()})
		}
	case evUnsubscribe:
		delete(b.subs, ev.sub)
	case evResolve:
		if err := b.eng.startResolve(now, ev.id, ev.label); err != nil {
			ev.ch <- resolveResult{err: err}
			return
		}
		b.pending[ev.id] = ev.ch
	case evCancel:
		delete(b.pending, ev.id)
		b.eng.cancelResolve(ev.id)
	case evStats:
		ev.ch <- b.eng.snapshotStats()
	case evSync:
		b.ack = ev.ch
	}
}

// shutdown closes every socket (which ends the readers) and fails what is waiting.
func (b *Browser) shutdown() {
	for idx, s := range b.queriers {
		s.Close()
		delete(b.queriers, idx)
	}
	if b.listener != nil {
		b.listener.Close()
		b.listener = nil
	}
	b.eng.failAll(ErrClosed)
}

// startPoll enumerates the interfaces on its own goroutine: on Windows that can
// take long enough to matter, and the run loop must not wait for it.
func (b *Browser) startPoll() {
	b.polling = true
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		list, err := b.listIf()
		select {
		case b.events <- evIfaces{list, err}:
		case <-b.quit:
		}
	}()
}

// startReader pumps a socket's datagrams into the run loop. Closing the socket
// ends it. When the run loop is behind the datagram is dropped and counted:
// mDNS is lossy anyway and a flooded Browser must not grow without bound.
func (b *Browser) startReader(lane laneID, idx int, s Sock) {
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		buf := make([]byte, maxPacket)
		for {
			n, src, err := s.ReadFrom(buf)
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return
				}
				// Not closed, so a transient failure (an ICMP error surfacing, say).
				// Pause so a persistent one cannot spin the CPU.
				select {
				case <-time.After(200 * time.Millisecond):
					continue
				case <-b.quit:
					return
				}
			}
			b.enqueue(lane, idx, src, buf[:n])
		}
	}()
}

// enqueue hands a datagram to the run loop, or drops and counts it when the loop
// is behind. The datagram is copied (the reader reuses its buffer) only once there
// is room for it: under a flood most datagrams are dropped, and copying each
// first would cost an allocation per datagram for nothing.
func (b *Browser) enqueue(lane laneID, idx int, src netip.AddrPort, data []byte) {
	if len(b.events) == cap(b.events) {
		b.dropped.Add(1)
		return
	}
	select {
	case b.events <- evPacket{lane, idx, src, append([]byte(nil), data...)}:
	default:
		b.dropped.Add(1)
	}
}

// ---- host: what the engine asks of the outside world ------------------------------

func (b *Browser) openListener() error {
	l, err := b.netw.Listener()
	if err != nil {
		return err
	}
	b.listener = l
	b.startReader(laneB, 0, l)
	return nil
}

func (b *Browser) openQuerier(ifc Iface, bind netip.Addr) error {
	s, err := b.netw.Querier(ifc, bind)
	if err != nil {
		return err
	}
	b.queriers[ifc.Index] = s
	b.startReader(laneA, ifc.Index, s)
	return nil
}

func (b *Browser) closeQuerier(idx int) {
	if s := b.queriers[idx]; s != nil {
		s.Close()
		delete(b.queriers, idx)
	}
}

func (b *Browser) join(ifc Iface) error {
	if err := b.listener.Join(ifc); err != nil {
		return err
	}
	b.joined[ifc.Index] = ifc
	return nil
}

func (b *Browser) leave(ifc Iface) error {
	delete(b.joined, ifc.Index)
	return b.listener.Leave(ifc)
}

func (b *Browser) closeListener() {
	if b.listener != nil {
		b.listener.Close() // ends its reader and drops every membership
		b.listener = nil
	}
	clear(b.joined)
}

func (b *Browser) sendA(idx int, pkt []byte) error {
	return b.queriers[idx].WriteTo(pkt, b.group)
}

func (b *Browser) sendB(idx int, pkt []byte) error {
	return b.listener.SendVia(b.joined[idx], pkt, b.group)
}

func (b *Browser) emit(ev Event) {
	for sub := range b.subs {
		sub.push(Event{Kind: ev.Kind, Instance: ev.Instance.clone()})
	}
}

func (b *Browser) resolved(id uint64, in Instance, err error) {
	if ch := b.pending[id]; ch != nil {
		delete(b.pending, id)
		ch <- resolveResult{in, err}
	}
}

// ---- subscribers -----------------------------------------------------------------

// subscriber is one Browse call's outgoing stream. The run loop never blocks on
// a consumer: it pushes into a queue, and a pump goroutine drains the queue into
// the channel the consumer reads. While events wait in the queue those about the
// same instance are merged (the latest state wins, and an instance that appeared
// and vanished before the consumer read either is never mentioned), so a stalled
// consumer costs at most one queued event per instance. An instance is told
// apart by its exact name: a case-only rename is a Removed for the old spelling
// and an Added for the new one, and merging them by DNS case rules would lose
// the Removed.
type subscriber struct {
	ctx  context.Context
	out  chan Event
	wake chan struct{}

	mu    sync.Mutex
	order []string         // names of the queued events, oldest first
	queue map[string]Event // the queued event per name
	known map[string]bool  // names the consumer has been told are present
}

func newSubscriber(ctx context.Context) *subscriber {
	return &subscriber{
		ctx: ctx, out: make(chan Event), wake: make(chan struct{}, 1),
		queue: map[string]Event{}, known: map[string]bool{},
	}
}

func (s *subscriber) push(ev Event) {
	k := ev.Instance.Name
	s.mu.Lock()
	switch prev, queued := s.queue[k]; {
	case !queued:
		s.queue[k] = ev
		s.order = append(s.order, k)
	case ev.Kind == Removed && prev.Kind == Added && !s.known[k]:
		// It came and went before the consumer was told: say nothing.
		delete(s.queue, k)
		s.order = slices.DeleteFunc(s.order, func(o string) bool { return o == k })
	default:
		s.queue[k] = ev
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *subscriber) pop() (Event, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.order) == 0 {
		return Event{}, false
	}
	k := s.order[0]
	s.order = s.order[1:]
	ev := s.queue[k]
	delete(s.queue, k)
	if ev.Kind == Added {
		s.known[k] = true
	} else {
		delete(s.known, k)
	}
	return ev, true
}

// pump runs until the consumer's context ends or the Browser closes, then closes
// the channel and takes the subscriber out of the run loop.
func (s *subscriber) pump(b *Browser) {
	defer func() {
		close(s.out)
		select {
		case b.events <- evUnsubscribe{s}:
		case <-b.quit:
		}
	}()
	for {
		ev, ok := s.pop()
		if !ok {
			select {
			case <-s.wake:
				continue
			case <-s.ctx.Done():
				return
			case <-b.quit:
				return
			}
		}
		select {
		case s.out <- ev:
		case <-s.ctx.Done():
			return
		case <-b.quit:
			return
		}
	}
}

// ---- helpers ---------------------------------------------------------------------

func newRand() *rand.Rand {
	return rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
}
