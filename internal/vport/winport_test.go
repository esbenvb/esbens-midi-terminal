package vport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/bits"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"emmterm/internal/namematrix"
)

// ---- a fake teVirtualMIDI.dll ----------------------------------------------------

// teFake implements teAPI the way the DLL documents itself, and records every
// way a caller can break its rules (concurrent GetData or SendData on one port,
// a call after ClosePort, ClosePort while GetData is inside, ...) as violations,
// which fail the test at the end. It is what lets the race detector and the
// ordering assertions mean something without a Windows machine.
type teFake struct {
	mu         sync.Mutex
	nextHandle teHandle
	ports      map[teHandle]*teFakePort
	owners     map[string]bool // names taken system-wide, by anyone
	calls      []teCreateCall
	events     []string
	violations []string

	createErr      error
	sysexLimit     uint32        // if set, CreatePort fails with sysexErr for a larger maxSysexLength
	sysexErr       error         // what a refused maxSysexLength fails with
	closeGate      chan struct{} // if set, ClosePort blocks until it is closed
	ignoreShutdown bool          // Shutdown fails and leaves GetData blocked: a broken driver
	logMask        uint32
	logCalls       int
	ver, drv       teVersion
	verErr, drvErr error

	teardown chan struct{} // closed at the end of the test: releases anything still blocked
}

type teCreateCall struct {
	Name     string
	MaxSysex uint32
	Flags    uint32
}

type teFakePort struct {
	h    teHandle
	name string

	in     chan []byte // what applications send to the port; GetData hands it out
	errs   chan error  // failures for GetData to report
	stopCh chan struct{}

	shut, closed     bool
	getting, sending int
	pending          []byte // a command that did not fit the caller's buffer
	sent             [][]byte
	attempts         int
	firstBuf         int // the length of the buffer GetData was first given
	sendErr          error
	sendGate         chan struct{} // if set, SendData blocks until it is closed
	sendEntered      chan struct{}
}

func newTEFake(t *testing.T) *teFake {
	f := &teFake{
		ports:    map[teHandle]*teFakePort{},
		owners:   map[string]bool{},
		teardown: make(chan struct{}),
		ver:      teVersion{1, 3, 0, 43, "fake DLL"},
		drv:      teVersion{1, 3, 0, 43, "fake driver"},
	}
	t.Cleanup(func() {
		close(f.teardown)
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, v := range f.violations {
			t.Errorf("DLL rule broken: %s", v)
		}
	})
	return f
}

func (f *teFake) violate(format string, args ...any) {
	f.violations = append(f.violations, fmt.Sprintf(format, args...))
}

func (f *teFake) event(kind, name string) { f.events = append(f.events, kind+":"+name) }

// eventsFor returns the recorded events of one port, as "kind" strings.
func (f *teFake) eventsFor(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, e := range f.events {
		if k, n, _ := strings.Cut(e, ":"); n == name {
			out = append(out, k)
		}
	}
	return out
}

// waitReading blocks until the port's reader goroutine is inside GetData, which
// is where Shutdown is meant to find it.
func (f *teFake) waitReading(t *testing.T, name string) {
	t.Helper()
	winEventually(t, "the reader of "+name+" to enter GetData", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, p := range f.ports {
			if p.name == name && !p.closed {
				return p.getting == 1
			}
		}
		return false
	})
}

func (f *teFake) with(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *teFake) port(name string) *teFakePort {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.ports {
		if p.name == name && !p.closed {
			return p
		}
	}
	return nil
}

// fromApp makes an application send msg to the port.
func (f *teFake) fromApp(name string, msg []byte) { f.port(name).in <- append([]byte(nil), msg...) }

func (f *teFake) sentTo(name string) [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.ports {
		if p.name == name {
			return append([][]byte(nil), p.sent...)
		}
	}
	return nil
}

func (f *teFake) CreatePort(name string, maxSysex, flags uint32) (teHandle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, teCreateCall{name, maxSysex, flags})
	if f.createErr != nil {
		return 0, f.createErr
	}
	if f.sysexLimit != 0 && maxSysex > f.sysexLimit {
		return 0, f.sysexErr
	}
	if f.owners[name] {
		return 0, teErrAlreadyExists
	}
	f.nextHandle++
	p := &teFakePort{
		h: f.nextHandle, name: name,
		in: make(chan []byte, 4096), errs: make(chan error, 4), stopCh: make(chan struct{}),
		sendEntered: make(chan struct{}, 64),
	}
	f.ports[p.h] = p
	f.owners[name] = true
	f.event("create", name)
	return p.h, nil
}

func (f *teFake) ClosePort(h teHandle) {
	f.mu.Lock()
	p := f.ports[h]
	if p == nil || p.closed {
		f.violate("ClosePort on an unknown or already closed handle %d", h)
		f.mu.Unlock()
		return
	}
	f.event("close", p.name)
	if p.getting > 0 {
		f.violate("ClosePort on %q while GetData is inside the DLL", p.name)
	}
	if p.sending > 0 {
		f.violate("ClosePort on %q while SendData is inside the DLL", p.name)
	}
	gate := f.closeGate
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-f.teardown:
		}
	}
	f.mu.Lock()
	p.closed = true
	delete(f.owners, p.name) // ClosePort returns once the name is gone
	f.mu.Unlock()
}

func (f *teFake) SendData(h teHandle, msg []byte) error {
	f.mu.Lock()
	p := f.ports[h]
	if p == nil || p.closed {
		f.violate("SendData on an unknown or closed handle %d", h)
		f.mu.Unlock()
		return teErrInvalidHandle
	}
	if p.shut {
		f.mu.Unlock()
		return teErrInvalidHandle // after Shutdown every call but ClosePort fails
	}
	p.sending++
	p.attempts++
	if p.sending > 1 {
		f.violate("concurrent SendData on %q", p.name)
	}
	gate, serr := p.sendGate, p.sendErr
	f.mu.Unlock()

	select {
	case p.sendEntered <- struct{}{}:
	default:
	}
	if gate != nil {
		select {
		case <-gate:
		case <-f.teardown:
		}
	}
	f.mu.Lock()
	p.sending--
	if serr == nil {
		p.sent = append(p.sent, append([]byte(nil), msg...))
	}
	f.mu.Unlock()
	return serr
}

func (f *teFake) GetData(h teHandle, buf []byte) (int, error) {
	f.mu.Lock()
	p := f.ports[h]
	if p == nil || p.closed {
		f.violate("GetData on an unknown or closed handle %d", h)
		f.mu.Unlock()
		return 0, teErrInvalidHandle
	}
	if p.shut {
		f.mu.Unlock()
		return 0, teErrInvalidHandle
	}
	p.getting++
	if p.getting > 1 {
		f.violate("concurrent GetData on %q", p.name)
	}
	if p.firstBuf == 0 {
		p.firstBuf = len(buf)
	}
	m := p.pending
	p.pending = nil
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		p.getting--
		f.mu.Unlock()
	}()

	if m == nil {
		select {
		case m = <-p.in:
		case err := <-p.errs:
			return 0, err
		case <-p.stopCh:
			f.mu.Lock()
			f.event("get-aborted", p.name)
			f.mu.Unlock()
			return 0, teErrInvalidHandle
		case <-f.teardown:
			return 0, teErrInvalidHandle
		}
	}
	if len(m) > len(buf) {
		f.mu.Lock()
		p.pending = m
		f.mu.Unlock()
		return len(m), teErrInsufficientBuf // the size needed, as the header documents
	}
	return copy(buf, m), nil
}

func (f *teFake) Shutdown(h teHandle) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.ports[h]
	if p == nil || p.closed {
		f.violate("Shutdown on an unknown or closed handle %d", h)
		return teErrInvalidHandle
	}
	f.event("shutdown", p.name)
	if f.ignoreShutdown {
		return teErrInvalidHandle
	}
	if !p.shut {
		p.shut = true
		close(p.stopCh)
	}
	return nil
}

func (f *teFake) Version() (teVersion, error)       { return f.ver, f.verErr }
func (f *teFake) DriverVersion() (teVersion, error) { return f.drv, f.drvErr }

func (f *teFake) Logging(mask uint32) uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	old := f.logMask
	f.logMask = mask
	f.logCalls++
	return old
}

var _ teAPI = (*teFake)(nil)

// ---- helpers ---------------------------------------------------------------------

// winLogCapture is a slog.Handler that keeps what it is given.
type winLogCapture struct {
	mu   sync.Mutex
	recs []winLogRec
}

type winLogRec struct {
	Level slog.Level
	Msg   string
	Attrs map[string]string
}

func (c *winLogCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *winLogCapture) WithAttrs([]slog.Attr) slog.Handler       { return c }
func (c *winLogCapture) WithGroup(string) slog.Handler            { return c }
func (c *winLogCapture) Handle(_ context.Context, r slog.Record) error {
	rec := winLogRec{Level: r.Level, Msg: r.Message, Attrs: map[string]string{}}
	r.Attrs(func(a slog.Attr) bool {
		rec.Attrs[a.Key] = a.Value.String()
		return true
	})
	c.mu.Lock()
	c.recs = append(c.recs, rec)
	c.mu.Unlock()
	return nil
}

// at returns the records of exactly the given level.
func (c *winLogCapture) at(l slog.Level) []winLogRec {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []winLogRec
	for _, r := range c.recs {
		if r.Level == l {
			out = append(out, r)
		}
	}
	return out
}

type winHarness struct {
	t   *testing.T
	f   *teFake
	b   *winBackend
	log *winLogCapture
}

// newWinHarness makes a backend on a fake DLL. Timeouts are short enough for
// the tests of failure paths and long enough not to matter in the others.
func newWinHarness(t *testing.T, cfg winConfig) *winHarness {
	t.Helper()
	if cfg.ReaderStop == 0 {
		cfg.ReaderStop = 5 * time.Second
	}
	if cfg.ClosePort == 0 {
		cfg.ClosePort = 5 * time.Second
	}
	f := newTEFake(t)
	b := winNewBackend(f, cfg)
	h := &winHarness{t: t, f: f, b: b, log: &winLogCapture{}}
	b.SetLogger(slog.New(h.log))
	t.Cleanup(func() { b.Close() })
	return h
}

func (h *winHarness) create(name string) *winPort {
	h.t.Helper()
	p, err := h.b.Create(name)
	if err != nil {
		h.t.Fatalf("Create(%q): %v", name, err)
	}
	wp := p.(*winPort)
	h.f.waitReading(h.t, wp.EffectiveName()) // the fake knows the port by the name the driver was given
	return wp
}

// winQuiet sends a backend's log output nowhere.
func winQuiet(b *winBackend) *winBackend {
	b.SetLogger(slog.New(&winLogCapture{}))
	return b
}

func winEventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// winCollector is a receive handler that remembers what it gets.
type winCollector struct {
	mu   sync.Mutex
	msgs [][]byte
}

func (c *winCollector) handle(b []byte) {
	c.mu.Lock()
	c.msgs = append(c.msgs, b) // deliberately not copied: the port must hand over memory it no longer reuses
	c.mu.Unlock()
}

func (c *winCollector) snapshot() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([][]byte(nil), c.msgs...)
}

func (c *winCollector) count() int { return len(c.snapshot()) }

// winClock is a clock the tests move by hand; every reading also moves it by step.
type winClock struct {
	mu   sync.Mutex
	t    time.Time
	step time.Duration
}

func newWinClock() *winClock { return &winClock{t: time.Unix(1_000_000, 0)} }

func (c *winClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(c.step)
	return c.t
}

func (c *winClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// warnsWith returns the WARN records that carry the attribute key.
func (c *winLogCapture) warnsWith(key string) []winLogRec {
	var out []winLogRec
	for _, r := range c.at(slog.LevelWarn) {
		if _, ok := r.Attrs[key]; ok {
			out = append(out, r)
		}
	}
	return out
}

// ---- creating ports ---------------------------------------------------------------

func TestWinCreate(t *testing.T) {
	h := newWinHarness(t, winConfig{Library: `C:\Windows\System32\teVirtualMIDI64.dll`})
	p := h.create("Digitakt")
	if p.Name() != "Digitakt" || p.EffectiveName() != "Digitakt" {
		t.Errorf("Name %q, EffectiveName %q", p.Name(), p.EffectiveName())
	}
	if got := h.f.calls; len(got) != 1 || got[0].Name != "Digitakt" {
		t.Fatalf("driver calls %+v, want one CreatePort(Digitakt)", got)
	}
	c := h.f.calls[0]
	// The most the driver allows (0xffff0 = 1048560), not the SDK sample's 65535: the
	// driver drops, without a word, any SysEx an application sends that is longer
	// than this, and the bridge carries SysEx patch dumps in both directions.
	if c.MaxSysex != 0xffff0 {
		t.Errorf("maxSysexLength = %d, want the driver's maximum 1048560", c.MaxSysex)
	}
	// The receive buffer holds a command of that size (plus headroom) in one go.
	fp := h.f.port("Digitakt")
	h.f.with(func() {
		if got := fp.firstBuf; got != 0xffff0+teGetHeadroom {
			t.Errorf("GetData was given a %d byte buffer, want %d", got, 0xffff0+teGetHeadroom)
		}
	})
	// PARSE_RX on, PARSE_TX off, and neither INSTANTIATE_RX_ONLY (4) nor
	// INSTANTIATE_TX_ONLY (8): a bidirectional port, parsed on receive only.
	if c.Flags != 1 {
		t.Errorf("flags = %d, want 1 (PARSE_RX only)", c.Flags)
	}
	if s := p.Stats(); s != (Stats{}) {
		t.Errorf("Stats = %+v, want zero", s)
	}
}

// Versions are logged once, at INFO, the first time a port is created.
func TestWinInfoIsLoggedOnce(t *testing.T) {
	h := newWinHarness(t, winConfig{Library: `C:\Windows\System32\teVirtualMIDI64.dll`})
	for _, n := range []string{"One", "Two", "Three"} {
		h.create(n)
	}
	infos := h.log.at(slog.LevelInfo)
	if len(infos) != 1 {
		t.Fatalf("%d INFO lines, want 1", len(infos))
	}
	d := infos[0].Attrs["details"]
	for _, want := range []string{"DLL 1.3.0.43 (fake DLL)", "driver 1.3.0.43 (fake driver)", `C:\Windows\System32\teVirtualMIDI64.dll`, "1048560"} {
		if !strings.Contains(d, want) {
			t.Errorf("INFO details %q lack %q", d, want)
		}
	}
	if h.b.Info() != d {
		t.Errorf("Info() = %q, logged %q", h.b.Info(), d)
	}
}

func TestWinInfoWhenVersionsAreUnavailable(t *testing.T) {
	f := newTEFake(t)
	f.verErr, f.drvErr = errors.New("no version"), errors.New("no driver")
	info := winQuiet(winNewBackend(f, winConfig{})).Info()
	for _, want := range []string{"DLL unknown (no version)", "driver unknown (no driver)", "loaded from unknown"} {
		if !strings.Contains(info, want) {
			t.Errorf("Info() = %q, lacks %q", info, want)
		}
	}
}

func TestWinLoggingMask(t *testing.T) {
	f := newTEFake(t)
	winNewBackend(f, winConfig{})
	if f.logCalls != 0 {
		t.Error("the DLL's logging was touched although none was asked for")
	}
	winNewBackend(f, winConfig{LogMask: teLogMisc | teLogTX})
	if f.logMask != 5 {
		t.Errorf("logging mask = %d, want 5", f.logMask)
	}
}

func TestWinMaxSysex(t *testing.T) {
	old := teMaxSysexLength
	t.Cleanup(func() { teMaxSysexLength = old })
	teMaxSysexLength = 1000

	f := newTEFake(t)
	b := winQuiet(winNewBackend(f, winConfig{}))
	if _, err := b.Create("From var"); err != nil {
		t.Fatal(err)
	}
	b2 := winQuiet(winNewBackend(f, winConfig{MaxSysex: 4000}))
	if _, err := b2.Create("From config"); err != nil {
		t.Fatal(err)
	}
	if f.calls[0].MaxSysex != 1000 || f.calls[1].MaxSysex != 4000 {
		t.Errorf("maxSysexLength given to the driver: %d and %d, want 1000 and 4000", f.calls[0].MaxSysex, f.calls[1].MaxSysex)
	}
	b.Close()
	b2.Close()
}

// The default maxSysexLength is the driver's maximum, but it has never been tried
// on the real driver: a refusal must not fail every port. The next smaller value
// the vendor itself uses is tried instead, the one that works is remembered for
// the ports that follow and reported, and the receive buffer is sized by it.
func TestWinCreateFallsBackWhenTheDriverRefusesTheSysexLimit(t *testing.T) {
	tests := []struct {
		name      string
		limit     uint32 // the largest maxSysexLength the fake driver accepts
		code      teErrno
		wantCalls []uint32
	}{
		{"accepted", teMaxSysexLimit, teErrBadArguments, []uint32{0xffff0}},
		{"legacy default", 0x1fffe, teErrBadArguments, []uint32{0xffff0, 0x1fffe}},
		{"SDK sample value, invalid parameter", 65535, teErrInvalidParameter, []uint32{0xffff0, 0x1fffe, 65535}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newWinHarness(t, winConfig{})
			h.f.sysexLimit, h.f.sysexErr = tc.limit, tc.code
			p := h.create("First")
			var got []uint32
			for _, c := range h.f.calls {
				got = append(got, c.MaxSysex)
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.wantCalls) {
				t.Fatalf("maxSysexLength offered to the driver: %v, want %v", got, tc.wantCalls)
			}
			used := tc.wantCalls[len(tc.wantCalls)-1]
			fp := h.f.port("First")
			h.f.with(func() {
				if fp.firstBuf != int(used)+teGetHeadroom {
					t.Errorf("receive buffer is %d bytes, want %d for the value that worked", fp.firstBuf, int(used)+teGetHeadroom)
				}
			})
			warns := h.log.at(slog.LevelWarn)
			if used == teMaxSysexLimit {
				if len(warns) != 0 {
					t.Errorf("warnings %v for a driver that accepts the default", warns)
				}
			} else if len(warns) != 1 || warns[0].Attrs["using"] != fmt.Sprint(used) ||
				!strings.Contains(warns[0].Attrs["refused"], fmt.Sprint(tc.wantCalls[0])) || !strings.Contains(warns[0].Msg, "dropped") {
				t.Errorf("warnings %+v, want one that names the value that works (%d) and the ones refused", warns, used)
			}
			if !strings.HasSuffix(h.b.Info(), fmt.Sprintf("receives SysEx up to %d bytes", used)) {
				t.Errorf("Info() = %q, want it to give the limit in force, %d", h.b.Info(), used)
			}

			// The next port starts from the value that worked, without asking again.
			n := len(h.f.calls)
			h.create("Second")
			if len(h.f.calls) != n+1 || h.f.calls[n].MaxSysex != used {
				t.Errorf("second port: calls %v, want one with %d", h.f.calls[n:], used)
			}
			if len(h.log.at(slog.LevelWarn)) != len(warns) {
				t.Errorf("the fallback was reported again for the second port")
			}
			_ = p
		})
	}
}

// If nothing the driver is offered is accepted the cause is not the SysEx size:
// the error says what was tried and the next port starts from the top again.
func TestWinCreateSysexFallbackExhausted(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	h.f.sysexLimit, h.f.sysexErr = 100, teErrBadArguments
	_, err := h.b.Create("Hopeless")
	if err == nil {
		t.Fatal("Create succeeded")
	}
	for _, w := range []string{"ERROR_BAD_ARGUMENTS (160)", "maxSysexLength tried: [1048560 131070 65535]"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q lacks %q", err, w)
		}
	}
	if len(h.f.calls) != 3 {
		t.Errorf("%d calls to the driver, want 3 (one per value)", len(h.f.calls))
	}
	h.f.with(func() { h.f.sysexLimit = 0 })
	h.create("Fine")
	if got := h.f.calls[len(h.f.calls)-1].MaxSysex; got != teMaxSysexLimit {
		t.Errorf("after the failure the next port was offered %d: nothing should have been remembered", got)
	}
}

// Errors that are not a refusal of the arguments are not answered with a smaller
// limit, and neither is a refusal once the limit has made a port: then it is
// something else.
func TestWinCreateSysexFallbackOnlyForRefusals(t *testing.T) {
	t.Run("other errors", func(t *testing.T) {
		h := newWinHarness(t, winConfig{})
		h.f.createErr = teErrTooManySess
		h.b.Create("X")
		if len(h.f.calls) != 1 {
			t.Errorf("%d calls to the driver, want 1", len(h.f.calls))
		}
	})
	t.Run("confirmed value", func(t *testing.T) {
		h := newWinHarness(t, winConfig{})
		h.create("Works")
		n := len(h.f.calls)
		h.f.with(func() { h.f.createErr = teErrBadArguments })
		if _, err := h.b.Create("Later"); err == nil {
			t.Fatal("Create succeeded")
		}
		if len(h.f.calls) != n+1 {
			t.Errorf("%d calls to the driver after the first port, want 1: the value is known to work", len(h.f.calls)-n)
		}
	})
}

// A value the user asked for with EMMTERM_TEVIRTUALMIDI_MAX_SYSEX takes effect as
// given: no quiet substitution, and a refusal is an error that says which setting
// to change.
func TestWinCreateWithAChosenSysexLimit(t *testing.T) {
	cfg, err := winConfigFromEnv(func(k string) string {
		if k == teMaxSysexEnv {
			return "200000"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Run("accepted", func(t *testing.T) {
		h := newWinHarness(t, cfg)
		h.create("Chosen")
		if len(h.f.calls) != 1 || h.f.calls[0].MaxSysex != 200000 {
			t.Errorf("calls %v, want one with 200000", h.f.calls)
		}
		if !strings.HasSuffix(h.b.Info(), "receives SysEx up to 200000 bytes") {
			t.Errorf("Info() = %q", h.b.Info())
		}
	})
	t.Run("refused", func(t *testing.T) {
		h := newWinHarness(t, cfg)
		h.f.sysexLimit, h.f.sysexErr = 100000, teErrBadArguments
		_, err := h.b.Create("Chosen")
		if err == nil {
			t.Fatal("Create succeeded with a different value than the one asked for")
		}
		for _, w := range []string{teMaxSysexEnv, "200000", "ERROR_BAD_ARGUMENTS (160)"} {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("error %q lacks %q", err, w)
			}
		}
		if len(h.f.calls) != 1 {
			t.Errorf("%d calls to the driver, want 1: a chosen value is not negotiated", len(h.f.calls))
		}
	})
}

// On Windows on ARM64 the x64 build runs under emulation and there is no driver to
// install: a missing driver says so instead of advising to install loopMIDI.
func TestWinCreateOnEmulatedARM64(t *testing.T) {
	for _, code := range []teErrno{teErrPathNotFound, teErrModNotFound} {
		t.Run(code.Error(), func(t *testing.T) {
			h := newWinHarness(t, winConfig{EmulatedARM64: true})
			h.f.createErr = code
			_, err := h.b.Create("X")
			if err == nil || !errors.Is(err, teErrDriverMissing) {
				t.Fatalf("Create = %v, want a missing driver", err)
			}
			var en teErrno
			if !errors.As(err, &en) || en != code {
				t.Errorf("the Windows error code is not reachable: %v", err)
			}
			for _, w := range []string{`"X"`, "emulation", "Windows on ARM64", "no ARM64 build", "will not help", code.Error()} {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
			if strings.Contains(err.Error(), "install or repair") {
				t.Errorf("error %q still advises to install the driver", err)
			}
		})
	}
	t.Run("other errors are not blamed on the platform", func(t *testing.T) {
		h := newWinHarness(t, winConfig{EmulatedARM64: true})
		h.f.createErr = teErrAlreadyExists
		_, err := h.b.Create("X")
		if !errors.Is(err, ErrDuplicate) || strings.Contains(err.Error(), "ARM64") {
			t.Errorf("Create = %v", err)
		}
	})
	t.Run("elsewhere the advice stays", func(t *testing.T) {
		h := newWinHarness(t, winConfig{})
		h.f.createErr = teErrPathNotFound
		_, err := h.b.Create("X")
		if err == nil || !strings.Contains(err.Error(), "install or repair loopMIDI or rtpMIDI") || strings.Contains(err.Error(), "ARM64") {
			t.Errorf("Create = %v", err)
		}
	})
}

// Every name the bridge must carry exactly reaches the driver exactly, except
// for the forbidden characters.
func TestWinCreateMatrixNames(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	for _, n := range namematrix.Names {
		p := h.create(n)
		if p.Name() != n {
			t.Errorf("Name() = %q, want %q", p.Name(), n)
		}
		want := winEffectiveName(n).Effective
		if !strings.ContainsAny(n, winForbiddenChars) && want != n {
			t.Fatalf("policy changed %q", n)
		}
		if p.EffectiveName() != want {
			t.Errorf("EffectiveName() = %q, want %q", p.EffectiveName(), want)
		}
	}
	if len(h.f.calls) != len(namematrix.Names) {
		t.Fatalf("%d driver calls for %d names", len(h.f.calls), len(namematrix.Names))
	}
	for i, n := range namematrix.Names {
		got := h.f.calls[i].Name
		if want := winEffectiveName(n).Effective; got != want || !bytes.Equal([]byte(got), []byte(want)) {
			t.Errorf("driver was given % x for %q, want % x", got, n, want)
		}
		if !strings.ContainsAny(n, winForbiddenChars) && got != n {
			t.Errorf("driver was given %q for %q, which has nothing the driver forbids", got, n)
		}
	}
}

func TestWinCreateWarnings(t *testing.T) {
	long := strings.Repeat("L", 40)
	tests := []struct {
		name         string
		in           string
		wantReplaced bool
		wantLong     bool
	}{
		{"plain", "Digitakt", false, false},
		{"NFD, emoji: not forbidden, short", "Mu\u0308ller \U0001F3B9", false, false},
		{"slash", "Test I/O Port", true, false},
		{"long", long, false, true},
		{"long and forbidden", long + "/x", true, true},
		{"31 units exactly", strings.Repeat("a", 31), false, false},
		{"emoji pushes it over", strings.Repeat("a", 30) + "\U0001F3B9", false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newWinHarness(t, winConfig{})
			h.create(tc.in)
			var replaced, longW []winLogRec
			for _, r := range h.log.at(slog.LevelWarn) {
				if _, ok := r.Attrs["replaced"]; ok {
					replaced = append(replaced, r)
				}
				if _, ok := r.Attrs["legacy_name"]; ok && r.Attrs["units"] != "" {
					longW = append(longW, r)
				}
			}
			if got := len(h.log.at(slog.LevelWarn)); got != len(replaced)+len(longW) {
				t.Errorf("%d warnings, of which %d replaced and %d long: some warning is of an unknown kind", got, len(replaced), len(longW))
			}
			wn := winEffectiveName(tc.in)
			if (len(replaced) == 1) != tc.wantReplaced || len(replaced) > 1 {
				t.Fatalf("%d replacement warnings, want one: %v", len(replaced), tc.wantReplaced)
			}
			if tc.wantReplaced {
				r := replaced[0]
				if r.Attrs["name"] != tc.in || r.Attrs["effective"] != wn.Effective {
					t.Errorf("warning names %q -> %q, want %q -> %q", r.Attrs["name"], r.Attrs["effective"], tc.in, wn.Effective)
				}
			}
			if (len(longW) == 1) != tc.wantLong || len(longW) > 1 {
				t.Fatalf("%d legacy-length warnings, want one: %v", len(longW), tc.wantLong)
			}
			if tc.wantLong {
				r := longW[0]
				if r.Attrs["name"] != tc.in || r.Attrs["legacy_name"] != wn.Legacy || r.Attrs["units"] != fmt.Sprint(wn.Units) {
					t.Errorf("warning attrs %v, want name %q legacy_name %q units %d", r.Attrs, tc.in, wn.Legacy, wn.Units)
				}
			}
		})
	}
}

func TestWinCreateRejectsBadNames(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	for _, bad := range []string{"", "nul\x00byte", "bad\xffutf8"} {
		if _, err := h.b.Create(bad); err == nil {
			t.Errorf("Create(%q) succeeded, want an error", bad)
		}
	}
	if len(h.f.calls) != 0 {
		t.Errorf("the driver was asked to create %v", h.f.calls)
	}
}

func TestWinCreateDuplicates(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	p := h.create("Twice")
	if _, err := h.b.Create("Twice"); !errors.Is(err, ErrDuplicate) {
		t.Errorf("second Create = %v, want ErrDuplicate", err)
	}
	if len(h.f.calls) != 1 {
		t.Errorf("the driver was asked %d times, want once", len(h.f.calls))
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.b.Create("Twice"); err != nil {
		t.Errorf("Create after Close: %v", err)
	}
}

// Replacing a forbidden character can make two names one. The driver would
// refuse the second; the error says why, and says it about the right name: the
// altered one is not always the one being created (it was the other way round in
// the first version, which blamed the new name's characters in every case).
func TestWinCreateNamesThatBecomeOne(t *testing.T) {
	tests := []struct {
		name          string
		first, second string
		want          []string // the error must contain all of these
		wantNot       []string // ... and none of these
	}{
		{
			name: "the new name is altered", first: "Synth a-b", second: "Synth a/b",
			want:    []string{`creating "Synth a/b"`, "forbids some of its characters", `"Synth a-b"`},
			wantNot: []string{"had characters the driver forbids replaced"},
		},
		{
			// The new name has no forbidden characters: the message must not say it has.
			name: "the existing port is the altered one", first: "Synth a/b", second: "Synth a-b",
			want:    []string{`creating "Synth a-b"`, `existing port "Synth a/b"`, "had characters the driver forbids replaced", `driver name "Synth a-b"`, "created first"},
			wantNot: []string{"forbids some of its characters"},
		},
		{
			name: "both are altered", first: "Synth a/b", second: "Synth a:b",
			want:    []string{`creating "Synth a:b"`, `"Synth a-b"`, `existing port "Synth a/b"`, "same replacement"},
			wantNot: []string{"had characters the driver forbids replaced"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newWinHarness(t, winConfig{})
			h.create(tc.first)
			_, err := h.b.Create(tc.second)
			if !errors.Is(err, ErrDuplicate) {
				t.Fatalf("Create = %v, want ErrDuplicate", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not mention %s", err, w)
				}
			}
			for _, w := range tc.wantNot {
				if strings.Contains(err.Error(), w) {
					t.Errorf("error %q says %s, which is not true here", err, w)
				}
			}
			if len(h.f.calls) != 1 {
				t.Errorf("the driver was asked %d times, want only for the first", len(h.f.calls))
			}
		})
	}
}

// The port that exists is not closed to make room for a later name that could be
// carried exactly: it may be in use. Which of the two names gets the driver name
// is decided by order, and the error says so.
func TestWinCreateAnExactNameDoesNotEvictAnAlteredOne(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	first := h.create("Synth a/b")
	if _, err := h.b.Create("Synth a-b"); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("Create = %v, want ErrDuplicate", err)
	}
	if got := h.f.eventsFor("Synth a-b"); fmt.Sprint(got) != fmt.Sprint([]string{"create"}) {
		t.Errorf("calls to the driver about the contested name: %v, want only the creation of the first port", got)
	}
	if err := first.Emit([]byte{0x90, 0x3C, 0x7F}); err != nil {
		t.Errorf("the existing port was disturbed: %v", err)
	}
	// Once the first is closed, the exact name can have the driver name.
	first.Close()
	if _, err := h.b.Create("Synth a-b"); err != nil {
		t.Errorf("Create after Close: %v", err)
	}
}

// Names that differ only beyond the 31 units WinMM shows are created, but the
// owner is told they cannot be told apart there.
func TestWinCreateNamesThatLookAlikeToWinMM(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	a := strings.Repeat("q", 31) + "-one"
	b := strings.Repeat("q", 31) + "-two"
	h.create(a)
	h.create(b)
	var got []winLogRec
	for _, r := range h.log.at(slog.LevelWarn) {
		if _, ok := r.Attrs["also"]; ok {
			got = append(got, r)
		}
	}
	if len(got) != 1 {
		t.Fatalf("%d look-alike warnings, want 1 (%v)", len(got), h.log.at(slog.LevelWarn))
	}
	if r := got[0]; r.Attrs["name"] != b || r.Attrs["also"] != a || r.Attrs["legacy_name"] != strings.Repeat("q", 31) {
		t.Errorf("warning attrs %v", r.Attrs)
	}
}

func TestWinCreateDriverErrors(t *testing.T) {
	long := strings.Repeat("n", 50)
	tests := []struct {
		name       string
		port       string
		err        error
		isDup      bool
		isMissing  bool
		wantInText []string
	}{
		{"already exists", "X", teErrAlreadyExists, true, false, []string{"already exists", "rtpMIDI", "ERROR_ALREADY_EXISTS (183)"}},
		{"alias exists", "X", teErrAliasExists, true, false, []string{"already exists", "ERROR_ALIAS_EXISTS (1379)"}},
		{"already exists, long name", long, teErrAlreadyExists, true, false, []string{"50 UTF-16 code units", "first 31"}},
		{"too many ports", "X", teErrTooManySess, false, false, []string{"256", "rtpMIDI", "ERROR_TOO_MANY_SESS (69)"}},
		{"revision mismatch", "X", teErrRevisionMismatch, false, false, []string{"different versions", "loopMIDI or rtpMIDI", "ERROR_REVISION_MISMATCH (1306)"}},
		{"invalid name", "X", teErrInvalidName, false, false, []string{"rejected the port name", "ERROR_INVALID_NAME (123)"}},
		{"invalid name, long", long, teErrInvalidName, false, false, []string{"50 UTF-16 code units", "over 31"}},
		{"driver missing: path not found", "X", teErrPathNotFound, false, true, []string{"not installed", "ERROR_PATH_NOT_FOUND (3)"}},
		{"driver missing: module not found", "X", teErrModNotFound, false, true, []string{"not installed", "ERROR_MOD_NOT_FOUND (126)"}},
		{"too old windows", "X", teErrOldWinVersion, false, false, []string{"too old", "ERROR_OLD_WIN_VERSION (1150)"}},
		{"unsupported call", "X", teErrInvalidFunction, false, false, []string{"too old", "ERROR_INVALID_FUNCTION (1)"}},
		{"bad arguments", "X", teErrBadArguments, false, false, []string{"arguments", "ERROR_BAD_ARGUMENTS (160)"}},
		{"invalid parameter", "X", teErrInvalidParameter, false, false, []string{"arguments", "ERROR_INVALID_PARAMETER (87)"}},
		{"unknown code", "X", teErrno(31337), false, false, []string{"Windows error 31337"}},
		{"no code at all", "X", teErrno(0), false, false, []string{"without a Windows error code"}},
		{"not a Windows error", "X", errors.New("something else"), false, false, []string{"something else"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newWinHarness(t, winConfig{})
			h.f.createErr = tc.err
			_, err := h.b.Create(tc.port)
			if err == nil {
				t.Fatal("Create succeeded")
			}
			if got := errors.Is(err, ErrDuplicate); got != tc.isDup {
				t.Errorf("errors.Is(ErrDuplicate) = %v, want %v: %v", got, tc.isDup, err)
			}
			if got := errors.Is(err, teErrDriverMissing); got != tc.isMissing {
				t.Errorf("errors.Is(driver missing) = %v, want %v: %v", got, tc.isMissing, err)
			}
			var en teErrno
			if want, ok := tc.err.(teErrno); ok && (!errors.As(err, &en) || en != want) {
				t.Errorf("the Windows error code is not reachable: %v", err)
			}
			for _, w := range tc.wantInText {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
			if !strings.Contains(err.Error(), fmt.Sprintf("%q", tc.port)) {
				t.Errorf("error %q does not name the port", err)
			}
			// A failed Create leaves no trace: the name can be tried again.
			h.f.with(func() { h.f.createErr = nil })
			if _, err := h.b.Create(tc.port); err != nil {
				t.Errorf("Create after the failure cleared: %v", err)
			}
		})
	}
}

// A name that another application owns is refused by the driver, whatever this
// backend knows.
func TestWinCreateNameOwnedElsewhere(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	h.f.owners["loopMIDI Port"] = true
	if _, err := h.b.Create("loopMIDI Port"); !errors.Is(err, ErrDuplicate) {
		t.Errorf("Create = %v, want ErrDuplicate", err)
	}
}

func TestTEError(t *testing.T) {
	base := errors.New("boom")
	err := teError("op", base)
	if !errors.Is(err, base) || !strings.Contains(err.Error(), "op") {
		t.Errorf("a non-Windows error must stay reachable and name the operation: %v", err)
	}
	if got := teErrno(122).Error(); got != "ERROR_INSUFFICIENT_BUFFER (122)" {
		t.Errorf("teErrno(122) = %q", got)
	}
}

// BOOL is 32 bits. Only the low half of the register means anything.
func TestTEBool(t *testing.T) {
	if bits.UintSize < 64 {
		t.Skip("needs a 64-bit uintptr")
	}
	hi := uint64(1) << 32
	tests := []struct {
		name string
		r    uint64
		want bool
	}{
		{"zero", 0, false},
		{"one", 1, true},
		{"TRUE as the API says", 1, true},
		{"any non-zero BOOL", 0xFFFFFFFF, true},
		{"garbage above a zero BOOL is still FALSE", hi, false},
		{"garbage above a zero BOOL, more of it", 0xDEADBEEF00000000, false},
		{"garbage above a TRUE BOOL is still TRUE", hi | 1, true},
	}
	for _, tc := range tests {
		if got := teBool(uintptr(tc.r)); got != tc.want {
			t.Errorf("%s: teBool(%#x) = %v, want %v", tc.name, tc.r, got, tc.want)
		}
	}
}

// ---- sending ----------------------------------------------------------------------

func TestWinEmit(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	p := h.create("Emitter")
	emit := func(s string) {
		t.Helper()
		if err := p.Emit(winHex(t, s)); err != nil {
			t.Fatalf("Emit(%s): %v", s, err)
		}
	}
	emit("90 3C 7F 80 3C 00") // two commands in one Emit: two calls to the driver
	emit("F0 43 12")          // a SysEx message in three pieces: one call
	emit("00 01 02")
	emit("F8") // realtime in between goes out at once, on its own
	emit("03 F7")
	emit("")
	emit("C0 05")

	var got []string
	for _, m := range h.f.sentTo("Emitter") {
		got = append(got, fmt.Sprintf("%X", m))
	}
	want := []string{"903C7F", "803C00", "F8", "F04312000102" + "03F7", "C005"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("driver received %v, want %v", got, want)
	}
}

func TestWinEmitErrors(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	p := h.create("Failing")
	fp := h.f.port("Failing")
	h.f.with(func() { fp.sendErr = teErrInvalidHandle })

	err := p.Emit(winHex(t, "90 3C 7F 80 3C 00"))
	if err == nil {
		t.Fatal("Emit succeeded")
	}
	for _, w := range []string{`"Failing"`, "ERROR_INVALID_HANDLE (6)", "not enabled"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q lacks %q", err, w)
		}
	}
	h.f.with(func() {
		if fp.attempts != 2 {
			t.Errorf("the driver was asked %d times, want both commands tried", fp.attempts)
		}
	})
}

// Bytes that belong to no command are dropped, and mentioned in a warning: the
// first at once, then at most one per interval, with the number dropped since the
// last. (Before, the first drop used up the one warning a port ever got, and the
// rest went to debug level.)
func TestWinEmitDroppedBytesAreLoggedAtMostOncePerInterval(t *testing.T) {
	clk := newWinClock()
	h := newWinHarness(t, winConfig{Now: clk.Now, DropLogEvery: 10 * time.Second})
	p := h.create("Noisy")
	stray := func() {
		t.Helper()
		// Two undefined status bytes: always dropped, whatever came before (data bytes
		// would be taken for running status after a note).
		if err := p.Emit([]byte{0xF9, 0xFD}); err != nil {
			t.Fatal(err)
		}
	}
	dropped := func() (out []string) {
		for _, r := range h.log.warnsWith("dropped") {
			if r.Attrs["name"] != "Noisy" {
				t.Errorf("warning %+v does not name the port", r)
			}
			out = append(out, r.Attrs["dropped"])
		}
		return out
	}
	check := func(when string, want ...string) {
		t.Helper()
		if got := dropped(); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: warnings about %v dropped bytes, want %v", when, got, want)
		}
	}

	stray()
	check("the first drop is reported at once", "2")
	clk.Advance(time.Second)
	stray()
	clk.Advance(8 * time.Second) // 9 s after the warning
	stray()
	check("within the interval, nothing more", "2")
	if n := len(h.log.at(slog.LevelDebug)); n != 2 {
		t.Errorf("%d debug lines, want the 2 repeats", n)
	}
	clk.Advance(time.Second) // 10 s
	stray()
	check("after the interval, with the count since the last line", "2", "6")

	// Pending drops are also reported by an Emit that drops nothing, once the
	// interval is over, so that they do not wait for the next stray byte.
	clk.Advance(time.Second)
	stray() // suppressed: 1 s after the last line
	clk.Advance(20 * time.Second)
	if err := p.Emit(winHex(t, "90 3C 7F")); err != nil {
		t.Fatal(err)
	}
	check("an Emit that drops nothing", "2", "6", "2")
	if n := len(h.f.sentTo("Noisy")); n != 1 {
		t.Errorf("%d messages reached the driver, want the one note", n)
	}

	// And at Close, whatever the interval says.
	clk.Advance(time.Second)
	stray()
	stray()
	check("still within the interval", "2", "6", "2")
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	check("at Close", "2", "6", "2", "4")
}

// A SysEx message over the driver's limit for one call is dropped as a whole. It
// must stay visible: a stray byte earlier in the session must not have used up the
// warning for it (the old code gave a port one warning for every kind of drop,
// and then said nothing at the default log level).
func TestWinEmitOversizeSysexIsWarnedAbout(t *testing.T) {
	clk := newWinClock()
	h := newWinHarness(t, winConfig{Now: clk.Now})
	p := h.create("Dump")
	p.framer.maxSysex = 64 // the real limit is 512 KiB; the same code, a smaller number

	if err := p.Emit([]byte{0xF9}); err != nil { // stray: its warning is used up
		t.Fatal(err)
	}
	if n := len(h.log.warnsWith("dropped")); n != 1 {
		t.Fatalf("%d stray-byte warnings, want 1", n)
	}
	big := append(append([]byte{0xF0}, bytes.Repeat([]byte{0x11}, 100)...), 0xF7)
	clk.Advance(time.Second)
	if err := p.Emit(big); err != nil {
		t.Fatal(err)
	}
	if err := p.Emit(winHex(t, "90 3C 7F")); err != nil { // the stream is back in step
		t.Fatal(err)
	}
	if got := h.f.sentTo("Dump"); len(got) != 1 || !bytes.Equal(got[0], winHex(t, "90 3C 7F")) {
		t.Errorf("driver received %x, want only the note", got)
	}
	w := h.log.warnsWith("messages")
	if len(w) != 1 || w[0].Attrs["name"] != "Dump" || w[0].Attrs["messages"] != "1" || w[0].Attrs["limit"] != fmt.Sprint(winMaxSysex) ||
		!strings.Contains(w[0].Msg, "SysEx") {
		t.Fatalf("warnings about dropped SysEx messages: %+v, want one naming the port and the limit", w)
	}

	// A second one within the interval is held back, but not lost: it comes with
	// the next report, at Close at the latest.
	clk.Advance(time.Second)
	for i := 0; i < 2; i++ {
		if err := p.Emit(big); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(h.log.warnsWith("messages")); n != 1 {
		t.Errorf("%d warnings about dropped SysEx, want the rate limit to hold the others back", n)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	w = h.log.warnsWith("messages")
	if len(w) != 2 || w[1].Attrs["messages"] != "2" {
		t.Errorf("warnings about dropped SysEx: %+v, want a second one for the 2 held back", w)
	}
}

// Several goroutines may emit at once (the engine does not promise otherwise);
// the DLL allows one SendData at a time per port, and the fake fails the test if
// it ever sees two.
func TestWinEmitConcurrent(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	p := h.create("Busy")
	const workers, per = 8, 200
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < per; i++ {
				if err := p.Emit([]byte{0x90, 0x3C, 0x7F, 0xF8, 0x80, 0x3C, 0x00}); err != nil {
					t.Errorf("Emit: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if got, want := len(h.f.sentTo("Busy")), workers*per*3; got != want {
		t.Errorf("driver received %d messages, want %d", got, want)
	}
}

// ---- receiving --------------------------------------------------------------------

func TestWinReceive(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	p := h.create("Receiver")

	// Before a handler is set, what arrives is discarded and counted.
	h.f.fromApp("Receiver", winHex(t, "90 3C 7F"))
	winEventually(t, "the early message to be counted", func() bool { return p.Stats().RxDropped == 1 })

	var c winCollector
	p.OnReceive(c.handle)
	const n = 1000
	for i := 0; i < n; i++ {
		h.f.fromApp("Receiver", []byte{0xB0, 7, byte(i % 128)})
	}
	winEventually(t, "all messages", func() bool { return c.count() == n })

	for i, m := range c.snapshot() {
		if want := []byte{0xB0, 7, byte(i % 128)}; !bytes.Equal(m, want) {
			t.Fatalf("message %d = % x, want % x: lost, reordered or overwritten by a later read", i, m, want)
		}
	}
	if d := p.Stats().RxDropped; d != 1 {
		t.Errorf("RxDropped = %d, want only the early message", d)
	}

	p.OnReceive(nil)
	h.f.fromApp("Receiver", winHex(t, "90 3C 7F"))
	winEventually(t, "the message after OnReceive(nil) to be counted", func() bool { return p.Stats().RxDropped == 2 })
}

func TestWinReceiveSysex(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	p := h.create("Dump")
	var c winCollector
	p.OnReceive(c.handle)
	// The largest message the driver passes on by default: maxSysexLength bytes,
	// 1 MiB less 16, which is well past the 64 KiB the SDK's samples use.
	big := append(append([]byte{0xF0}, bytes.Repeat([]byte{0x2A}, teMaxSysexLimit-2)...), 0xF7)
	h.f.fromApp("Dump", big)
	winEventually(t, "the SysEx message", func() bool { return c.count() == 1 })
	if got := c.snapshot()[0]; !bytes.Equal(got, big) {
		t.Errorf("received %d bytes, want the %d byte message intact", len(got), len(big))
	}
}

// If the driver reports that a command does not fit, the reader asks again with
// a buffer of the size it named; the command is not lost.
func TestWinReceiveGrowsTheBuffer(t *testing.T) {
	h := newWinHarness(t, winConfig{MaxSysex: 2}) // a buffer of 2+16 bytes
	p := h.create("Growing")
	var c winCollector
	p.OnReceive(c.handle)
	big := append(append([]byte{0xF0}, bytes.Repeat([]byte{0x11}, 1000)...), 0xF7)
	h.f.fromApp("Growing", big)
	h.f.fromApp("Growing", winHex(t, "90 3C 7F"))
	winEventually(t, "both messages", func() bool { return c.count() == 2 })
	got := c.snapshot()
	if !bytes.Equal(got[0], big) || !bytes.Equal(got[1], winHex(t, "90 3C 7F")) {
		t.Errorf("received %d and %d bytes: the large command was lost or mangled", len(got[0]), len(got[1]))
	}
	if n := len(h.log.at(slog.LevelWarn)); n != 0 {
		t.Errorf("%d warnings for something that is handled", n)
	}
}

// A command that wants an absurd buffer is a driver fault, not a reason to
// allocate gigabytes: the reader gives up and says so.
func TestWinReceiveRefusesAbsurdBuffers(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	p := h.create("Absurd")
	h.f.fromApp("Absurd", make([]byte, 2*teMaxGetBuffer))
	winEventually(t, "the reader to give up", func() bool { return len(h.log.at(slog.LevelWarn)) == 1 })
	if w := h.log.at(slog.LevelWarn)[0]; w.Attrs["name"] != "Absurd" || !strings.Contains(w.Msg, "died") {
		t.Errorf("warning %+v", w)
	}
	select {
	case <-p.readerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the reader is still running")
	}
	// The engine is told, and why.
	select {
	case <-p.Done():
	default:
		t.Fatal("Done is not closed although the reader gave up")
	}
	if err := p.Err(); err == nil || !strings.Contains(err.Error(), "more than the") {
		t.Errorf("Err = %v, want the buffer size explained", err)
	}
}

// A buffer growth that stays within what the driver can pass on is not a failure.
func TestWinReceiveBufferGrowthDoesNotKillThePort(t *testing.T) {
	h := newWinHarness(t, winConfig{MaxSysex: 2})
	p := h.create("Growing again")
	var c winCollector
	p.OnReceive(c.handle)
	h.f.fromApp("Growing again", make([]byte, teMaxGetBuffer)) // as large as it gets
	h.f.fromApp("Growing again", winHex(t, "90 3C 7F"))
	winEventually(t, "both messages", func() bool { return c.count() == 2 })
	if p.Err() != nil {
		t.Errorf("Err = %v", p.Err())
	}
}

// The handler may be slow: commands queue up, and once the queue and the grace
// period are used up the driver is not stalled forever: they are dropped and
// counted. What is delivered stays in order.
func TestWinReceiveBackPressure(t *testing.T) {
	h := newWinHarness(t, winConfig{RxQueue: 2, RxGrace: 10 * time.Millisecond})
	p := h.create("Slow")
	gate := make(chan struct{})
	var c winCollector
	p.OnReceive(func(b []byte) {
		<-gate
		c.handle(b)
	})
	const n = 30
	for i := 0; i < n; i++ {
		h.f.fromApp("Slow", []byte{0xB0, 1, byte(i)})
	}
	winEventually(t, "drops to be counted", func() bool { return p.Stats().RxDropped > 0 })
	close(gate)
	winEventually(t, "the handler to catch up", func() bool {
		return uint64(c.count())+p.Stats().RxDropped == n
	})
	last := -1
	for _, m := range c.snapshot() {
		if int(m[2]) <= last {
			t.Fatalf("message %d delivered after %d", m[2], last)
		}
		last = int(m[2])
	}
	if c.count() == n {
		t.Error("nothing was dropped")
	}
}

// The receive queue is bounded by bytes as well as by count: 8192 commands of up
// to 1 MiB would otherwise be 8 GiB. A command that does not fit waits the grace
// period for the handler and is then dropped and counted, as with a full queue.
func TestWinReceiveQueueIsBoundedByBytes(t *testing.T) {
	h := newWinHarness(t, winConfig{RxBytes: 100, RxGrace: 20 * time.Millisecond}) // the count limit, 8192, is far away
	p := h.create("Heavy")
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	var c winCollector
	p.OnReceive(func(b []byte) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-gate
		c.handle(b)
	})
	msg := func(i int) []byte { // 60 bytes: two do not fit in 100
		m := bytes.Repeat([]byte{0x11}, 60)
		m[0], m[1], m[59] = 0xF0, byte(i), 0xF7
		return m
	}
	h.f.fromApp("Heavy", msg(0))
	<-started // the handler holds the first; it is off the queue
	const n = 10
	for i := 1; i < n; i++ {
		h.f.fromApp("Heavy", msg(i))
	}
	// Message 1 is queued (60 bytes); each of the other 8 finds no room, waits the
	// grace period, and is dropped.
	winEventually(t, "the drops to be counted", func() bool { return p.Stats().RxDropped == n-2 })
	close(gate)
	winEventually(t, "the handler to catch up", func() bool { return c.count() == 2 })
	got := c.snapshot()
	if got[0][1] != 0 || got[1][1] != 1 {
		t.Errorf("delivered messages %d and %d, want 0 and 1", got[0][1], got[1][1])
	}
	p.qMu.Lock()
	left := p.qBytes
	p.qMu.Unlock()
	if left != 0 {
		t.Errorf("%d bytes are still accounted as queued after everything was delivered", left)
	}
	if d := p.Stats().RxDropped; d != n-2 {
		t.Errorf("RxDropped = %d, want %d", d, n-2)
	}
}

// ... and never refuses a command for good: a single command larger than the
// whole budget is accepted into an empty queue.
func TestWinReceiveAnOversizedCommandFitsAnEmptyQueue(t *testing.T) {
	h := newWinHarness(t, winConfig{RxBytes: 10})
	p := h.create("Big")
	var c winCollector
	p.OnReceive(c.handle)
	big := append(append([]byte{0xF0}, bytes.Repeat([]byte{0x22}, 500)...), 0xF7)
	h.f.fromApp("Big", big)
	h.f.fromApp("Big", big)
	winEventually(t, "both commands", func() bool { return c.count() == 2 })
	if d := p.Stats().RxDropped; d != 0 {
		t.Errorf("RxDropped = %d", d)
	}
}

// A handler that is merely slow gets all of it: the reader waits for room (the
// handler signals when it takes a command off the queue) and nothing is dropped.
func TestWinReceiveByteBudgetBackPressure(t *testing.T) {
	h := newWinHarness(t, winConfig{RxBytes: 100, RxGrace: 5 * time.Second})
	p := h.create("Patient")
	var c winCollector
	p.OnReceive(func(b []byte) {
		time.Sleep(time.Millisecond)
		c.handle(b)
	})
	const n = 100
	for i := 0; i < n; i++ {
		m := bytes.Repeat([]byte{0x33}, 60)
		m[0] = byte(i)
		h.f.fromApp("Patient", m)
	}
	winEventually(t, "all commands", func() bool { return c.count() == n })
	for i, m := range c.snapshot() {
		if m[0] != byte(i) {
			t.Fatalf("command %d is %d: out of order or lost", i, m[0])
		}
	}
	if d := p.Stats().RxDropped; d != 0 {
		t.Errorf("RxDropped = %d, want nothing dropped for a handler that keeps up, slowly", d)
	}
}

// A GetData that fails for good (the driver was disabled, or an installer is
// updating it) ends the reader, and the port is dead: Done is closed, Err says
// why, Emit fails with it, and the engine can Close and re-create the port. Before,
// the reader merely logged and left, Emit went on succeeding and nobody was told.
func TestWinReaderFailureKillsThePort(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	p := h.create("Dying")
	if p.Err() != nil {
		t.Fatalf("Err = %v on a live port", p.Err())
	}
	select {
	case <-p.Done():
		t.Fatal("Done is closed on a live port")
	default:
	}

	h.f.port("Dying").errs <- teErrInvalidHandle
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Done was not closed although the reader failed")
	}
	select {
	case <-p.readerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the reader is still running")
	}
	err := p.Err()
	for _, w := range []string{`"Dying"`, "ERROR_INVALID_HANDLE (6)", "receiving failed"} {
		if err == nil || !strings.Contains(err.Error(), w) {
			t.Errorf("Err = %v, lacks %q", err, w)
		}
	}
	warns := h.log.at(slog.LevelWarn)
	if len(warns) != 1 || warns[0].Attrs["name"] != "Dying" || !strings.Contains(warns[0].Attrs["err"], "ERROR_INVALID_HANDLE") ||
		!strings.Contains(warns[0].Attrs["hint"], "quit it before updating") {
		t.Errorf("warnings %+v, want one that names the port, the error and what to do", warns)
	}

	// Emit fails with the same error, without troubling the driver.
	fp := h.f.port("Dying")
	if e := p.Emit([]byte{0x90, 0x3C, 0x7F}); e != err {
		t.Errorf("Emit = %v, want %v", e, err)
	}
	h.f.with(func() {
		if fp.attempts != 0 {
			t.Errorf("a dead port still sent %d commands to the driver", fp.attempts)
		}
	})

	// Closing a dead port works, releases the name, and does not wait for a reader
	// that is long gone. The engine re-creates the port the same way.
	if err := p.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if got := h.f.eventsFor("Dying"); got[len(got)-1] != "close" {
		t.Errorf("calls to the driver: %v, want ClosePort last", got)
	}
	if q, err := h.b.Create("Dying"); err != nil {
		t.Errorf("Create after the port died and was closed: %v", err)
	} else if q.(*winPort).Err() != nil {
		t.Errorf("the new port is dead: %v", q.(*winPort).Err())
	}
}

// Only the first cause is kept, and a port closed on purpose never counts as dead:
// Shutdown makes GetData and SendData fail, which is no news.
func TestWinCloseIsNotDeath(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	p := h.create("Closing")
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.Done():
		t.Errorf("Done is closed after Close; Err = %v", p.Err())
	default:
	}
	if n := len(h.log.at(slog.LevelWarn)); n != 0 {
		t.Errorf("%d warnings for a normal Close", n)
	}
}

// The same for an Emit that is inside SendData when Close starts: Shutdown makes it
// fail with ERROR_INVALID_HANDLE, and that must not be taken for the driver having
// pulled the port.
func TestWinSendFailingBecauseOfCloseIsNotDeath(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	p := h.create("Racing")
	fp := h.f.port("Racing")
	gate := make(chan struct{})
	h.f.with(func() { fp.sendGate, fp.sendErr = gate, teErrInvalidHandle })
	emitDone := make(chan error, 1)
	go func() { emitDone <- p.Emit([]byte{0x90, 0x3C, 0x7F}) }()
	<-fp.sendEntered
	closeDone := make(chan error, 1)
	go func() { closeDone <- p.Close() }()
	winEventually(t, "Shutdown", func() bool { return len(h.f.eventsFor("Racing")) >= 2 })
	close(gate)
	if err := <-emitDone; err == nil {
		t.Error("Emit succeeded although SendData failed")
	}
	if err := <-closeDone; err != nil {
		t.Errorf("Close: %v", err)
	}
	select {
	case <-p.Done():
		t.Errorf("a SendData that failed during Close killed the port: %v", p.Err())
	default:
	}
}

// ERROR_INVALID_HANDLE from SendData on a port that is not being closed means the
// driver no longer has the port (disabled, or being updated): the port is dead,
// whether or not the reader has noticed yet.
func TestWinSendReportingAGonePortKillsIt(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	p := h.create("Gone")
	fp := h.f.port("Gone")
	h.f.with(func() { fp.sendErr = teErrInvalidHandle })
	err := p.Emit([]byte{0x90, 0x3C, 0x7F})
	if err == nil {
		t.Fatal("Emit succeeded")
	}
	select {
	case <-p.Done():
	default:
		t.Fatal("Done is not closed")
	}
	if p.Err() != err {
		t.Errorf("Err = %v, want the error Emit returned: %v", p.Err(), err)
	}
	// Other failures of SendData are not the end of the port.
	p2 := h.create("Not gone")
	fp2 := h.f.port("Not gone")
	h.f.with(func() { fp2.sendErr = teErrTooManyCmds })
	if err := p2.Emit([]byte{0x90, 0x3C, 0x7F}); err == nil {
		t.Fatal("Emit succeeded")
	}
	if p2.Err() != nil {
		t.Errorf("a command the driver found too large killed the port: %v", p2.Err())
	}
}

// A successful GetData that returns nothing is not documented. It is no longer
// taken for the driver having been deactivated (which ended the reader for good):
// the port goes on.
func TestWinEmptyReadsAreHarmless(t *testing.T) {
	h := newWinHarness(t, winConfig{Now: newWinClock().Now})
	p := h.create("Hiccup")
	var c winCollector
	p.OnReceive(c.handle)
	for round := 0; round < 3; round++ {
		// Just below the limit, and a real message in between, which ends the run.
		for i := 0; i < winEmptyReads-1; i++ {
			h.f.fromApp("Hiccup", nil)
		}
		h.f.fromApp("Hiccup", []byte{0xB0, 7, byte(round)})
		want := round + 1
		winEventually(t, "the message after the empty reads", func() bool { return c.count() == want })
	}
	if p.Err() != nil {
		t.Errorf("Err = %v: empty reads killed the port", p.Err())
	}
	if w := h.log.at(slog.LevelWarn); len(w) != 0 {
		t.Errorf("warnings %v", w)
	}
}

// ... but a driver that answers again and again at once without data would make
// the reader spin: that is the end of the port, and the error says why.
func TestWinEmptyReadsInARowKillThePort(t *testing.T) {
	h := newWinHarness(t, winConfig{Now: newWinClock().Now}) // the clock stands still: all within the window
	p := h.create("Spinning")
	for i := 0; i < winEmptyReads; i++ {
		h.f.fromApp("Spinning", nil)
	}
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the reader keeps going on a driver that returns nothing, nonstop")
	}
	for _, w := range []string{`"Spinning"`, "without data", "1000 times", "deactivated"} {
		if err := p.Err(); err == nil || !strings.Contains(err.Error(), w) {
			t.Errorf("Err = %v, lacks %q", err, w)
		}
	}
	select {
	case <-p.readerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the reader is still running")
	}
}

// Empty results that are spread out are not a spin, however many: only the count
// within the window matters.
func TestWinEmptyReadsSpreadOutAreNotASpin(t *testing.T) {
	clk := newWinClock()
	clk.step = 2 * time.Millisecond // 500 per second, never 1000 within a second
	h := newWinHarness(t, winConfig{Now: clk.Now})
	p := h.create("Slow hiccup")
	var c winCollector
	p.OnReceive(c.handle)
	for i := 0; i < 5*winEmptyReads; i++ {
		h.f.fromApp("Slow hiccup", nil)
	}
	h.f.fromApp("Slow hiccup", []byte{0xB0, 7, 1})
	winEventually(t, "the message after 5000 empty reads", func() bool { return c.count() == 1 })
	if p.Err() != nil {
		t.Errorf("Err = %v", p.Err())
	}
}

// ---- closing ----------------------------------------------------------------------

func TestWinCloseOrder(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	p := h.create("Ordered")
	var c winCollector
	p.OnReceive(c.handle)
	h.f.fromApp("Ordered", winHex(t, "90 3C 7F"))
	winEventually(t, "a message", func() bool { return c.count() == 1 })

	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if w := h.log.at(slog.LevelWarn); len(w) != 0 {
		t.Errorf("a normal Close logged warnings: %v", w)
	}
	// Shutdown aborts the blocked GetData; only after that has returned may the
	// port be closed. (The fake also fails the test if ClosePort overlaps GetData.)
	want := []string{"create", "shutdown", "get-aborted", "close"}
	if got := h.f.eventsFor("Ordered"); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("calls to the driver: %v, want %v", got, want)
	}
	h.f.with(func() {
		if h.f.owners["Ordered"] {
			t.Error("the name is still taken after Close returned")
		}
	})
}

func TestWinCloseIsIdempotentAndConcurrent(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	p := h.create("Closed once")
	var wg sync.WaitGroup
	errs := make([]error, 12)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = p.Close()
		}()
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Errorf("Close #%d = %v", i, e)
		}
	}
	if got := h.f.eventsFor("Closed once"); fmt.Sprint(got) != fmt.Sprint([]string{"create", "shutdown", "get-aborted", "close"}) {
		t.Errorf("calls to the driver: %v: ClosePort must run exactly once", got)
	}
	if err := p.Emit([]byte{0xF8}); err == nil {
		t.Error("Emit on a closed port succeeded")
	}
	// Closed means gone: the name is free again at once.
	if _, err := h.b.Create("Closed once"); err != nil {
		t.Errorf("Create after Close: %v", err)
	}
}

// Emit may run while Close does. The fake fails the test if SendData is ever
// called after ClosePort, or overlaps it.
func TestWinCloseWhileEmitting(t *testing.T) {
	for round := 0; round < 20; round++ {
		f := newTEFake(t)
		b := winQuiet(winNewBackend(f, winConfig{}))
		p, err := b.Create("Racy")
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var afterClose atomic.Int32
		var closed atomic.Bool
		for w := 0; w < 4; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 500; i++ {
					wasClosed := closed.Load()
					err := p.Emit([]byte{0x90, 0x3C, 0x7F})
					if wasClosed && err == nil {
						afterClose.Add(1) // started after Close had returned, yet succeeded
					}
				}
			}()
		}
		time.Sleep(time.Duration(round%5) * 100 * time.Microsecond)
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		closed.Store(true)
		wg.Wait()
		if n := afterClose.Load(); n != 0 {
			t.Fatalf("round %d: %d Emit calls succeeded after Close returned", round, n)
		}
	}
}

// ClosePort must not start while a SendData is inside the DLL: Close waits for
// the Emit that is in flight.
func TestWinCloseWaitsForAnEmitInFlight(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	p := h.create("Sending")
	gate := make(chan struct{})
	h.f.with(func() {
		for _, fp := range h.f.ports {
			fp.sendGate = gate
		}
	})
	emitDone := make(chan error, 1)
	go func() { emitDone <- p.Emit([]byte{0x90, 0x3C, 0x7F}) }()
	<-h.f.port("Sending").sendEntered // the Emit is now inside SendData

	closeDone := make(chan error, 1)
	go func() { closeDone <- p.Close() }()
	winEventually(t, "Shutdown", func() bool { return len(h.f.eventsFor("Sending")) >= 2 })
	select {
	case <-closeDone:
		t.Fatal("Close finished while a SendData was still inside the DLL")
	case <-time.After(50 * time.Millisecond):
	}
	close(gate)
	if err := <-closeDone; err != nil {
		t.Errorf("Close: %v", err)
	}
	<-emitDone
}

// ClosePort may block (Windows removes the name first). Close gives up waiting
// after a while rather than hanging the program, the name stays reserved while
// the driver has it, and the port is forgotten once ClosePort does return.
func TestWinCloseBlockedClosePort(t *testing.T) {
	h := newWinHarness(t, winConfig{ClosePort: 50 * time.Millisecond})
	gate := make(chan struct{})
	h.f.closeGate = gate
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)

	p := h.create("Stuck")
	start := time.Now()
	err := p.Close()
	if err == nil || !strings.Contains(err.Error(), "has not removed it") {
		t.Fatalf("Close = %v, want the ClosePort timeout", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("Close took %v", d)
	}
	if err2 := p.Close(); err2 == nil || err2.Error() != err.Error() {
		t.Errorf("second Close = %v, want the same error", err2)
	}
	if e := p.Emit([]byte{0xF8}); e == nil {
		t.Error("Emit on a port being closed succeeded")
	}
	before := len(h.f.calls)
	if _, e := h.b.Create("Stuck"); !errors.Is(e, ErrDuplicate) {
		t.Errorf("Create while the driver still has the name = %v, want ErrDuplicate", e)
	}
	if n := len(h.f.calls) - before; n != 0 {
		t.Errorf("the backend asked the driver for a name it knows is still taken (%d calls)", n)
	}

	release()
	winEventually(t, "the name to be free", func() bool {
		q, e := h.b.Create("Stuck")
		if e == nil {
			q.Close()
		}
		return e == nil
	})
}

// If Shutdown does not release the reader, ClosePort must not be called (the
// reader is still inside the DLL): Close gives up and says so, and the port is
// left to the operating system.
func TestWinCloseWithAStuckReader(t *testing.T) {
	h := newWinHarness(t, winConfig{ReaderStop: 50 * time.Millisecond})
	h.f.ignoreShutdown = true
	p := h.create("Hung")
	err := p.Close()
	if err == nil {
		t.Fatal("Close succeeded although the reader never left the DLL")
	}
	for _, w := range []string{`"Hung"`, "did not release its reader", "virtualMIDIShutdown: ", "ERROR_INVALID_HANDLE"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q lacks %q", err, w)
		}
	}
	for _, e := range h.f.eventsFor("Hung") {
		if e == "close" {
			t.Error("ClosePort was called with a reader still inside GetData")
		}
	}
	if e := p.Emit([]byte{0xF8}); e == nil {
		t.Error("Emit on a closing port succeeded")
	}
	if err2 := p.Close(); err2 == nil || err2.Error() != err.Error() {
		t.Errorf("second Close = %v, want the same error", err2)
	}
}

// ClosePort must not run while a SendData is inside the DLL, and Shutdown is not
// documented to abort one. If an Emit does not return, Close gives up after a
// while, as it does for a reader (it used to wait without limit), without calling
// ClosePort. Unlike the reader case it can do better afterwards: once the Emit
// does come back, nothing is inside the DLL any more and the port is closed then,
// which frees the name.
func TestWinCloseWithAStuckSend(t *testing.T) {
	h := newWinHarness(t, winConfig{SendStop: 50 * time.Millisecond})
	p := h.create("Stuck send")
	fp := h.f.port("Stuck send")
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	h.f.with(func() { fp.sendGate = gate })
	emitDone := make(chan error, 1)
	go func() { emitDone <- p.Emit([]byte{0x90, 0x3C, 0x7F}) }()
	<-fp.sendEntered

	start := time.Now()
	err := p.Close()
	if err == nil {
		t.Fatal("Close succeeded although a SendData is still inside the DLL")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("Close took %v", d)
	}
	for _, w := range []string{`"Stuck send"`, "SendData call did not return", "50ms"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q lacks %q", err, w)
		}
	}
	for _, e := range h.f.eventsFor("Stuck send") {
		if e == "close" {
			t.Error("ClosePort was called with a SendData still inside the DLL")
		}
	}
	if err2 := p.Close(); err2 == nil || err2.Error() != err.Error() {
		t.Errorf("second Close = %v, want the same error", err2)
	}
	n := len(h.f.calls)
	if _, e := h.b.Create("Stuck send"); !errors.Is(e, ErrDuplicate) || len(h.f.calls) != n {
		t.Errorf("Create while the port is not closed yet = %v (%d driver calls), want ErrDuplicate without asking the driver", e, len(h.f.calls)-n)
	}

	release()
	<-emitDone
	if e := p.Emit([]byte{0xF8}); e == nil {
		t.Error("Emit on a closed port succeeded")
	}
	winEventually(t, "the port to be closed once the Emit returned", func() bool {
		q, e := h.b.Create("Stuck send")
		if e == nil {
			q.Close()
		}
		return e == nil
	})
	// ClosePort ran exactly once, after the SendData (the fake also fails the test
	// if the two ever overlap).
	closes := 0
	for _, e := range h.f.eventsFor("Stuck send") {
		if e == "close" {
			closes++
		}
	}
	if closes < 1 {
		t.Error("ClosePort never ran")
	}
}

func TestWinBackendClose(t *testing.T) {
	h := newWinHarness(t, winConfig{})
	for _, n := range []string{"A", "B", "C"} {
		h.create(n)
	}
	if err := h.b.Close(); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"A", "B", "C"} {
		if got := h.f.eventsFor(n); len(got) == 0 || got[len(got)-1] != "close" {
			t.Errorf("port %s: calls %v, want it closed", n, got)
		}
	}
	h.f.with(func() {
		if len(h.f.owners) != 0 {
			t.Errorf("names still taken: %v", h.f.owners)
		}
	})
	if _, err := h.b.Create("D"); err == nil {
		t.Error("Create after the backend was closed succeeded")
	}
	if err := h.b.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func TestWinBackendCloseReportsEveryFailure(t *testing.T) {
	h := newWinHarness(t, winConfig{ReaderStop: 20 * time.Millisecond})
	h.f.ignoreShutdown = true
	h.create("First stuck")
	h.create("Second stuck")
	err := h.b.Close()
	if err == nil || !strings.Contains(err.Error(), "First stuck") || !strings.Contains(err.Error(), "Second stuck") {
		t.Errorf("Close = %v, want both failures", err)
	}
}

// ---- the DLL search plan ----------------------------------------------------------

func TestTEDLLCandidates(t *testing.T) {
	got, err := teDLLCandidates("")
	if err != nil {
		t.Fatal(err)
	}
	want := []teDLLCandidate{
		{"teVirtualMIDI64.dll", teLoadSearchSystem32, false},
		{"teVirtualMIDI.dll", teLoadSearchSystem32, false},
		{"teVirtualMIDI64.dll", teLoadSearchDefaultDirs, false},
		{"teVirtualMIDI.dll", teLoadSearchDefaultDirs, false},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("candidates %v, want %v", got, want)
	}
	for _, c := range got {
		if c.Flags&(teLoadSearchSystem32|teLoadSearchDefaultDirs) == 0 {
			t.Errorf("%v would search the current directory", c)
		}
		if strings.ContainsAny(c.Path, `\/:`) {
			t.Errorf("%v: a search candidate must be a bare file name", c)
		}
	}
}

func TestTEDLLCandidatesOverride(t *testing.T) {
	for _, p := range []string{`C:\Tools\teVirtualMIDI64.dll`, `d:\x\te.dll`, `\\server\share\te.dll`, `\\?\C:\x\te.dll`} {
		got, err := teDLLCandidates(p)
		if err != nil || len(got) != 1 || got[0].Path != p || !got[0].Explicit {
			t.Errorf("override %q: %v, %v", p, got, err)
			continue
		}
		if got[0].Flags&teLoadSearchDLLLoadDir == 0 || got[0].Flags&teLoadSearchDefaultDirs == 0 {
			t.Errorf("override %q: flags %#x do not search the DLL's own directory for its dependencies", p, got[0].Flags)
		}
	}
	for _, p := range []string{`teVirtualMIDI64.dll`, `.\te.dll`, `..\te.dll`, `C:te.dll`, `\te.dll`, `/te.dll`, `C:`, `1:\x`} {
		if _, err := teDLLCandidates(p); err == nil || !strings.Contains(err.Error(), teDLLEnv) {
			t.Errorf("override %q accepted or error does not name the variable: %v", p, err)
		}
	}
}

// LoadLibraryEx wants backslashes, and LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR a fully
// qualified path: C:/x/te.dll, which is what a path copied from Git Bash or a Go
// tool looks like, is refused here, with the spelling that works (it used to be
// accepted and then fail to load with an error that suggested a missing file).
func TestTEDLLCandidatesOverrideWithForwardSlashes(t *testing.T) {
	tests := []struct{ in, suggest string }{
		{`C:/Program Files/loopMIDI/teVirtualMIDI64.dll`, `C:\Program Files\loopMIDI\teVirtualMIDI64.dll`},
		{`d:/x/te.dll`, `d:\x\te.dll`},
		{`C:\Program Files/x/te.dll`, `C:\Program Files\x\te.dll`}, // mixed
		{`//server/share/te.dll`, `\\server\share\te.dll`},
	}
	for _, tc := range tests {
		got, err := teDLLCandidates(tc.in)
		if err == nil {
			t.Errorf("override %q accepted: %v", tc.in, got)
			continue
		}
		for _, w := range []string{teDLLEnv, `"` + tc.in + `"`, "backslashes", `"` + tc.suggest + `"`} {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("override %q: error %q lacks %q", tc.in, err, w)
			}
		}
	}
	// Nothing to suggest for something that is not a full path either way.
	if _, err := teDLLCandidates(`te/x.dll`); err == nil || strings.Contains(err.Error(), "backslashes") {
		t.Errorf("a relative path got advice about backslashes: %v", err)
	}
}

func TestTEIsWinAbs(t *testing.T) {
	for p, want := range map[string]bool{
		`C:\x`:           true,
		`z:\`:            true,
		`\\server\share`: true,
		`\\?\C:\x`:       true,
		`C:/x`:           false, // LoadLibraryEx: backslashes, not forward slashes
		`C:\x/y`:         false,
		`c:/`:            false,
		`//server/share`: false,
		`C:x`:            false,
		`C:`:             false,
		`\x`:             false,
		`x`:              false,
		``:               false,
	} {
		if got := teIsWinAbs(p); got != want {
			t.Errorf("teIsWinAbs(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestTEDLLLoadError(t *testing.T) {
	sys := teDLLCandidate{Path: "teVirtualMIDI64.dll", Flags: teLoadSearchSystem32}
	notFound := []teDLLAttempt{
		{sys, teErrModNotFound},
		{teDLLCandidate{Path: "teVirtualMIDI.dll", Flags: teLoadSearchSystem32}, teErrModNotFound},
		{teDLLCandidate{Path: "teVirtualMIDI64.dll", Flags: teLoadSearchDefaultDirs}, teErrFileNotFound},
		{teDLLCandidate{Path: "teVirtualMIDI.dll", Flags: teLoadSearchDefaultDirs}, teErrPathNotFound},
	}
	t.Run("nothing installed", func(t *testing.T) {
		err := teDLLLoadError(notFound, false)
		if !errors.Is(err, teErrDriverMissing) {
			t.Errorf("not reported as a missing driver: %v", err)
		}
		for _, w := range []string{"loopMIDI", "rtpMIDI", "Tobias Erichsen", "licence", "redistributing", teDLLEnv, "teVirtualMIDI64.dll"} {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("error lacks %q: %v", w, err)
			}
		}
	})
	t.Run("a 32-bit file is found", func(t *testing.T) {
		attempts := append([]teDLLAttempt{{sys, teErrBadExeFormat}}, notFound[1:]...)
		err := teDLLLoadError(attempts, false)
		if errors.Is(err, teErrDriverMissing) {
			t.Errorf("a file that exists but cannot be loaded is not a missing driver: %v", err)
		}
		for _, w := range []string{"teVirtualMIDI64.dll", "ERROR_BAD_EXE_FORMAT (193)", "64-bit"} {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("error lacks %q: %v", w, err)
			}
		}
		var en teErrno
		if !errors.As(err, &en) || en != teErrBadExeFormat {
			t.Errorf("the error code is not reachable: %v", err)
		}
	})
	t.Run("the user's path does not exist", func(t *testing.T) {
		c := teDLLCandidate{Path: `C:\nowhere\te.dll`, Flags: teLoadSearchDefaultDirs, Explicit: true}
		err := teDLLLoadError([]teDLLAttempt{{c, teErrFileNotFound}}, false)
		for _, w := range []string{teDLLEnv, `"C:\nowhere\te.dll"`} {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("error lacks %q: %v", w, err)
			}
		}
		if strings.Contains(err.Error(), "install") {
			t.Errorf("a wrong setting is not cured by installing something: %v", err)
		}
	})
	// On Windows on ARM64 the x64 build runs under emulation, and there is no
	// driver to install: saying "install loopMIDI" would send the user in circles.
	t.Run("nothing installed, on ARM64", func(t *testing.T) {
		err := teDLLLoadError(notFound, true)
		if !errors.Is(err, teErrDriverMissing) {
			t.Errorf("not reported as a missing driver: %v", err)
		}
		for _, w := range []string{"emulation", "ARM64", "no ARM64 build", "will not help"} {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("error lacks %q: %v", w, err)
			}
		}
		if strings.Contains(err.Error(), "and run emmterm again") {
			t.Errorf("the advice to install something is still there: %v", err)
		}
	})
	t.Run("a wrong setting is a wrong setting on ARM64 too", func(t *testing.T) {
		c := teDLLCandidate{Path: `C:\nowhere\te.dll`, Flags: teLoadSearchDefaultDirs, Explicit: true}
		err := teDLLLoadError([]teDLLAttempt{{c, teErrFileNotFound}}, true)
		if !strings.Contains(err.Error(), teDLLEnv) || strings.Contains(err.Error(), "emulation") {
			t.Errorf("%v", err)
		}
	})
	t.Run("access denied", func(t *testing.T) {
		err := teDLLLoadError([]teDLLAttempt{{sys, teErrAccessDenied}}, false)
		if errors.Is(err, teErrDriverMissing) || !strings.Contains(err.Error(), "ERROR_ACCESS_DENIED (5)") {
			t.Errorf("%v", err)
		}
	})
}

func TestWinConfigFromEnv(t *testing.T) {
	env := func(kv ...string) func(string) string {
		return func(k string) string {
			for i := 0; i+1 < len(kv); i += 2 {
				if kv[i] == k {
					return kv[i+1]
				}
			}
			return ""
		}
	}
	tests := []struct {
		name     string
		env      func(string) string
		wantSys  uint32
		wantMask uint32
		wantErr  string
	}{
		{"nothing set", env(), 0, 0, ""},
		{"max sysex", env(teMaxSysexEnv, "200000"), 200000, 0, ""},
		{"max sysex has spaces", env(teMaxSysexEnv, " 4096 "), 4096, 0, ""},
		{"smallest sysex", env(teMaxSysexEnv, "2"), 2, 0, ""},
		{"largest sysex", env(teMaxSysexEnv, "1048560"), 1048560, 0, ""},
		{"sysex too large", env(teMaxSysexEnv, "1048561"), 0, 0, teMaxSysexEnv},
		{"sysex too small", env(teMaxSysexEnv, "1"), 0, 0, teMaxSysexEnv},
		{"sysex not a number", env(teMaxSysexEnv, "lots"), 0, 0, teMaxSysexEnv},
		{"sysex negative", env(teMaxSysexEnv, "-5"), 0, 0, teMaxSysexEnv},
		{"log one", env(teLogEnv, "rx"), 0, teLogRX, ""},
		{"log several, mixed case and spaces", env(teLogEnv, "Misc, TX"), 0, teLogMisc | teLogTX, ""},
		{"log all", env(teLogEnv, "all"), 0, 7, ""},
		{"log unknown", env(teLogEnv, "rx,verbose"), 0, 0, `"verbose"`},
		{"log empty item", env(teLogEnv, "rx,,tx"), 0, 0, teLogEnv},
		{"both", env(teMaxSysexEnv, "100", teLogEnv, "tx"), 100, teLogTX, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := winConfigFromEnv(tc.env)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %v, want one naming %s", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.MaxSysex != tc.wantSys || c.LogMask != tc.wantMask {
				t.Errorf("MaxSysex %d LogMask %d, want %d and %d", c.MaxSysex, c.LogMask, tc.wantSys, tc.wantMask)
			}
		})
	}
}
