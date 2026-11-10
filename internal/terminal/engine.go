// Package terminal is the engine of the client: it watches the network for
// RTP-MIDI endpoints and, for each one, keeps a local virtual MIDI port of the
// very same name wired to an AppleMIDI session with it.
//
// It has no UI and no platform code. Discovery, virtual ports and the network
// session are all injected, which is what lets the same engine drive a terminal
// today and a GUI, or another operating system, later.
package terminal

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"emmterm/internal/discover"
	"emmterm/internal/rtpmidi"
	"emmterm/internal/vport"
)

// Session is a live AppleMIDI session with one remote endpoint.
// *rtpmidi.Client implements it.
type Session interface {
	// Send transmits MIDI bytes (whole messages or SysEx fragments, in order).
	Send(data []byte)
	// Done is closed when the session has ended for any reason.
	Done() <-chan struct{}
	// Err says why it ended (nil after a clean Close).
	Err() error
	// Close ends the session politely.
	Close() error
}

// DialFunc opens a session to host:controlPort. The handler receives what the
// remote endpoint sends.
type DialFunc func(ctx context.Context, host string, controlPort int, h rtpmidi.Handler) (Session, error)

// State is where one endpoint's bridge currently stands.
type State int

const (
	// Connecting: a session is being established.
	Connecting State = iota
	// Connected: the session is up and MIDI flows both ways.
	Connected
	// Waiting: the last attempt failed or the session ended; trying again after a pause.
	Waiting
	// Absent: the endpoint disappeared from the network; the port is kept for a
	// grace period in case it comes back.
	Absent
)

func (s State) String() string {
	return [...]string{"connecting", "connected", "waiting", "absent"}[s]
}

// Status is a snapshot of one bridged endpoint.
type Status struct {
	Name      string // the port's name, identical to the endpoint's
	State     State
	Host      string // address being used, empty if none yet
	Port      int    // AppleMIDI control port
	Since     time.Time
	Connects  int    // sessions established so far
	LastError string // why the last session or attempt failed
	RxDropped uint64 // chunks from local apps dropped (no session, or too slow)
}

// Config configures an Engine.
type Config struct {
	// LocalName is the session name shown to the remote endpoints (the Pi lists
	// it as the peer). Defaults to the host name.
	LocalName string
	// Accept decides which discovered endpoints to bridge. nil bridges every
	// endpoint that is not announced from this machine.
	Accept func(discover.Endpoint) bool
	// Grace is how long a vanished endpoint's port is kept. Default 15 s.
	Grace time.Duration
	// Dial opens sessions. Default: rtpmidi.Dial.
	Dial DialFunc
	// Backoff is the pause before re-attempt number n (1, 2, ...). Default:
	// 500 ms doubling up to 10 s.
	Backoff func(attempt int) time.Duration
	// OnStatus is told about every status change. It must not block.
	OnStatus func(Status)
	Log      *slog.Logger
}

// Engine bridges discovered endpoints to local virtual ports.
type Engine struct {
	cfg Config
	d   discover.Discoverer
	vb  vport.Backend
	log *slog.Logger

	mu      sync.Mutex
	bridges map[string]*bridge
	wg      sync.WaitGroup
}

// New creates an Engine. It owns neither d nor vb; the caller closes them.
func New(cfg Config, d discover.Discoverer, vb vport.Backend) *Engine {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Grace <= 0 {
		cfg.Grace = 15 * time.Second
	}
	if cfg.LocalName == "" {
		cfg.LocalName, _ = os.Hostname()
		if cfg.LocalName == "" {
			cfg.LocalName = "emmterm"
		}
	}
	if cfg.Backoff == nil {
		cfg.Backoff = func(n int) time.Duration {
			d := 500 * time.Millisecond
			for i := 1; i < n && d < 10*time.Second; i++ {
				d *= 2
			}
			if d > 10*time.Second {
				d = 10 * time.Second
			}
			return d
		}
	}
	e := &Engine{cfg: cfg, d: d, vb: vb, log: cfg.Log, bridges: map[string]*bridge{}}
	if cfg.Dial == nil {
		e.cfg.Dial = func(ctx context.Context, host string, port int, h rtpmidi.Handler) (Session, error) {
			c, err := rtpmidi.Dial(ctx, rtpmidi.Config{
				Name:               e.cfg.LocalName,
				ReleaseNotesOnLoss: true, // a lost Note Off must not leave a note stuck in a local app
				Logger:             e.protocolLog(),
			}, host, port, h)
			if err != nil {
				return nil, err
			}
			return c, nil
		}
	}
	return e
}

// Run watches the network until ctx ends, then tears everything down: sessions
// are closed politely and the virtual ports disappear.
func (e *Engine) Run(ctx context.Context) error {
	events, err := e.d.Browse(ctx)
	if err != nil {
		return err
	}
	defer e.shutdown()
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return ctx.Err()
			}
			e.handle(ctx, ev)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Status returns a snapshot of every bridged endpoint, sorted by name.
func (e *Engine) Status() []Status {
	e.mu.Lock()
	bs := make([]*bridge, 0, len(e.bridges))
	for _, b := range e.bridges {
		bs = append(bs, b)
	}
	e.mu.Unlock()
	out := make([]Status, len(bs))
	for i, b := range bs {
		out[i] = b.status()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (e *Engine) accept(ep discover.Endpoint) bool {
	if e.cfg.Accept != nil {
		return e.cfg.Accept(ep)
	}
	return !ep.Local
}

func (e *Engine) handle(ctx context.Context, ev discover.Event) {
	ep := ev.Endpoint
	switch ev.Kind {
	case discover.Added:
		if !e.accept(ep) {
			e.log.Debug("ignoring endpoint", "name", ep.Name, "local", ep.Local)
			return
		}
		e.mu.Lock()
		b := e.bridges[ep.Name]
		e.mu.Unlock()
		if b != nil {
			b.update(ep)
			return
		}
		e.add(ctx, ep)
	case discover.Removed:
		e.mu.Lock()
		b := e.bridges[ep.Name]
		e.mu.Unlock()
		if b != nil {
			b.markAbsent(e.cfg.Grace)
		}
	}
}

// collisionSuffix matches the numeric suffix Bonjour (" (2)") or Avahi (" #2")
// appends when two services claim one name. Seeing it means the name on the
// network is no longer the one the owner chose.
var collisionSuffix = regexp.MustCompile(` (\(\d+\)|#\d+)$`)

func (e *Engine) add(ctx context.Context, ep discover.Endpoint) {
	port, err := e.vb.Create(ep.Name)
	if err != nil {
		e.log.Error("cannot create local MIDI port", "name", ep.Name, "err", err)
		return
	}
	if collisionSuffix.MatchString(ep.Name) {
		e.log.Warn("endpoint name ends like a name-collision suffix; if that is not part of the real name, "+
			"two services are claiming one name and the device will not match what vendor software expects",
			"name", ep.Name)
	}
	bctx, cancel := context.WithCancel(ctx)
	b := &bridge{
		e: e, name: ep.Name, port: port, ctx: bctx, cancel: cancel,
		ep: ep, present: true, state: Connecting, since: time.Now(),
		kick: make(chan struct{}, 1), wake: make(chan struct{}, 1),
	}
	port.OnReceive(b.fromLocal)
	e.mu.Lock()
	e.bridges[ep.Name] = b
	e.mu.Unlock()
	e.log.Info("endpoint appeared; local MIDI port created", "name", ep.Name, "host", ep.Host, "port", ep.Port)
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		b.run()
	}()
}

func (e *Engine) remove(b *bridge) {
	e.mu.Lock()
	if e.bridges[b.name] == b {
		delete(e.bridges, b.name)
	}
	e.mu.Unlock()
	b.cancel()
	_ = b.port.Close()
	e.log.Info("endpoint gone; local MIDI port removed", "name", b.name)
}

func (e *Engine) shutdown() {
	e.mu.Lock()
	bs := make([]*bridge, 0, len(e.bridges))
	for _, b := range e.bridges {
		bs = append(bs, b)
	}
	e.bridges = map[string]*bridge{}
	e.mu.Unlock()
	for _, b := range bs {
		b.cancel()
	}
	e.wg.Wait() // sessions are closed (BY sent) by each bridge as it exits
	for _, b := range bs {
		_ = b.port.Close()
	}
}

// ---- one bridged endpoint ---------------------------------------------------------

type bridge struct {
	e      *Engine
	name   string
	port   vport.Port
	ctx    context.Context
	cancel context.CancelFunc

	session   atomic.Pointer[Session]
	rxDropped atomic.Uint64
	kick      chan struct{} // the target changed: stop waiting and redial now (never drops a working session)
	wake      chan struct{} // presence changed

	mu       sync.Mutex
	ep       discover.Endpoint
	present  bool
	state    State
	since    time.Time
	connects int
	lastErr  string
	absent   *time.Timer
}

func (b *bridge) status() Status {
	b.mu.Lock()
	defer b.mu.Unlock()
	host, _ := b.ep.Target()
	return Status{
		Name: b.name, State: b.state, Host: host, Port: b.ep.Port, Since: b.since,
		Connects: b.connects, LastError: b.lastErr,
		RxDropped: b.rxDropped.Load() + b.port.Stats().RxDropped,
	}
}

// setState records a change and tells the owner. detail, if not empty, becomes LastError.
func (b *bridge) setState(s State, detail string) {
	b.mu.Lock()
	changed := b.state != s || (detail != "" && detail != b.lastErr)
	if b.state != s {
		b.state, b.since = s, time.Now()
	}
	if detail != "" {
		b.lastErr = detail
	}
	b.mu.Unlock()
	if changed && b.e.cfg.OnStatus != nil {
		b.e.cfg.OnStatus(b.status())
	}
}

// fromLocal receives what local applications send to the port and forwards it.
func (b *bridge) fromLocal(data []byte) {
	if s := b.session.Load(); s != nil {
		(*s).Send(data)
		return
	}
	b.rxDropped.Add(1)
}

// toLocal delivers what the remote endpoint sent to local applications.
func (b *bridge) toLocal(_ rtpmidi.PeerInfo, data []byte) {
	if err := b.port.Emit(data); err != nil {
		b.rxDropped.Add(1)
	}
}

// update takes a fresh sighting of the endpoint.
func (b *bridge) update(ep discover.Endpoint) {
	b.mu.Lock()
	if b.absent != nil {
		b.absent.Stop()
		b.absent = nil
	}
	wasPresent := b.present
	oldHost, _ := b.ep.Target()
	oldPort := b.ep.Port
	newHost, _ := ep.Target()
	moved := oldHost != newHost || oldPort != ep.Port
	b.ep, b.present = ep, true
	b.mu.Unlock()

	if !wasPresent {
		b.signal(b.wake)
	}
	if moved {
		b.e.log.Info("endpoint moved", "name", b.name, "from", fmt.Sprintf("%s:%d", oldHost, oldPort), "to", fmt.Sprintf("%s:%d", newHost, ep.Port))
		b.signal(b.kick)
	}
}

func (b *bridge) markAbsent(grace time.Duration) {
	b.mu.Lock()
	b.present = false
	if b.absent != nil {
		b.absent.Stop()
	}
	b.absent = time.AfterFunc(grace, func() {
		b.mu.Lock()
		still := !b.present
		b.mu.Unlock()
		if still {
			b.e.remove(b)
		}
	})
	b.mu.Unlock()
	if b.session.Load() == nil {
		b.setState(Absent, "")
	}
	b.e.log.Info("endpoint left the network; keeping its port for a while", "name", b.name, "grace", grace)
}

func (b *bridge) signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// waitPresent blocks until the endpoint is on the network (false if the bridge is cancelled).
func (b *bridge) waitPresent() bool {
	for {
		b.mu.Lock()
		p := b.present
		b.mu.Unlock()
		if p {
			return true
		}
		b.setState(Absent, "")
		select {
		case <-b.wake:
		case <-b.ctx.Done():
			return false
		}
	}
}

// sleep pauses for d, cut short by a target change; false if the bridge is cancelled.
func (b *bridge) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-b.kick:
		return true
	case <-b.ctx.Done():
		return false
	}
}

const (
	dialTimeout = 6 * time.Second
	// A session that lasted this long counts as having worked: the next
	// failure starts the backoff over instead of continuing it.
	stableAfter = 30 * time.Second
)

// run keeps a session with the endpoint alive until the bridge is cancelled.
func (b *bridge) run() {
	attempt := 0
	for {
		if !b.waitPresent() {
			return
		}
		b.mu.Lock()
		ep := b.ep
		b.mu.Unlock()

		// The first attempt uses what discovery just reported. After a failure the
		// host may have changed address while keeping its name, so ask again.
		if attempt > 0 {
			rctx, cancel := context.WithTimeout(b.ctx, dialTimeout)
			fresh, err := b.e.d.Resolve(rctx, b.name)
			cancel()
			if err == nil && !fresh.Local {
				b.mu.Lock()
				b.ep, ep = fresh, fresh
				b.mu.Unlock()
			}
		}
		host, ok := ep.Target()
		if !ok {
			b.setState(Waiting, "endpoint has no address")
			attempt++
			if !b.sleep(b.e.cfg.Backoff(attempt)) {
				return
			}
			continue
		}

		b.setState(Connecting, "")
		dctx, cancel := context.WithTimeout(b.ctx, dialTimeout)
		sess, err := b.e.cfg.Dial(dctx, host, ep.Port, rtpmidi.Handler{OnMIDI: b.toLocal})
		cancel()
		if err != nil {
			if b.ctx.Err() != nil {
				return
			}
			attempt++
			b.setState(Waiting, err.Error())
			b.e.log.Warn("cannot connect", "name", b.name, "host", host, "port", ep.Port, "err", err, "retry", b.e.cfg.Backoff(attempt))
			if !b.sleep(b.e.cfg.Backoff(attempt)) {
				return
			}
			continue
		}

		started := time.Now()
		b.session.Store(&sess)
		b.mu.Lock()
		b.connects++
		b.lastErr = ""
		b.mu.Unlock()
		b.setState(Connected, "")
		b.e.log.Info("session established", "name", b.name, "host", host, "port", ep.Port)

		var why string
		select {
		case <-sess.Done():
			why = "session ended"
			if err := sess.Err(); err != nil {
				why = err.Error()
			}
		case <-b.ctx.Done():
			b.session.Store(nil)
			_ = sess.Close() // sends BY
			return
		}
		b.session.Store(nil)
		_ = sess.Close()
		if time.Since(started) >= stableAfter {
			attempt = 0
		}
		attempt++
		b.setState(Waiting, why)
		b.e.log.Warn("session lost", "name", b.name, "why", why, "retry", b.e.cfg.Backoff(attempt))
		if !b.sleep(b.e.cfg.Backoff(attempt)) {
			return
		}
	}
}

// protocolLog is the logger handed to the RTP-MIDI client. Its own "session
// established" line would only repeat the engine's, so unless debugging it
// speaks only when something is wrong.
func (e *Engine) protocolLog() *slog.Logger {
	if e.log.Enabled(context.Background(), slog.LevelDebug) {
		return e.log
	}
	return slog.New(minLevel{Handler: e.log.Handler(), min: slog.LevelWarn})
}

// minLevel raises the level threshold of the handler it wraps.
type minLevel struct {
	slog.Handler
	min slog.Level
}

func (m minLevel) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= m.min && m.Handler.Enabled(ctx, l)
}
func (m minLevel) WithAttrs(a []slog.Attr) slog.Handler {
	return minLevel{Handler: m.Handler.WithAttrs(a), min: m.min}
}
func (m minLevel) WithGroup(n string) slog.Handler {
	return minLevel{Handler: m.Handler.WithGroup(n), min: m.min}
}
