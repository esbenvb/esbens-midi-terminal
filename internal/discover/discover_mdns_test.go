//go:build !(darwin && cgo)

package discover

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"testing"
	"time"

	"emmterm/internal/mdns"
	"emmterm/internal/namematrix"
)

// fakeBrowser stands in for *mdns.Browser.
type fakeBrowser struct {
	events    chan mdns.Event
	browseErr error
	resolve   func(ctx context.Context, name string) (mdns.Instance, error)
	closed    int
}

func (f *fakeBrowser) Browse(ctx context.Context) (<-chan mdns.Event, error) {
	if f.browseErr != nil {
		return nil, f.browseErr
	}
	// Like the real one: the channel ends with the context.
	out := make(chan mdns.Event)
	go func() {
		defer close(out)
		for {
			select {
			case ev, ok := <-f.events:
				if !ok {
					return
				}
				select {
				case out <- ev:
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

func (f *fakeBrowser) Resolve(ctx context.Context, name string) (mdns.Instance, error) {
	return f.resolve(ctx, name)
}

func (f *fakeBrowser) Close() error { f.closed++; return nil }

func TestBrowseConvertsEveryNameVerbatim(t *testing.T) {
	f := &fakeBrowser{events: make(chan mdns.Event)}
	d := &mdnsDiscoverer{f}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := d.Browse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i, n := range namematrix.Names {
		in := mdns.Instance{
			Name: n, Host: "emm.local.", Port: 5004 + i, Local: i%2 == 0,
			Addrs: []netip.Addr{netip.MustParseAddr("192.168.1.50"), netip.MustParseAddr("fe80::1%eth0")},
			TXT:   map[string]string{"emm": "1", "k": "v=w"},
		}
		f.events <- mdns.Event{Kind: mdns.Added, Instance: in}
		got := <-ch
		want := Endpoint{Name: n, Host: "emm.local.", Port: 5004 + i, Local: i%2 == 0, Addrs: in.Addrs, TXT: in.TXT}
		if got.Kind != Added || !got.Endpoint.Equal(want) {
			t.Errorf("%q: got %v %+v, want Added %+v", n, got.Kind, got.Endpoint, want)
		}
		if got.Endpoint.Name != n {
			t.Errorf("name % x came back as % x", n, got.Endpoint.Name)
		}
		// What is delivered is the consumer's own copy.
		got.Endpoint.Addrs[0] = netip.MustParseAddr("10.9.9.9")
		got.Endpoint.TXT["emm"] = "changed"
		if in.Addrs[0].String() != "192.168.1.50" || in.TXT["emm"] != "1" {
			t.Error("the endpoint shares memory with the mdns instance")
		}
		f.events <- mdns.Event{Kind: mdns.Removed, Instance: in}
		if got := <-ch; got.Kind != Removed || got.Endpoint.Name != n {
			t.Errorf("%q: got %v %q, want Removed", n, got.Kind, got.Endpoint.Name)
		}
	}
}

func TestBrowseChannelEnds(t *testing.T) {
	t.Run("when the source ends", func(t *testing.T) {
		f := &fakeBrowser{events: make(chan mdns.Event)}
		ch, _ := (&mdnsDiscoverer{f}).Browse(context.Background())
		close(f.events)
		select {
		case _, ok := <-ch:
			if ok {
				t.Error("an event from nowhere")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("not closed")
		}
	})
	t.Run("when the context ends, even with a consumer that stopped reading", func(t *testing.T) {
		base := runtime.NumGoroutine()
		f := &fakeBrowser{events: make(chan mdns.Event)}
		ctx, cancel := context.WithCancel(context.Background())
		ch, _ := (&mdnsDiscoverer{f}).Browse(ctx)
		f.events <- mdns.Event{Kind: mdns.Added, Instance: mdns.Instance{Name: "x"}}
		time.Sleep(10 * time.Millisecond) // the converter now holds an event nobody takes
		cancel()
		deadline := time.Now().Add(5 * time.Second)
		for runtime.NumGoroutine() > base {
			if time.Now().After(deadline) {
				t.Fatalf("goroutines leaked: %d, was %d", runtime.NumGoroutine(), base)
			}
			time.Sleep(time.Millisecond)
		}
		if _, ok := <-ch; ok {
			t.Error("the channel delivered after cancellation")
		}
	})
}

func TestBrowseErrorPassesThrough(t *testing.T) {
	want := errors.New("no sockets for you")
	if _, err := (&mdnsDiscoverer{&fakeBrowser{browseErr: want}}).Browse(context.Background()); !errors.Is(err, want) {
		t.Errorf("err = %v", err)
	}
}

func TestResolveMapsErrors(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		what         string
		err          error
		wantNotFound bool
	}{
		{"nobody answered", mdns.ErrNotFound, true},
		{"nobody answered, with detail", errors.Join(errors.New("detail"), mdns.ErrNotFound), true},
		{"no interface says nothing about the service", mdns.ErrNoInterface, false},
		{"cancelled", context.Canceled, false},
		{"closed", mdns.ErrClosed, false},
		{"something else", boom, false},
	} {
		f := &fakeBrowser{resolve: func(context.Context, string) (mdns.Instance, error) { return mdns.Instance{}, tc.err }}
		_, err := (&mdnsDiscoverer{f}).Resolve(context.Background(), "x")
		if errors.Is(err, ErrNotFound) != tc.wantNotFound {
			t.Errorf("%s: errors.Is(ErrNotFound) = %v, want %v (err: %v)", tc.what, !tc.wantNotFound, tc.wantNotFound, err)
		}
		if !errors.Is(err, tc.err) {
			t.Errorf("%s: the original error was lost: %v", tc.what, err)
		}
	}
}

func TestResolveConvertsTheInstance(t *testing.T) {
	f := &fakeBrowser{resolve: func(_ context.Context, name string) (mdns.Instance, error) {
		return mdns.Instance{Name: name, Host: "h.local.", Port: 5006, Addrs: []netip.Addr{netip.MustParseAddr("10.0.0.2")}, TXT: map[string]string{"a": "b"}}, nil
	}}
	for _, n := range namematrix.Names {
		ep, err := (&mdnsDiscoverer{f}).Resolve(context.Background(), n)
		if err != nil || ep.Name != n || ep.Port != 5006 || ep.Host != "h.local." || ep.TXT["a"] != "b" {
			t.Errorf("%q: %+v, %v", n, ep, err)
		}
		if host, ok := ep.Target(); !ok || host != "10.0.0.2" {
			t.Errorf("Target = %q, %v", host, ok)
		}
	}
}

func TestCloseClosesTheBrowser(t *testing.T) {
	f := &fakeBrowser{}
	d := &mdnsDiscoverer{f}
	if err := d.Close(); err != nil || f.closed != 1 {
		t.Errorf("Close: %v, closed %d times", err, f.closed)
	}
}

// New opens nothing and is closed without ever having been used.
func TestNewIsInertUntilUsed(t *testing.T) {
	base := runtime.NumGoroutine()
	d, err := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Browse(context.Background()); err == nil {
		t.Error("Browse after Close succeeded")
	}
	if n := runtime.NumGoroutine(); n > base {
		t.Errorf("%d goroutines, was %d", n, base)
	}
	if _, err := New(nil); err != nil {
		t.Errorf("New(nil): %v", err)
	}
}

// The real thing against a real avahi-daemon: publishes every name in the
// matrix and checks what comes out of the Discoverer. Skipped unless
// EMMTERM_NET_TESTS=1 and avahi-publish-service exists (it is the Linux
// counterpart of the macOS test that uses dns-sd).
func TestNetBrowseAvahi(t *testing.T) {
	if os.Getenv("EMMTERM_NET_TESTS") != "1" {
		t.Skip("set EMMTERM_NET_TESTS=1 to run tests that use the network")
	}
	bin, err := exec.LookPath("avahi-publish-service")
	if err != nil {
		t.Skip("avahi-publish-service not available")
	}
	const basePort = 24200
	ports := map[string]int{}
	procs := map[string]*exec.Cmd{}
	t.Cleanup(func() {
		for _, c := range procs {
			_ = c.Process.Kill()
			_, _ = c.Process.Wait()
		}
	})
	for i, n := range namematrix.Names {
		port := basePort + 2*i
		c := exec.Command(bin, n, ServiceType, strconv.Itoa(port), "emm=1")
		if err := c.Start(); err != nil {
			t.Fatalf("starting avahi-publish-service for %q: %v", n, err)
		}
		ports[n], procs[n] = port, c
	}

	d, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	events, err := d.Browse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Endpoint{}
	start := time.Now()
	for len(got) < len(ports) {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("event channel closed early")
			}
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
	t.Logf("found all %d names in %v", len(got), time.Since(start).Round(time.Millisecond))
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

	// Killing the publisher makes avahi send goodbyes.
	const victim = "Prophet 6.1"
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
	rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
	defer rcancel()
	ep, err := d.Resolve(rctx, "M\xc3\xbcller Synth")
	if err != nil || ep.Name != "M\xc3\xbcller Synth" || ep.Port != ports["M\xc3\xbcller Synth"] {
		t.Errorf("Resolve = %+v, %v", ep, err)
	}
	if _, err := d.Resolve(rctx, victim); !errors.Is(err, ErrNotFound) {
		t.Errorf("Resolve of the withdrawn service: %v, want ErrNotFound", err)
	}
	cancel()
	for range events {
	}
}
