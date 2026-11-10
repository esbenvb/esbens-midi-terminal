//go:build darwin && cgo

package discover

import (
	"context"
	"io"
	"log/slog"
	"net/netip"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"emmterm/internal/namematrix"
)

// publishLocal announces each name as an _apple-midi._udp service on the
// local-only interface (`dns-sd -lo`), so it is visible to this machine only
// and never reaches the LAN. It returns the port each name was given.
func publishLocal(t *testing.T, names []string, basePort int) (ports map[string]int, procs map[string]*exec.Cmd) {
	t.Helper()
	if _, err := exec.LookPath("dns-sd"); err != nil {
		t.Skip("dns-sd not available")
	}
	ports = map[string]int{}
	procs = map[string]*exec.Cmd{}
	t.Cleanup(func() {
		for _, c := range procs {
			_ = c.Process.Kill()
			_, _ = c.Process.Wait()
		}
	})
	for i, n := range names {
		port := basePort + i*2
		c := exec.Command("dns-sd", "-lo", "-R", n, ServiceType, "local", strconv.Itoa(port), "emm=1")
		if err := c.Start(); err != nil {
			t.Fatalf("starting dns-sd for %q: %v", n, err)
		}
		ports[n], procs[n] = port, c
	}
	return ports, procs
}

func TestBrowseReportsNamesVerbatim(t *testing.T) {
	ports, procs := publishLocal(t, namematrix.Names, 24000)

	d, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	events, err := d.Browse(ctx)
	if err != nil {
		t.Fatalf("Browse: %v", err)
	}

	got := map[string]Endpoint{}
	for len(got) < len(ports) {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("event channel closed early")
			}
			// Other services on the network are none of this test's business.
			if _, ours := ports[ev.Endpoint.Name]; ours && ev.Kind == Added {
				got[ev.Endpoint.Name] = ev.Endpoint
			}
		case <-ctx.Done():
			for n := range ports {
				if _, ok := got[n]; !ok {
					t.Errorf("never saw %q (% x)", n, n)
				}
			}
			t.Fatalf("saw %d of %d names before the timeout", len(got), len(ports))
		}
	}

	for n, want := range ports {
		ep := got[n]
		if ep.Name != n {
			t.Errorf("name %q came back as %q", n, ep.Name)
		}
		if ep.Port != want {
			t.Errorf("%q: port %d, want %d", n, ep.Port, want)
		}
		if !ep.Local {
			t.Errorf("%q: Local = false for a service announced from this machine", n)
		}
		if _, ok := ep.Target(); !ok {
			t.Errorf("%q: no address", n)
		}
		if ep.TXT["emm"] != "1" {
			t.Errorf("%q: TXT = %v, want emm=1", n, ep.TXT)
		}
	}

	// Withdrawing a service must produce a Removed event for that exact name.
	const victim = "Digitakt"
	_ = procs[victim].Process.Kill()
	_, _ = procs[victim].Process.Wait()
	for {
		select {
		case ev := <-events:
			if ev.Kind == Removed && ev.Endpoint.Name == victim {
				goto removed
			}
		case <-ctx.Done():
			t.Fatalf("no Removed event for %q after its announcer died", victim)
		}
	}
removed:

	// Cancelling the context closes the channel.
	cancel()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-events:
			if !ok {
				return
			}
		case <-timeout:
			t.Fatal("event channel not closed after cancel")
		}
	}
}

func TestResolveByName(t *testing.T) {
	ports, _ := publishLocal(t, []string{"Resolve Me \xc3\xa9", "Plain"}, 24500)
	time.Sleep(time.Second) // let mDNSResponder register them

	d, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for n, port := range ports {
		ep, err := d.Resolve(ctx, n)
		if err != nil {
			t.Errorf("Resolve(%q): %v", n, err)
			continue
		}
		if ep.Name != n || ep.Port != port {
			t.Errorf("Resolve(%q) = name %q port %d, want port %d", n, ep.Name, ep.Port, port)
		}
		if _, ok := ep.Target(); !ok {
			t.Errorf("Resolve(%q): no address", n)
		}
	}

	if _, err := d.Resolve(ctx, "No Such Endpoint"); err == nil {
		t.Error("Resolve of a name nobody announced succeeded")
	}
}

// newTestBrowse builds a browse without touching DNS-SD, with loopback = interface 1.
func newTestBrowse() *browse {
	d := &sysDiscoverer{
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		loopback: map[uint32]bool{1: true},
		settle:   40 * time.Millisecond,
		done:     make(chan struct{}),
	}
	return &browse{d: d, ctx: context.Background(), svcs: map[string]*service{}, wake: make(chan struct{}, 1)}
}

func queued(b *browse) []Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]Event(nil), b.q...)
}

func ep(name, ip string) *Endpoint {
	return &Endpoint{Name: name, Host: "h.local.", Port: 5004, Addrs: []netip.Addr{netip.MustParseAddr(ip)}}
}

// A service this Mac announces shows up on loopback and on en0, resolving at
// different moments. Consumers must get one answer, the real network address,
// not "127.0.0.1" followed by a correction.
func TestPublicationWaitsForOtherInterfaces(t *testing.T) {
	b := newTestBrowse()
	svc := &service{name: "X", insts: map[uint32]*instance{1: {iface: 1}, 14: {iface: 14}}}
	b.svcs["X"] = svc

	b.mu.Lock()
	svc.insts[1].ep = ep("X", "127.0.0.1")
	b.schedulePublishLocked(svc)
	b.mu.Unlock()
	time.Sleep(10 * time.Millisecond)
	b.mu.Lock()
	svc.insts[14].ep = ep("X", "192.168.1.5")
	b.schedulePublishLocked(svc)
	b.mu.Unlock()
	time.Sleep(200 * time.Millisecond)

	evs := queued(b)
	if len(evs) != 1 {
		t.Fatalf("got %d events %+v, want exactly one", len(evs), evs)
	}
	got := evs[0]
	if got.Kind != Added || got.Endpoint.Addrs[0].String() != "192.168.1.5" || !got.Endpoint.Local {
		t.Errorf("event = %v %+v; want Added with the network address and Local set", got.Kind, got.Endpoint)
	}
}

func TestServiceGoneDuringSettleWindowIsNeverReported(t *testing.T) {
	b := newTestBrowse()
	svc := &service{name: "Y", insts: map[uint32]*instance{14: {iface: 14}}}
	b.svcs["Y"] = svc

	b.mu.Lock()
	svc.insts[14].ep = ep("Y", "192.168.1.6")
	b.schedulePublishLocked(svc)
	b.mu.Unlock()
	b.onRemove(14, "Y")
	time.Sleep(150 * time.Millisecond)

	if evs := queued(b); len(evs) != 0 {
		t.Errorf("got events %+v for a service that vanished before it was ever published", evs)
	}
}

func TestRemovalIsReportedForPublishedService(t *testing.T) {
	b := newTestBrowse()
	svc := &service{name: "Z", insts: map[uint32]*instance{14: {iface: 14}}}
	b.svcs["Z"] = svc

	b.mu.Lock()
	svc.insts[14].ep = ep("Z", "192.168.1.7")
	b.schedulePublishLocked(svc)
	b.mu.Unlock()
	time.Sleep(150 * time.Millisecond)
	b.onRemove(14, "Z")

	evs := queued(b)
	if len(evs) != 2 || evs[0].Kind != Added || evs[1].Kind != Removed || evs[1].Endpoint.Name != "Z" {
		t.Errorf("events = %+v, want Added then Removed for Z", evs)
	}
}
