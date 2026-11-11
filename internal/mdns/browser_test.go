package mdns

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"
)

// collector reads a Browse channel in the background.
type collector struct {
	mu     sync.Mutex
	events []Event
	closed bool
}

func collect(ch <-chan Event) *collector {
	c := &collector{}
	go func() {
		for ev := range ch {
			c.mu.Lock()
			c.events = append(c.events, ev)
			c.mu.Unlock()
		}
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
	}()
	return c
}

func (c *collector) get() []Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Event(nil), c.events...)
}

func (c *collector) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// takeAll waits until at least n events have arrived, then returns and clears them.
func (c *collector) wait(t testing.TB, n int) []Event {
	t.Helper()
	waitFor(t, fmt.Sprintf("%d events", n), func() bool { return len(c.get()) >= n })
	c.mu.Lock()
	defer c.mu.Unlock()
	ev := c.events
	c.events = nil
	return ev
}

// The reason this package exists, through the real Browser (run loop, readers,
// subscribers) on a fake clock and network: every name, in every responder
// personality, comes out once and byte for byte, with the right port and TXT.
func TestBrowserReportsEveryNameVerbatim(t *testing.T) {
	for _, p := range []personality{avahiStyle, appleStyle, embeddedStyle, omittingStyle} {
		t.Run(p.String(), func(t *testing.T) {
			e := newEnv(t, []Iface{ethA})
			var svcs []svc
			for i, n := range matrixNames() {
				svcs = append(svcs, svc{label: n, port: uint16(5004 + 2*i), host: name{"emm", "local"},
					addrs: []netip.Addr{devIP}, txt: txtOf("emm=1", fmt.Sprintf("i=%d", i))})
			}
			e.net.segment[2] = []*responder{{p: p, addr: devIP, svcs: svcs}}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ch, err := e.b.Browse(ctx)
			if err != nil {
				t.Fatal(err)
			}
			c := collect(ch)
			waitFor(t, "the interface to come up", func() bool { return e.net.querierOpen(2) && e.net.joinedOn(2) })
			e.advance(20 * time.Second)
			got := c.wait(t, len(svcs))
			e.advance(time.Minute)
			got = append(got, c.get()...)

			byName := map[string]Instance{}
			for _, ev := range got {
				if ev.Kind != Added {
					t.Errorf("unexpected %v for %q", ev.Kind, ev.Instance.Name)
					continue
				}
				if _, dup := byName[ev.Instance.Name]; dup {
					t.Errorf("%q reported twice", ev.Instance.Name)
				}
				byName[ev.Instance.Name] = ev.Instance
			}
			for i, n := range matrixNames() {
				in, ok := byName[n]
				if !ok {
					t.Errorf("name % x never reported", n)
					continue
				}
				if in.Port != 5004+2*i || in.TXT["i"] != fmt.Sprint(i) || in.TXT["emm"] != "1" || !slices.Equal(in.Addrs, []netip.Addr{devIP}) || in.Local {
					t.Errorf("%q: %+v", n, in)
				}
			}
			if len(byName) != len(svcs) {
				t.Errorf("%d instances reported, want %d", len(byName), len(svcs))
			}
		})
	}
}

// Added, Removed (goodbye), Added again; a Browse that starts later is told what
// is there first.
func TestBrowserLifecycleAndLateSubscribers(t *testing.T) {
	e := newEnv(t, []Iface{ethA})
	r := &responder{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}
	e.net.segment[2] = []*responder{r}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := e.b.Browse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first := collect(ch)
	waitFor(t, "interface", func() bool { return e.net.querierOpen(2) })
	e.advance(5 * time.Second)
	if ev := first.wait(t, 1); len(ev) != 1 || ev[0].Kind != Added || ev[0].Instance.Name != "Digitakt" {
		t.Fatalf("events = %+v", ev)
	}

	// A subscriber arriving now hears the current state first.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	ch2, err := e.b.Browse(ctx2)
	if err != nil {
		t.Fatal(err)
	}
	second := collect(ch2)
	if ev := second.wait(t, 1); ev[0].Kind != Added || ev[0].Instance.Name != "Digitakt" || ev[0].Instance.Port != 5004 {
		t.Errorf("late subscriber got %+v", ev)
	}

	// The host shuts down. Both subscribers are told, once.
	e.net.segment[2] = nil
	for _, p := range r.goodbye() {
		e.net.deliverB(devSrc, p)
	}
	e.advance(2 * time.Second)
	for i, c := range []*collector{first, second} {
		if ev := c.wait(t, 1); len(ev) != 1 || ev[0].Kind != Removed || ev[0].Instance.Name != "Digitakt" {
			t.Errorf("subscriber %d: %+v", i+1, ev)
		}
	}

	// And it comes back.
	e.net.segment[2] = []*responder{r}
	for _, p := range r.announce() {
		e.net.deliverB(devSrc, p)
	}
	e.advance(2 * time.Second)
	if ev := first.wait(t, 1); ev[0].Kind != Added {
		t.Errorf("%+v", ev)
	}
}

// Resolve through the real run loop.
func TestBrowserResolve(t *testing.T) {
	e := newEnv(t, []Iface{ethA})
	e.net.segment[2] = []*responder{{p: appleStyle, addr: devIP, svcs: []svc{oneService("Prophet 6.1")}}}
	ch, _ := e.b.Browse(context.Background())
	_ = ch
	waitFor(t, "interface", func() bool { return e.net.querierOpen(2) })
	e.advance(5 * time.Second)

	type outcome struct {
		in  Instance
		err error
	}
	resolve := func(ctx context.Context, name string) <-chan outcome {
		out := make(chan outcome, 1)
		go func() {
			in, err := e.b.Resolve(ctx, name)
			out <- outcome{in, err}
		}()
		return out
	}
	await := func(out <-chan outcome, advanceBy time.Duration) outcome {
		t.Helper()
		var o outcome
		for step := 0; step < 50; step++ {
			select {
			case o = <-out:
				return o
			case <-time.After(5 * time.Millisecond):
				e.advance(advanceBy)
			}
		}
		t.Fatal("Resolve did not return")
		return o
	}

	t.Run("found", func(t *testing.T) {
		o := await(resolve(context.Background(), "Prophet 6.1"), 100*time.Millisecond)
		if o.err != nil || o.in.Name != "Prophet 6.1" || o.in.Port != 5004 || o.in.Addrs[0] != devIP {
			t.Errorf("%+v", o)
		}
	})
	t.Run("not found", func(t *testing.T) {
		o := await(resolve(context.Background(), "Nobody Home"), time.Second)
		if !errors.Is(o.err, ErrNotFound) {
			t.Errorf("err = %v", o.err)
		}
	})
	t.Run("the caller gives up", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		out := resolve(ctx, "Nobody Home Either")
		e.quiesce()
		cancel()
		o := await(out, 10*time.Millisecond)
		if !errors.Is(o.err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", o.err)
		}
		e.quiesce()
		if n := len(e.b.eng.ops); n != 0 {
			t.Errorf("%d lookups still running after the caller left", n)
		}
	})
	t.Run("an invalid name is refused at once", func(t *testing.T) {
		o := await(resolve(context.Background(), ""), time.Millisecond)
		if !errors.Is(o.err, ErrNotFound) {
			t.Errorf("err = %v", o.err)
		}
	})
}

// closeWithin closes the Browser and fails the test, instead of hanging it, if
// that takes too long (which is what a leaked reader goroutine looks like).
func closeWithin(t testing.TB, b *Browser, d time.Duration) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- b.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(d):
		buf := make([]byte, 1<<16)
		buf = buf[:runtime.Stack(buf, true)]
		t.Fatalf("Close did not return within %v\n%s", d, buf)
	}
}

// settleGoroutines waits for the goroutine count to come back down to base.
func settleGoroutines(t testing.TB, base int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > base {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			buf = buf[:runtime.Stack(buf, true)]
			t.Fatalf("goroutines leaked: %d now, %d before\n%s", runtime.NumGoroutine(), base, buf)
		}
		time.Sleep(time.Millisecond)
	}
}

// Closing ends everything: sockets, readers, the interface poller, subscribers,
// lookups in flight. No goroutine survives.
func TestBrowserCloseLeavesNothingBehind(t *testing.T) {
	base := runtime.NumGoroutine()
	e := newEnv(t, []Iface{ethA, mkIface(3, "wlan0", "10.0.0.5/24")})
	e.net.segment[2] = []*responder{{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}}
	ch, err := e.b.Browse(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	c := collect(ch)
	waitFor(t, "interfaces", func() bool { return e.net.querierOpen(2) && e.net.querierOpen(3) })
	e.advance(5 * time.Second)
	c.wait(t, 1)

	lookup := make(chan error, 1)
	go func() {
		_, err := e.b.Resolve(context.Background(), "Pending")
		lookup <- err
	}()
	e.quiesce()

	closeWithin(t, e.b, 5*time.Second)
	if err := e.b.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if err := <-lookup; !errors.Is(err, ErrClosed) {
		t.Errorf("a lookup in flight ended with %v, want ErrClosed", err)
	}
	waitFor(t, "the event channel to close", c.isClosed)
	if n := e.net.openSockets(); n != 0 {
		t.Errorf("%d sockets still open", n)
	}
	if _, err := e.b.Browse(context.Background()); !errors.Is(err, ErrClosed) {
		t.Errorf("Browse after Close: %v", err)
	}
	if _, err := e.b.Resolve(context.Background(), "x"); !errors.Is(err, ErrClosed) {
		t.Errorf("Resolve after Close: %v", err)
	}
	if s := e.b.Stats(); s.Instances != 0 {
		t.Errorf("Stats after Close: %+v", s)
	}
	settleGoroutines(t, base)
}

// A Browser that was never used, and one closed before its first call, own no goroutines.
func TestBrowserUnusedAndEarlyClose(t *testing.T) {
	base := runtime.NumGoroutine()
	e := newEnv(t, nil)
	if err := e.b.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.b.Browse(context.Background()); !errors.Is(err, ErrClosed) {
		t.Errorf("Browse: %v", err)
	}
	settleGoroutines(t, base)
}

// Ending a Browse's context ends its channel and goroutine; the Browser carries
// on for the others.
func TestBrowseContextCancellation(t *testing.T) {
	base := runtime.NumGoroutine()
	e := newEnv(t, []Iface{ethA})
	e.net.segment[2] = []*responder{{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}}
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := e.b.Browse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c := collect(ch)
	waitFor(t, "interface", func() bool { return e.net.querierOpen(2) })
	e.advance(5 * time.Second)
	c.wait(t, 1)

	cancel()
	waitFor(t, "the channel to close", c.isClosed)
	e.quiesce()
	if n := len(e.b.subs); n != 0 {
		t.Errorf("%d subscribers still registered after cancellation", n)
	}

	// Another Browse works, and sees the instance.
	ch2, err := e.b.Browse(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ev := collect(ch2).wait(t, 1); ev[0].Instance.Name != "Digitakt" {
		t.Errorf("%+v", ev)
	}
	e.b.Close()
	settleGoroutines(t, base)
}

// Browse with a context that is already over closes at once.
func TestBrowseWithDeadContext(t *testing.T) {
	e := newEnv(t, []Iface{ethA})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ch, err := e.b.Browse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the channel to close", collect(ch).isClosed)
}

// The run loop owns the sockets: an interface that appears gets a lane-A socket
// and a group membership, one that goes away loses both.
func TestBrowserFollowsInterfaces(t *testing.T) {
	e := newEnv(t, nil)
	if _, err := e.b.Browse(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the shared socket", e.net.hasListener)
	e.advance(6 * time.Second)
	if e.net.querierOpen(2) {
		t.Fatal("a socket for an interface that does not exist")
	}

	e.setIfaces(ethA)
	e.advance(6 * time.Second)
	waitFor(t, "the interface to come up", func() bool { return e.net.querierOpen(2) && e.net.joinedOn(2) })
	if got := e.net.binds[2]; got != netip.MustParseAddr("192.168.1.5") {
		t.Errorf("lane A bound to %v, want the interface's address", got)
	}

	e.setIfaces()
	e.advance(6 * time.Second)
	waitFor(t, "the interface to go away", func() bool { return !e.net.querierOpen(2) && !e.net.joinedOn(2) })
	e.quiesce()
	if !e.logs.contains("no longer querying on interface") {
		t.Error("the interface's departure was not logged")
	}
}

func (s *syncBuffer) contains(sub string) bool {
	return len(sub) > 0 && indexOf(s.String(), sub) >= 0
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// If the shared socket cannot be opened the Browser still works, on lane A.
func TestBrowserWithoutTheSharedSocket(t *testing.T) {
	e := newEnv(t, []Iface{ethA})
	e.net.listenErr = errors.New("address already in use")
	e.net.segment[2] = []*responder{{p: avahiStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}}
	ch, err := e.b.Browse(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	c := collect(ch)
	waitFor(t, "interface", func() bool { return e.net.querierOpen(2) })
	e.advance(5 * time.Second)
	if ev := c.wait(t, 1); ev[0].Instance.Name != "Digitakt" {
		t.Errorf("%+v", ev)
	}
	if s := e.b.Stats(); s.SharedSocket || s.PacketsA == 0 || s.PacketsB != 0 || len(s.Interfaces) != 1 {
		t.Errorf("stats = %+v", s)
	}
}

// Stats say which lane heard what.
func TestBrowserStats(t *testing.T) {
	e := newEnv(t, []Iface{ethA})
	e.net.segment[2] = []*responder{{p: appleStyle, addr: devIP, svcs: []svc{oneService("Digitakt")}}}
	ch, _ := e.b.Browse(context.Background())
	collect(ch)
	waitFor(t, "interface", func() bool { return e.net.querierOpen(2) })
	e.advance(5 * time.Second)
	s := e.b.Stats()
	if !s.SharedSocket || s.PTRsA == 0 || s.PTRsB == 0 || s.QueriesA == 0 || s.QueriesB == 0 || s.Instances != 1 || !slices.Equal(s.Interfaces, []string{"eth0"}) {
		t.Errorf("stats = %+v", s)
	}
}

func TestNewValidatesTheGroup(t *testing.T) {
	if _, err := New(Config{Group: netip.MustParseAddrPort("192.168.1.1:5353")}); err == nil {
		t.Error("a unicast group was accepted with the real network")
	}
	if _, err := New(Config{Group: netip.MustParseAddrPort("[ff02::fb]:5353")}); err == nil {
		t.Error("an IPv6 group was accepted")
	}
	b, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if b.group != DefaultGroup {
		t.Errorf("default group = %v", b.group)
	}
	b.Close()
}
