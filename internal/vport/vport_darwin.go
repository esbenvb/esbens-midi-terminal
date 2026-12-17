//go:build darwin && cgo

package vport

// macOS backend: virtual CoreMIDI endpoints, or, where emmterm's own driver is
// installed, endpoints of that (driver_darwin.go). What follows is about the
// virtual ones.
//
// MIDISourceCreate / MIDIDestinationCreate make endpoints that belong to no
// device, so their name and display name are exactly the string we pass in. The
// "to be deprecated" legacy calls are used on purpose: they are what every
// vendor tool and DAW has been tested against, and what the mainframe's own
// CoreMIDI helper uses.
//
// Threading: CoreMIDI calls the destination's read proc on its own real-time
// thread. The proc only copies the bytes and queues them; one goroutine per port
// drains the queue in order, so a slow network can never stall CoreMIDI's thread
// for longer than the short grace period in deliver(). Callbacks reach Go through
// small integer tokens looked up in a registry, never through Go pointers, so a
// late callback for a port that was just disposed finds nothing and does nothing.

/*
#cgo CFLAGS: -Wno-deprecated-declarations -Wno-unused-function
#cgo LDFLAGS: -framework CoreMIDI -framework CoreFoundation
#include <CoreMIDI/CoreMIDI.h>
#include <CoreFoundation/CoreFoundation.h>
#include <stdint.h>
#include <stdlib.h>

// Implemented in Go (//export below). Declaration only: this preamble is
// compiled into more than one C file.
extern void goVPRead(uintptr_t token, void *data, int n);

static void vpReadProc(const MIDIPacketList *pl, void *readRefCon, void *srcRefCon) {
	const MIDIPacket *p = &pl->packet[0];
	for (UInt32 i = 0; i < pl->numPackets; i++) {
		if (p->length > 0) {
			goVPRead((uintptr_t)readRefCon, (void *)p->data, (int)p->length);
		}
		p = MIDIPacketNext(p);
	}
}

static int vpClientCreate(const char *name, uint32_t *client) {
	CFStringRef s = CFStringCreateWithCString(NULL, name, kCFStringEncodingUTF8);
	if (!s) return -1;
	MIDIClientRef c = 0;
	OSStatus st = MIDIClientCreate(s, NULL, NULL, &c);
	CFRelease(s);
	*client = (uint32_t)c;
	return (int)st;
}

static int vpClientDispose(uint32_t client) { return (int)MIDIClientDispose((MIDIClientRef)client); }

// Creates the source and the destination, both named exactly name.
static int vpPairCreate(uint32_t client, const char *name, uintptr_t token, uint32_t *src, uint32_t *dst) {
	CFStringRef s = CFStringCreateWithCString(NULL, name, kCFStringEncodingUTF8);
	if (!s) return -1;
	MIDIEndpointRef so = 0, de = 0;
	OSStatus st = MIDISourceCreate((MIDIClientRef)client, s, &so);
	if (st == noErr) st = MIDIDestinationCreate((MIDIClientRef)client, s, vpReadProc, (void *)token, &de);
	CFRelease(s);
	if (st != noErr) {
		if (so) MIDIEndpointDispose(so);
		so = de = 0;
	}
	*src = (uint32_t)so;
	*dst = (uint32_t)de;
	return (int)st;
}

static void vpDispose(uint32_t ep) { if (ep) MIDIEndpointDispose((MIDIEndpointRef)ep); }

static int vpSetUID(uint32_t obj, int32_t uid) {
	return (int)MIDIObjectSetIntegerProperty((MIDIObjectRef)obj, kMIDIPropertyUniqueID, (SInt32)uid);
}

static int32_t vpGetUID(uint32_t obj) {
	SInt32 u = 0;
	MIDIObjectGetIntegerProperty((MIDIObjectRef)obj, kMIDIPropertyUniqueID, &u);
	return (int32_t)u;
}

// Sends n bytes out of a virtual source, in packets small enough for the stack buffer.
static int vpEmit(uint32_t src, const void *data, int n) {
	Byte buf[2048] __attribute__((aligned(8)));
	int off = 0;
	while (off < n) {
		int len = n - off;
		if (len > 1024) len = 1024;
		MIDIPacketList *pl = (MIDIPacketList *)buf;
		MIDIPacket *pkt = MIDIPacketListInit(pl);
		pkt = MIDIPacketListAdd(pl, sizeof(buf), pkt, 0, (ByteCount)len, (const Byte *)data + off);
		if (!pkt) return -1;
		OSStatus st = MIDIReceived((MIDIEndpointRef)src, pl);
		if (st != noErr) return (int)st;
		off += len;
	}
	return 0;
}

static int vpCount(int dest) { return dest ? (int)MIDIGetNumberOfDestinations() : (int)MIDIGetNumberOfSources(); }
static uint32_t vpEndpoint(int dest, int i) {
	return dest ? (uint32_t)MIDIGetDestination((ItemCount)i) : (uint32_t)MIDIGetSource((ItemCount)i);
}

static void vpGetString(uint32_t obj, CFStringRef prop, char *out, int outLen) {
	out[0] = 0;
	CFStringRef s = NULL;
	if (MIDIObjectGetStringProperty((MIDIObjectRef)obj, prop, &s) == noErr && s) {
		if (!CFStringGetCString(s, out, outLen, kCFStringEncodingUTF8)) out[0] = 0;
		CFRelease(s);
	}
}

static void vpInfo(uint32_t ep, char *name, int nameLen, char *disp, int dispLen) {
	vpGetString(ep, kMIDIPropertyName, name, nameLen);
	vpGetString(ep, kMIDIPropertyDisplayName, disp, dispLen);
}
*/
import "C"

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"emmterm/internal/cmrun"
)

// registry maps callback tokens to ports.
var (
	registry  sync.Map // uintptr -> *cmPort
	nextToken atomic.Uintptr
)

type cmBackend struct {
	client uint32
	drv    *drvConn // nil: no driver, see drvErr
	drvErr error

	mu    sync.Mutex
	ports map[string]*cmPort
	log   *slog.Logger
	told  bool // the log says which kind of port is in use
}

// NewBackend creates the CoreMIDI client that will own every port. clientName is
// what CoreMIDI shows as the owning application.
func NewBackend(clientName string) (Backend, error) {
	if err := CheckName(clientName); err != nil {
		return nil, err
	}
	if err := cmrun.Start(); err != nil {
		return nil, fmt.Errorf("vport: %w", err)
	}
	cname := C.CString(clientName)
	defer C.free(unsafe.Pointer(cname))
	var c C.uint32_t
	if st := C.vpClientCreate(cname, &c); st != 0 {
		return nil, fmt.Errorf("vport: MIDIClientCreate: OSStatus %d", int(st))
	}
	b := &cmBackend{client: uint32(c), ports: map[string]*cmPort{}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	b.drv, b.drvErr = drvDial(b.client)
	return b, nil
}

// SetLogger sets where the backend says which kind of port it makes.
func (b *cmBackend) SetLogger(l *slog.Logger) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.log = l
}

// tell says once what kind of ports this run has. Called with mu held.
func (b *cmBackend) tell() {
	if b.told {
		return
	}
	b.told = true
	switch {
	case b.drv != nil:
		b.log.Info("using the emmterm driver: big SysEx dumps go to applications at full speed")
	case errors.Is(b.drvErr, errNoDriver):
		b.log.Info("the emmterm driver is not installed: big SysEx dumps go to applications at 7.9 KB/s (\"emmterm driver install\" lifts that)")
	default:
		b.log.Warn("the emmterm driver cannot be used: big SysEx dumps go to applications at 7.9 KB/s (\"emmterm driver install\" may help)", "err", b.drvErr)
	}
}

func (b *cmBackend) Create(name string) (Port, error) {
	if err := CheckName(name); err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, dup := b.ports[name]; dup {
		return nil, ErrDuplicate
	}
	p := &cmPort{
		name: name,
		b:    b,
		q:    make(chan []byte, 8192),
		done: make(chan struct{}),
	}
	p.token = nextToken.Add(1)
	registry.Store(p.token, p)

	b.tell()
	if b.drv != nil {
		err := b.drv.open(p)
		if err == nil {
			go p.deliverLoop()
			b.ports[name] = p
			return p, nil
		}
		b.log.Warn("no port of the emmterm driver: using a virtual port, with big SysEx dumps slowed down", "name", name, "err", err)
	}
	cname := C.CString(name)
	defer C.free(unsafe.Pointer(cname))
	var src, dst C.uint32_t
	if st := C.vpPairCreate(C.uint32_t(b.client), cname, C.uintptr_t(p.token), &src, &dst); st != 0 {
		registry.Delete(p.token)
		return nil, fmt.Errorf("vport: creating %q: OSStatus %d", name, int(st))
	}
	p.src, p.dst = uint32(src), uint32(dst)
	p.out = newCMPacer(p.emitNow)
	p.srcUID = assignUID(p.src, name, "source")
	p.dstUID = assignUID(p.dst, name, "destination")

	go p.deliverLoop()
	b.ports[name] = p
	return p, nil
}

// assignUID gives the endpoint its stable ID, stepping past collisions. If no
// ID can be set the system-assigned one stays (it just will not survive a
// restart) and is returned.
func assignUID(ep uint32, name, role string) int32 {
	for attempt := 0; attempt < 64; attempt++ {
		uid := StableUID(name, role, attempt)
		st := C.vpSetUID(C.uint32_t(ep), C.int32_t(uid))
		if st == 0 {
			return uid
		}
		if int(st) != int(C.kMIDIIDNotUnique) {
			break
		}
	}
	return int32(C.vpGetUID(C.uint32_t(ep)))
}

func (b *cmBackend) Close() error {
	b.mu.Lock()
	ports := b.ports
	b.ports = map[string]*cmPort{}
	b.mu.Unlock()
	for _, p := range ports {
		p.dispose()
	}
	if b.drv != nil {
		b.drv.close()
	}
	if st := C.vpClientDispose(C.uint32_t(b.client)); st != 0 {
		return fmt.Errorf("vport: MIDIClientDispose: OSStatus %d", int(st))
	}
	return nil
}

type cmPort struct {
	name     string
	b        *cmBackend
	token    uintptr
	src, dst uint32
	srcUID   int32
	dstUID   int32

	handler atomic.Pointer[func([]byte)]
	q       chan []byte
	done    chan struct{}
	dropped atomic.Uint64
	once    sync.Once
	out     *cmPacer // macOS silences a virtual source that sends too much: see cm_pace.go

	drv        *drvConn // not nil: a port of the driver, which has feed and back instead of src, dst and out
	feed, back uint32
}

func (p *cmPort) Name() string { return p.name }

func (p *cmPort) OnReceive(fn func([]byte)) {
	if fn == nil {
		p.handler.Store(nil)
		return
	}
	p.handler.Store(&fn)
}

func (p *cmPort) Stats() Stats {
	return Stats{RxDropped: p.dropped.Load(), SourceUID: p.srcUID, DestinationUID: p.dstUID}
}

// Emit never waits: SysEx beyond what macOS lets through at once is sent by and
// by (cm_pace.go). A nil error then means that it was taken, not that it is out.
// A port of the driver sends everything at once.
func (p *cmPort) Emit(b []byte) error {
	if p.drv == nil {
		return p.out.emit(b)
	}
	select {
	case <-p.done:
		return errCMClosed
	default:
		return p.drv.send(p.feed, b)
	}
}

// emitNow hands b to CoreMIDI.
func (p *cmPort) emitNow(b []byte) error {
	if st := C.vpEmit(C.uint32_t(p.src), unsafe.Pointer(&b[0]), C.int(len(b))); st != 0 {
		return fmt.Errorf("vport: MIDIReceived: OSStatus %d", int(st))
	}
	return nil
}

// deliver runs on CoreMIDI's thread: queue the bytes, and only if the queue is
// full wait a moment (back-pressure) before giving up on this chunk.
func (p *cmPort) deliver(b []byte) {
	select {
	case p.q <- b:
		return
	default:
	}
	t := time.NewTimer(200 * time.Millisecond)
	defer t.Stop()
	select {
	case p.q <- b:
	case <-t.C:
		p.dropped.Add(1)
	case <-p.done:
	}
}

func (p *cmPort) deliverLoop() {
	for {
		select {
		case b := <-p.q:
			if h := p.handler.Load(); h != nil {
				(*h)(b)
			} else {
				p.dropped.Add(1)
			}
		case <-p.done:
			return
		}
	}
}

func (p *cmPort) dispose() {
	p.once.Do(func() {
		registry.Delete(p.token)
		close(p.done)
		if p.drv != nil {
			p.drv.release(p) // the driver takes the device offline
			return
		}
		p.out.close() // nothing is sent from here on
		C.vpDispose(C.uint32_t(p.src))
		C.vpDispose(C.uint32_t(p.dst))
	})
}

func (p *cmPort) Close() error {
	p.b.mu.Lock()
	if p.b.ports[p.name] == p {
		delete(p.b.ports, p.name)
	}
	p.b.mu.Unlock()
	p.dispose()
	return nil
}

//export goVPRead
func goVPRead(token C.uintptr_t, data unsafe.Pointer, n C.int) {
	v, ok := registry.Load(uintptr(token))
	if !ok {
		return
	}
	v.(*cmPort).deliver(C.GoBytes(data, n))
}

// ListEndpoints returns every MIDI source and destination CoreMIDI currently
// knows, as the system itself names them.
func ListEndpoints() ([]Endpoint, error) {
	var out []Endpoint
	for _, dest := range []bool{false, true} {
		kind, d := "source", C.int(0)
		if dest {
			kind, d = "destination", 1
		}
		n := int(C.vpCount(d))
		for i := 0; i < n; i++ {
			ep := C.vpEndpoint(d, C.int(i))
			var name, disp [1024]C.char
			C.vpInfo(ep, &name[0], 1024, &disp[0], 1024)
			out = append(out, Endpoint{
				Kind:        kind,
				Name:        C.GoString(&name[0]),
				DisplayName: C.GoString(&disp[0]),
				UniqueID:    int32(C.vpGetUID(ep)),
			})
		}
	}
	return out, nil
}
