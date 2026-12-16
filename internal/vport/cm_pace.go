package vport

// Flow control for what a macOS port sends to the applications connected to it.
//
// Like alsa_pace.go this file has no build constraint: time and the system are
// reached through functions, so cm_pace_test.go runs it on any platform against
// a fake clock.
//
// WHY. macOS (measured on 27.2) allows a virtual source about 100 KB per ten
// seconds. When it has sent more, everything it sends is thrown away: the calls
// still succeed, no application gets anything, and it stays that way for as
// long as more than that keeps coming. A Circuit Tracks pack (5 MB, at 17 KB/s from
// the router) stopped after ten blocks of 9 KB. It does not depend on how the
// port was made or the data handed over: time stamps, the MaxSysExSpeed property,
// small or big packets, MIDIReceivedEventList and a MIDI 2.0 endpoint
// (MIDIUMPMutableEndpoint) all stopped at the same amount. Ports of real USB
// devices do not have the limit.
//
// WHAT IT DOES. SysEx is let through as it comes up to cmPaceBurst bytes, and
// beyond that evenly at cmPaceRate (no long pauses: an editor that waits for the
// next block gives up after some seconds). What has to wait is kept here, so Emit
// never blocks the goroutine that reads the network. Other messages never wait
// for a dump: they go out at once, between two SysEx messages (inside one only
// realtime bytes may), and so overtake the SysEx that is still waiting.

import (
	"bytes"
	"errors"
	"sync"
	"time"
)

const (
	// In any ten seconds at most cmPaceBurst + 10*cmPaceRate bytes of SysEx go
	// out: 95,000. 94 KB passed in every measurement, 103 KB in none.
	cmPaceBurst = 16000
	cmPaceRate  = 7900 // bytes per second
	// What may wait. The longest file of a pack is under 300 KB, and an editor asks
	// for the next one only when it has it.
	cmPaceBacklog = 8 << 20
)

var (
	errCMBacklog = errors.New("vport: too much SysEx is waiting: macOS limits how fast a virtual port may send")
	errCMClosed  = errors.New("vport: port closed")
)

type cmPacer struct {
	send  func([]byte) error                 // hands bytes to the system; called with mu held
	now   func() time.Time                   // the clock
	after func(time.Duration, func()) func() // calls the function once, later; returns its cancel function

	mu     sync.Mutex
	level  float64 // bytes that may go out now; below 0 after messages that did not wait
	at     time.Time
	q      [][]byte // SysEx (and what came in one piece with it) that waits, in order
	qBytes int
	later  [][]byte // other messages that came while a SysEx was half sent

	inSysEx  bool // what came in ends inside a SysEx
	outSysEx bool // what went out ends inside a SysEx
	skipping bool // the rest of the SysEx that is coming in is dropped (backlog full)
	cancel   func()
	closed   bool
}

func newCMPacer(send func([]byte) error) *cmPacer {
	return &cmPacer{
		send: send,
		now:  time.Now,
		after: func(d time.Duration, f func()) func() {
			t := time.AfterFunc(d, f)
			return func() { t.Stop() }
		},
		level: cmPaceBurst,
	}
}

// sysExOpen reports whether a stream that was inside a SysEx (open) or not still
// is after b. A status byte other than realtime ends a SysEx as F7 does.
func sysExOpen(open bool, b []byte) bool {
	for _, c := range b {
		switch {
		case c == 0xF0:
			open = true
		case c >= 0x80 && c < 0xF8:
			open = false
		}
	}
	return open
}

func onlyRealtime(b []byte) bool {
	for _, c := range b {
		if c < 0xF8 {
			return false
		}
	}
	return true
}

// emit takes the port's next bytes: whole messages, or a SysEx in fragments. An
// error means that b, or a part of it, will not reach the applications.
func (p *cmPacer) emit(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errCMClosed
	}
	if p.inSysEx && onlyRealtime(b) || !p.inSysEx && bytes.IndexByte(b, 0xF0) < 0 {
		if p.outSysEx && !onlyRealtime(b) {
			p.later = append(p.later, bytes.Clone(b))
			return nil
		}
		return p.put(b)
	}
	if p.skipping {
		i := endOfSysEx(b)
		if i < 0 {
			return errCMBacklog
		}
		p.skipping, p.inSysEx = false, false
		if b = b[i:]; len(b) == 0 {
			return errCMBacklog
		}
	}
	started := p.inSysEx
	p.inSysEx = sysExOpen(p.inSysEx, b)
	if p.qBytes+len(b) > cmPaceBacklog {
		if started { // its beginning is on its way: end it
			p.push([]byte{0xF7})
		}
		p.skipping = p.inSysEx
		return errCMBacklog
	}
	if len(p.q) == 0 && len(b) <= cmPaceBurst && p.refill() >= float64(len(b)) {
		return p.put(b)
	}
	p.push(bytes.Clone(b))
	p.pump()
	return nil
}

// endOfSysEx returns where the SysEx that b continues has ended, or -1.
func endOfSysEx(b []byte) int {
	for i, c := range b {
		switch {
		case c == 0xF7:
			return i + 1
		case c >= 0x80 && c < 0xF8:
			return i
		}
	}
	return -1
}

func (p *cmPacer) push(b []byte) {
	p.q = append(p.q, b)
	p.qBytes += len(b)
}

// put sends b now and counts it.
func (p *cmPacer) put(b []byte) error {
	p.refill()
	p.level -= float64(len(b))
	p.outSysEx = sysExOpen(p.outSysEx, b)
	return p.send(b)
}

func (p *cmPacer) refill() float64 {
	now := p.now()
	if !p.at.IsZero() {
		p.level = min(cmPaceBurst, p.level+now.Sub(p.at).Seconds()*cmPaceRate)
	}
	p.at = now
	return p.level
}

// pump sends what may go now and comes back for the rest. An error of the
// system has nobody to go to here: it only fails for a port that is gone.
func (p *cmPacer) pump() {
	if p.cancel != nil {
		p.cancel()
		p.cancel = nil
	}
	for {
		if !p.outSysEx {
			for _, b := range p.later {
				_ = p.put(b)
			}
			p.later = nil
		}
		if len(p.q) == 0 {
			p.q = nil // (the array goes too)
			return
		}
		b := p.q[0]
		n := min(len(b), cmPaceBurst)
		if short := float64(n) - p.refill(); short > 0 {
			wait := time.Duration(short/cmPaceRate*float64(time.Second)) + time.Millisecond
			p.cancel = p.after(wait, func() {
				p.mu.Lock()
				defer p.mu.Unlock()
				if !p.closed {
					p.pump()
				}
			})
			return
		}
		_ = p.put(b[:n])
		p.qBytes -= n
		if p.q[0] = b[n:]; len(p.q[0]) == 0 {
			p.q[0] = nil
			p.q = p.q[1:]
		}
	}
}

// close drops what is waiting. Nothing is sent once it has returned.
func (p *cmPacer) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	if p.cancel != nil {
		p.cancel()
		p.cancel = nil
	}
	p.q, p.later, p.qBytes = nil, nil, 0
}
