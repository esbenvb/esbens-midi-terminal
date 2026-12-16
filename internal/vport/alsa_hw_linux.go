//go:build linux && (amd64 || arm64)

package vport

// Access to the MIDI ports of sound cards (kernel sequencer clients), for
// internal/hostmidi: the other direction from the rest of this package, which
// makes ports. It lives here because it needs the same kernel ABI.
//
// One user client does it all, with one port that nobody else can see or
// connect to (NO_EXPORT). Receiving from a card's port is a subscription from
// that port to ours; the reader tells the cards apart by the sender's address,
// which for a kernel client is exact. Sending is direct: each event is
// addressed to the card's port, so no subscription is needed for it, and a card
// whose output buffer is full refuses the event (the write fails with ENOMEM or
// EAGAIN) instead of losing it, so the sender waits and tries again. That is
// what keeps a SysEx dump to a slow instrument (a DIN port takes 3 KB/s) whole.

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"emmterm/internal/seqevent"
)

// HWPort is one port of a sound card's sequencer client.
type HWPort struct {
	Client, Port uint8
	ClientName   string
	Name         string
	Readable     bool // it sends MIDI that can be subscribed to
	Writable     bool // it takes MIDI
}

// hwSendWait is how long one event to a card may wait for room in its output
// buffer before it is dropped.
const hwSendWait = 10 * time.Second

// HWSeq is a sequencer client that reads and writes card ports.
type HWSeq struct {
	f            *os.File
	client, port uint8

	mu    sync.Mutex
	links map[alsaAddr]*HWLink
	done  chan struct{}
	once  sync.Once
}

// OpenHWSeq creates the client, named name.
func OpenHWSeq(name string) (s *HWSeq, err error) {
	f, err := alsaOpen()
	if err != nil {
		return nil, fmt.Errorf("vport: %w", err)
	}
	defer func() {
		if err != nil {
			f.Close()
		}
	}()
	var id int32
	if err := alsaIoctl(f, alsaIoctlClientID, unsafe.Pointer(&id)); err != nil {
		return nil, fmt.Errorf("vport: asking for the client id: %w", err)
	}
	ci := alsaClientInfo{Client: id}
	if err := alsaIoctl(f, alsaIoctlGetClientInfo, unsafe.Pointer(&ci)); err != nil {
		return nil, fmt.Errorf("vport: reading the client info: %w", err)
	}
	if len(name) > alsaMaxName {
		name = name[:alsaMaxName]
	}
	alsaSetName(&ci.Name, name)
	if err := alsaIoctl(f, alsaIoctlSetClientInfo, unsafe.Pointer(&ci)); err != nil {
		return nil, fmt.Errorf("vport: naming the client: %w", err)
	}
	pool := alsaClientPool{Client: id, InputPool: alsaMaxInputPool}
	_ = alsaIoctl(f, alsaIoctlSetClientPool, unsafe.Pointer(&pool)) // only limits the size of one SysEx event

	pi := alsaPortInfo{
		Addr:         alsaAddr{Client: uint8(id)},
		Capability:   alsaCapWrite | alsaCapNoExport,
		Type:         alsaTypeMIDIGeneric | alsaTypeApplication,
		MIDIChannels: 16,
	}
	alsaSetName(&pi.Name, name)
	if err := alsaIoctl(f, alsaIoctlCreatePort, unsafe.Pointer(&pi)); err != nil {
		return nil, fmt.Errorf("vport: creating the port: %w", err)
	}
	s = &HWSeq{f: f, client: uint8(id), port: pi.Addr.Port, links: map[alsaAddr]*HWLink{}, done: make(chan struct{})}
	go s.readLoop()
	return s, nil
}

// Ports lists the ports of every kernel client (sound card), in the order of
// their addresses.
func (s *HWSeq) Ports() ([]HWPort, error) {
	var out []HWPort
	ci := alsaClientInfo{Client: -1}
	for {
		if err := alsaIoctl(s.f, alsaIoctlQueryNextClient, unsafe.Pointer(&ci)); err != nil {
			if errors.Is(err, syscall.ENOENT) {
				return out, nil
			}
			return nil, fmt.Errorf("vport: listing ALSA sequencer clients: %w", err)
		}
		if ci.Type != alsaClientKernel {
			continue
		}
		cname := alsaName(ci.Name)
		pi := alsaPortInfo{Addr: alsaAddr{Client: uint8(ci.Client), Port: 255}}
		for {
			if err := alsaIoctl(s.f, alsaIoctlQueryNextPort, unsafe.Pointer(&pi)); err != nil {
				if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENXIO) {
					break
				}
				return nil, fmt.Errorf("vport: listing the ports of ALSA client %d: %w", ci.Client, err)
			}
			if pi.Capability&alsaCapNoExport != 0 {
				continue
			}
			out = append(out, HWPort{
				Client: pi.Addr.Client, Port: pi.Addr.Port, ClientName: cname, Name: alsaName(pi.Name),
				Readable: pi.Capability&(alsaCapRead|alsaCapSubsRead) == alsaCapRead|alsaCapSubsRead,
				Writable: pi.Capability&alsaCapWrite != 0,
			})
		}
	}
}

// Connect starts delivering what p sends to recv (one goroutine, in order) if
// p is Readable, and returns a link that sends to p if it is Writable. One link
// per port at a time.
func (s *HWSeq) Connect(p HWPort, recv func([]byte)) (*HWLink, error) {
	addr := alsaAddr{Client: p.Client, Port: p.Port}
	l := &HWLink{s: s, addr: addr, name: p.Name, write: p.Writable, recv: recv,
		enc: seqevent.NewEncoder(alsaSysExChunk), q: make(chan []byte, 8192), done: make(chan struct{})}
	s.mu.Lock()
	if _, dup := s.links[addr]; dup {
		s.mu.Unlock()
		return nil, fmt.Errorf("vport: %d:%d is already connected", p.Client, p.Port)
	}
	s.links[addr] = l
	s.mu.Unlock()
	go l.deliverLoop()
	if p.Readable {
		sub := alsaPortSubscribe{Sender: addr, Dest: alsaAddr{Client: s.client, Port: s.port}}
		if err := alsaIoctl(s.f, alsaIoctlSubscribePort, unsafe.Pointer(&sub)); err != nil {
			l.Close()
			return nil, fmt.Errorf("vport: subscribing to %q (%d:%d): %w", p.Name, p.Client, p.Port, err)
		}
		l.subscribed = true
	}
	return l, nil
}

// Close removes the client; the kernel ends every subscription.
func (s *HWSeq) Close() error {
	var err error
	s.once.Do(func() {
		close(s.done)
		s.mu.Lock()
		links := s.links
		s.links = map[alsaAddr]*HWLink{}
		s.mu.Unlock()
		for _, l := range links {
			l.closeOnly()
		}
		err = s.f.Close()
	})
	return err
}

func (s *HWSeq) readLoop() {
	buf := make([]byte, alsaReadBuf)
	for {
		_ = s.f.SetReadDeadline(time.Now().Add(alsaReadPoll))
		n, err := s.f.Read(buf)
		switch {
		case err == nil:
		case errors.Is(err, os.ErrDeadlineExceeded):
			continue
		case errors.Is(err, os.ErrClosed):
			return
		case errors.Is(err, syscall.ENOSPC):
			slog.Warn("the input queue of the ALSA client that reads the USB ports overflowed; some MIDI from the device was lost")
			continue
		default:
			select {
			case <-s.done:
				return
			default:
			}
			slog.Error("reading the ALSA sequencer failed; MIDI from the USB ports no longer arrives", "err", err)
			return
		}
		_ = alsaParseEvents(buf[:n], func(src alsaAddr, ev seqevent.Event) {
			s.mu.Lock()
			l := s.links[src]
			s.mu.Unlock()
			if l == nil {
				return // an announcement of the system client, or a link just closed
			}
			var b []byte
			if ev.Type == seqevent.SysEx {
				b = append([]byte(nil), ev.SysEx...) // ev.SysEx aliases buf
			} else if b, err = seqevent.Decode(nil, ev); err != nil {
				return
			}
			if len(b) > 0 {
				l.deliver(b)
			}
		})
	}
}

// HWLink is a connection to one card port.
type HWLink struct {
	s          *HWSeq
	addr       alsaAddr
	name       string
	write      bool
	recv       func([]byte)
	subscribed bool

	wmu  sync.Mutex
	enc  *seqevent.Encoder
	wbuf []byte

	q    chan []byte
	done chan struct{}
	once sync.Once
}

func (l *HWLink) deliver(b []byte) {
	select {
	case l.q <- b:
		return
	default:
	}
	t := time.NewTimer(200 * time.Millisecond)
	defer t.Stop()
	select {
	case l.q <- b:
	case <-t.C:
	case <-l.done:
	}
}

func (l *HWLink) deliverLoop() {
	for {
		select {
		case b := <-l.q:
			l.recv(b)
		case <-l.done:
			return
		}
	}
}

// Send passes MIDI bytes to the port, event by event, waiting while the card's
// output buffer is full (up to hwSendWait per event).
func (l *HWLink) Send(b []byte) error {
	if !l.write || len(b) == 0 {
		return nil
	}
	l.wmu.Lock()
	defer l.wmu.Unlock()
	for _, c := range b {
		ev, ok := l.enc.Feed(c)
		if !ok {
			continue
		}
		l.wbuf = alsaAppendEventTo(l.wbuf[:0], l.s.port, l.addr, ev)
		if err := l.write1(); err != nil {
			return err
		}
	}
	return nil
}

func (l *HWLink) write1() error {
	deadline := time.Now().Add(hwSendWait)
	for {
		select {
		case <-l.done:
			return errAlsaClosed
		default:
		}
		err := alsaWrite(l.s.f, l.wbuf)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, syscall.ENOMEM), errors.Is(err, syscall.EAGAIN):
			if time.Now().After(deadline) {
				return fmt.Errorf("vport: %q did not take an event for %v (its output buffer stays full)", l.name, hwSendWait)
			}
			time.Sleep(2 * time.Millisecond)
		default:
			return fmt.Errorf("vport: writing to %q: %w", l.name, err)
		}
	}
}

// Close ends the subscription and the link.
func (l *HWLink) Close() error {
	l.s.mu.Lock()
	if l.s.links[l.addr] == l {
		delete(l.s.links, l.addr)
	}
	l.s.mu.Unlock()
	if l.subscribed {
		sub := alsaPortSubscribe{Sender: l.addr, Dest: alsaAddr{Client: l.s.client, Port: l.s.port}}
		_ = alsaIoctl(l.s.f, alsaIoctlUnsubscribePort, unsafe.Pointer(&sub)) // fails if the card has gone, which ends it anyway
	}
	l.closeOnly()
	return nil
}

func (l *HWLink) closeOnly() { l.once.Do(func() { close(l.done) }) }
