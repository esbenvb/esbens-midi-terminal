// Package usbbridge gives every port of a USB-MIDI device (Esben's MIDI
// Server's forwarded instruments) a local virtual MIDI port named exactly like
// the jack, wired to it both ways, so software that looks a device up by its
// own name ("JT MINI") finds it, instead of a port of "EMM MIDI server".
//
// It has no platform code: the device's jacks come from a hostmidi.System and
// the ports from a vport.Backend, both injected.
//
// # Lifecycle
//
// One loop does everything. It lists the jacks at start, whenever the system
// says the MIDI setup changed, and once a second (for the grace period and for
// ports that could not be created). A jack name that is listed gets a port and
// a link to the jack. A name that is no longer listed (the cable was pulled, the
// router rebuilt its ports) loses its link at once, and its port after the
// grace period, so applications keep the port across a short interruption.
// Notes that were switched on through a link and not off again are switched off
// at the port when the link goes.
package usbbridge

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"emmterm/internal/hostmidi"
	"emmterm/internal/midi"
	"emmterm/internal/vport"
)

// Config is how the bridge behaves.
type Config struct {
	// Device is the name of the USB-MIDI device whose jacks are bridged
	// (letter case ignored). Default "EMM MIDI server".
	Device string
	// Accept decides whether a jack name is bridged (nil: all).
	Accept func(name string) bool
	// Grace is how long a port is kept after its jack has gone. Default 15 s.
	Grace time.Duration
	// Tick is how often the loop looks again without being told. Default 1 s.
	Tick time.Duration
	Log  *slog.Logger
	// now is the clock (tests).
	now func() time.Time
}

// DefaultDevice is the USB product name of Esben's MIDI Server.
const DefaultDevice = "EMM MIDI server"

// Bridge keeps the ports.
type Bridge struct {
	cfg Config
	sys hostmidi.System
	vb  vport.Backend
	log *slog.Logger

	entries map[string]*entry
	told    map[string]bool // log lines said once per name ("dup:", "skip:", "fail:")
	present bool            // the device was seen at the last listing
}

// entry is one bridged name.
type entry struct {
	name string

	mu        sync.Mutex
	port      vport.Port
	link      hostmidi.Link
	jack      hostmidi.Jack
	gen       uint64 // counts links; a late delivery from an older one is dropped
	held      *heldNotes
	goneAt    time.Time // when the jack went; zero while it is listed
	sendFails uint64
}

// New makes a bridge. Run starts it.
func New(cfg Config, sys hostmidi.System, vb vport.Backend) *Bridge {
	if cfg.Device == "" {
		cfg.Device = DefaultDevice
	}
	if cfg.Grace <= 0 {
		cfg.Grace = 15 * time.Second
	}
	if cfg.Tick <= 0 {
		cfg.Tick = time.Second
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(discard{}, nil))
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	return &Bridge{cfg: cfg, sys: sys, vb: vb, log: cfg.Log, entries: map[string]*entry{}, told: map[string]bool{}}
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// Run bridges until ctx ends, then closes every link and port.
func (b *Bridge) Run(ctx context.Context) error {
	defer b.shutdown()
	b.sync(true)
	t := time.NewTicker(b.cfg.Tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-b.sys.Changes():
			b.sync(false)
		case <-t.C:
			b.sync(false)
		}
	}
}

// Names returns the names that have a port now, sorted as created (tests, status).
func (b *Bridge) Names() []string {
	var out []string
	for n, e := range b.entries {
		e.mu.Lock()
		if e.port != nil {
			out = append(out, n)
		}
		e.mu.Unlock()
	}
	return out
}

// once reports whether key is new (and remembers it).
func (b *Bridge) once(key string) bool {
	if b.told[key] {
		return false
	}
	b.told[key] = true
	return true
}

func (b *Bridge) sync(first bool) {
	jacks, err := b.sys.List(b.cfg.Device)
	if err != nil {
		if b.once("list:" + err.Error()) {
			b.log.Error("cannot list the MIDI devices", "err", err)
		}
		return
	}

	// The jacks wanted now, by name: the first of a name wins.
	want := map[string]hostmidi.Jack{}
	for _, j := range jacks {
		if j.Name == "" {
			continue
		}
		if _, dup := want[j.Name]; dup {
			if b.once("dup:" + j.Name) {
				b.log.Error("two ports of the device have the same name; only the first is bridged (give the instruments distinct names on the router)", "name", j.Name)
			}
			continue
		}
		if b.cfg.Accept != nil && !b.cfg.Accept(j.Name) {
			if b.once("skip:" + j.Name) {
				b.log.Info("not bridging port: it does not match --only", "name", j.Name)
			}
			continue
		}
		want[j.Name] = j
	}

	present := len(jacks) > 0
	switch {
	case present && !b.present:
		b.log.Info("device found", "device", b.cfg.Device, "ports", len(jacks))
	case !present && first:
		b.log.Warn("no MIDI ports of the device yet; waiting for it", "device", b.cfg.Device, "devices_seen", strings.Join(b.sys.DeviceNames(), ", "))
	case !present && b.present:
		b.log.Warn("the device has no MIDI ports now (unplugged, or the router is rebuilding them)", "device", b.cfg.Device)
	}
	b.present = present

	now := b.cfg.now()
	for name, j := range want {
		e := b.entries[name]
		if e == nil {
			e = &entry{name: name, held: newHeldNotes()}
			b.entries[name] = e
		}
		b.keep(e, j)
	}
	for name, e := range b.entries {
		if _, ok := want[name]; ok {
			continue
		}
		e.mu.Lock()
		if e.link != nil {
			b.dropLink(e)
			e.goneAt = now
			b.log.Info("port gone from the device; keeping the local port for the grace period", "name", name, "grace", b.cfg.Grace)
		} else if e.goneAt.IsZero() {
			e.goneAt = now
		}
		expired := now.Sub(e.goneAt) >= b.cfg.Grace
		port := e.port
		if expired {
			e.port = nil
		}
		e.mu.Unlock()
		if expired {
			delete(b.entries, name)
			if port != nil {
				port.Close()
				b.log.Info("local port removed", "name", name)
			}
		}
	}
}

// keep makes sure e has a live port and a link to j.
func (b *Bridge) keep(e *entry, j hostmidi.Jack) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.goneAt = time.Time{}

	if e.port != nil && portDead(e.port) {
		b.log.Warn("local port died; creating it again", "name", e.name, "err", e.port.(vport.Liveness).Err())
		b.dropLink(e)
		e.port.Close()
		e.port = nil
	}
	if e.port == nil {
		p, err := b.vb.Create(e.name)
		if err != nil {
			if b.once("fail:" + e.name + ":" + err.Error()) {
				b.log.Error("cannot create the local port; retrying", "name", e.name, "err", err)
			}
			return
		}
		b.forget("fail:" + e.name + ":")
		e.port = p
		p.OnReceive(func(data []byte) { b.fromLocal(e, data) })
		st := p.Stats()
		b.log.Info("local port created", "name", e.name, "source_uid", st.SourceUID, "destination_uid", st.DestinationUID)
	}
	if e.link != nil && e.jack == j {
		return
	}
	if e.link != nil { // same name, other endpoints: the router rebuilt its ports
		b.dropLink(e)
	}
	e.gen++
	gen := e.gen
	l, err := b.sys.Open(j, func(data []byte) { b.fromDevice(e, gen, data) })
	if err != nil {
		if b.once("open:" + e.name + ":" + err.Error()) {
			b.log.Error("cannot open the device's port; retrying", "name", e.name, "err", err)
		}
		return
	}
	b.forget("open:" + e.name + ":")
	e.link, e.jack = l, j
	b.log.Info("bridged", "name", e.name, "from_device", j.Source != 0, "to_device", j.Dest != 0)
}

// forget drops the said-once marks that start with prefix, so the next failure
// after a success is logged again.
func (b *Bridge) forget(prefix string) {
	for k := range b.told {
		if strings.HasPrefix(k, prefix) {
			delete(b.told, k)
		}
	}
}

func portDead(p vport.Port) bool {
	l, ok := p.(vport.Liveness)
	if !ok {
		return false
	}
	select {
	case <-l.Done():
		return true
	default:
		return false
	}
}

// dropLink closes e's link and switches off the notes it left on. e.mu is held.
func (b *Bridge) dropLink(e *entry) {
	if e.link == nil {
		return
	}
	e.link.Close()
	e.link, e.jack = nil, hostmidi.Jack{}
	e.gen++ // whatever the old link still delivers is dropped
	if offs := e.held.release(); len(offs) > 0 && e.port != nil {
		if err := e.port.Emit(offs); err != nil {
			e.held.restore(offs)
		} else {
			b.log.Info("switched off notes still held", "name", e.name, "notes", len(offs)/3)
		}
	}
}

// fromDevice passes what the jack sent to the local port.
func (b *Bridge) fromDevice(e *entry, gen uint64, data []byte) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if gen != e.gen || e.port == nil {
		return
	}
	err := e.port.Emit(data)
	e.held.observe(data, err == nil)
}

// fromLocal passes what an application sent to the local port to the jack.
func (b *Bridge) fromLocal(e *entry, data []byte) {
	e.mu.Lock()
	l := e.link
	e.mu.Unlock()
	if l == nil {
		return // the jack is gone for now; nowhere to send it
	}
	if err := l.Send(data); err != nil {
		e.mu.Lock()
		e.sendFails++
		n := e.sendFails
		e.mu.Unlock()
		if n == 1 || n%100 == 0 {
			b.log.Warn("cannot send to the device", "name", e.name, "failures", n, "err", err)
		}
	}
}

func (b *Bridge) shutdown() {
	var errs []error
	for name, e := range b.entries {
		e.mu.Lock()
		b.dropLink(e)
		if e.port != nil {
			errs = append(errs, e.port.Close())
			e.port = nil
		}
		e.mu.Unlock()
		delete(b.entries, name)
	}
	if err := errors.Join(errs...); err != nil {
		b.log.Warn("closing ports", "err", err)
	}
}

// heldNotes remembers which notes were switched on at a local port and not yet
// off, so they can be switched off when the link they came through goes.
// (internal/terminal has the same for network sessions.)
type heldNotes struct {
	parser *midi.Parser
	on     [16][2]uint64
}

func newHeldNotes() *heldNotes { return &heldNotes{parser: midi.NewParser()} }

func (h *heldNotes) observe(data []byte, delivered bool) {
	h.parser.Feed(data, func(ev midi.Event) {
		if ev.SysEx || len(ev.Data) != 3 {
			return
		}
		st, note := ev.Data[0], ev.Data[1]&0x7F
		ch := st & 0x0F
		switch st & 0xF0 {
		case 0x90:
			if ev.Data[2] != 0 {
				h.on[ch][note>>6] |= 1 << (note & 63)
				return
			}
			fallthrough
		case 0x80:
			if delivered {
				h.on[ch][note>>6] &^= 1 << (note & 63)
			}
		}
	})
}

func (h *heldNotes) release() []byte {
	var out []byte
	for ch := range h.on {
		for note := 0; note < 128; note++ {
			if h.on[ch][note>>6]&(1<<(note&63)) != 0 {
				out = append(out, 0x80|byte(ch), byte(note), 0)
			}
		}
		h.on[ch] = [2]uint64{}
	}
	h.parser.Reset()
	return out
}

func (h *heldNotes) restore(offs []byte) {
	for i := 0; i+2 < len(offs); i += 3 {
		ch, note := offs[i]&0x0F, offs[i+1]&0x7F
		h.on[ch][note>>6] |= 1 << (note & 63)
	}
}
