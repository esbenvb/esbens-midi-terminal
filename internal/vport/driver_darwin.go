//go:build darwin && cgo

package vport

// Ports that belong to emmterm's CoreMIDI driver (../cmdriver), which macOS does
// not slow down as it does virtual ones (cm_pace.go). The driver is optional: see
// cmBackend.Create for what happens without it.

/*
#include <CoreMIDI/CoreMIDI.h>
#include <stdint.h>

extern void goDrvRead(uintptr_t token, void *data, int n);

// One input port serves all connections; the token comes with the connection.
static void drvReadProc(const MIDIPacketList *pl, void *readRefCon, void *srcRefCon) {
	const MIDIPacket *p = &pl->packet[0];
	for (UInt32 i = 0; i < pl->numPackets; i++) {
		if (p->length > 0) goDrvRead((uintptr_t)srcRefCon, (void *)p->data, (int)p->length);
		p = MIDIPacketNext(p);
	}
}

static int drvPorts(uint32_t client, uint32_t *in, uint32_t *out) {
	MIDIPortRef i = 0, o = 0;
	OSStatus st = MIDIInputPortCreate((MIDIClientRef)client, CFSTR("driver in"), drvReadProc, NULL, &i);
	if (st == noErr) st = MIDIOutputPortCreate((MIDIClientRef)client, CFSTR("driver out"), &o);
	*in = (uint32_t)i;
	*out = (uint32_t)o;
	return (int)st;
}

// The endpoint with that unique ID, or 0. (Hidden ones are found this way only.)
static uint32_t drvFind(int32_t uid, int dest) {
	MIDIObjectRef o = 0;
	MIDIObjectType t = kMIDIObjectType_Other;
	if (MIDIObjectFindByUniqueID((MIDIUniqueID)uid, &o, &t) != noErr) return 0;
	t &= ~kMIDIObjectType_ExternalMask;
	return t == (dest ? kMIDIObjectType_Destination : kMIDIObjectType_Source) ? (uint32_t)o : 0;
}

static int drvConnect(uint32_t in, uint32_t src, uintptr_t token) {
	return (int)MIDIPortConnectSource((MIDIPortRef)in, (MIDIEndpointRef)src, (void *)token);
}
static void drvDisconnect(uint32_t in, uint32_t src) { MIDIPortDisconnectSource((MIDIPortRef)in, (MIDIEndpointRef)src); }
static void drvPortDispose(uint32_t p) { if (p) MIDIPortDispose((MIDIPortRef)p); }

// Whether applications (this one, for all others) find the endpoints in the lists.
static int drvListed(uint32_t src, uint32_t dst) {
	int n = 0;
	for (ItemCount i = MIDIGetNumberOfSources(); i-- > 0;) n += MIDIGetSource(i) == src;
	for (ItemCount i = MIDIGetNumberOfDestinations(); i-- > 0;) n += MIDIGetDestination(i) == dst;
	return n;
}

static int drvSend(uint32_t out, uint32_t dst, const void *data, int n) {
	Byte buf[2048] __attribute__((aligned(8)));
	for (int off = 0; off < n;) {
		int len = n - off > 1024 ? 1024 : n - off;
		MIDIPacketList *pl = (MIDIPacketList *)buf;
		if (!MIDIPacketListAdd(pl, sizeof buf, MIDIPacketListInit(pl), 0, (ByteCount)len, (const Byte *)data + off)) return -1;
		OSStatus st = MIDISend((MIDIPortRef)out, (MIDIEndpointRef)dst, pl);
		if (st != noErr) return (int)st;
		off += len;
	}
	return 0;
}

// Removes the driver's devices from the MIDI settings; returns how many, or an error below 0.
static int drvForget(void) {
	int n = 0;
	for (ItemCount i = MIDIGetNumberOfDevices(); i-- > 0;) {
		MIDIDeviceRef d = MIDIGetDevice(i);
		CFStringRef s = NULL;
		if (MIDIObjectGetStringProperty(d, kMIDIPropertyDriverOwner, &s) != noErr || !s) continue;
		int ours = CFEqual(s, CFSTR("dk.vonbuchwald.emmterm.driver"));
		CFRelease(s);
		if (!ours) continue;
		if (MIDISetupRemoveDevice(d) != noErr) return -1;
		n++;
	}
	return n;
}
*/
import "C"

import (
	"errors"
	"fmt"
	"sync"
	"time"
	"unsafe"
)

var (
	errNoDriver   = errors.New("the emmterm driver is not installed")
	errDrvVersion = errors.New("the installed emmterm driver is of another version")
)

const drvTimeout = 3 * time.Second

// findUID returns the endpoint with that unique ID, hidden or not; 0 if there is none.
func findUID(uid int32, dest bool) uint32 {
	var d C.int
	if dest {
		d = 1
	}
	return uint32(C.drvFind(C.int32_t(uid), d))
}

// drvConn is the backend's connection to the driver.
type drvConn struct {
	in, out  uint32
	ctlSrc   uint32
	ctlDst   uint32
	ctlToken uintptr

	mu      sync.Mutex // one request at a time
	req     uint32
	buf     []byte // the reply that is coming in (only touched by CoreMIDI's thread)
	answers chan drvAnswer
}

// drvDial connects to the driver and asks for its version.
func drvDial(client uint32) (*drvConn, error) {
	src, dst := findUID(drvCtlSrc, false), findUID(drvCtlDst, true)
	if src == 0 || dst == 0 {
		return nil, errNoDriver
	}
	d := &drvConn{ctlSrc: src, ctlDst: dst, answers: make(chan drvAnswer, 8), req: uint32(time.Now().UnixNano())}
	var in, out C.uint32_t
	if st := C.drvPorts(C.uint32_t(client), &in, &out); st != 0 {
		return nil, fmt.Errorf("the emmterm driver: creating ports: OSStatus %d", int(st))
	}
	d.in, d.out = uint32(in), uint32(out)
	d.ctlToken = nextToken.Add(1)
	registry.Store(d.ctlToken, d)
	if err := d.connect(d.ctlSrc, d.ctlToken); err != nil {
		d.close()
		return nil, err
	}
	a, err := d.ask(drvHello, 0, 0, "")
	if err == nil && (a.version != drvVersion || a.status != drvOK) {
		err = errDrvVersion
	}
	if err != nil {
		d.close()
		return nil, err
	}
	return d, nil
}

func (d *drvConn) close() {
	registry.Delete(d.ctlToken)
	C.drvPortDispose(C.uint32_t(d.in))
	C.drvPortDispose(C.uint32_t(d.out))
}

// reply collects the driver's answers. Other emmterms get theirs through the same
// port, so ask looks at the number.
func (d *drvConn) reply(b []byte) {
	for _, c := range b {
		if c == 0xF0 {
			d.buf = d.buf[:0]
		}
		if len(d.buf) < drvReplyLn {
			d.buf = append(d.buf, c)
		}
		if c != 0xF7 {
			continue
		}
		if a, ok := parseDrvAnswer(d.buf); ok {
			select {
			case d.answers <- a:
			default:
			}
		}
	}
}

func (d *drvConn) send(dst uint32, b []byte) error {
	if len(b) == 0 {
		return nil
	}
	if st := C.drvSend(C.uint32_t(d.out), C.uint32_t(dst), unsafe.Pointer(&b[0]), C.int(len(b))); st != 0 {
		return fmt.Errorf("vport: MIDISend to the driver: OSStatus %d", int(st))
	}
	return nil
}

func (d *drvConn) ask(op byte, srcUID, dstUID int32, name string) (drvAnswer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.req = (d.req + 1) & 0x0FFFFFFF
	if err := d.send(d.ctlDst, drvRequest(op, d.req, srcUID, dstUID, name)); err != nil {
		return drvAnswer{}, err
	}
	t := time.NewTimer(drvTimeout)
	defer t.Stop()
	for {
		select {
		case a := <-d.answers:
			if a.req == d.req && a.op == op {
				return a, nil
			}
		case <-t.C:
			return drvAnswer{}, errors.New("the emmterm driver does not answer")
		}
	}
}

// open makes p a port of the driver.
func (d *drvConn) open(p *cmPort) error {
	if len(p.name) > drvNameMax {
		return errors.New("the name is too long for the emmterm driver")
	}
	a, err := d.ask(drvOpen, StableUID(p.name, "source", 0), StableUID(p.name, "destination", 0), p.name)
	if err != nil {
		return err
	}
	switch a.status {
	case drvOK:
	case drvBusy:
		return errors.New("another emmterm has a port of that name")
	case drvFull:
		return errors.New("the emmterm driver has no room for more names")
	default:
		return fmt.Errorf("the emmterm driver could not make the device (status %d)", a.status)
	}
	feed, back := findUID(a.feed, true), findUID(a.back, false)
	if feed == 0 || back == 0 {
		return errors.New("the emmterm driver's hidden ports are not there")
	}
	p.drv, p.feed, p.back = d, feed, back
	p.srcUID, p.dstUID = a.src, a.dst
	// The device is online from here on, until this connection is gone.
	if err := d.connect(p.back, p.token); err != nil {
		p.drv = nil
		return err
	}
	p.src, p.dst = findUID(p.srcUID, false), findUID(p.dstUID, true)
	if !p.listed(2) {
		d.release(p)
		p.drv = nil
		return errors.New("the emmterm driver's device does not appear")
	}
	return nil
}

func (d *drvConn) connect(src uint32, token uintptr) error {
	if st := C.drvConnect(C.uint32_t(d.in), C.uint32_t(src), C.uintptr_t(token)); st != 0 {
		return fmt.Errorf("connecting to the emmterm driver: OSStatus %d", int(st))
	}
	return nil
}

// release gives the port back; the driver then takes its device offline.
func (d *drvConn) release(p *cmPort) {
	C.drvDisconnect(C.uint32_t(d.in), C.uint32_t(p.back))
	p.listed(0)
}

// listed waits until n of the port's two endpoints are in the system's lists. The
// driver does its part on the MIDI server's main thread, a few milliseconds later.
func (p *cmPort) listed(n int) bool {
	for end := time.Now().Add(2 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		if int(C.drvListed(C.uint32_t(p.src), C.uint32_t(p.dst))) == n {
			return true
		}
		if time.Now().After(end) {
			return false
		}
	}
}

//export goDrvRead
func goDrvRead(token C.uintptr_t, data unsafe.Pointer, n C.int) {
	v, ok := registry.Load(uintptr(token))
	if !ok {
		return
	}
	b := C.GoBytes(data, n)
	switch x := v.(type) {
	case *cmPort:
		x.deliver(b)
	case *drvConn:
		x.reply(b)
	}
}

// DriverStatus asks the running driver whether it is there and fits this emmterm:
// nil if so. It starts the Mac's MIDI server if that is not running.
func DriverStatus() error {
	b, err := NewBackend("emmterm driver check")
	if err != nil {
		return err
	}
	defer b.Close()
	return b.(*cmBackend).drvErr
}

// ForgetDriverDevices removes what an uninstalled driver left in the MIDI settings.
// saved reports whether the settings on disk are rid of it: the MIDI server writes
// them some time later, and not at all if it ends first, which it does soon after
// its last client has gone. So this stays connected, and tries again.
func ForgetDriverDevices(saved func() bool) (int, error) {
	b, err := NewBackend("emmterm driver uninstall")
	if err != nil {
		return 0, err
	}
	defer b.Close()
	total := 0
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		n := int(C.drvForget())
		if n < 0 {
			return total, errors.New("the driver's devices could not be removed from the MIDI settings")
		}
		total += n
		if n == 0 && saved() {
			return total, nil
		}
		if time.Now().After(end) {
			return total, errors.New("the driver is removed, but macOS has not saved its MIDI settings without the driver's devices: they may come back greyed out in Audio MIDI Setup, where they can be deleted")
		}
	}
}
