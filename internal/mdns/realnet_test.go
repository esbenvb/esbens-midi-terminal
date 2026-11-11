//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package mdns

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"
)

// These tests use real UDP sockets, the production socket setup and a real
// multicast group, but on a port of their own: 5353 belongs to the system's own
// mDNS responder, and tests must neither need it nor disturb it.

// realLink is an interface to run them on and a free port.
type realLink struct {
	ifc   Iface // as the Browser will see it: usable, whatever the OS says
	ip    netip.Addr
	port  uint16
	group netip.AddrPort
}

// pickLink chooses a multicast-capable interface with an IPv4 address: a
// loopback interface that has the multicast flag (macOS), else the first real
// one that is up (Linux's loopback has no multicast flag).
func pickLink(t *testing.T) realLink {
	t.Helper()
	ifs, err := SystemInterfaces()
	if err != nil {
		t.Skipf("cannot list interfaces: %v", err)
	}
	var pick *Iface
	for pass := 0; pass < 2 && pick == nil; pass++ {
		for i := range ifs {
			ifc := ifs[i]
			if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagMulticast == 0 {
				continue
			}
			isLo := ifc.Flags&net.FlagLoopback != 0
			if (pass == 0) != isLo {
				continue
			}
			if _, ok := ifc.bindAddr(); ok {
				pick = &ifs[i]
				break
			}
		}
	}
	if pick == nil {
		t.Skip("no multicast-capable interface with an IPv4 address")
	}
	pick.Flags &^= net.FlagLoopback
	ip, _ := pick.bindAddr()
	// A port of our own. The probe below cannot tell that another process uses it
	// (the group-style socket sets SO_REUSEPORT, so it always binds), so choose it at
	// random: the clock of macOS has microsecond resolution, a time-derived port
	// takes only 20 distinct values, and two test processes running at once would
	// share one with probability 1/20. Probing still finds ports that cannot be bound.
	for port := 20000 + rand.IntN(20000); ; port++ {
		g := netip.AddrPortFrom(netip.MustParseAddr("224.0.0.251"), uint16(port))
		c, err := listenGroup(g)
		if err != nil {
			continue
		}
		c.Close()
		return realLink{ifc: *pick, ip: ip, port: uint16(port), group: g}
	}
}

// liveResponder is a fake mDNS stack on real sockets: it joins the group on the
// link, answers legacy queries by unicast and multicast queries by multicast,
// and can announce and say goodbye.
type liveResponder struct {
	t    *testing.T
	l    realLink
	mu   sync.Mutex
	r    *responder
	lis  *net.UDPConn
	snd  *net.UDPConn
	sndP *ipv4.PacketConn
	wg   sync.WaitGroup
}

func startResponder(t *testing.T, l realLink, r *responder) *liveResponder {
	t.Helper()
	pc, err := listenGroup(l.group)
	if err != nil {
		t.Fatalf("responder listener: %v", err)
	}
	lis := pc.(*net.UDPConn)
	if err := ipv4.NewPacketConn(lis).JoinGroup(netInterface(l.ifc), &net.UDPAddr{IP: l.group.Addr().AsSlice()}); err != nil {
		t.Fatalf("responder join: %v", err)
	}
	// The sender is bound to the interface address on the mDNS port: replies must
	// come from that port to be believed.
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			if serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); serr == nil {
				serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
			}
		}); err != nil {
			return err
		}
		return serr
	}}
	sc, err := lc.ListenPacket(context.Background(), "udp4", netip.AddrPortFrom(l.ip, l.port).String())
	if err != nil {
		t.Fatalf("responder sender: %v", err)
	}
	snd := sc.(*net.UDPConn)
	sp := ipv4.NewPacketConn(snd)
	if err := sp.SetMulticastInterface(netInterface(l.ifc)); err != nil {
		t.Fatalf("responder multicast interface: %v", err)
	}
	_ = sp.SetMulticastLoopback(true)
	_ = sp.SetMulticastTTL(255)
	lr := &liveResponder{t: t, l: l, r: r, lis: lis, snd: snd, sndP: sp}
	lr.wg.Add(1)
	go lr.serve()
	t.Cleanup(lr.stop)
	return lr
}

func (lr *liveResponder) serve() {
	defer lr.wg.Done()
	buf := make([]byte, maxPacket)
	for {
		n, src, err := lr.lis.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		legacy := src.Port() != lr.l.port
		lr.mu.Lock()
		reps := lr.r.answer(append([]byte(nil), buf[:n]...), legacy)
		lr.mu.Unlock()
		for _, rep := range reps {
			dst := lr.l.group
			if !rep.multicast {
				dst = src
			}
			_, _ = lr.snd.WriteToUDPAddrPort(rep.pkt, dst)
		}
	}
}

func (lr *liveResponder) send(pkts [][]byte) {
	for _, p := range pkts {
		if _, err := lr.snd.WriteToUDPAddrPort(p, lr.l.group); err != nil {
			lr.t.Errorf("multicast send: %v", err)
		}
	}
}

func (lr *liveResponder) announce() {
	lr.mu.Lock()
	p := lr.r.announce()
	lr.mu.Unlock()
	lr.send(p)
}

func (lr *liveResponder) goodbye() {
	lr.mu.Lock()
	p := lr.r.goodbye()
	lr.mu.Unlock()
	lr.send(p)
}

// withdraw says goodbye and stops answering for the services, as one step: a
// responder that still answered the PTR query the goodbye makes the browser send
// (it asks, so that another responder can rescue the instance) would be one that
// has not really gone.
func (lr *liveResponder) withdraw() {
	lr.mu.Lock()
	p := lr.r.goodbye()
	lr.r.svcs = nil
	lr.mu.Unlock()
	lr.send(p)
}

func (lr *liveResponder) stop() {
	lr.lis.Close()
	lr.snd.Close()
	lr.wg.Wait()
}

func (lr *liveResponder) setServices(s ...svc) {
	lr.mu.Lock()
	lr.r.svcs = s
	lr.mu.Unlock()
}

func realBrowser(t *testing.T, l realLink, opts ...func(*Config)) *Browser {
	t.Helper()
	log, logs := newTestLogger()
	cfg := Config{Log: log, Group: l.group, Interfaces: func() ([]Iface, error) { return []Iface{l.ifc}, nil }}
	for _, o := range opts {
		o(&cfg)
	}
	b, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		b.Close()
		if t.Failed() {
			t.Logf("browser log:\n%s", logs)
		}
	})
	return b
}

// nextEvent waits for an event or fails.
func nextEvent(t *testing.T, ch <-chan Event, within time.Duration) Event {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("the event channel closed")
		}
		return ev
	case <-time.After(within):
		t.Fatalf("no event within %v", within)
	}
	return Event{}
}

// The lane-B socket must be bound to the group, not the wildcard: it must see
// multicast to the group and must not see unicast aimed at the same port, which
// belongs to the system responder.
func TestGroupBoundSocketSeesMulticastButNotUnicast(t *testing.T) {
	l := pickLink(t)
	pc, err := listenGroup(l.group)
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	c := pc.(*net.UDPConn)
	if got := c.LocalAddr().(*net.UDPAddr); !got.IP.Equal(l.group.Addr().AsSlice()) || got.Port != int(l.port) {
		t.Fatalf("bound to %v, want the group address %v (net.ListenPacket would have silently used the wildcard)", got, l.group)
	}
	if err := ipv4.NewPacketConn(c).JoinGroup(netInterface(l.ifc), &net.UDPAddr{IP: l.group.Addr().AsSlice()}); err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 8)
	go func() {
		buf := make([]byte, 100)
		for {
			n, _, err := c.ReadFromUDP(buf)
			if err != nil {
				return
			}
			got <- string(buf[:n])
		}
	}()

	// A second, ordinary sender on the interface address.
	snd, err := net.ListenPacket("udp4", netip.AddrPortFrom(l.ip, 0).String())
	if err != nil {
		t.Fatal(err)
	}
	defer snd.Close()
	sp := ipv4.NewPacketConn(snd)
	if err := sp.SetMulticastInterface(netInterface(l.ifc)); err != nil {
		t.Fatal(err)
	}
	_ = sp.SetMulticastLoopback(true)

	if _, err := snd.WriteTo([]byte("unicast"), &net.UDPAddr{IP: l.ip.AsSlice(), Port: int(l.port)}); err != nil {
		t.Fatal(err)
	}
	if _, err := snd.WriteTo([]byte("multicast"), &net.UDPAddr{IP: l.group.Addr().AsSlice(), Port: int(l.port)}); err != nil {
		t.Fatal(err)
	}
	select {
	case s := <-got:
		if s != "multicast" {
			t.Fatalf("the group-bound socket received %q first; unicast must never reach it", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the group-bound socket never received the multicast datagram")
	}
	// What this test is about is that unicast never reaches the socket; another
	// test process on the same machine may share the group and port and multicast
	// to it, which is not a defect.
	deadline := time.After(300 * time.Millisecond)
	for {
		select {
		case s := <-got:
			if s == "unicast" {
				t.Fatalf("the group-bound socket received the unicast datagram %q", s)
			}
		case <-deadline:
			return
		}
	}
}

// Two stacks on one machine share the port: our socket coexists with another
// holder of the same (group, port).
func TestSharedPortCoexists(t *testing.T) {
	l := pickLink(t)
	other, err := listenGroup(l.group)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	mine, err := listenGroup(l.group)
	if err != nil {
		t.Fatalf("a second socket could not share the port: %v", err)
	}
	mine.Close()
}

type realCase struct {
	what         string
	p            personality
	laneA, laneB bool
}

// The whole thing over real sockets: discovery, byte-exact names through the
// real kernel and codec, goodbye, re-announcement, Resolve, and shutdown.
func TestRealSockets(t *testing.T) {
	for _, tc := range []realCase{
		{"lane A alone against an Avahi-style host", avahiStyle, true, false},
		{"lane A alone against an Apple-style host", appleStyle, true, false},
		{"lane B alone against a multicast-only host", embeddedStyle, false, true},
		{"both lanes against an Apple-style host", appleStyle, true, true},
		{"both lanes against a host that volunteers nothing", omittingStyle, true, true},
	} {
		t.Run(tc.what, func(t *testing.T) {
			l := pickLink(t)
			names := []string{"Prophet 6.1", "M\xc3\xbcller Synth", "Mu\xcc\x88ller Synth NFD", "Esben\xe2\x80\x99s Mainframe", "back\\slash", "Synth \xf0\x9f\x8e\xb9 Keys"}
			var svcs []svc
			for i, n := range names {
				s := oneService(n)
				s.port = uint16(5004 + 2*i)
				s.addrs = []netip.Addr{l.ip}
				svcs = append(svcs, s)
			}
			lr := startResponder(t, l, &responder{p: tc.p, addr: l.ip, svcs: svcs})
			b := realBrowser(t, l, func(c *Config) { c.DisableLaneA, c.DisableLaneB = !tc.laneA, !tc.laneB })

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			ch, err := b.Browse(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]Instance{}
			start := time.Now()
			for len(got) < len(names) {
				ev := nextEvent(t, ch, 10*time.Second)
				if ev.Kind != Added {
					t.Fatalf("unexpected %v for %q", ev.Kind, ev.Instance.Name)
				}
				if _, dup := got[ev.Instance.Name]; dup {
					t.Errorf("%q reported twice", ev.Instance.Name)
				}
				got[ev.Instance.Name] = ev.Instance
			}
			t.Logf("found %d names in %v", len(got), time.Since(start).Round(time.Millisecond))
			for i, n := range names {
				in, ok := got[n]
				if !ok {
					t.Errorf("name % x missing", n)
					continue
				}
				if in.Port != 5004+2*i || len(in.Addrs) != 1 || in.Addrs[0] != l.ip || in.TXT["emm"] != "1" {
					t.Errorf("%q: %+v", n, in)
				}
				if !in.Local {
					t.Errorf("%q: Local = false for a responder on this machine (source %v)", n, l.ip)
				}
			}
			st := b.Stats()
			if tc.laneA && !tc.laneB && (st.PacketsA == 0 || st.PacketsB != 0 || st.SharedSocket) {
				t.Errorf("lane A alone: stats %+v", st)
			}
			if !tc.laneA && tc.laneB && (st.PacketsB == 0 || st.PacketsA != 0) {
				t.Errorf("lane B alone: stats %+v", st)
			}

			// Resolve, through the kernel.
			rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
			defer rcancel()
			in, err := b.Resolve(rctx, names[1])
			if err != nil || in.Name != names[1] || in.Port != 5006 {
				t.Errorf("Resolve = %+v, %v", in, err)
			}

			// Goodbye, then back.
			// Goodbyes are multicast, so only lane B hears them (lane A alone would
			// notice a vanished host only after its records' hold ran out).
			if tc.laneB {
				lr.withdraw()
				for removed := 0; removed < len(names); {
					if ev := nextEvent(t, ch, 10*time.Second); ev.Kind == Removed {
						removed++
					}
				}
				lr.setServices(svcs...)
				lr.announce()
				if ev := nextEvent(t, ch, 10*time.Second); ev.Kind != Added {
					t.Errorf("after the re-announcement: %+v", ev)
				}
			}
			cancel()
			for range ch {
			}
		})
	}
}

// A service nobody announces cannot be resolved, and the failure is quick and
// typed.
func TestRealResolveOfNothing(t *testing.T) {
	l := pickLink(t)
	startResponder(t, l, &responder{p: appleStyle, addr: l.ip})
	b := realBrowser(t, l, func(c *Config) { c.ResolveTimeout = 1500 * time.Millisecond })
	start := time.Now()
	_, err := b.Resolve(context.Background(), "Nothing Here")
	if err == nil || !isNotFound(err) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if d := time.Since(start); d < time.Second || d > 5*time.Second {
		t.Errorf("took %v", d)
	}
}

func isNotFound(err error) bool { return errors.Is(err, ErrNotFound) }

// TestNetHelperResponder runs a fake mDNS responder on the real mDNS port of one
// interface, as a stand-in for another machine: started inside a network
// namespace it lets the firewall behaviour of the two lanes be reproduced on one
// host (a responder on the same host would be reached through the loopback,
// which firewalls always admit). Opt-in:
//
//	EMMTERM_NET_HELPER=<interface>,<avahi|apple|embedded|omitting>,<seconds>
func TestNetHelperResponder(t *testing.T) {
	spec := os.Getenv("EMMTERM_NET_HELPER")
	if spec == "" {
		t.Skip("set EMMTERM_NET_HELPER=<interface>,<personality>,<seconds> to run a responder")
	}
	f := strings.Split(spec, ",")
	if len(f) != 3 {
		t.Fatalf("bad EMMTERM_NET_HELPER %q", spec)
	}
	secs, err := strconv.Atoi(f[2])
	if err != nil {
		t.Fatal(err)
	}
	var p personality
	switch f[1] {
	case "avahi":
		p = avahiStyle
	case "apple":
		p = appleStyle
	case "embedded":
		p = embeddedStyle
	case "omitting":
		p = omittingStyle
	default:
		t.Fatalf("unknown personality %q", f[1])
	}
	ifs, err := SystemInterfaces()
	if err != nil {
		t.Fatal(err)
	}
	var ifc *Iface
	for i := range ifs {
		if ifs[i].Name == f[0] {
			ifc = &ifs[i]
		}
	}
	if ifc == nil {
		t.Fatalf("no interface %q", f[0])
	}
	ip, ok := ifc.bindAddr()
	if !ok {
		t.Fatalf("interface %q has no IPv4 address", f[0])
	}
	l := realLink{ifc: *ifc, ip: ip, port: DefaultGroup.Port(), group: DefaultGroup}
	var svcs []svc
	for i, n := range []string{"Digitakt", "Prophet 6.1", "M\xc3\xbcller Synth"} {
		s := oneService(n)
		s.port = uint16(5004 + 2*i)
		s.addrs = []netip.Addr{ip}
		svcs = append(svcs, s)
	}
	lr := startResponder(t, l, &responder{p: p, addr: ip, svcs: svcs})
	fmt.Printf("HELPER responding as %s on %s (%v) for %ds\n", f[1], ip, f[0], secs)
	lr.announce()
	time.Sleep(time.Duration(secs) * time.Second)
}
