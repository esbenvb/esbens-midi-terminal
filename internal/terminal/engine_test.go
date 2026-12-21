package terminal

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"emmterm/internal/discover"
	"emmterm/internal/namematrix"
	"emmterm/internal/rtpmidi"
	"emmterm/internal/vport"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func fastBackoff(int) time.Duration { return 30 * time.Millisecond }

// ---- fakes --------------------------------------------------------------------

type fakeDisc struct {
	events  chan discover.Event
	mu      sync.Mutex
	resolve func(name string) (discover.Endpoint, error)
}

func newFakeDisc() *fakeDisc { return &fakeDisc{events: make(chan discover.Event, 64)} }

func (f *fakeDisc) Browse(ctx context.Context) (<-chan discover.Event, error) { return f.events, nil }
func (f *fakeDisc) Close() error                                              { return nil }
func (f *fakeDisc) Resolve(ctx context.Context, name string) (discover.Endpoint, error) {
	f.mu.Lock()
	fn := f.resolve
	f.mu.Unlock()
	if fn == nil {
		return discover.Endpoint{}, discover.ErrNotFound
	}
	return fn(name)
}
func (f *fakeDisc) setResolve(fn func(string) (discover.Endpoint, error)) {
	f.mu.Lock()
	f.resolve = fn
	f.mu.Unlock()
}

type fakePort struct {
	name string

	mu        sync.Mutex
	received  []byte // what Emit delivered, i.e. what local apps would read
	handler   func([]byte)
	closing   bool
	closed    bool
	closeHook func()               // runs in Close before the name is released; may block
	emitHook  func(b []byte) error // runs first in Emit; an error refuses the bytes

	// Liveness, for the ones a backend hands out as livePort.
	done    chan struct{}
	dieOnce sync.Once
	dieErr  error
}

func (p *fakePort) Name() string { return p.name }
func (p *fakePort) Emit(b []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errors.New("closed")
	}
	if p.emitHook != nil {
		if err := p.emitHook(b); err != nil {
			return err
		}
	}
	p.received = append(p.received, b...)
	return nil
}
func (p *fakePort) OnReceive(fn func([]byte)) { p.mu.Lock(); p.handler = fn; p.mu.Unlock() }
func (p *fakePort) Stats() vport.Stats        { return vport.Stats{} }

// Close releases the name only when it has finished, as the Windows driver does:
// a Create of the same name while it runs is a duplicate.
func (p *fakePort) Close() error {
	p.mu.Lock()
	p.closing = true
	hook := p.closeHook
	p.mu.Unlock()
	if hook != nil {
		hook()
	}
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	return nil
}

// die plays the part of the OS side of the port dying by itself.
func (p *fakePort) die(err error) {
	p.dieOnce.Do(func() {
		p.mu.Lock()
		p.dieErr = err
		p.mu.Unlock()
		close(p.done)
	})
}

// inject plays the part of a local application sending to the port.
func (p *fakePort) inject(b []byte) {
	p.mu.Lock()
	h := p.handler
	p.mu.Unlock()
	h(append([]byte(nil), b...))
}
func (p *fakePort) got() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]byte(nil), p.received...)
}
func (p *fakePort) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}
func (p *fakePort) isClosing() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closing
}

// livePort is a fakePort that implements vport.Liveness.
type livePort struct{ *fakePort }

func (p livePort) Done() <-chan struct{} { return p.done }
func (p livePort) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dieErr
}

type fakeBackend struct {
	mu       sync.Mutex
	ports    map[string]*fakePort   // the latest port of each name
	all      map[string][]*fakePort // every port ever made, by name
	attempts map[string]int         // Create calls per name, failed ones included
	created  int
	live     bool // hand out ports that implement vport.Liveness
	fold     bool // names that differ only in letter case are the same name (a case-insensitive driver)

	// createHook runs first in Create (n counts that name's calls, from 1) and
	// may fail it or block it; afterCreate runs on every port made.
	createHook  func(name string, n int) error
	afterCreate func(p *fakePort)
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{ports: map[string]*fakePort{}, all: map[string][]*fakePort{}, attempts: map[string]int{}}
}

func (b *fakeBackend) Create(name string) (vport.Port, error) {
	b.mu.Lock()
	b.attempts[name]++
	n, hook := b.attempts[name], b.createHook
	b.mu.Unlock()
	if hook != nil {
		if err := hook(name, n); err != nil {
			return nil, err
		}
	}
	if err := vport.CheckName(name); err != nil {
		return nil, err
	}
	b.mu.Lock()
	for _, p := range b.all {
		for _, q := range p {
			if !q.isClosed() && (q.name == name || b.fold && strings.EqualFold(q.name, name)) {
				b.mu.Unlock()
				return nil, vport.ErrDuplicate
			}
		}
	}
	p := &fakePort{name: name, done: make(chan struct{})}
	b.ports[name] = p
	b.all[name] = append(b.all[name], p)
	b.created++
	live, after := b.live, b.afterCreate
	b.mu.Unlock()
	if after != nil {
		after(p)
	}
	if live {
		return livePort{p}, nil
	}
	return p, nil
}
func (b *fakeBackend) Close() error { return nil }
func (b *fakeBackend) port(name string) *fakePort {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ports[name]
}
func (b *fakeBackend) portsOf(name string) []*fakePort {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]*fakePort(nil), b.all[name]...)
}
func (b *fakeBackend) createdCount() int { b.mu.Lock(); defer b.mu.Unlock(); return b.created }
func (b *fakeBackend) attemptsFor(name string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.attempts[name]
}
func (b *fakeBackend) setCreateHook(fn func(string, int) error) {
	b.mu.Lock()
	b.createHook = fn
	b.mu.Unlock()
}

// ---- a real AppleMIDI endpoint on loopback --------------------------------------

type remote struct {
	srv  *rtpmidi.Server
	ctrl int
	mu   sync.Mutex
	rx   []byte
}

func (r *remote) received() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]byte(nil), r.rx...)
}

func startRemote(t *testing.T, name string, controlPort int) *remote {
	t.Helper()
	r := &remote{}
	r.srv = rtpmidi.NewServer(rtpmidi.Config{Name: name, BindAddr: "127.0.0.1", ControlPort: controlPort, Logger: quiet()},
		rtpmidi.Handler{OnMIDI: func(_ rtpmidi.PeerInfo, data []byte) {
			r.mu.Lock()
			r.rx = append(r.rx, data...)
			r.mu.Unlock()
		}})
	if err := r.srv.Start(); err != nil {
		t.Fatalf("starting remote endpoint: %v", err)
	}
	r.ctrl, _ = r.srv.Ports()
	t.Cleanup(func() { r.srv.Close() })
	return r
}

func endpointFor(name string, port int) discover.Endpoint {
	return discover.Endpoint{Name: name, Host: "test.local.", Addrs: []netip.Addr{netip.MustParseAddr("127.0.0.1")}, Port: port}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

type harness struct {
	t      *testing.T
	fd     *fakeDisc
	fb     *fakeBackend
	eng    *Engine
	cancel context.CancelFunc
	done   chan error
}

func start(t *testing.T, cfg Config) *harness {
	t.Helper()
	h := &harness{t: t, fd: newFakeDisc(), fb: newFakeBackend(), done: make(chan error, 1)}
	if cfg.Log == nil {
		cfg.Log = quiet()
	}
	if cfg.Backoff == nil {
		cfg.Backoff = fastBackoff
	}
	if cfg.LocalName == "" {
		cfg.LocalName = "emmterm-test"
	}
	h.eng = New(cfg, h.fd, h.fb)
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go func() { h.done <- h.eng.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-h.done })
	return h
}

func (h *harness) status(name string) (Status, bool) {
	for _, s := range h.eng.Status() {
		if s.Name == name {
			return s, true
		}
	}
	return Status{}, false
}

func (h *harness) waitState(name string, st State) {
	h.t.Helper()
	waitFor(h.t, name+" to be "+st.String(), func() bool {
		s, ok := h.status(name)
		return ok && s.State == st
	})
}

func sysex(n int) []byte {
	b := []byte{0xF0}
	for i := 0; i < n; i++ {
		b = append(b, byte((i*7)&0x7F))
	}
	return append(b, 0xF7)
}

// ---- tests ----------------------------------------------------------------------

func TestBridgesBothWays(t *testing.T) {
	r := startRemote(t, "Digitakt", 0)
	h := start(t, Config{})
	h.fd.events <- discover.Event{Kind: discover.Added, Endpoint: endpointFor("Digitakt", r.ctrl)}

	waitFor(t, "the local port", func() bool { return h.fb.port("Digitakt") != nil })
	h.waitState("Digitakt", Connected)
	p := h.fb.port("Digitakt")

	// network -> local apps
	r.srv.Send([]byte{0x90, 60, 100})
	waitFor(t, "a note from the endpoint", func() bool { return bytes.Contains(p.got(), []byte{0x90, 60, 100}) })
	dump := sysex(3000)
	r.srv.Send(dump)
	waitFor(t, "a 3000-byte SysEx from the endpoint", func() bool { return bytes.Contains(p.got(), dump) })

	// local apps -> network
	p.inject([]byte{0xB0, 7, 99})
	waitFor(t, "a controller change at the endpoint", func() bool { return bytes.Contains(r.received(), []byte{0xB0, 7, 99}) })
	up := sysex(5000)
	p.inject(up)
	waitFor(t, "a 5000-byte SysEx at the endpoint", func() bool { return bytes.Contains(r.received(), up) })
}

func TestSkipsEndpointsAnnouncedFromThisMachine(t *testing.T) {
	r := startRemote(t, "Esben's MacBook Pro", 0)
	h := start(t, Config{})
	ep := endpointFor("Esben's MacBook Pro", r.ctrl)
	ep.Local = true
	h.fd.events <- discover.Event{Kind: discover.Added, Endpoint: ep}
	// A second, ordinary one proves the engine is processing events at all.
	h.fd.events <- discover.Event{Kind: discover.Added, Endpoint: endpointFor("Other", 1)}
	waitFor(t, "the ordinary endpoint", func() bool { return h.fb.port("Other") != nil })
	if h.fb.port("Esben's MacBook Pro") != nil {
		t.Error("a port was created for a service announced from this machine")
	}
}

func TestAcceptFilter(t *testing.T) {
	h := start(t, Config{Accept: func(ep discover.Endpoint) bool { return ep.Name == "Wanted" }})
	h.fd.events <- discover.Event{Kind: discover.Added, Endpoint: endpointFor("Unwanted", 1)}
	h.fd.events <- discover.Event{Kind: discover.Added, Endpoint: endpointFor("Wanted", 1)}
	waitFor(t, "the accepted endpoint", func() bool { return h.fb.port("Wanted") != nil })
	if h.fb.port("Unwanted") != nil {
		t.Error("filtered endpoint got a port")
	}
}

func TestPortNamesAreVerbatim(t *testing.T) {
	failDial := func(context.Context, string, int, DialOpts, rtpmidi.Handler) (Session, error) {
		return nil, errors.New("down")
	}
	h := start(t, Config{Dial: failDial, Grace: 50 * time.Millisecond})
	for _, n := range namematrix.Names {
		h.fd.events <- discover.Event{Kind: discover.Added, Endpoint: endpointFor(n, 1)}
	}
	waitFor(t, "every port", func() bool { return h.fb.createdCount() == len(namematrix.Names) })
	for _, n := range namematrix.Names {
		p := h.fb.port(n)
		if p == nil || p.Name() != n {
			t.Errorf("no port named exactly %q", n)
		}
	}
	// Unreachable endpoints still keep their port and report why.
	h.waitState(namematrix.Names[0], Waiting)
	if s, _ := h.status(namematrix.Names[0]); s.LastError != "down" {
		t.Errorf("LastError = %q, want the dial error", s.LastError)
	}

	for _, n := range namematrix.Names {
		h.fd.events <- discover.Event{Kind: discover.Removed, Endpoint: endpointFor(n, 1)}
	}
	waitFor(t, "every port to be removed after the grace period", func() bool {
		for _, n := range namematrix.Names {
			if p := h.fb.port(n); p == nil || !p.isClosed() {
				return false
			}
		}
		return len(h.eng.Status()) == 0
	})
}

func TestRemovedEndpointKeepsItsPortForAGracePeriod(t *testing.T) {
	r := startRemote(t, "Flappy", 0)
	const grace = 400 * time.Millisecond
	h := start(t, Config{Grace: grace})
	ep := endpointFor("Flappy", r.ctrl)
	h.fd.events <- discover.Event{Kind: discover.Added, Endpoint: ep}
	h.waitState("Flappy", Connected)
	p := h.fb.port("Flappy")

	// An mDNS flap: gone and back inside the grace period. Same port, session untouched.
	h.fd.events <- discover.Event{Kind: discover.Removed, Endpoint: ep}
	time.Sleep(100 * time.Millisecond)
	h.fd.events <- discover.Event{Kind: discover.Added, Endpoint: ep}
	time.Sleep(600 * time.Millisecond) // well past the original deadline
	if p.isClosed() || h.fb.createdCount() != 1 {
		t.Fatal("port was torn down although the endpoint came back within the grace period")
	}
	if s, _ := h.status("Flappy"); s.State != Connected || s.Connects != 1 {
		t.Errorf("status after a flap = %+v, want still connected on the first session", s)
	}

	// Gone for good: the endpoint stops answering and stops being announced. The
	// port goes after the grace period, not before. (While the session is still up
	// it would stay: see TestPortStaysWhileTheSessionIsUp.)
	r.srv.Close()
	h.waitState("Flappy", Waiting)
	gone := time.Now()
	h.fd.events <- discover.Event{Kind: discover.Removed, Endpoint: ep}
	time.Sleep(100 * time.Millisecond)
	// Only an early close is wrong. A test goroutine that was descheduled past the
	// grace period finds the port rightly gone: then the clock says nothing.
	if closed := p.isClosed(); closed && time.Since(gone) < grace {
		t.Fatal("port removed before the grace period ended")
	}
	waitFor(t, "the port to be removed", p.isClosed)
}

func TestRedialsWhenTheEndpointRestarts(t *testing.T) {
	r := startRemote(t, "Sturdy", 0)
	h := start(t, Config{})
	h.fd.events <- discover.Event{Kind: discover.Added, Endpoint: endpointFor("Sturdy", r.ctrl)}
	h.waitState("Sturdy", Connected)
	p := h.fb.port("Sturdy")

	r.srv.Close() // the Pi reboots
	h.waitState("Sturdy", Waiting)
	if p.isClosed() {
		t.Fatal("the local port must stay while the endpoint is down")
	}

	startRemote2 := startRemote(t, "Sturdy", r.ctrl) // ...and comes back on the same port
	waitFor(t, "a second session", func() bool {
		s, _ := h.status("Sturdy")
		return s.State == Connected && s.Connects == 2
	})
	if h.fb.createdCount() != 1 || h.fb.port("Sturdy") != p {
		t.Error("the local port was re-created; apps would have lost it")
	}
	p.inject([]byte{0xC0, 5})
	waitFor(t, "traffic after the restart", func() bool { return bytes.Contains(startRemote2.received(), []byte{0xC0, 5}) })
}

func TestResolvesAgainBeforeRedialing(t *testing.T) {
	a := startRemote(t, "Mover", 0)
	h := start(t, Config{})
	h.fd.events <- discover.Event{Kind: discover.Added, Endpoint: endpointFor("Mover", a.ctrl)}
	h.waitState("Mover", Connected)

	// The host comes back on a different port; only a fresh lookup knows.
	a.srv.Close()
	b := startRemote(t, "Mover", 0)
	h.fd.setResolve(func(name string) (discover.Endpoint, error) { return endpointFor(name, b.ctrl), nil })

	waitFor(t, "a session with the new address", func() bool {
		s, _ := h.status("Mover")
		return s.State == Connected && s.Connects == 2 && s.Port == b.ctrl
	})
}

func TestHealthySessionSurvivesDiscoveryChurn(t *testing.T) {
	a := startRemote(t, "Steady", 0)
	h := start(t, Config{})
	h.fd.events <- discover.Event{Kind: discover.Added, Endpoint: endpointFor("Steady", a.ctrl)}
	h.waitState("Steady", Connected)
	p := h.fb.port("Steady")

	// Discovery changes its mind about the address (a second interface resolved, say).
	// The session works, so it must not be touched.
	h.fd.events <- discover.Event{Kind: discover.Added, Endpoint: endpointFor("Steady", a.ctrl+1000)}
	time.Sleep(300 * time.Millisecond)
	if s, _ := h.status("Steady"); s.State != Connected || s.Connects != 1 {
		t.Fatalf("status = %+v; a working session was dropped because discovery changed its answer", s)
	}
	a.srv.Send([]byte{0xC0, 9})
	waitFor(t, "traffic on the untouched session", func() bool { return bytes.Contains(p.got(), []byte{0xC0, 9}) })
}

func TestMovedWhileDownRedialsWithoutWaitingOutTheBackoff(t *testing.T) {
	a := startRemote(t, "Relocated", 0)
	// A backoff so long that only the announcement of the new address can end the wait.
	h := start(t, Config{Backoff: func(int) time.Duration { return time.Minute }})
	h.fd.events <- discover.Event{Kind: discover.Added, Endpoint: endpointFor("Relocated", a.ctrl)}
	h.waitState("Relocated", Connected)

	a.srv.Close()
	h.waitState("Relocated", Waiting)
	b := startRemote(t, "Relocated", 0)
	h.fd.events <- discover.Event{Kind: discover.Added, Endpoint: endpointFor("Relocated", b.ctrl)}
	waitFor(t, "a session on the new port", func() bool {
		s, _ := h.status("Relocated")
		return s.State == Connected && s.Connects == 2 && s.Port == b.ctrl
	})
	if h.fb.createdCount() != 1 {
		t.Error("port re-created on a move")
	}
}

func TestShutdownSaysGoodbyeAndRemovesPorts(t *testing.T) {
	r := startRemote(t, "Polite", 0)
	h := start(t, Config{})
	h.fd.events <- discover.Event{Kind: discover.Added, Endpoint: endpointFor("Polite", r.ctrl)}
	h.waitState("Polite", Connected)
	waitFor(t, "the endpoint to list us as a peer", func() bool { return len(r.srv.Peers()) == 1 })
	p := h.fb.port("Polite")

	h.cancel()
	select {
	case err := <-h.done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run returned %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	h.done <- nil // the cleanup waits for a value
	if !p.isClosed() {
		t.Error("the local port survived shutdown")
	}
	waitFor(t, "the endpoint to see us leave", func() bool { return len(r.srv.Peers()) == 0 })
}
