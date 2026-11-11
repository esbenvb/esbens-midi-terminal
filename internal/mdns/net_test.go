package mdns

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"emmterm/internal/namematrix"
)

// The tests in this file use the real network and the system's real mDNS
// responder on port 5353, so they are skipped unless EMMTERM_NET_TESTS=1.
//
//	EMMTERM_MDNS_LANES   a, b or ab (default): which lanes the Browser may use
//	EMMTERM_NET_SECONDS  how long TestNetLAN watches (default 15)
//	EMMTERM_NET_COUNT    how many names of the matrix TestNetAvahiMatrix publishes
//	                     (default all). Lane A alone cannot see them all: Avahi cuts
//	                     a legacy-unicast reply at 512 bytes, so only the first few
//	                     instances fit; with lane A alone the test accepts a subset
//	                     and reports which.

func netTestsEnabled(t *testing.T) {
	t.Helper()
	if os.Getenv("EMMTERM_NET_TESTS") != "1" {
		t.Skip("set EMMTERM_NET_TESTS=1 to run tests that use the real network")
	}
}

func lanesFromEnv() (laneA, laneB bool, label string) {
	switch l := os.Getenv("EMMTERM_MDNS_LANES"); l {
	case "a":
		return true, false, "A"
	case "b":
		return false, true, "B"
	default:
		return true, true, "AB"
	}
}

func realNetBrowser(t *testing.T) *Browser {
	t.Helper()
	a, b, _ := lanesFromEnv()
	log, logs := newTestLogger()
	br, err := New(Config{Log: log, DisableLaneA: !a, DisableLaneB: !b})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		br.Close()
		t.Logf("browser log:\n%s", logs)
	})
	return br
}

// TestNetLAN watches the real LAN through the system's real port 5353 and prints
// what it finds, in the format "emmterm browse" uses (without its timestamp), so
// that the two can be compared line by line.
func TestNetLAN(t *testing.T) {
	netTestsEnabled(t)
	secs := 15
	if v, err := strconv.Atoi(os.Getenv("EMMTERM_NET_SECONDS")); err == nil && v > 0 {
		secs = v
	}
	br := realNetBrowser(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(secs)*time.Second)
	defer cancel()
	ch, err := br.Browse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for ev := range ch {
		e := ev.Instance
		host := ""
		for _, a := range e.Addrs {
			if a.Is4() {
				host = a.String()
				break
			}
		}
		if host == "" && len(e.Addrs) > 0 {
			host = e.Addrs[0].String()
		}
		fmt.Printf("NET %-7s %q  %s:%d  host=%s local=%v txt=%v  (+%v)\n", ev.Kind, e.Name, host, e.Port, e.Host, e.Local, e.TXT, time.Since(start).Round(time.Millisecond))
	}
	st := br.Stats()
	fmt.Printf("NET stats: %+v\n", st)
}

// TestNetAvahiMatrix publishes every name of the matrix with the real
// avahi-publish-service and checks that the Browser, on the lanes selected, finds
// them byte for byte with the right port and TXT, notices the goodbye when the
// publisher is killed, and sees the service come back.
func TestNetAvahiMatrix(t *testing.T) {
	netTestsEnabled(t)
	bin, err := exec.LookPath("avahi-publish-service")
	if err != nil {
		t.Skip("avahi-publish-service not available")
	}
	_, _, lanes := lanesFromEnv()
	const basePort = 24400
	count := len(namematrix.Names)
	if v, err := strconv.Atoi(os.Getenv("EMMTERM_NET_COUNT")); err == nil && v > 0 && v < count {
		count = v
	}
	laneAOnly := lanes == "A"
	ports := map[string]int{}
	procs := map[string]*exec.Cmd{}
	publish := func(n string) {
		port := ports[n]
		c := exec.Command(bin, n, "_apple-midi._udp", strconv.Itoa(port), "emm=1", "name="+n)
		if err := c.Start(); err != nil {
			t.Fatalf("avahi-publish-service %q: %v", n, err)
		}
		procs[n] = c
	}
	for i, n := range namematrix.Names[:count] {
		ports[n] = basePort + 2*i
	}
	t.Cleanup(func() {
		for _, c := range procs {
			_ = c.Process.Kill()
			_, _ = c.Process.Wait()
		}
	})
	for _, n := range namematrix.Names[:count] {
		publish(n)
	}

	br := realNetBrowser(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ch, err := br.Browse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]Instance{}
	foundAt := map[string]time.Duration{}
	start := time.Now()
	wait := func(until func() bool) {
		t.Helper()
		for !until() {
			select {
			case ev, ok := <-ch:
				if !ok {
					t.Fatal("channel closed")
				}
				if _, ours := ports[ev.Instance.Name]; !ours {
					if strings.Contains(ev.Instance.Name, "#") || strings.Contains(ev.Instance.Name, "(2)") {
						t.Errorf("a name was renamed by a conflict: %q", ev.Instance.Name)
					}
					continue
				}
				switch ev.Kind {
				case Added:
					if _, dup := found[ev.Instance.Name]; !dup {
						foundAt[ev.Instance.Name] = time.Since(start)
					}
					found[ev.Instance.Name] = ev.Instance
				case Removed:
					delete(found, ev.Instance.Name)
				}
			case <-ctx.Done():
				t.Fatalf("timed out; found %d of %d", len(found), len(ports))
			}
		}
	}
	if laneAOnly && count > 4 {
		// Avahi's 512-byte cap on a legacy-unicast reply hides all but the first few.
		deadline := time.After(20 * time.Second)
	collect:
		for {
			select {
			case ev, ok := <-ch:
				if !ok {
					break collect
				}
				if _, ours := ports[ev.Instance.Name]; ours && ev.Kind == Added {
					found[ev.Instance.Name] = ev.Instance
					foundAt[ev.Instance.Name] = time.Since(start)
				}
			case <-deadline:
				break collect
			}
		}
		var got []string
		for n := range found {
			got = append(got, fmt.Sprintf("%q@%v", n, foundAt[n].Round(10*time.Millisecond)))
		}
		t.Logf("lane A alone saw %d of %d published names (Avahi's 512-byte legacy reply limit): %s", len(found), len(ports), strings.Join(got, ", "))
		if len(found) == 0 {
			t.Fatal("lane A found nothing")
		}
		subset := map[string]int{} // what was found must still be exactly what was published
		for n := range found {
			subset[n] = ports[n]
		}
		verify(t, br, found, subset)
		return
	}
	wait(func() bool { return len(found) == len(ports) })
	// An instance is reported as soon as it has a port and an address; a TXT
	// record that was still on its way follows as a second Added. Give such
	// updates a moment before comparing.
	grace := time.After(3 * time.Second)
	for settled := false; !settled; {
		select {
		case ev := <-ch:
			if _, ours := ports[ev.Instance.Name]; ours && ev.Kind == Added {
				found[ev.Instance.Name] = ev.Instance
			}
		case <-grace:
			settled = true
		}
	}
	var slowest time.Duration
	for _, d := range foundAt {
		slowest = max(slowest, d)
	}
	t.Logf("lanes %s: all %d names found, the last after %v", lanes, len(found), slowest.Round(time.Millisecond))
	verify(t, br, found, ports)

	// Goodbye when the publisher dies.
	const victim = "Prophet 6.1"
	killedAt := time.Now()
	_ = procs[victim].Process.Kill()
	_, _ = procs[victim].Process.Wait()
	wait(func() bool { _, there := found[victim]; return !there })
	t.Logf("%q reported Removed %v after its publisher was killed", victim, time.Since(killedAt).Round(time.Millisecond))

	// And back again.
	publish(victim)
	restartedAt := time.Now()
	wait(func() bool { _, there := found[victim]; return there })
	t.Logf("%q reported Added again %v after it was republished", victim, time.Since(restartedAt).Round(time.Millisecond))

	// A fresh lookup of a name with a dot and, when it is among the published
	// names, one with non-ASCII.
	resolveNames := []string{"Prophet 6.1"}
	if _, ok := ports["M\xc3\xbcller Synth"]; ok {
		resolveNames = append(resolveNames, "M\xc3\xbcller Synth")
	}
	for _, n := range resolveNames {
		rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
		in, err := br.Resolve(rctx, n)
		rcancel()
		if err != nil || in.Name != n || in.Port != ports[n] {
			t.Errorf("Resolve(%q) = %+v, %v", n, in, err)
		}
	}
}

// verify checks that what was found is exactly what was published.
func verify(t *testing.T, br *Browser, found map[string]Instance, ports map[string]int) {
	t.Helper()
	for n, want := range ports {
		in := found[n]
		if in.Name != n {
			t.Errorf("name % x came back as % x", n, in.Name)
		}
		if in.Port != want || in.TXT["emm"] != "1" || in.TXT["name"] != n {
			t.Errorf("%q: port %d TXT %v", n, in.Port, in.TXT)
		}
		if !in.Local {
			t.Errorf("%q: Local = false (an announcement from this very machine)", n)
		}
		if len(in.Addrs) == 0 {
			t.Errorf("%q: no addresses", n)
		}
	}
	st := br.Stats()
	t.Logf("stats: lane A heard %d datagrams (%d PTR), lane B %d (%d PTR); sent %d/%d queries", st.PacketsA, st.PTRsA, st.PacketsB, st.PTRsB, st.QueriesA, st.QueriesB)
}
