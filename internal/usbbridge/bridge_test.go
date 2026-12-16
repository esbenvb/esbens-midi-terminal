package usbbridge

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"emmterm/internal/hostmidi"
	"emmterm/internal/vport"
)

// --- fakes ---

type fakeSys struct {
	mu      sync.Mutex
	jacks   []hostmidi.Jack
	device  string
	links   []*fakeLink
	openErr error
	changes chan struct{}
}

func newFakeSys(names ...string) *fakeSys {
	s := &fakeSys{device: DefaultDevice, changes: make(chan struct{}, 1)}
	s.set(names...)
	return s
}

// set replaces the device's jacks: name i gets refs 100+i / 200+i, plus base.
func (s *fakeSys) setBase(base uint32, names ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jacks = nil
	for i, n := range names {
		s.jacks = append(s.jacks, hostmidi.Jack{Name: n, Source: base + 100 + uint32(i), Dest: base + 200 + uint32(i)})
	}
}
func (s *fakeSys) set(names ...string) { s.setBase(0, names...) }

func (s *fakeSys) List(device string) ([]hostmidi.Jack, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if device != s.device {
		return nil, nil
	}
	return slices.Clone(s.jacks), nil
}
func (s *fakeSys) Changes() <-chan struct{} { return s.changes }
func (s *fakeSys) DeviceNames() []string    { return []string{s.device} }
func (s *fakeSys) Close() error             { return nil }
func (s *fakeSys) Open(j hostmidi.Jack, recv func([]byte)) (hostmidi.Link, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.openErr != nil {
		return nil, s.openErr
	}
	l := &fakeLink{jack: j, recv: recv}
	s.links = append(s.links, l)
	return l, nil
}

// link returns the newest link to name.
func (s *fakeSys) link(name string) *fakeLink {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.links) - 1; i >= 0; i-- {
		if s.links[i].jack.Name == name {
			return s.links[i]
		}
	}
	return nil
}

type fakeLink struct {
	jack   hostmidi.Jack
	recv   func([]byte)
	mu     sync.Mutex
	sent   []byte
	closed bool
}

func (l *fakeLink) Send(b []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return errors.New("closed")
	}
	l.sent = append(l.sent, b...)
	return nil
}
func (l *fakeLink) Close() error { l.mu.Lock(); l.closed = true; l.mu.Unlock(); return nil }
func (l *fakeLink) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}
func (l *fakeLink) got() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.sent)
}

type fakePort struct {
	name    string
	mu      sync.Mutex
	emitted []byte
	handler func([]byte)
	closed  bool
	done    chan struct{}
	err     error
}

func (p *fakePort) Name() string { return p.name }
func (p *fakePort) Emit(b []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errors.New("closed")
	}
	p.emitted = append(p.emitted, b...)
	return nil
}
func (p *fakePort) OnReceive(fn func([]byte)) { p.mu.Lock(); p.handler = fn; p.mu.Unlock() }
func (p *fakePort) Stats() vport.Stats        { return vport.Stats{} }
func (p *fakePort) Close() error              { p.mu.Lock(); p.closed = true; p.mu.Unlock(); return nil }
func (p *fakePort) Done() <-chan struct{}     { return p.done }
func (p *fakePort) Err() error                { p.mu.Lock(); defer p.mu.Unlock(); return p.err }
func (p *fakePort) inject(b []byte) {
	p.mu.Lock()
	h := p.handler
	p.mu.Unlock()
	h(b)
}
func (p *fakePort) got() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.emitted)
}
func (p *fakePort) isClosed() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.closed }

type fakeBackend struct {
	mu        sync.Mutex
	ports     []*fakePort
	createErr error
}

func (b *fakeBackend) Create(name string) (vport.Port, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.createErr != nil {
		return nil, b.createErr
	}
	for _, p := range b.ports {
		if p.name == name && !p.isClosed() {
			return nil, vport.ErrDuplicate
		}
	}
	p := &fakePort{name: name, done: make(chan struct{})}
	b.ports = append(b.ports, p)
	return p, nil
}
func (b *fakeBackend) Close() error { return nil }

// port returns the newest port of name.
func (b *fakeBackend) port(name string) *fakePort {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := len(b.ports) - 1; i >= 0; i-- {
		if b.ports[i].name == name {
			return b.ports[i]
		}
	}
	return nil
}
func (b *fakeBackend) count() int { b.mu.Lock(); defer b.mu.Unlock(); return len(b.ports) }

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func setup(t *testing.T, names ...string) (*Bridge, *fakeSys, *fakeBackend, *clock) {
	t.Helper()
	sys := newFakeSys(names...)
	vb := &fakeBackend{}
	c := &clock{t: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)}
	b := New(Config{Grace: 10 * time.Second, now: c.now}, sys, vb)
	b.sync(true)
	return b, sys, vb, c
}

// --- tests ---

func TestPortsNamedExactlyLikeTheJacks(t *testing.T) {
	names := []string{"JT MINI", "H4MIDI-WC 1", "DIN 1", "Müller’s 🎹"}
	_, _, vb, _ := setup(t, names...)
	for _, n := range names {
		if vb.port(n) == nil {
			t.Errorf("no port named %q", n)
		}
	}
	if vb.count() != len(names) {
		t.Errorf("%d ports, want %d", vb.count(), len(names))
	}
}

func TestBothDirections(t *testing.T) {
	_, sys, vb, _ := setup(t, "JT MINI")
	l, p := sys.link("JT MINI"), vb.port("JT MINI")
	l.recv([]byte{0x90, 60, 100})
	if got := p.got(); !bytes.Equal(got, []byte{0x90, 60, 100}) {
		t.Errorf("port got % x", got)
	}
	sx := append([]byte{0xF0}, bytes.Repeat([]byte{0x11}, 5000)...)
	sx = append(sx, 0xF7)
	p.inject(sx[:3000])
	p.inject(sx[3000:])
	if got := l.got(); !bytes.Equal(got, sx) {
		t.Errorf("device got %d bytes, want the %d-byte SysEx", len(got), len(sx))
	}
}

func TestDeviceNameMustMatch(t *testing.T) {
	sys := newFakeSys("JT MINI")
	sys.device = "Other device"
	vb := &fakeBackend{}
	New(Config{}, sys, vb).sync(true)
	if vb.count() != 0 {
		t.Errorf("bridged %d ports of another device", vb.count())
	}
}

func TestAccept(t *testing.T) {
	sys := newFakeSys("JT MINI", "DIN 1")
	vb := &fakeBackend{}
	New(Config{Accept: func(n string) bool { return n == "DIN 1" }}, sys, vb).sync(true)
	if vb.port("JT MINI") != nil || vb.port("DIN 1") == nil {
		t.Errorf("Accept not honoured")
	}
}

func TestDuplicateNamesFirstWins(t *testing.T) {
	_, sys, vb, _ := setup(t, "Synth", "Synth")
	if vb.count() != 1 {
		t.Fatalf("%d ports, want 1", vb.count())
	}
	if l := sys.link("Synth"); l.jack.Source != 100 {
		t.Errorf("linked to the second jack (source %d)", l.jack.Source)
	}
}

func TestGoneJackKeepsPortForGrace(t *testing.T) {
	b, sys, vb, c := setup(t, "JT MINI")
	l, p := sys.link("JT MINI"), vb.port("JT MINI")
	l.recv([]byte{0x90, 60, 100, 0x91, 61, 90, 0x80, 61, 0}) // 60 on ch 1 and 61 on ch 2 held (the Note Off is for ch 1)

	sys.set()
	b.sync(false)
	if !l.isClosed() {
		t.Error("link to a gone jack still open")
	}
	if p.isClosed() {
		t.Fatal("port closed at once, not after the grace period")
	}
	want := []byte{0x80, 60, 0, 0x81, 61, 0}
	if got := p.got(); !bytes.HasSuffix(got, want) {
		t.Errorf("held notes not switched off: port got % x, want suffix % x", got, want)
	}
	p.inject([]byte{0x90, 1, 1}) // nowhere to go: must not panic

	c.t = c.t.Add(9 * time.Second)
	b.sync(false)
	if p.isClosed() {
		t.Fatal("port closed before the grace period")
	}
	c.t = c.t.Add(2 * time.Second)
	b.sync(false)
	if !p.isClosed() {
		t.Fatal("port kept after the grace period")
	}
	if len(b.Names()) != 0 {
		t.Errorf("names left: %v", b.Names())
	}
}

func TestJackBackWithinGraceReusesPort(t *testing.T) {
	b, sys, vb, c := setup(t, "JT MINI")
	p := vb.port("JT MINI")
	sys.set()
	b.sync(false)
	c.t = c.t.Add(5 * time.Second)
	sys.setBase(1000, "JT MINI") // the router rebuilt its ports: new endpoints
	b.sync(false)
	c.t = c.t.Add(20 * time.Second)
	b.sync(false)
	if vb.count() != 1 || p.isClosed() {
		t.Fatalf("port not kept across the gap (ports %d, closed %v)", vb.count(), p.isClosed())
	}
	l := sys.link("JT MINI")
	if l.jack.Source != 1100 || l.isClosed() {
		t.Fatalf("not linked to the new endpoints: %+v closed=%v", l.jack, l.isClosed())
	}
	p.inject([]byte{0xC0, 5})
	if !bytes.Equal(l.got(), []byte{0xC0, 5}) {
		t.Errorf("new link got % x", l.got())
	}
}

func TestEndpointsChangeUnderSameName(t *testing.T) {
	b, sys, _, _ := setup(t, "JT MINI")
	old := sys.link("JT MINI")
	sys.setBase(1000, "JT MINI")
	b.sync(false)
	if !old.isClosed() {
		t.Error("old link not closed")
	}
	nl := sys.link("JT MINI")
	if nl == old {
		t.Fatal("no new link")
	}
}

func TestLateDeliveryFromOldLinkDropped(t *testing.T) {
	b, sys, vb, _ := setup(t, "JT MINI")
	old := sys.link("JT MINI")
	sys.set()
	b.sync(false)
	before := len(vb.port("JT MINI").got())
	old.recv([]byte{0x90, 64, 100})
	if len(vb.port("JT MINI").got()) != before {
		t.Error("a delivery from a closed link reached the port")
	}
}

func TestCreateFailureIsRetried(t *testing.T) {
	sys := newFakeSys("JT MINI")
	vb := &fakeBackend{createErr: errors.New("busy")}
	b := New(Config{}, sys, vb)
	b.sync(true)
	if vb.count() != 0 {
		t.Fatal("port made despite the error")
	}
	vb.mu.Lock()
	vb.createErr = nil
	vb.mu.Unlock()
	b.sync(false)
	if vb.port("JT MINI") == nil || sys.link("JT MINI") == nil {
		t.Fatal("not retried")
	}
}

func TestOpenFailureIsRetried(t *testing.T) {
	sys := newFakeSys("JT MINI")
	sys.openErr = errors.New("nope")
	vb := &fakeBackend{}
	b := New(Config{}, sys, vb)
	b.sync(true)
	sys.mu.Lock()
	sys.openErr = nil
	sys.mu.Unlock()
	b.sync(false)
	if sys.link("JT MINI") == nil || vb.count() != 1 {
		t.Fatalf("not retried (links %v, ports %d)", sys.link("JT MINI"), vb.count())
	}
}

func TestDeadPortRecreated(t *testing.T) {
	b, sys, vb, _ := setup(t, "JT MINI")
	p := vb.port("JT MINI")
	p.mu.Lock()
	p.err = errors.New("driver gone")
	p.mu.Unlock()
	close(p.done)
	b.sync(false)
	if vb.count() != 2 || !p.isClosed() {
		t.Fatalf("port not recreated (ports %d)", vb.count())
	}
	np := vb.port("JT MINI")
	sys.link("JT MINI").recv([]byte{0xB0, 7, 100})
	if !bytes.Equal(np.got(), []byte{0xB0, 7, 100}) {
		t.Errorf("new port got % x", np.got())
	}
}

func TestRunFollowsChangesAndClosesOnStop(t *testing.T) {
	sys := newFakeSys()
	vb := &fakeBackend{}
	b := New(Config{Tick: time.Hour}, sys, vb)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()

	sys.set("JT MINI")
	sys.changes <- struct{}{}
	deadline := time.Now().Add(5 * time.Second)
	for sys.link("JT MINI") == nil {
		if time.Now().After(deadline) {
			t.Fatal("change not followed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Run: %v", err)
	}
	if !vb.port("JT MINI").isClosed() || !sys.link("JT MINI").isClosed() {
		t.Error("port or link left open after Run")
	}
}
