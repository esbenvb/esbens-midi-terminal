// Package terminal is the engine of the client: it watches the network for
// RTP-MIDI endpoints and, for each one, keeps a local virtual MIDI port of the
// very same name wired to an AppleMIDI session with it.
//
// It has no UI and no platform code. Discovery, virtual ports and the network
// session are all injected, which is what lets the same engine drive a terminal
// today and a GUI, or another operating system, later.
//
// # Lifecycle
//
// The engine keeps one record per endpoint name (entry): the latest sighting and
// whether the endpoint is still announced. What exists for it, a bridge (the
// local port plus its session), is separate, because the two do not live equally
// long. A name can be wanted while its port is not there yet (Create failed and
// is retried, or the old port is still being closed), and a port outlives its
// endpoint for a grace period. Creating and closing ports can take seconds (on
// Windows, Close waits for the driver), so both run on their own goroutines, never
// on the loop that reads discovery events; each name has at most one such
// goroutine at a time, and when it finishes it looks at the record again, so an
// Added that arrived meanwhile is acted on, not lost. Creates queue behind one
// another (the backends make one port at a time anyway), and each asks, when its
// turn comes, whether the name is still wanted and the engine still running.
//
// A port outlives its endpoint's announcement: for the grace period, and for as
// long as its session is up, because discovery can lose an endpoint (a purged
// cache, a silent multicast path) that is perfectly reachable. The grace period
// is counted from the later of "gone from discovery" and "the session ended". One
// thing does not count as a session that proves the endpoint is there: a session
// to an address and port that another name now claims, which is what a rename on
// the mainframe looks like (the old name goes, the new one appears, and the old
// session, to the very same endpoint, never ends by itself). The reverse is also
// ended: a name that is announced again at another endpoint (two devices that
// swapped names, or a name that another device took over) whose session still goes
// to the endpoint that carries another name now. Two names whose records share an
// address and port are one endpoint under two names, not that: as long as they
// still share one, a change in either's address list ends no session.
package terminal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"emmterm/internal/discover"
	"emmterm/internal/rtpmidi"
	"emmterm/internal/rtx"
	"emmterm/internal/vport"
)

// Session is a live AppleMIDI session with one remote endpoint.
// *rtpmidi.Client implements it.
//
// Close ends the session and returns once the Handler has been called for the
// last time (the client's does). The engine does not depend on that for the
// order of what reaches the local port: it gates every session's deliveries
// itself.
type Session interface {
	// Send transmits MIDI bytes (whole messages or SysEx fragments, in order). The
	// engine hands it at most sendPiece bytes at a time, so that a long SysEx
	// dump is spread over many calls (and over many write deadlines).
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
type DialFunc func(ctx context.Context, host string, controlPort int, opts DialOpts, h rtpmidi.Handler) (Session, error)

// DialOpts are what the engine knows about an endpoint that the session needs.
type DialOpts struct {
	// Resend: the endpoint offers packet resend (TXT key emx=1, the router) and
	// it is not switched off (Config.NoResend). The default Dial then runs the
	// session through internal/rtx, which adds resend if the endpoint agrees.
	Resend bool
}

// resender is implemented by a Session that runs through the resend relay.
type resender interface {
	ResendOn() bool   // the endpoint asks for what it misses, and gets it again
	ResendInOn() bool // it also sends again what is lost on its way here
	ResendStats() rtx.Stats
}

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
	Host      string // address being used (while connected: the one the session dialled), empty if none yet
	Port      int    // AppleMIDI control port
	Since     time.Time
	Connects  int    // sessions established so far
	LastError string // why the last session or attempt failed
	// RxDropped counts what local applications sent that did not reach the
	// endpoint, in units that differ by cause and platform: chunks handed to the
	// bridge while no session was up, pieces (up to 16 KiB) whose network send
	// failed, and whatever the virtual port counted itself (vport.Stats.RxDropped:
	// a receive handler that could not keep up, and on Linux and Windows
	// messages or commands the port had to give up on; see there for what each
	// platform counts: a SysEx dump that is lost on Linux may add 2). It also
	// counts chunks from the endpoint that the local port refused. It is a
	// health indicator, not a message count.
	RxDropped uint64
	// ResendOn: the session resends what the network lost on its way to the
	// endpoint (see internal/rtx). ResendInOn: the endpoint resends what was lost
	// on its way here. Resend is what both did in this session: Recovered, GaveUp,
	// DupIn and WorstRecovery (the slowest) are about what comes from the endpoint.
	ResendOn   bool
	ResendInOn bool
	Resend     rtx.Stats
}

// Config configures an Engine.
type Config struct {
	// LocalName is the session name shown to the remote endpoints (the Pi lists
	// it as the peer). Defaults to the host name.
	LocalName string
	// Accept decides which discovered endpoints to bridge. nil bridges every
	// endpoint that is not announced from this machine.
	Accept func(discover.Endpoint) bool
	// Grace is how long a vanished endpoint's port is kept. Default 15 s. The
	// port is kept for as long as its session is still up, however long.
	Grace time.Duration
	// Dial opens sessions. Default: rtpmidi.Dial, through the resend relay
	// (internal/rtx) when DialOpts.Resend.
	Dial DialFunc
	// NoResend never offers packet resend, not even to an endpoint that has it.
	NoResend bool
	// Backoff is the pause before re-attempt number n (1, 2, ...) of a session,
	// and of creating a local port that could not be created. Default: 500 ms
	// doubling up to 10 s. Port attempts are spread by about 25% either way.
	Backoff func(attempt int) time.Duration
	// OnStatus is told about every status change. It must not block.
	OnStatus func(Status)
	Log      *slog.Logger

	// Test hooks; zero means the default.
	shutdownTimeout time.Duration    // overall bound on closing everything at shutdown (20 s)
	stopWait        time.Duration    // how long a closing bridge may take to end its session (10 s)
	now             func() time.Time // the clock for log rate limits (time.Now)
	statsEvery      time.Duration    // how often a session's resend counters are looked at (1 s)
}

// Engine bridges discovered endpoints to local virtual ports.
type Engine struct {
	cfg Config
	d   discover.Discoverer
	vb  vport.Backend
	log *slog.Logger

	// createMu serialises Create, as every real backend does itself, so that what
	// is queued for the backend can still be called off (see createWorker). It is
	// taken before mu, never the other way round.
	createMu sync.Mutex

	mu       sync.Mutex
	ctx      context.Context // Run's; bridges derive theirs from it
	entries  map[string]*entry
	others   map[string]discover.Endpoint // announced, but not accepted: what a rename may have gone to
	pending  map[string]string            // name -> "creating" or "closing", for a port a goroutine is working on
	stopping bool                         // shutdown has begun: nothing new is started
	reported map[string]string            // Create error (without the port name) -> name it was first logged for
	wg       sync.WaitGroup               // every goroutine the engine starts
	now      func() time.Time
}

// entry is what the engine knows and wants about one endpoint name. All fields
// are guarded by Engine.mu, which is what makes "the endpoint is still gone" and
// "close its port" one decision.
//
// A name that is wanted (present) always has a bridge, a goroutine working on its
// port (busy), or a retry timer pending. That is the invariant that keeps a
// failed Create, or an Added at an unlucky moment, from leaving it unbridged.
type entry struct {
	name    string
	ep      discover.Endpoint // the latest sighting
	present bool              // announced right now
	br      *bridge           // the live bridge; nil while the port is being created, closed or retried
	busy    bool              // a goroutine is creating or closing this name's port

	timer *time.Timer // grace timer (br != nil, endpoint gone) or retry timer (br == nil, wanted)
	gen   uint64      // names the armed timer; a callback with another gen was superseded

	fails         int    // consecutive failures: Creates that failed, ports that died young
	lastErr       string // Create error, name removed, of the last failure (to log a repeat quietly)
	refused       bool   // the last Create was refused (see createFailed): its retry may be brought forward (see retryNow)
	graceExtended bool   // already said that the grace period was extended for this absence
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
	if cfg.shutdownTimeout <= 0 {
		cfg.shutdownTimeout = 20 * time.Second
	}
	if cfg.stopWait <= 0 {
		cfg.stopWait = 10 * time.Second
	}
	if cfg.statsEvery <= 0 {
		cfg.statsEvery = time.Second
	}
	e := &Engine{
		cfg: cfg, d: d, vb: vb, log: cfg.Log, entries: map[string]*entry{}, reported: map[string]string{},
		others: map[string]discover.Endpoint{}, pending: map[string]string{}, now: cfg.now,
	}
	if e.now == nil {
		e.now = time.Now
	}
	if cfg.Dial == nil {
		lossFrom := func(env string) string {
			s := os.Getenv(env)
			if _, err := rtx.ParseLoss(s); err != nil {
				e.log.Error("ignoring a bad "+env, "err", err)
				return ""
			}
			return s
		}
		lossSpec, lossInSpec := lossFrom(rtx.LossEnv), lossFrom(rtx.LossInEnv)
		e.cfg.Dial = func(ctx context.Context, host string, port int, opts DialOpts, h rtpmidi.Handler) (Session, error) {
			fails := &writeFailures{}
			cfg := rtpmidi.Config{
				Name: e.cfg.LocalName,
				// The client ignores this (review finding c5), so the engine releases
				// held notes itself, see bridge.endSession. It is kept so that a client
				// that honours it needs no change here.
				ReleaseNotesOnLoss: true,
				Logger:             e.protocolLog(fails),
			}
			if !opts.Resend {
				c, err := rtpmidi.Dial(ctx, cfg, host, port, h)
				if err != nil {
					return nil, err
				}
				return clientSession{c, fails}, nil
			}
			loss, _ := rtx.ParseLoss(lossSpec) // fresh ones for every session
			lossIn, _ := rtx.ParseLoss(lossInSpec)
			r, err := rtx.Listen(rtx.Config{Host: host, Port: port, Flags: rtx.FlagSend | rtx.FlagRecv,
				Loss: loss, LossIn: lossIn, Log: e.relayLog()})
			if err != nil {
				return nil, err
			}
			c, err := rtpmidi.Dial(ctx, cfg, "127.0.0.1", r.CtrlPort(), h)
			if err != nil {
				r.Close()
				return nil, err
			}
			return relaySession{clientSession{c, fails}, r}, nil
		}
	}
	return e
}

// Run watches the network until ctx ends, then tears everything down: sessions
// are closed politely and the virtual ports disappear. It is meant to be called
// once.
func (e *Engine) Run(ctx context.Context) error {
	events, err := e.d.Browse(ctx)
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.ctx = ctx
	e.mu.Unlock()
	defer e.shutdown()
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return ctx.Err()
			}
			e.handle(ev)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Status returns a snapshot of every bridged endpoint, sorted by name.
func (e *Engine) Status() []Status {
	e.mu.Lock()
	bs := make([]*bridge, 0, len(e.entries))
	for _, en := range e.entries {
		if en.br != nil {
			bs = append(bs, en.br)
		}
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

// handle applies one discovery event. It only updates records and starts
// goroutines; it never waits for the backend, so discovery keeps flowing.
func (e *Engine) handle(ev discover.Event) {
	ep := ev.Endpoint
	switch ev.Kind {
	case discover.Added:
		if !e.accept(ep) {
			e.log.Debug("ignoring endpoint", "name", ep.Name, "local", ep.Local)
			e.mu.Lock()
			if !e.stopping {
				e.others[ep.Name] = ep // not bridged, but a rename to it must still be noticed
				e.dropMisnamedSessions()
			}
			e.mu.Unlock()
			return
		}
		e.mu.Lock()
		if e.stopping {
			e.mu.Unlock()
			return
		}
		delete(e.others, ep.Name)
		en := e.entries[ep.Name]
		if en == nil {
			en = &entry{name: ep.Name}
			e.entries[ep.Name] = en
		}
		b := e.sighted(en, ep)
		e.dropMisnamedSessions()
		e.mu.Unlock()
		if b != nil {
			b.report() // may call OnStatus, so not under the lock
		}
	case discover.Removed:
		e.mu.Lock()
		delete(e.others, ep.Name)
		b := e.vanished(ep.Name)
		e.mu.Unlock()
		if b != nil {
			b.showAbsent()
		}
	}
}

// sighted records a fresh sighting and returns the bridge whose reported state
// changed because of it, if any (to be reported once e.mu is released). Called
// with e.mu held.
func (e *Engine) sighted(en *entry, ep discover.Endpoint) *bridge {
	old, wasPresent := en.ep, en.present
	en.ep, en.present, en.graceExtended = ep, true, false
	switch {
	case en.br != nil:
		e.disarm(en) // back inside the grace period
		if en.br.sighted(old, ep, wasPresent) {
			return en.br
		}
	case en.busy || en.timer != nil:
		// Its port is being created or closed, and that goroutine reads the record
		// when it is done; or a retry is already scheduled.
	default:
		e.startCreate(en)
	}
	return nil
}

// vanished records that the endpoint is gone and returns the bridge that should
// show it, if any. Called with e.mu held.
func (e *Engine) vanished(name string) *bridge {
	en := e.entries[name]
	if en == nil || !en.present || e.stopping {
		return nil
	}
	en.present = false
	switch {
	case en.br != nil:
		e.armGrace(en)
		e.log.Info("endpoint left the network; keeping its port for a while", "name", name, "grace", e.cfg.Grace)
		return en.br
	case en.busy:
		// The goroutine working on the port sees present == false when it is done.
	default:
		// Only a pending retry: nothing to keep.
		e.disarm(en)
		delete(e.entries, name)
	}
	return nil
}

// arm (re)arms the entry's one timer. fn runs with e.mu held, and only if the
// timer was not superseded or the engine stopped meanwhile: Stop cannot recall a
// callback that already started, so the generation is what makes it safe.
func (e *Engine) arm(en *entry, d time.Duration, fn func()) {
	e.disarm(en)
	gen := en.gen
	en.timer = time.AfterFunc(d, func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if en.gen != gen || e.stopping || e.entries[en.name] != en {
			return
		}
		en.timer = nil
		fn()
	})
}

func (e *Engine) disarm(en *entry) {
	en.gen++
	if en.timer != nil {
		en.timer.Stop()
		en.timer = nil
	}
}

// armGrace starts the countdown after which a vanished endpoint's port is
// removed. The decision is taken under e.mu, the lock handle takes for an Added,
// so an endpoint that comes back is never caught half-way.
//
// A port whose session is up is not removed: the session proves the endpoint is
// there, whatever discovery says (a silent multicast path, a browser that purged
// its cache), and closing the port would take the device away from a working
// connection. The countdown just runs on (a tick that finds the session up arms
// the next), and bridge.sessionEnded restarts it the moment that session ends, so
// that the grace period is counted from the loss of the session, not from a tick
// that happened to come soon after it.
func (e *Engine) armGrace(en *entry) {
	e.arm(en, e.cfg.Grace, func() {
		b := en.br
		if en.present || b == nil {
			return
		}
		if b.hasSession() {
			// A rename on the mainframe is a Removed for the old name and an Added for
			// the new one, but the session to the endpoint goes on, so "session up"
			// would keep the old name's port for ever, next to the new one's, with two
			// sessions to one endpoint. A session to an address and port that another
			// name now claims is the new name's business, not the old one's.
			if now, ok := e.claimedBy(en, b, nil); ok {
				e.log.Info("endpoint was renamed; removing the local MIDI port of its old name",
					"name", en.name, "now", now)
				e.startClose(en, false)
				return
			}
			if !en.graceExtended {
				en.graceExtended = true
				e.log.Info("endpoint is gone from discovery but its session is still up; keeping its port",
					"name", en.name)
			}
			e.armGrace(en)
			return
		}
		e.startClose(en, false)
	})
}

// claimedBy returns the name of another announced endpoint that has the address
// and control port the bridge's session dialled: the same endpoint under a
// different name. A pure scan of what discovery said, with no I/O, so it is safe
// under e.mu. When own is given, an endpoint that is also announced at one of
// own's addresses and ports does not count: it is own's endpoint under yet
// another name, not a taker (see misnamed). Called with e.mu held.
func (e *Engine) claimedBy(en *entry, b *bridge, own *discover.Endpoint) (string, bool) {
	host, port := b.dialled()
	if host == "" {
		return "", false
	}
	claims := func(ep discover.Endpoint) bool {
		return announces(ep, host, port) && (own == nil || !sharesAddress(ep, *own))
	}
	for name, o := range e.entries {
		if o != en && o.present && claims(o.ep) {
			return name, true
		}
	}
	for name, ep := range e.others {
		if name != en.name && claims(ep) {
			return name, true
		}
	}
	return "", false
}

// sharesAddress says whether a and b are announced at one address and port.
func sharesAddress(a, b discover.Endpoint) bool {
	if a.Port != b.Port {
		return false
	}
	for _, x := range a.Addrs {
		if slices.Contains(b.Addrs, x) {
			return true
		}
	}
	return false
}

// announces says whether ep is announced at host:port.
func announces(ep discover.Endpoint, host string, port int) bool {
	if ep.Port != port {
		return false
	}
	for _, a := range ep.Addrs {
		if a.String() == host {
			return true
		}
	}
	return false
}

// misnamed returns the other name that is announced at the address and port the
// bridge's session was made to, when the name's own record no longer points
// there: the endpoint was renamed, or two were swapped, and what this name
// stands for now is another endpoint. A session survives all that (nothing on
// the wire ends it), so it would go on feeding the old device through a port that
// carries the new one's name. Not for a name that is only announced twice at one
// place (its own record still says so): that is a rename in progress, and the
// old name's port is dealt with when its endpoint is removed. Nor when the other
// name is announced at an address and port of this name's own record as well
// (it announces the dialled address and one the record still has): that is the
// same endpoint under two names, whose address list changes, not another device.
// A swap or a takeover has no address in common at a port, so it is still seen.
// A pure scan, like claimedBy. Called with e.mu held.
func (e *Engine) misnamed(en *entry, b *bridge) (string, bool) {
	if !en.present || !b.hasSession() {
		return "", false
	}
	if host, port := b.dialled(); host == "" || announces(en.ep, host, port) {
		return "", false
	}
	return e.claimedBy(en, b, &en.ep)
}

// dropMisnamedSessions ends every session that misnamed finds, so that its
// bridge dials what its name stands for. It runs after every sighting, of a
// bridged name or not, and looks at every bridge: the claim and the record that
// contradicts the session arrive in either order, and the one that comes second
// is the one that makes the difference (a swap of two names sends both). Called
// with e.mu held.
func (e *Engine) dropMisnamedSessions() {
	for _, o := range e.entries {
		if o.br != nil {
			if now, ok := e.misnamed(o, o.br); ok {
				o.br.dropSession(now)
			}
		}
	}
}

// armRetry schedules the next attempt to create the name's port.
func (e *Engine) armRetry(en *entry) {
	e.arm(en, jitter(e.cfg.Backoff(en.fails)), func() {
		if en.present && en.br == nil && !en.busy {
			e.startCreate(en)
		}
	})
}

// jitter spreads d by up to a quarter either way, so that the endpoints of one
// mainframe, which all fail together, do not all retry together.
func jitter(d time.Duration) time.Duration {
	if d <= 3 {
		return d
	}
	return d - d/4 + time.Duration(rand.Int63n(int64(d/2)+1))
}

// ---- creating and closing ports ----------------------------------------------------

// collisionSuffix matches the numeric suffix Bonjour (" (2)") or Avahi (" #2")
// appends when two services claim one name. Seeing it means the name on the
// network is no longer the one the owner chose.
var collisionSuffix = regexp.MustCompile(` (\(\d+\)|#\d+)$`)

// startCreate creates the name's port on its own goroutine. Called with e.mu
// held, for a name with no bridge and no goroutine already on it.
func (e *Engine) startCreate(en *entry) {
	e.disarm(en)
	en.busy, en.refused = true, false
	e.pending[en.name] = "creating"
	e.wg.Add(1)
	go e.createWorker(en)
}

func (e *Engine) createWorker(en *entry) {
	defer e.wg.Done()
	// The backends make one port at a time, so a burst of endpoints (the mainframe
	// has a dozen) queues up for their lock, and every one of them would still call
	// Create after Ctrl-C, or for an endpoint that has left since, and show a port
	// to other applications that is closed at once. The queue is therefore kept here,
	// where "still wanted?" can be asked once it is this name's turn, not before.
	e.createMu.Lock()
	e.mu.Lock()
	if e.stopping || !en.present {
		en.busy = false
		delete(e.pending, en.name)
		if !e.stopping && e.entries[en.name] == en {
			delete(e.entries, en.name) // it left while it waited, and has no port to keep
		}
		e.mu.Unlock()
		e.createMu.Unlock()
		return
	}
	e.mu.Unlock()
	port, err := e.vb.Create(en.name) // en.name never changes
	e.createMu.Unlock()
	e.mu.Lock()
	en.busy = false
	delete(e.pending, en.name)
	if e.stopping {
		e.mu.Unlock()
		if err == nil {
			_ = port.Close() // nobody will own it
		}
		return
	}
	if err != nil {
		e.createFailed(en, err)
	} else {
		// If the endpoint left while Create ran, the port is kept for the grace
		// period like any vanished endpoint's (see install), not closed on the spot.
		e.install(en, port)
	}
	e.mu.Unlock()
}

// createFailed logs a failed Create and schedules the next attempt while the
// endpoint is still there. Called with e.mu held.
func (e *Engine) createFailed(en *entry, err error) {
	en.fails++
	text := strings.ReplaceAll(err.Error(), strconv.Quote(en.name), `"<name>"`) // errors carry the name; the cause is what repeats
	switch {
	case text == en.lastErr:
		e.log.Debug("still cannot create local MIDI port", "name", en.name, "attempt", en.fails, "err", err)
	case e.reported[text] != "" && e.reported[text] != en.name:
		// Many endpoints failing alike (no driver, say): the full text once is enough.
		e.log.Error("cannot create local MIDI port; same error as for another endpoint", "name", en.name, "other", e.reported[text])
	default:
		e.reported[text] = en.name
		e.log.Error("cannot create local MIDI port", "name", en.name, "err", err)
	}
	en.lastErr = text
	if !en.present {
		delete(e.entries, en.name) // it left while we were trying
		return
	}
	en.refused = true
	e.armRetry(en)
}

// install turns a created port into a bridge. Called with e.mu held.
func (e *Engine) install(en *entry, port vport.Port) {
	clear(e.reported) // the backend works, so earlier errors say nothing about the next one
	bctx, cancel := context.WithCancel(e.ctx)
	now := time.Now()
	b := &bridge{
		e: e, en: en, name: en.name, port: port, ctx: bctx, cancel: cancel,
		born: now, done: make(chan struct{}),
		state: Connecting, since: now,
		kick: make(chan struct{}, 1), drop: make(chan struct{}, 1), wake: make(chan struct{}, 1),
		held:      newHeldNotes(),
		dialFails: dialLog{q: throttle{every: dialReminder}},
		sendLog:   throttle{every: sendLogEvery},
		resentLog: throttle{every: sendLogEvery}, resendLostLog: throttle{every: sendLogEvery},
		recoveredLog: throttle{every: sendLogEvery}, gaveUpLog: throttle{every: sendLogEvery},
	}
	port.OnReceive(b.fromLocal)
	en.br, en.lastErr, en.refused = b, "", false

	if collisionSuffix.MatchString(en.name) {
		e.log.Warn("endpoint name ends like a name-collision suffix; if that is not part of the real name, "+
			"two services are claiming one name and the device will not match what vendor software expects",
			"name", en.name)
	}
	args := []any{"name", en.name, "host", en.ep.Host, "port", en.ep.Port}
	if en.fails > 0 {
		args = append(args, "failed_attempts", en.fails)
	}
	e.log.Info("endpoint appeared; local MIDI port created", args...)

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		b.run()
	}()
	if lp, ok := port.(vport.Liveness); ok {
		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			b.watch(lp)
		}()
	}
	if !en.present {
		e.armGrace(en) // it left while the port was being created
	}
}

// startClose detaches the live bridge and closes it on its own goroutine, since
// Close can take seconds. died says the port itself failed, as opposed to the
// endpoint having gone. Called with e.mu held, for a name with a bridge.
func (e *Engine) startClose(en *entry, died bool) {
	b := en.br
	en.br, en.busy = nil, true
	e.pending[en.name] = "closing"
	e.disarm(en)
	if !died {
		en.fails = 0
	}
	e.wg.Add(1)
	go e.closeWorker(en, b, died)
}

func (e *Engine) closeWorker(en *entry, b *bridge, died bool) {
	defer e.wg.Done()
	e.stopBridge(b)
	if err := b.port.Close(); err != nil {
		e.log.Warn("closing the local MIDI port failed", "name", b.name, "err", err)
	}
	if died {
		e.log.Info("dead local MIDI port closed", "name", b.name)
	} else {
		e.log.Info("endpoint gone; local MIDI port removed", "name", b.name)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	en.busy = false
	delete(e.pending, en.name)
	if e.stopping {
		return
	}
	// A name that was refused while this one was open (a driver that takes names
	// to be equal regardless of case, as for a rename that only changes the case)
	// is waiting for its next retry; the name is free now, so do not make it wait.
	e.retryNow()
	if !en.present {
		delete(e.entries, en.name)
		return
	}
	// Wanted again: back while we were closing, or the port died. Create it
	// now, unless it keeps dying young, then pace it like a failing Create.
	if en.fails == 0 {
		e.startCreate(en)
	} else {
		e.armRetry(en)
	}
}

// retryNow makes every name whose last Create was refused try again now: a name
// that was taken may be free. A name that is waiting for another reason keeps its
// pause: one that is pacing a port that keeps dying young (see closeWorker) must
// not be woken by the close of another such port, or two of them would wake each
// other and the pauses would never apply. A refused name woken here and refused
// again closes nothing, so it wakes nobody, and one close wakes it only once.
// Called with e.mu held.
func (e *Engine) retryNow() {
	for _, o := range e.entries {
		if o.refused && o.present && o.br == nil && !o.busy && o.timer != nil {
			e.startCreate(o) // disarms its retry timer
		}
	}
}

// stopBridge ends a bridge's session (BY sent, held notes released) and waits
// for that, but not for ever: a port that is stuck must still get closed.
func (e *Engine) stopBridge(b *bridge) {
	b.cancel()
	t := time.NewTimer(e.cfg.stopWait)
	defer t.Stop()
	select {
	case <-b.done:
	case <-t.C:
		e.log.Warn("a session is slow to end; closing its local MIDI port anyway", "name", b.name)
	}
}

// portDied reacts to a port whose OS side died by itself (vport.Liveness): close
// it and make a new one. The session is ended with it and dialled again with the
// new port, which is simpler than rewiring a live one and costs one handshake.
func (e *Engine) portDied(en *entry, b *bridge, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopping || en.br != b {
		return // we closed it, or already are
	}
	if err == nil {
		err = errors.New("no reason given")
	}
	e.log.Warn("the local MIDI port died; closing it and creating it again", "name", b.name, "err", err)
	if time.Since(b.born) >= stableAfter {
		en.fails = 0
	} else {
		en.fails++ // dying young, repeatedly: do not recreate it in a tight loop
	}
	e.startClose(en, true)
}

// shutdown ends every session and closes every port, all at once, and gives up
// waiting after cfg.shutdownTimeout: with a slow driver, one after another would
// take a multiple of it.
func (e *Engine) shutdown() {
	e.mu.Lock()
	e.stopping = true
	var bs []*bridge
	for _, en := range e.entries {
		e.disarm(en)
		if en.br != nil {
			bs = append(bs, en.br)
			e.pending[en.name] = "closing"
		}
	}
	e.entries = map[string]*entry{}
	e.mu.Unlock()

	for _, b := range bs {
		e.wg.Add(1)
		go func(b *bridge) {
			defer e.wg.Done()
			e.stopBridge(b) // BY is sent, held notes released
			if err := b.port.Close(); err != nil {
				e.log.Warn("closing the local MIDI port failed", "name", b.name, "err", err)
			}
			e.mu.Lock()
			delete(e.pending, b.name)
			e.mu.Unlock()
		}(b)
	}
	finished := make(chan struct{})
	go func() {
		e.wg.Wait()
		close(finished)
	}()
	t := time.NewTimer(e.cfg.shutdownTimeout)
	defer t.Stop()
	select {
	case <-finished:
	case <-t.C:
		// Everything a goroutine is still working on, whether it began before the
		// shutdown (a Close that hangs in the driver, a Create that never returns) or
		// because of it. One attribute per name, so that names with spaces in them
		// stay apart.
		args := []any{"waited", e.cfg.shutdownTimeout}
		e.mu.Lock()
		names := make([]string, 0, len(e.pending))
		for n := range e.pending {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			key := "still_closing"
			if e.pending[n] == "creating" {
				key = "still_creating"
			}
			args = append(args, key, n)
		}
		e.mu.Unlock()
		e.log.Warn("shutdown is taking too long; giving up on what is left", args...)
	}
}

// ---- one bridged endpoint ---------------------------------------------------------

type bridge struct {
	e      *Engine
	en     *entry // the record this bridge serves: its ep and present are read under e.mu
	name   string
	port   vport.Port
	ctx    context.Context
	cancel context.CancelFunc
	born   time.Time
	done   chan struct{} // closed when run has returned: session closed, held notes released

	session   atomic.Pointer[Session]
	rxDropped atomic.Uint64
	kick      chan struct{} // the target changed: stop waiting and redial now (never drops a working session)
	drop      chan struct{} // the one case that does end a working session: its endpoint has another name now (see Engine.misnamed)
	wake      chan struct{} // presence changed

	// emitMu serialises everything that reaches port.Emit, and with it the
	// held-note tracking and the end-of-session release (see endSession).
	emitMu sync.Mutex
	held   *heldNotes

	mu       sync.Mutex
	state    State
	since    time.Time
	connects int
	lastErr  string
	sessHost string // what the established session dialled
	sessPort int
	movedTo  string // the name announced at what the session dialled, when drop was signalled

	dialFails dialLog // only touched by run

	// What the session's resend counters were when last looked at, and how often
	// a change is reported. Only touched by run.
	resendSeen    rtx.Stats
	resentLog     throttle
	resendLostLog throttle
	recoveredLog  throttle
	gaveUpLog     throttle

	sendMu  sync.Mutex
	sendLog throttle // how often a failed network send is reported
}

func (b *bridge) status() Status {
	b.e.mu.Lock()
	ep := b.en.ep
	b.e.mu.Unlock()
	host, _ := ep.Target()
	port := ep.Port

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.session.Load() != nil && b.sessHost != "" {
		host, port = b.sessHost, b.sessPort // not what discovery says now, but what the session uses
	}
	st := Status{
		Name: b.name, State: b.state, Host: host, Port: port, Since: b.since,
		Connects: b.connects, LastError: b.lastErr,
		RxDropped: b.rxDropped.Load() + b.port.Stats().RxDropped,
	}
	if sp := b.session.Load(); sp != nil {
		if rs, ok := (*sp).(resender); ok {
			st.ResendOn, st.ResendInOn, st.Resend = rs.ResendOn(), rs.ResendInOn(), rs.ResendStats()
		}
	}
	return st
}

// setState records a change and tells the owner. detail, if not empty, becomes LastError.
// It calls OnStatus, so it must not be called with Engine.mu held.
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

// report tells the owner the current state. It calls OnStatus, so it must not
// be called with Engine.mu held.
func (b *bridge) report() {
	if b.e.cfg.OnStatus != nil {
		b.e.cfg.OnStatus(b.status())
	}
}

// showAbsent reports Absent unless a session is (or is being) established.
func (b *bridge) showAbsent() {
	b.mu.Lock()
	if b.session.Load() != nil || b.state == Absent || b.state == Connected {
		b.mu.Unlock()
		return
	}
	b.state, b.since = Absent, time.Now()
	b.mu.Unlock()
	b.report()
}

// reappeared undoes showAbsent when the endpoint is announced again: a bridge
// that is sitting out a pause before its next attempt is not waiting for the
// endpoint to come back any more, and would otherwise go on saying so until the
// pause ended. It reports whether the state changed. Called with Engine.mu held,
// so the caller reports it later.
func (b *bridge) reappeared() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != Absent || b.session.Load() != nil {
		return false
	}
	b.state, b.since = Waiting, time.Now()
	return true
}

// hasSession is true while a session is recorded: up, or just ended with
// sessionEnded about to follow. The grace timer's question is "is the endpoint
// reachable", and a session that ended a moment ago is answered by sessionEnded,
// which restarts the countdown.
func (b *bridge) hasSession() bool { return b.session.Load() != nil }

// dialled is the address and control port the established session was made to.
func (b *bridge) dialled() (host string, port int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sessHost, b.sessPort
}

// sessionEnded records that the session is over, and, when the endpoint is gone
// from discovery and only that session kept the port, starts the grace period
// afresh. Clearing the session and restarting the countdown are one step under
// Engine.mu, the lock the grace timer takes, so a tick cannot fall between them
// and remove the port the instant its session was lost. Not for a bridge that is
// being stopped: its port is on its way out already.
func (b *bridge) sessionEnded() {
	e, en := b.e, b.en
	e.mu.Lock()
	defer e.mu.Unlock()
	b.session.Store(nil)
	if e.stopping || en.br != b || en.present || e.entries[en.name] != en {
		return
	}
	e.armGrace(en)
}

// sendPiece is the most one Session.Send is given at a time. The RTP-MIDI client
// gives every Send one short deadline (100 ms) for all the datagrams it writes, so
// a whole 1 MiB SysEx dump handed over in one piece is cut off in the middle on
// any link slower than about 100 Mbit/s, and the receiver drops the rest. In
// pieces, each gets its own deadline, and the stream is the same: the client's
// encoder keeps its state, SysEx included, from one Send to the next, and only the
// port's delivery goroutine calls fromLocal, so the pieces stay in order.
const sendPiece = 16 << 10

// sendFailureCounter is implemented by a Session that can say how many sends it
// gave up on. rtpmidi.Client's Send returns nothing and logs a failure at debug
// level only, so the default Dial wraps it (clientSession).
type sendFailureCounter interface {
	SendFailures() (n uint64, last string)
}

// fromLocal receives what local applications send to the port and forwards it.
func (b *bridge) fromLocal(data []byte) {
	sp := b.session.Load()
	if sp == nil {
		b.rxDropped.Add(1)
		return
	}
	s := *sp
	fc, _ := s.(sendFailureCounter)
	var before uint64
	if fc != nil {
		before, _ = fc.SendFailures()
	}
	for len(data) > 0 {
		n := min(len(data), sendPiece)
		s.Send(data[:n])
		data = data[n:]
	}
	if fc != nil {
		if after, last := fc.SendFailures(); after > before {
			b.sendFailed(after-before, last)
		}
	}
}

// sendFailed counts pieces that could not be sent and says so: data from a local
// application was lost on its way to the endpoint, which nothing else shows. The
// first time at once, then at most one line per sendLogEvery, with the count.
func (b *bridge) sendFailed(n uint64, last string) {
	b.rxDropped.Add(n)
	b.sendMu.Lock()
	loud, count := b.sendLog.hit(b.e.now(), n)
	b.sendMu.Unlock()
	if loud {
		b.e.log.Warn("sending to the endpoint failed; MIDI from a local application was lost (the link is down or too slow)",
			"name", b.name, "failed_sends", count, "err", last)
	}
}

// writeFailures is what the RTP-MIDI client's failed writes add up to.
type writeFailures struct {
	n    atomic.Uint64
	mu   sync.Mutex
	last string
}

func (w *writeFailures) note(err string) {
	w.mu.Lock()
	w.last = err
	w.mu.Unlock()
	w.n.Add(1)
}

func (w *writeFailures) get() (uint64, string) {
	n := w.n.Load()
	w.mu.Lock()
	defer w.mu.Unlock()
	return n, w.last
}

// clientSession is the Session the default Dial returns: the RTP-MIDI client,
// plus the failed writes its logger counted.
type clientSession struct {
	*rtpmidi.Client
	fails *writeFailures
}

func (c clientSession) SendFailures() (uint64, string) { return c.fails.get() }

// relaySession is the Session the default Dial returns for an endpoint that
// offers resend: the client, dialled through the relay.
type relaySession struct {
	clientSession
	relay *rtx.Relay
}

// Close ends the client first: the relay passes its BY on.
func (s relaySession) Close() error {
	err := s.clientSession.Close()
	s.relay.Close()
	return err
}

func (s relaySession) ResendOn() bool         { return s.relay.Resend() }
func (s relaySession) ResendInOn() bool       { return s.relay.ResendIn() }
func (s relaySession) ResendStats() rtx.Stats { return s.relay.Stats() }

// resendReport says what the session's resend did since it was last looked at:
// packets the network lost on their way to the endpoint and that were sent
// again (info), and packets the endpoint asked for that were no longer held, so
// that what they carried was lost after all (warning). The same for the other
// direction: packets from the endpoint that were missing and came after all (info),
// and those that did not (warning). Each the first time at once, then at most one
// line per sendLogEvery, with the count.
func (b *bridge) resendReport(rs resender) {
	st := rs.ResendStats()
	resent, lost := st.Resent-b.resendSeen.Resent, st.Evicted-b.resendSeen.Evicted
	failed := st.WriteFailed - b.resendSeen.WriteFailed
	recovered, gaveUp := st.Recovered-b.resendSeen.Recovered, st.GaveUp-b.resendSeen.GaveUp
	b.resendSeen = st
	if failed > 0 && !rs.ResendOn() {
		// Without resend, a packet the relay could not write is gone, as one the
		// client could not write is.
		b.sendFailed(failed, "the relay could not write to the endpoint")
	}
	now := b.e.now()
	if resent > 0 {
		if loud, n := b.resentLog.hit(now, resent); loud {
			b.e.log.Info("the network lost packets on their way to the endpoint; they were sent again",
				"name", b.name, "resent", n)
		}
	}
	if lost > 0 {
		if loud, n := b.resendLostLog.hit(now, lost); loud {
			b.e.log.Warn("the network lost packets on their way to the endpoint, and they could not be sent again; the endpoint dropped what they carried",
				"name", b.name, "requests", n)
		}
	}
	if recovered > 0 {
		if loud, n := b.recoveredLog.hit(now, recovered); loud {
			b.e.log.Info("the network lost packets on their way from the endpoint; they were recovered",
				"name", b.name, "recovered", n, "slowest", st.WorstRecovery.Round(time.Millisecond))
		}
	}
	if gaveUp > 0 {
		if loud, n := b.gaveUpLog.hit(now, gaveUp); loud {
			b.e.log.Warn("the network lost packets on their way from the endpoint, and they could not be recovered; a SysEx message they were part of was dropped",
				"name", b.name, "gave_up", n)
		}
	}
}

// throttle limits how loudly something that repeats is reported: the first time at
// once, and then once per interval, with how many there were in between. The zero
// value reports the first; set every before use.
type throttle struct {
	every   time.Duration
	last    time.Time
	shown   bool
	skipped uint64
}

// hit records n occurrences at now. loud says whether to report now; count is
// then how many occurrences this report stands for (those since the last one).
func (q *throttle) hit(now time.Time, n uint64) (loud bool, count uint64) {
	if !q.shown || now.Sub(q.last) >= q.every {
		count, q.skipped = q.skipped+n, 0
		q.shown, q.last = true, now
		return true, count
	}
	q.skipped += n
	return false, 0
}

func (q *throttle) reset() { *q = throttle{every: q.every} }

// dialLog decides how loudly a failed attempt to connect is reported, so that an
// endpoint that is announced but dead (a Pi that lost power without a goodbye,
// still listed by the system's DNS-SD cache) does not print a warning every
// retry for as long as the listing lasts: the first failure of a run of them is a
// warning with the whole error, the repeats are debug lines, and a reminder
// follows at most every dialReminder saying how many attempts failed. It goes by
// the run of failures, not by the error text, which alternates ("context deadline
// exceeded", "no answer to invitation"), and starts afresh when the target
// changes or an attempt succeeds.
type dialLog struct {
	q      throttle
	target string
}

const (
	dialReminder = 10 * time.Minute
	sendLogEvery = 10 * time.Second
)

func (d *dialLog) reset() { d.q.reset(); d.target = "" }

// dialFailed reports a failed attempt to connect to host:port (see dialLog).
func (b *bridge) dialFailed(host string, port int, err error, retry time.Duration) {
	d := &b.dialFails
	if target := fmt.Sprintf("%s:%d", host, port); target != d.target {
		d.q.reset() // a different place is a different story
		d.target = target
	}
	loud, count := d.q.hit(b.e.now(), 1)
	switch {
	case loud && count <= 1:
		b.e.log.Warn("cannot connect", "name", b.name, "host", host, "port", port, "err", err, "retry", retry)
	case loud:
		b.e.log.Warn("still cannot connect", "name", b.name, "host", host, "port", port,
			"failed_attempts", count, "err", err, "retry", retry)
	default:
		b.e.log.Debug("cannot connect", "name", b.name, "host", host, "port", port, "err", err, "retry", retry)
	}
}

// sink is the door through which one session's incoming MIDI reaches the port.
// It is shut by endSession, so that nothing from a session that has ended can
// reach the port after its held notes were released.
type sink struct {
	b      *bridge
	closed bool // guarded by b.emitMu
}

// onMIDI delivers what the remote endpoint sent to local applications.
func (s *sink) onMIDI(_ rtpmidi.PeerInfo, data []byte) {
	b := s.b
	b.emitMu.Lock()
	defer b.emitMu.Unlock()
	if s.closed {
		return
	}
	err := b.port.Emit(data)
	if err != nil {
		b.rxDropped.Add(1)
	}
	b.held.observe(data, err == nil)
}

// endSession must be called when a session is over, after it was closed. It shuts
// the sink and switches off every note the session left sounding in local
// applications: whatever ended the session (BY, silence, a redial, shutdown, the
// endpoint's removal), the Note Off that would have followed is not coming.
//
// The sink's lock is the one every Emit takes, so no Emit is in flight, and none
// can follow, while the Note Offs go out; and endSession runs before the port is
// closed, because removal and shutdown wait for the bridge to end first.
// rtpmidi.Client was meant to do this (review finding c5) and does not.
func (b *bridge) endSession(s *sink) {
	b.emitMu.Lock()
	defer b.emitMu.Unlock()
	s.closed = true
	b.releaseHeld()
}

// releaseHeld emits a Note Off for every note still held. Called with emitMu
// held. A Note Off the port refuses is not forgotten: unless the port is on its
// way out, it stays sounding in the local applications, so it is held again and
// the next attempt (the next session's start or end) tries it once more. The
// chunks after a failed one are still sent; they may well get through.
func (b *bridge) releaseHeld() {
	offs := b.held.release()
	if len(offs) == 0 {
		return
	}
	b.e.log.Debug("switching off the notes a session left held", "name", b.name, "notes", len(offs)/3)
	var failed []byte
	var err error
	for len(offs) > 0 {
		n := min(len(offs), 96) // whole messages, and small for the backends' sake
		if e := b.port.Emit(offs[:n]); e != nil {
			failed, err = append(failed, offs[:n]...), e
		}
		offs = offs[n:]
	}
	if len(failed) > 0 {
		b.held.restore(failed)
		b.e.log.Debug("the port refused Note Offs; they will be tried again", "name", b.name, "notes", len(failed)/3, "err", err)
	}
}

// watch ends the bridge's port when the OS side of it dies by itself.
func (b *bridge) watch(lp vport.Liveness) {
	select {
	case <-lp.Done():
		b.e.portDied(b.en, b, lp.Err())
	case <-b.ctx.Done():
	}
}

// sighted takes a fresh sighting of the endpoint; old is the one before. It
// reports whether the state shown changed (see reappeared). Called with
// Engine.mu held, so it only records and signals.
func (b *bridge) sighted(old, ep discover.Endpoint, wasPresent bool) (changed bool) {
	if !wasPresent {
		b.signal(b.wake)
		changed = b.reappeared()
	}
	if !targetMoved(old, ep) {
		return changed
	}
	oldHost, _ := old.Target()
	newHost, _ := ep.Target()
	from, to := fmt.Sprintf("%s:%d", oldHost, old.Port), fmt.Sprintf("%s:%d", newHost, ep.Port)
	if b.session.Load() != nil {
		if now, ok := b.e.misnamed(b.en, b); ok {
			b.dropSession(now) // not churn: what the session goes to is another name's now
			return changed
		}
		// A working session is never dropped because discovery changed its mind (a
		// second interface resolved, an address list that shrinks and grows again).
		// The record is updated, so the redial, if one is ever needed, uses it.
		b.e.log.Debug("endpoint's address changed; keeping the working session", "name", b.name, "from", from, "to", to)
		return changed
	}
	b.e.log.Info("endpoint moved", "name", b.name, "from", from, "to", to)
	b.signal(b.kick)
	return changed
}

// dropSession asks run to end the working session and dial the name's record
// again, because the endpoint the session goes to is announced under another
// name now (see Engine.misnamed). Called with Engine.mu held, so it only records
// and signals.
func (b *bridge) dropSession(now string) {
	b.mu.Lock()
	b.movedTo = now
	b.mu.Unlock()
	b.signal(b.drop)
}

// targetMoved says whether a new sighting means the endpoint can no longer be
// reached where it was: its port changed, or the address that was dialled is no
// longer among its addresses. Reordered addresses, or another one added or
// dropped, are not a move: a two-homed host announces each address on its own,
// and the first IPv4 address of the set then changes without anything moving.
func targetMoved(old, ep discover.Endpoint) bool {
	if _, ok := ep.Target(); !ok {
		return false // nowhere to go
	}
	if old.Port != ep.Port {
		return true
	}
	oldHost, ok := old.Target()
	if !ok {
		return true // it had no address and now has
	}
	for _, a := range ep.Addrs {
		if a.String() == oldHost {
			return false
		}
	}
	return true
}

func (b *bridge) signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// waitPresent blocks until the endpoint is on the network and returns it (false
// if the bridge is cancelled).
func (b *bridge) waitPresent() (discover.Endpoint, bool) {
	for {
		b.e.mu.Lock()
		present, ep := b.en.present, b.en.ep
		b.e.mu.Unlock()
		if present {
			return ep, true
		}
		b.setState(Absent, "")
		select {
		case <-b.wake:
		case <-b.ctx.Done():
			return discover.Endpoint{}, false
		}
	}
}

// adopt takes the result of a fresh lookup as the endpoint's record.
func (b *bridge) adopt(fresh discover.Endpoint) {
	b.e.mu.Lock()
	b.en.ep = fresh
	b.e.mu.Unlock()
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
	// failure starts the backoff over instead of continuing it. The same goes
	// for a port that lived this long before it died.
	stableAfter = 30 * time.Second
)

// run keeps a session with the endpoint alive until the bridge is cancelled.
func (b *bridge) run() {
	defer close(b.done)
	attempt := 0
	for {
		ep, ok := b.waitPresent()
		if !ok {
			return
		}

		// The first attempt uses what discovery just reported. After a failure the
		// host may have changed address while keeping its name, so ask again.
		if attempt > 0 {
			rctx, cancel := context.WithTimeout(b.ctx, dialTimeout)
			fresh, err := b.e.d.Resolve(rctx, b.name)
			cancel()
			if err == nil && !fresh.Local {
				b.adopt(fresh)
				ep = fresh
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

		select {
		case <-b.drop: // meant for a session that is gone; a new one is signalled only once it is up
		default:
		}
		b.setState(Connecting, "")
		b.emitMu.Lock()
		b.releaseHeld() // Note Offs a port refused at the end of the last session, if any
		b.emitMu.Unlock()
		s := &sink{b: b}
		dctx, cancel := context.WithTimeout(b.ctx, dialTimeout)
		opts := DialOpts{Resend: ep.TXT["emx"] == "1" && !b.e.cfg.NoResend}
		sess, err := b.e.cfg.Dial(dctx, host, ep.Port, opts, rtpmidi.Handler{OnMIDI: s.onMIDI})
		cancel()
		if err != nil {
			b.endSession(s)
			if b.ctx.Err() != nil {
				return
			}
			attempt++
			b.setState(Waiting, err.Error())
			retry := b.e.cfg.Backoff(attempt)
			b.dialFailed(host, ep.Port, err, retry)
			if !b.sleep(retry) {
				return
			}
			continue
		}
		b.dialFails.reset()

		started := time.Now()
		b.mu.Lock()
		b.connects++
		b.lastErr = ""
		b.sessHost, b.sessPort = host, ep.Port // before the session is visible: Engine.misnamed reads them
		b.mu.Unlock()
		b.session.Store(&sess)
		select {
		case <-b.kick: // a move noticed while dialling is moot now: we are connected
		default:
		}
		// Moot unless where we connected to has been given to another name meanwhile:
		// the sighting that said so was handled while this session did not exist yet.
		b.e.mu.Lock()
		if now, ok := b.e.misnamed(b.en, b); ok {
			b.dropSession(now)
		}
		b.e.mu.Unlock()
		b.setState(Connected, "")
		rs, _ := sess.(resender)
		onOff := map[bool]string{true: "on", false: "off"}
		b.e.log.Info("session established", "name", b.name, "host", host, "port", ep.Port,
			"resend", onOff[rs != nil && rs.ResendOn()], "resend_in", onOff[rs != nil && rs.ResendInOn()])

		var why string
		dropped, ended := false, false
		b.resendSeen = rtx.Stats{}
		var poll <-chan time.Time
		var tk *time.Ticker
		if rs != nil {
			tk = time.NewTicker(b.e.cfg.statsEvery)
			poll = tk.C
		}
		for !ended {
			select {
			case <-sess.Done():
				why = "session ended"
				if err := sess.Err(); err != nil {
					why = err.Error()
				}
				ended = true
			case <-b.drop:
				dropped, ended = true, true
			case <-poll:
				b.resendReport(rs)
			case <-b.ctx.Done():
				b.session.Store(nil)
				_ = sess.Close() // sends BY
				b.endSession(s)
				if rs != nil {
					tk.Stop()
					b.resendReport(rs)
				}
				return
			}
		}
		if rs != nil {
			tk.Stop()
			b.resendReport(rs)
		}
		b.sessionEnded() // clears the session; restarts the grace period if the endpoint is gone
		_ = sess.Close()
		b.endSession(s)
		if dropped {
			// Not a failure and nothing to wait for: the endpoint is fine, it is just
			// not the one this name stands for. Dial the record, at once.
			b.mu.Lock()
			now := b.movedTo
			b.mu.Unlock()
			b.e.log.Info("session ended: the endpoint it went to is announced under another name now; dialling this name's own endpoint",
				"name", b.name, "host", host, "port", ep.Port, "now", now)
			attempt = 0
			continue
		}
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
// speaks only when something is wrong. fails counts the writes it reports as
// failed, at debug level, because Client.Send has no other way to say so.
func (e *Engine) protocolLog(fails *writeFailures) *slog.Logger {
	h := e.log.Handler()
	if !e.log.Enabled(context.Background(), slog.LevelDebug) {
		h = minLevel{Handler: h, min: slog.LevelWarn}
	}
	return slog.New(failCounter{next: h, fails: fails})
}

// relayLog is the logger handed to the resend relay: like protocolLog's, it
// speaks only when something is wrong unless debugging.
func (e *Engine) relayLog() *slog.Logger {
	h := e.log.Handler()
	if !e.log.Enabled(context.Background(), slog.LevelDebug) {
		h = minLevel{Handler: h, min: slog.LevelWarn}
	}
	return slog.New(h)
}

// failCounter is a slog.Handler that counts the client's "udp write failed"
// records before passing every record on to next, whose level it still obeys.
type failCounter struct {
	next  slog.Handler
	fails *writeFailures
}

func (h failCounter) Enabled(context.Context, slog.Level) bool { return true } // Handle filters

func (h failCounter) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == udpWriteFailed {
		last := ""
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "err" {
				last = a.Value.String()
			}
			return true
		})
		h.fails.note(last)
	}
	if !h.next.Enabled(ctx, r.Level) {
		return nil
	}
	return h.next.Handle(ctx, r)
}

func (h failCounter) WithAttrs(a []slog.Attr) slog.Handler {
	return failCounter{next: h.next.WithAttrs(a), fails: h.fails}
}
func (h failCounter) WithGroup(n string) slog.Handler {
	return failCounter{next: h.next.WithGroup(n), fails: h.fails}
}

// udpWriteFailed is the message rtpmidi.Client logs (at debug level) when a
// datagram could not be written. internal/rtpmidi is a verbatim copy of the
// mainframe's: if a sync changes that text, TestClientSessionCountsFailedWrites,
// which uses a real client, fails.
const udpWriteFailed = "udp write failed"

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
