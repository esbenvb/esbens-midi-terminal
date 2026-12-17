//go:build darwin && cgo

package hostmidi

// macOS: CoreMIDI devices, entities and endpoints.
//
// Changes are found by polling (List once a second, compared with the last
// time). CoreMIDI's own list is kept current by the run loop in ../cmrun.
// Reading is not affected: an input port's read proc runs on
// CoreMIDI's own thread. As in internal/vport, that proc only copies the bytes
// and queues them, and reaches Go through an integer token, never a Go pointer.

/*
#cgo CFLAGS: -Wno-deprecated-declarations -Wno-unused-function
#cgo LDFLAGS: -framework CoreMIDI -framework CoreFoundation
#include <CoreMIDI/CoreMIDI.h>
#include <CoreFoundation/CoreFoundation.h>
#include <stdint.h>
#include <stdlib.h>

// Implemented in Go (//export below). Declaration only: this preamble is
// compiled into more than one C file.
extern void goHMRead(uintptr_t token, void *data, int n);

static void hmReadProc(const MIDIPacketList *pl, void *readRefCon, void *srcRefCon) {
	const MIDIPacket *p = &pl->packet[0];
	for (UInt32 i = 0; i < pl->numPackets; i++) {
		if (p->length > 0) {
			goHMRead((uintptr_t)srcRefCon, (void *)p->data, (int)p->length);
		}
		p = MIDIPacketNext(p);
	}
}

static int hmClientCreate(const char *name, uint32_t *client, uint32_t *in, uint32_t *out) {
	CFStringRef s = CFStringCreateWithCString(NULL, name, kCFStringEncodingUTF8);
	if (!s) return -1;
	MIDIClientRef c = 0;
	MIDIPortRef ip = 0, op = 0;
	OSStatus st = MIDIClientCreate(s, NULL, NULL, &c);
	if (st == noErr) st = MIDIInputPortCreate(c, s, hmReadProc, NULL, &ip);
	if (st == noErr) st = MIDIOutputPortCreate(c, s, &op);
	CFRelease(s);
	if (st != noErr && c) {
		MIDIClientDispose(c);
		c = ip = op = 0;
	}
	*client = (uint32_t)c;
	*in = (uint32_t)ip;
	*out = (uint32_t)op;
	return (int)st;
}

static int hmClientDispose(uint32_t client) { return (int)MIDIClientDispose((MIDIClientRef)client); }

static void hmGetString(uint32_t obj, char *out, int outLen) {
	out[0] = 0;
	CFStringRef s = NULL;
	if (MIDIObjectGetStringProperty((MIDIObjectRef)obj, kMIDIPropertyName, &s) == noErr && s) {
		if (!CFStringGetCString(s, out, outLen, kCFStringEncodingUTF8)) out[0] = 0;
		CFRelease(s);
	}
}

static int hmOffline(uint32_t obj) {
	SInt32 v = 0;
	if (MIDIObjectGetIntegerProperty((MIDIObjectRef)obj, kMIDIPropertyOffline, &v) != noErr) return 0;
	return v != 0;
}

static int hmDeviceCount(void) { return (int)MIDIGetNumberOfDevices(); }
static uint32_t hmDevice(int i) { return (uint32_t)MIDIGetDevice((ItemCount)i); }
static int hmEntityCount(uint32_t d) { return (int)MIDIDeviceGetNumberOfEntities((MIDIDeviceRef)d); }
static uint32_t hmEntity(uint32_t d, int i) { return (uint32_t)MIDIDeviceGetEntity((MIDIDeviceRef)d, (ItemCount)i); }
static int hmSourceCount(uint32_t e) { return (int)MIDIEntityGetNumberOfSources((MIDIEntityRef)e); }
static uint32_t hmSource(uint32_t e, int i) { return (uint32_t)MIDIEntityGetSource((MIDIEntityRef)e, (ItemCount)i); }
static int hmDestCount(uint32_t e) { return (int)MIDIEntityGetNumberOfDestinations((MIDIEntityRef)e); }
static uint32_t hmDest(uint32_t e, int i) { return (uint32_t)MIDIEntityGetDestination((MIDIEntityRef)e, (ItemCount)i); }

static int hmConnect(uint32_t in, uint32_t src, uintptr_t token) {
	return (int)MIDIPortConnectSource((MIDIPortRef)in, (MIDIEndpointRef)src, (void *)token);
}
static int hmDisconnect(uint32_t in, uint32_t src) {
	return (int)MIDIPortDisconnectSource((MIDIPortRef)in, (MIDIEndpointRef)src);
}

// Sends n bytes to a destination, in packets small enough for the stack buffer.
static int hmSend(uint32_t out, uint32_t dst, const void *data, int n) {
	Byte buf[2048] __attribute__((aligned(8)));
	int off = 0;
	while (off < n) {
		int len = n - off;
		if (len > 1024) len = 1024;
		MIDIPacketList *pl = (MIDIPacketList *)buf;
		MIDIPacket *pkt = MIDIPacketListInit(pl);
		pkt = MIDIPacketListAdd(pl, sizeof(buf), pkt, 0, (ByteCount)len, (const Byte *)data + off);
		if (!pkt) return -1;
		OSStatus st = MIDISend((MIDIPortRef)out, (MIDIEndpointRef)dst, pl);
		if (st != noErr) return (int)st;
		off += len;
	}
	return 0;
}
*/
import "C"

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"emmterm/internal/cmrun"
)

// pollEvery is how often the setup is listed to find changes.
const pollEvery = time.Second

var (
	registry  sync.Map // uintptr -> *cmLink
	nextToken atomic.Uintptr
)

type cmSystem struct {
	client, in, out uint32

	changes chan struct{}
	stop    chan struct{}
	once    sync.Once
	wg      sync.WaitGroup
}

// New creates the CoreMIDI client that reads and writes the device's jacks.
// clientName is what CoreMIDI shows as the application connected to them.
func New(clientName string) (System, error) {
	if err := cmrun.Start(); err != nil { // without it, List would never change
		return nil, fmt.Errorf("hostmidi: %w", err)
	}
	cname := C.CString(clientName)
	defer C.free(unsafe.Pointer(cname))
	var c, in, out C.uint32_t
	if st := C.hmClientCreate(cname, &c, &in, &out); st != 0 {
		return nil, fmt.Errorf("hostmidi: creating the CoreMIDI client: OSStatus %d", int(st))
	}
	s := &cmSystem{
		client: uint32(c), in: uint32(in), out: uint32(out),
		changes: make(chan struct{}, 1),
		stop:    make(chan struct{}),
	}
	s.wg.Add(1)
	go s.poll(snapshot()) // (taken here: nothing that changes from now on is missed)
	return s, nil
}

func cString(obj uint32) string {
	var buf [1024]C.char
	C.hmGetString(C.uint32_t(obj), &buf[0], 1024)
	return C.GoString(&buf[0])
}

func offline(obj uint32) bool { return C.hmOffline(C.uint32_t(obj)) != 0 }

// snapshot is everything poll compares: every device's jacks, offline ones
// included, with their names and refs.
func snapshot() string {
	var b strings.Builder
	for i := 0; i < int(C.hmDeviceCount()); i++ {
		d := uint32(C.hmDevice(C.int(i)))
		fmt.Fprintf(&b, "D%d %q %v\n", d, cString(d), offline(d))
		for j := 0; j < int(C.hmEntityCount(C.uint32_t(d))); j++ {
			e := uint32(C.hmEntity(C.uint32_t(d), C.int(j)))
			fmt.Fprintf(&b, " E%d %q %v", e, cString(e), offline(e))
			for k := 0; k < int(C.hmSourceCount(C.uint32_t(e))); k++ {
				s := uint32(C.hmSource(C.uint32_t(e), C.int(k)))
				fmt.Fprintf(&b, " S%d %q %v", s, cString(s), offline(s))
			}
			for k := 0; k < int(C.hmDestCount(C.uint32_t(e))); k++ {
				s := uint32(C.hmDest(C.uint32_t(e), C.int(k)))
				fmt.Fprintf(&b, " T%d %q %v", s, cString(s), offline(s))
			}
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func (s *cmSystem) poll(last string) {
	defer s.wg.Done()
	t := time.NewTicker(pollEvery)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
		}
		if now := snapshot(); now != last {
			last = now
			select {
			case s.changes <- struct{}{}:
			default:
			}
		}
	}
}

func (s *cmSystem) Changes() <-chan struct{} { return s.changes }

func (s *cmSystem) DeviceNames() []string {
	var out []string
	for i := 0; i < int(C.hmDeviceCount()); i++ {
		out = append(out, cString(uint32(C.hmDevice(C.int(i)))))
	}
	return out
}

// List pairs the k-th source of an entity with its k-th destination (a USB-MIDI
// jack pair is one entity with one of each). The name is the source's, else the
// destination's, else the entity's.
func (s *cmSystem) List(device string) ([]Jack, error) {
	var out []Jack
	for i := 0; i < int(C.hmDeviceCount()); i++ {
		d := uint32(C.hmDevice(C.int(i)))
		if !strings.EqualFold(cString(d), device) || offline(d) {
			continue
		}
		for j := 0; j < int(C.hmEntityCount(C.uint32_t(d))); j++ {
			e := uint32(C.hmEntity(C.uint32_t(d), C.int(j)))
			if offline(e) {
				continue
			}
			ns, nd := int(C.hmSourceCount(C.uint32_t(e))), int(C.hmDestCount(C.uint32_t(e)))
			for k := 0; k < max(ns, nd); k++ {
				var jk Jack
				if k < ns {
					if ep := uint32(C.hmSource(C.uint32_t(e), C.int(k))); !offline(ep) {
						jk.Source = ep
					}
				}
				if k < nd {
					if ep := uint32(C.hmDest(C.uint32_t(e), C.int(k))); !offline(ep) {
						jk.Dest = ep
					}
				}
				if jk.Source == 0 && jk.Dest == 0 {
					continue
				}
				for _, ep := range []uint32{jk.Source, jk.Dest, e} {
					if ep != 0 && jk.Name == "" {
						jk.Name = cString(ep)
					}
				}
				out = append(out, jk)
			}
		}
	}
	return out, nil
}

func (s *cmSystem) Open(j Jack, recv func([]byte)) (Link, error) {
	l := &cmLink{s: s, jack: j, recv: recv, q: make(chan []byte, 8192), done: make(chan struct{})}
	if j.Source != 0 {
		l.token = nextToken.Add(1)
		registry.Store(l.token, l)
		go l.deliverLoop()
		if st := C.hmConnect(C.uint32_t(s.in), C.uint32_t(j.Source), C.uintptr_t(l.token)); st != 0 {
			l.Close()
			return nil, fmt.Errorf("hostmidi: connecting to %q: OSStatus %d", j.Name, int(st))
		}
		l.connected = true
	}
	return l, nil
}

func (s *cmSystem) Close() error {
	var err error
	s.once.Do(func() {
		close(s.stop)
		s.wg.Wait()
		if st := C.hmClientDispose(C.uint32_t(s.client)); st != 0 {
			err = fmt.Errorf("hostmidi: MIDIClientDispose: OSStatus %d", int(st))
		}
	})
	return err
}

type cmLink struct {
	s         *cmSystem
	jack      Jack
	recv      func([]byte)
	token     uintptr
	connected bool

	q    chan []byte
	done chan struct{}
	once sync.Once
}

// deliver runs on CoreMIDI's thread: queue the bytes, and only if the queue is
// full wait a moment (back-pressure) before giving up on this chunk.
func (l *cmLink) deliver(b []byte) {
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

func (l *cmLink) deliverLoop() {
	for {
		select {
		case b := <-l.q:
			l.recv(b)
		case <-l.done:
			return
		}
	}
}

func (l *cmLink) Send(b []byte) error {
	if len(b) == 0 || l.jack.Dest == 0 {
		return nil
	}
	select {
	case <-l.done:
		return errors.New("hostmidi: link closed")
	default:
	}
	if st := C.hmSend(C.uint32_t(l.s.out), C.uint32_t(l.jack.Dest), unsafe.Pointer(&b[0]), C.int(len(b))); st != 0 {
		return fmt.Errorf("hostmidi: MIDISend to %q: OSStatus %d", l.jack.Name, int(st))
	}
	return nil
}

func (l *cmLink) Close() error {
	l.once.Do(func() {
		if l.connected {
			C.hmDisconnect(C.uint32_t(l.s.in), C.uint32_t(l.jack.Source))
		}
		if l.token != 0 {
			registry.Delete(l.token)
		}
		close(l.done)
	})
	return nil
}

//export goHMRead
func goHMRead(token C.uintptr_t, data unsafe.Pointer, n C.int) {
	v, ok := registry.Load(uintptr(token))
	if !ok {
		return
	}
	v.(*cmLink).deliver(C.GoBytes(data, n))
}
