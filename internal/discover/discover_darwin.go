//go:build darwin && cgo

package discover

// macOS implementation on the system's own DNS-SD API (the same one Audio MIDI
// Setup uses), so instance names arrive as raw UTF-8 exactly as announced. A
// pure-Go mDNS library was tried first and corrupted every non-ASCII name and
// every backslash (see internal/namematrix).
//
// Known limit (second review, finding c12): when an endpoint is renamed to a
// spelling that differs from the old one only in letter case ("JT MINI" to
// "Jt Mini"), mDNSResponder treats the two as one service and keeps reporting
// the old spelling, so no Removed or Added arrives and the local port keeps the
// old case. Seen with this discoverer and with dns-sd -B against a local
// registration, and by the review with a remote announcer whose goodbye and
// new-case announcement come within a second, as Avahi's do. A fresh browse, dns-sd
// -L and dns-sd -Q for the new spelling all answer with the old one while the new
// one is registered, so the cache, not this file, holds it, and re-browsing or
// resolving cannot see through it. A rename that changes more than case is
// reported as usual (Removed, Added), and so is a case change made by going
// through another name with a few seconds between the two renames.
//
// All DNS-SD operations share one serial dispatch queue; their callbacks run
// there and only copy data and hand off to Go, never block. Callbacks reach Go
// through integer tokens looked up in a registry (never Go pointers), so a late
// callback for an operation that has been cancelled finds nothing.

/*
#cgo CFLAGS: -Wno-deprecated-declarations -Wno-unused-function
#include <dns_sd.h>
#include <dispatch/dispatch.h>
#include <arpa/inet.h>
#include <netinet/in.h>
#include <sys/socket.h>
#include <stdint.h>
#include <stdlib.h>

extern void goDNSBrowse(uintptr_t token, int add, uint32_t iface, char *name, char *domain, int err);
extern void goDNSResolve(uintptr_t token, uint32_t iface, char *host, int port, void *txt, int txtLen, int err);
extern void goDNSAddr(uintptr_t token, int add, int more, uint32_t iface, int family, void *addr, uint32_t scope, int err);

static dispatch_queue_t gQueue;

static void dnsInit(void) { gQueue = dispatch_queue_create("emmterm.dnssd", DISPATCH_QUEUE_SERIAL); }

static void dnsDealloc(void *ref) { DNSServiceRefDeallocate((DNSServiceRef)ref); }

// Deallocation goes through the same queue the callbacks run on, so a callback
// that is already running finishes first.
static void dnsRelease(DNSServiceRef ref) { if (ref) dispatch_async_f(gQueue, (void *)ref, dnsDealloc); }

static DNSServiceErrorType dnsAttach(DNSServiceRef *ref, DNSServiceErrorType e) {
	if (e != kDNSServiceErr_NoError) { *ref = NULL; return e; }
	e = DNSServiceSetDispatchQueue(*ref, gQueue);
	if (e != kDNSServiceErr_NoError) { DNSServiceRefDeallocate(*ref); *ref = NULL; }
	return e;
}

static void browseReply(DNSServiceRef sd, DNSServiceFlags flags, uint32_t ifIndex, DNSServiceErrorType err,
		const char *name, const char *regtype, const char *domain, void *ctx) {
	goDNSBrowse((uintptr_t)ctx, (flags & kDNSServiceFlagsAdd) ? 1 : 0, ifIndex, (char *)name, (char *)domain, (int)err);
}

static DNSServiceErrorType dnsBrowse(const char *regtype, uintptr_t token, DNSServiceRef *out) {
	return dnsAttach(out, DNSServiceBrowse(out, 0, kDNSServiceInterfaceIndexAny, regtype, NULL, browseReply, (void *)token));
}

static void resolveReply(DNSServiceRef sd, DNSServiceFlags flags, uint32_t ifIndex, DNSServiceErrorType err,
		const char *fullname, const char *host, uint16_t port, uint16_t txtLen, const unsigned char *txt, void *ctx) {
	goDNSResolve((uintptr_t)ctx, ifIndex, (char *)host, (int)ntohs(port), (void *)txt, (int)txtLen, (int)err);
}

static DNSServiceErrorType dnsResolve(uint32_t iface, const char *name, const char *regtype, const char *domain,
		uintptr_t token, DNSServiceRef *out) {
	return dnsAttach(out, DNSServiceResolve(out, 0, iface, name, regtype, domain, resolveReply, (void *)token));
}

static void addrReply(DNSServiceRef sd, DNSServiceFlags flags, uint32_t ifIndex, DNSServiceErrorType err,
		const char *hostname, const struct sockaddr *sa, uint32_t ttl, void *ctx) {
	int add = (flags & kDNSServiceFlagsAdd) ? 1 : 0;
	int more = (flags & kDNSServiceFlagsMoreComing) ? 1 : 0;
	if (err != kDNSServiceErr_NoError || !sa) {
		goDNSAddr((uintptr_t)ctx, add, more, ifIndex, 0, NULL, 0, err != kDNSServiceErr_NoError ? (int)err : (int)kDNSServiceErr_Unknown);
		return;
	}
	if (sa->sa_family == AF_INET) {
		goDNSAddr((uintptr_t)ctx, add, more, ifIndex, 4, (void *)&((const struct sockaddr_in *)sa)->sin_addr, 0, 0);
	} else if (sa->sa_family == AF_INET6) {
		const struct sockaddr_in6 *s6 = (const struct sockaddr_in6 *)sa;
		goDNSAddr((uintptr_t)ctx, add, more, ifIndex, 6, (void *)&s6->sin6_addr, s6->sin6_scope_id, 0);
	}
}

static DNSServiceErrorType dnsAddr(uint32_t iface, const char *host, uintptr_t token, DNSServiceRef *out) {
	return dnsAttach(out, DNSServiceGetAddrInfo(out, 0, iface, kDNSServiceProtocol_IPv4 | kDNSServiceProtocol_IPv6,
		host, addrReply, (void *)token));
}
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sort"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

// kDNSServiceInterfaceIndexLocalOnly is ((uint32_t)-1), a cast macro cgo cannot read.
const ifaceLocalOnly = 0xFFFFFFFF

const (
	resolveTimeout = 5 * time.Second
	addrTimeout    = 4 * time.Second
	addrSettle     = 150 * time.Millisecond // wait for the other address family after the first answer
	retryDelay     = 2 * time.Second
	maxResolveTry  = 4

	// A service is usually visible on several interfaces (this Mac's own ones on
	// loopback and on en0) and each resolves on its own schedule. Publishing the
	// first answer and then correcting it would make a consumer connect to the
	// wrong address and immediately move, so publication waits this long for the
	// others to arrive.
	defaultSettle = 250 * time.Millisecond
)

var (
	registry  sync.Map // uintptr -> *browse | *resolveOp | *addrOp
	nextToken atomic.Uintptr
	initOnce  sync.Once
)

func register(v any) uintptr {
	t := nextToken.Add(1)
	registry.Store(t, v)
	return t
}

type sysDiscoverer struct {
	log      *slog.Logger
	loopback map[uint32]bool // interface indexes that mean "this machine"
	settle   time.Duration
	done     chan struct{}
	once     sync.Once
}

// New returns a Discoverer backed by the system's DNS-SD service.
func New(log *slog.Logger) (Discoverer, error) {
	initOnce.Do(func() { C.dnsInit() })
	if log == nil {
		log = slog.Default()
	}
	d := &sysDiscoverer{log: log, loopback: map[uint32]bool{ifaceLocalOnly: true}, settle: defaultSettle, done: make(chan struct{})}
	if ifs, err := net.Interfaces(); err == nil {
		for _, i := range ifs {
			if i.Flags&net.FlagLoopback != 0 {
				d.loopback[uint32(i.Index)] = true
			}
		}
	}
	return d, nil
}

func (d *sysDiscoverer) Close() error {
	d.once.Do(func() { close(d.done) })
	return nil
}

// dnsError turns a DNS-SD error code into something a person can act on.
func dnsError(what string, code int) error {
	switch code {
	case int(C.kDNSServiceErr_PolicyDenied), int(C.kDNSServiceErr_NotPermitted), int(C.kDNSServiceErr_NoAuth):
		return fmt.Errorf("%s: DNS-SD error %d: macOS Local Network privacy probably blocked this program "+
			"(allow it under System Settings > Privacy & Security > Local Network)", what, code)
	case int(C.kDNSServiceErr_ServiceNotRunning):
		return fmt.Errorf("%s: DNS-SD error %d: the mDNSResponder service is not running", what, code)
	}
	return fmt.Errorf("%s: DNS-SD error %d", what, code)
}

// ---- one-shot lookup: SRV + TXT, then addresses --------------------------------

type resolveReply struct {
	iface uint32
	host  string
	port  int
	txt   []byte
	err   int
}

type resolveOp struct{ ch chan resolveReply }

type addrReply struct {
	add, more bool
	family    int
	ip        []byte
	scope     uint32
	err       int
}

type addrOp struct{ ch chan addrReply }

// lookup resolves one named service instance on one interface (0 = any).
func (d *sysDiscoverer) lookup(ctx context.Context, name, domain string, iface uint32) (Endpoint, error) {
	if domain == "" {
		domain = "local."
	}
	cname, creg, cdom := C.CString(name), C.CString(ServiceType), C.CString(domain)
	defer C.free(unsafe.Pointer(cname))
	defer C.free(unsafe.Pointer(creg))
	defer C.free(unsafe.Pointer(cdom))

	rop := &resolveOp{ch: make(chan resolveReply, 4)}
	rtok := register(rop)
	defer registry.Delete(rtok)
	var rref C.DNSServiceRef
	if e := C.dnsResolve(C.uint32_t(iface), cname, creg, cdom, C.uintptr_t(rtok), &rref); e != 0 {
		return Endpoint{}, dnsError("resolve "+name, int(e))
	}
	defer C.dnsRelease(rref)

	var rr resolveReply
	t := time.NewTimer(resolveTimeout)
	defer t.Stop()
	select {
	case rr = <-rop.ch:
	case <-ctx.Done():
		return Endpoint{}, ctx.Err()
	case <-d.done:
		return Endpoint{}, errors.New("discover: closed")
	case <-t.C:
		return Endpoint{}, fmt.Errorf("%w: %q did not resolve within %s", ErrNotFound, name, resolveTimeout)
	}
	if rr.err != 0 {
		return Endpoint{}, dnsError("resolve "+name, rr.err)
	}

	ep := Endpoint{Name: name, Host: rr.host, Port: rr.port, Local: d.loopback[rr.iface], TXT: parseTXT(rr.txt)}

	aop := &addrOp{ch: make(chan addrReply, 32)}
	atok := register(aop)
	defer registry.Delete(atok)
	chost := C.CString(rr.host)
	defer C.free(unsafe.Pointer(chost))
	var aref C.DNSServiceRef
	if e := C.dnsAddr(C.uint32_t(rr.iface), chost, C.uintptr_t(atok), &aref); e != 0 {
		return Endpoint{}, dnsError("addresses of "+rr.host, int(e))
	}
	defer C.dnsRelease(aref)

	deadline := time.NewTimer(addrTimeout)
	defer deadline.Stop()
	var settle <-chan time.Time
	for done := false; !done; {
		select {
		case ar := <-aop.ch:
			if ar.err != 0 {
				if len(ep.Addrs) > 0 {
					done = true
					break
				}
				return Endpoint{}, dnsError("addresses of "+rr.host, ar.err)
			}
			if !ar.add {
				continue
			}
			if a, ok := toAddr(ar); ok && !contains(ep.Addrs, a) {
				ep.Addrs = append(ep.Addrs, a)
			}
			if !ar.more && len(ep.Addrs) > 0 && settle == nil {
				settle = time.After(addrSettle)
			}
		case <-settle:
			done = true
		case <-deadline.C:
			if len(ep.Addrs) == 0 {
				return Endpoint{}, fmt.Errorf("%w: no address for host %q", ErrNotFound, rr.host)
			}
			done = true
		case <-ctx.Done():
			return Endpoint{}, ctx.Err()
		case <-d.done:
			return Endpoint{}, errors.New("discover: closed")
		}
	}
	sort.SliceStable(ep.Addrs, func(i, j int) bool { return ep.Addrs[i].Is4() && !ep.Addrs[j].Is4() })
	return ep, nil
}

func contains(s []netip.Addr, a netip.Addr) bool {
	for _, x := range s {
		if x == a {
			return true
		}
	}
	return false
}

func toAddr(ar addrReply) (netip.Addr, bool) {
	switch ar.family {
	case 4:
		if a, ok := netip.AddrFromSlice(ar.ip); ok {
			return a, true
		}
	case 6:
		if a, ok := netip.AddrFromSlice(ar.ip); ok {
			if ar.scope != 0 && (a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast()) {
				if ifc, err := net.InterfaceByIndex(int(ar.scope)); err == nil {
					a = a.WithZone(ifc.Name)
				}
			}
			return a, true
		}
	}
	return netip.Addr{}, false
}

// Resolve looks name up again on any interface.
func (d *sysDiscoverer) Resolve(ctx context.Context, name string) (Endpoint, error) {
	return d.lookup(ctx, name, "local.", 0)
}

// ---- browsing ------------------------------------------------------------------

type browse struct {
	d   *sysDiscoverer
	ctx context.Context
	out chan Event

	mu   sync.Mutex
	svcs map[string]*service
	q    []Event
	wake chan struct{}
}

type service struct {
	name  string
	insts map[uint32]*instance // by interface index
	last  *Endpoint            // what was last reported
	timer *time.Timer          // pending publication, see defaultSettle
}

type instance struct {
	iface uint32
	ep    *Endpoint // nil until resolved
}

func (d *sysDiscoverer) Browse(ctx context.Context) (<-chan Event, error) {
	b := &browse{
		d: d, ctx: ctx,
		out:  make(chan Event, 16),
		svcs: map[string]*service{},
		wake: make(chan struct{}, 1),
	}
	tok := register(b)
	creg := C.CString(ServiceType)
	defer C.free(unsafe.Pointer(creg))
	var ref C.DNSServiceRef
	if e := C.dnsBrowse(creg, C.uintptr_t(tok), &ref); e != 0 {
		registry.Delete(tok)
		return nil, dnsError("browse "+ServiceType, int(e))
	}
	go func() {
		select {
		case <-ctx.Done():
		case <-d.done:
		}
		registry.Delete(tok)
		C.dnsRelease(ref)
	}()
	go b.pump()
	return b.out, nil
}

// pump forwards queued events to the consumer, so callbacks never block on a slow reader.
func (b *browse) pump() {
	defer close(b.out)
	for {
		b.mu.Lock()
		evs := b.q
		b.q = nil
		b.mu.Unlock()
		for _, ev := range evs {
			select {
			case b.out <- ev:
			case <-b.ctx.Done():
				return
			case <-b.d.done:
				return
			}
		}
		select {
		case <-b.wake:
		case <-b.ctx.Done():
			return
		case <-b.d.done:
			return
		}
	}
}

func (b *browse) emitLocked(ev Event) {
	b.q = append(b.q, ev)
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

func (b *browse) onAdd(iface uint32, name, domain string) {
	b.mu.Lock()
	svc := b.svcs[name]
	if svc == nil {
		svc = &service{name: name, insts: map[uint32]*instance{}}
		b.svcs[name] = svc
	}
	inst := &instance{iface: iface}
	svc.insts[iface] = inst
	b.mu.Unlock()
	go b.resolveInstance(name, domain, svc, inst)
}

func (b *browse) resolveInstance(name, domain string, svc *service, inst *instance) {
	var ep Endpoint
	var err error
	for try := 1; ; try++ {
		ep, err = b.d.lookup(b.ctx, name, domain, inst.iface)
		if err == nil {
			break
		}
		if b.ctx.Err() != nil {
			return // shutting down: not worth a warning
		}
		if try >= maxResolveTry {
			b.d.log.Warn("could not resolve endpoint", "name", name, "interface", inst.iface, "err", err)
			return
		}
		select {
		case <-time.After(retryDelay):
		case <-b.ctx.Done():
			return
		}
		b.mu.Lock()
		stale := svc.insts[inst.iface] != inst // gone or replaced while we waited
		b.mu.Unlock()
		if stale {
			return
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if svc.insts[inst.iface] != inst {
		return
	}
	inst.ep = &ep
	b.schedulePublishLocked(svc)
}

// schedulePublishLocked arranges for the service's best endpoint to be reported
// once things have settled. A publication already pending will see the latest state.
func (b *browse) schedulePublishLocked(svc *service) {
	if svc.timer != nil {
		return
	}
	svc.timer = time.AfterFunc(b.d.settle, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		svc.timer = nil
		if b.svcs[svc.name] != svc {
			return // removed in the meantime
		}
		b.publishLocked(svc)
	})
}

// publishLocked reports the service's current best endpoint if it changed.
// Among several interfaces it prefers a real network one over loopback; Local
// says whether any loopback instance exists, i.e. the service is ours.
func (b *browse) publishLocked(svc *service) {
	var best *instance
	local := false
	for _, in := range svc.insts {
		if in.ep == nil {
			continue
		}
		isLo := b.d.loopback[in.iface]
		local = local || isLo
		switch {
		case best == nil:
			best = in
		case b.d.loopback[best.iface] && !isLo:
			best = in
		case b.d.loopback[best.iface] == isLo && in.iface < best.iface:
			best = in
		}
	}
	if best == nil {
		return
	}
	ep := *best.ep
	ep.Local = local
	if svc.last != nil && svc.last.Equal(ep) {
		return
	}
	svc.last = &ep
	b.emitLocked(Event{Kind: Added, Endpoint: ep})
}

func (b *browse) onRemove(iface uint32, name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	svc := b.svcs[name]
	if svc == nil {
		return
	}
	delete(svc.insts, iface)
	if len(svc.insts) > 0 {
		b.schedulePublishLocked(svc)
		return
	}
	if svc.timer != nil {
		svc.timer.Stop()
		svc.timer = nil
	}
	delete(b.svcs, name)
	if svc.last != nil {
		b.emitLocked(Event{Kind: Removed, Endpoint: *svc.last})
	}
}

// ---- callbacks from the dispatch queue ------------------------------------------

//export goDNSBrowse
func goDNSBrowse(token C.uintptr_t, add C.int, iface C.uint32_t, name, domain *C.char, err C.int) {
	v, ok := registry.Load(uintptr(token))
	if !ok {
		return
	}
	b, ok := v.(*browse)
	if !ok {
		return
	}
	if err != 0 {
		b.d.log.Error("browse failed", "err", dnsError("browse "+ServiceType, int(err)))
		return
	}
	n, dom := C.GoString(name), C.GoString(domain)
	if add != 0 {
		b.onAdd(uint32(iface), n, dom)
	} else {
		b.onRemove(uint32(iface), n)
	}
}

//export goDNSResolve
func goDNSResolve(token C.uintptr_t, iface C.uint32_t, host *C.char, port C.int, txt unsafe.Pointer, txtLen C.int, err C.int) {
	v, ok := registry.Load(uintptr(token))
	if !ok {
		return
	}
	op, ok := v.(*resolveOp)
	if !ok {
		return
	}
	r := resolveReply{iface: uint32(iface), err: int(err)}
	if err == 0 {
		r.host = C.GoString(host)
		r.port = int(port)
		if txt != nil && txtLen > 0 {
			r.txt = C.GoBytes(txt, txtLen)
		}
	}
	select {
	case op.ch <- r:
	default: // a later reply for an operation that already has its answer
	}
}

//export goDNSAddr
func goDNSAddr(token C.uintptr_t, add, more C.int, iface C.uint32_t, family C.int, addr unsafe.Pointer, scope C.uint32_t, err C.int) {
	v, ok := registry.Load(uintptr(token))
	if !ok {
		return
	}
	op, ok := v.(*addrOp)
	if !ok {
		return
	}
	r := addrReply{add: add != 0, more: more != 0, family: int(family), scope: uint32(scope), err: int(err)}
	switch family {
	case 4:
		r.ip = C.GoBytes(addr, 4)
	case 6:
		r.ip = C.GoBytes(addr, 16)
	}
	select {
	case op.ch <- r:
	default:
	}
}
