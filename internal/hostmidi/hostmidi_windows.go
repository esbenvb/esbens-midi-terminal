//go:build windows && amd64

package hostmidi

// Windows: the device's WinMM inputs and outputs. Their names come from the
// driver: Windows' own USB-MIDI driver numbers them ("EMM MIDI server",
// "MIDIIN2 (EMM MIDI server)", ...), and the instrument names are then read
// from the device's descriptors (usbdesc_windows.go); a driver that puts the
// jack name in the port name ("EMM MIDI server JT MINI") is taken at its word.
//
// WinMM gives a USB-MIDI port to one program at a time with that driver: while
// emmterm has it open, other programs cannot open the original "EMM MIDI
// server" ports, only ours.
//
// Changes are found by listing the devices once a second. WinMM renumbers its
// devices when one comes or goes, so a Jack's refs (index + 1) are only good
// until the next change, which the bridge follows.

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"emmterm/internal/midi"
	"emmterm/internal/vport"
)

const pollEvery = time.Second

var (
	winmm                    = windows.NewLazySystemDLL("winmm.dll")
	procMidiInOpen           = winmm.NewProc("midiInOpen")
	procMidiInClose          = winmm.NewProc("midiInClose")
	procMidiInStart          = winmm.NewProc("midiInStart")
	procMidiInStop           = winmm.NewProc("midiInStop")
	procMidiInReset          = winmm.NewProc("midiInReset")
	procMidiInPrepareHeader  = winmm.NewProc("midiInPrepareHeader")
	procMidiInUnprepareHdr   = winmm.NewProc("midiInUnprepareHeader")
	procMidiInAddBuffer      = winmm.NewProc("midiInAddBuffer")
	procMidiOutOpen          = winmm.NewProc("midiOutOpen")
	procMidiOutClose         = winmm.NewProc("midiOutClose")
	procMidiOutReset         = winmm.NewProc("midiOutReset")
	procMidiOutShortMsg      = winmm.NewProc("midiOutShortMsg")
	procMidiOutLongMsg       = winmm.NewProc("midiOutLongMsg")
	procMidiOutPrepareHeader = winmm.NewProc("midiOutPrepareHeader")
	procMidiOutUnprepareHdr  = winmm.NewProc("midiOutUnprepareHeader")
)

const (
	callbackFunction = 0x30000
	mimData          = 0x3C3
	mimLongData      = 0x3C4
	mhdrDone         = 0x1

	inBuffers   = 8
	inBufferLen = 4096
	sendWait    = 10 * time.Second
)

// midiHdr is MIDIHDR on 64-bit Windows (120 bytes).
type midiHdr struct {
	Data          *byte
	BufferLength  uint32
	BytesRecorded uint32
	User          uintptr
	Flags         uint32
	_             uint32
	Next          uintptr
	Reserved      uintptr
	Offset        uint32
	_             uint32
	Reserved2     [8]uintptr
}

var _ = [1]struct{}{}[unsafe.Sizeof(midiHdr{})-120]

func mmErr(what string, r uintptr) error {
	if r == 0 {
		return nil
	}
	return fmt.Errorf("hostmidi: %s: MMRESULT %d", what, uint32(r))
}

type winSystem struct {
	mu       sync.Mutex
	key      string // the WinMM device list the cache below belongs to
	fns      []MIDIFunction
	fnsFound bool

	changes chan struct{}
	stop    chan struct{}
	once    sync.Once
	wg      sync.WaitGroup
}

// New starts watching WinMM's devices.
func New(clientName string) (System, error) {
	if err := winmm.Load(); err != nil {
		return nil, fmt.Errorf("hostmidi: %w", err)
	}
	s := &winSystem{changes: make(chan struct{}, 1), stop: make(chan struct{})}
	s.wg.Add(1)
	go s.poll()
	return s, nil
}

func winmmNames() (ins, outs []string, key string, err error) {
	eps, err := vport.ListEndpoints()
	if err != nil {
		return nil, nil, "", err
	}
	var b strings.Builder
	for _, e := range eps {
		fmt.Fprintf(&b, "%s %d %q\n", e.Kind, e.UniqueID, e.Name)
		// UniqueID is the WinMM index; ListEndpoints lists each kind in index order.
		if e.Kind == "source" {
			ins = append(ins, e.Name)
		} else {
			outs = append(outs, e.Name)
		}
	}
	return ins, outs, b.String(), nil
}

func (s *winSystem) poll() {
	defer s.wg.Done()
	t := time.NewTicker(pollEvery)
	defer t.Stop()
	_, _, last, _ := winmmNames()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
		}
		_, _, key, err := winmmNames()
		if err == nil && key != last {
			last = key
			select {
			case s.changes <- struct{}{}:
			default:
			}
		}
	}
}

func (s *winSystem) Changes() <-chan struct{} { return s.changes }

func (s *winSystem) DeviceNames() []string {
	ins, outs, _, _ := winmmNames()
	return append(ins, outs...)
}

// ErrNoDescriptors is what List returns when the device's ports are numbered and
// its descriptors could not be read to name them.
var ErrNoDescriptors = errors.New("hostmidi: the device's MIDI ports are numbered and its USB descriptors could not be read to name them")

func (s *winSystem) List(device string) ([]Jack, error) {
	ins, outs, key, err := winmmNames()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if key != s.key || !s.fnsFound {
		// Ask the device only when WinMM's list changed (or it was not found
		// last time): these are USB control requests.
		s.key = key
		s.fns, s.fnsFound = nil, false
		if needsDescriptors(ins, outs, device) {
			s.fns, s.fnsFound = usbMIDIFunctions(device)
		}
	}
	fns := s.fns
	s.mu.Unlock()

	jacks, unnamed := pairPorts(ins, outs, device, fns)
	if len(jacks) == 0 && unnamed > 0 {
		return nil, ErrNoDescriptors
	}
	out := make([]Jack, 0, len(jacks))
	for _, j := range jacks {
		jk := Jack{Name: j.Name}
		if j.In >= 0 {
			jk.Source = uint32(j.In) + 1
		}
		if j.Out >= 0 {
			jk.Dest = uint32(j.Out) + 1
		}
		out = append(out, jk)
	}
	return out, nil
}

// needsDescriptors reports whether a port of the device is numbered.
func needsDescriptors(ins, outs []string, device string) bool {
	for _, n := range append(append([]string(nil), ins...), outs...) {
		if pn, ok := ParsePortName(n, device); ok && pn.Jack == "" {
			return true
		}
	}
	return false
}

func (s *winSystem) Close() error {
	s.once.Do(func() {
		close(s.stop)
		s.wg.Wait()
	})
	return nil
}

// ---- links ----

var (
	registry  sync.Map // uintptr -> *winLink
	nextToken atomic.Uintptr
	inProc    = windows.NewCallback(midiInProc)
)

// midiInProc runs on a WinMM thread. It must not call WinMM, so it only copies
// and queues; buffers go back to the driver from the link's own goroutine.
func midiInProc(h, msg, inst, p1, p2 uintptr) uintptr {
	v, ok := registry.Load(inst)
	if !ok {
		return 0
	}
	l := v.(*winLink)
	switch msg {
	case mimData:
		st := byte(p1)
		n := shortLen(st)
		b := []byte{st, byte(p1 >> 8), byte(p1 >> 16)}[:n]
		l.deliver(b)
	case mimLongData:
		hdr := l.header(p1)
		if hdr == nil {
			return 0
		}
		if hdr.BytesRecorded > 0 {
			l.deliver(append([]byte(nil), unsafe.Slice(hdr.Data, hdr.BytesRecorded)...))
		}
		select {
		case l.requeue <- hdr:
		default:
		}
	}
	return 0
}

// shortLen is the length of a short message with status st.
func shortLen(st byte) int {
	switch {
	case st >= 0xF8, st == 0xF6:
		return 1
	case st == 0xF1, st == 0xF3, st&0xF0 == 0xC0, st&0xF0 == 0xD0:
		return 2
	default:
		return 3
	}
}

type winLink struct {
	name  string
	token uintptr
	hin   uintptr
	hout  uintptr
	recv  func([]byte)

	bufs    [inBuffers]*midiHdr
	data    [inBuffers][]byte
	requeue chan *midiHdr

	q       chan []byte
	done    chan struct{}
	closing atomic.Bool
	once    sync.Once

	wmu    sync.Mutex
	parser *midi.Parser
	outHdr midiHdr
}

func (s *winSystem) Open(j Jack, recv func([]byte)) (Link, error) {
	l := &winLink{name: j.Name, recv: recv, requeue: make(chan *midiHdr, inBuffers),
		q: make(chan []byte, 8192), done: make(chan struct{}), parser: midi.NewParser()}
	l.parser.MaxChunk = inBufferLen
	if j.Dest != 0 {
		var h uintptr
		r, _, _ := procMidiOutOpen.Call(uintptr(unsafe.Pointer(&h)), uintptr(j.Dest-1), 0, 0, 0)
		if err := mmErr("opening the output of "+j.Name, r); err != nil {
			return nil, err
		}
		l.hout = h
	}
	if j.Source != 0 {
		l.token = nextToken.Add(1)
		registry.Store(l.token, l)
		go l.deliverLoop()
		var h uintptr
		r, _, _ := procMidiInOpen.Call(uintptr(unsafe.Pointer(&h)), uintptr(j.Source-1), inProc, l.token, callbackFunction)
		if err := mmErr("opening the input of "+j.Name, r); err != nil {
			l.Close()
			return nil, err
		}
		l.hin = h
		for i := range l.bufs {
			l.data[i] = make([]byte, inBufferLen)
			l.bufs[i] = &midiHdr{Data: &l.data[i][0], BufferLength: inBufferLen}
			hdr := l.bufs[i]
			if r, _, _ := procMidiInPrepareHeader.Call(h, uintptr(unsafe.Pointer(hdr)), unsafe.Sizeof(*hdr)); r != 0 {
				l.Close()
				return nil, mmErr("preparing an input buffer", r)
			}
			procMidiInAddBuffer.Call(h, uintptr(unsafe.Pointer(hdr)), unsafe.Sizeof(*hdr))
		}
		go l.requeueLoop()
		if r, _, _ := procMidiInStart.Call(h); r != 0 {
			l.Close()
			return nil, mmErr("starting the input of "+j.Name, r)
		}
	}
	return l, nil
}

// header finds the input buffer whose address WinMM handed back (looked up,
// not converted, so that no integer becomes a Go pointer).
func (l *winLink) header(p uintptr) *midiHdr {
	for _, h := range l.bufs {
		if h != nil && uintptr(unsafe.Pointer(h)) == p {
			return h
		}
	}
	return nil
}

func (l *winLink) requeueLoop() {
	for {
		select {
		case hdr := <-l.requeue:
			if l.closing.Load() {
				continue
			}
			hdr.BytesRecorded = 0
			procMidiInAddBuffer.Call(l.hin, uintptr(unsafe.Pointer(hdr)), unsafe.Sizeof(*hdr))
		case <-l.done:
			return
		}
	}
}

func (l *winLink) deliver(b []byte) {
	select {
	case l.q <- b:
	default: // the callback must not block for long; a full queue drops
	}
}

func (l *winLink) deliverLoop() {
	for {
		select {
		case b := <-l.q:
			l.recv(b)
		case <-l.done:
			return
		}
	}
}

func (l *winLink) Send(b []byte) error {
	if l.hout == 0 || len(b) == 0 {
		return nil
	}
	l.wmu.Lock()
	defer l.wmu.Unlock()
	var err error
	l.parser.Feed(b, func(ev midi.Event) {
		if err != nil {
			return
		}
		if ev.SysEx {
			err = l.long(ev.Data)
			return
		}
		var msg uintptr
		for i, c := range ev.Data {
			msg |= uintptr(c) << (8 * i)
		}
		r, _, _ := procMidiOutShortMsg.Call(l.hout, msg)
		err = mmErr("sending to "+l.name, r)
	})
	return err
}

// long sends SysEx bytes and waits until the driver has taken them.
func (l *winLink) long(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	h := &l.outHdr
	*h = midiHdr{Data: &data[0], BufferLength: uint32(len(data))}
	size := unsafe.Sizeof(*h)
	if r, _, _ := procMidiOutPrepareHeader.Call(l.hout, uintptr(unsafe.Pointer(h)), size); r != 0 {
		return mmErr("preparing SysEx for "+l.name, r)
	}
	defer procMidiOutUnprepareHdr.Call(l.hout, uintptr(unsafe.Pointer(h)), size)
	if r, _, _ := procMidiOutLongMsg.Call(l.hout, uintptr(unsafe.Pointer(h)), size); r != 0 {
		return mmErr("sending SysEx to "+l.name, r)
	}
	deadline := time.Now().Add(sendWait)
	for atomic.LoadUint32(&h.Flags)&mhdrDone == 0 {
		if time.Now().After(deadline) {
			procMidiOutReset.Call(l.hout) // returns the buffer, so it can be unprepared
			return fmt.Errorf("hostmidi: %q did not take SysEx within %v", l.name, sendWait)
		}
		time.Sleep(time.Millisecond)
	}
	runtime.KeepAlive(data)
	return nil
}

func (l *winLink) Close() error {
	l.once.Do(func() {
		l.closing.Store(true)
		if l.hin != 0 {
			procMidiInStop.Call(l.hin)
			procMidiInReset.Call(l.hin) // hands every buffer back
			for _, hdr := range l.bufs {
				if hdr != nil {
					procMidiInUnprepareHdr.Call(l.hin, uintptr(unsafe.Pointer(hdr)), unsafe.Sizeof(*hdr))
				}
			}
			procMidiInClose.Call(l.hin)
		}
		if l.token != 0 {
			registry.Delete(l.token)
		}
		close(l.done)
		l.wmu.Lock()
		if l.hout != 0 {
			procMidiOutReset.Call(l.hout)
			procMidiOutClose.Call(l.hout)
		}
		l.wmu.Unlock()
	})
	return nil
}
