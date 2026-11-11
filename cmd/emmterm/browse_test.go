package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"

	"emmterm/internal/discover"
)

type fakeDiscoverer struct {
	events []discover.Event
	err    error
}

func (f *fakeDiscoverer) Browse(ctx context.Context) (<-chan discover.Event, error) {
	if f.err != nil {
		return nil, f.err
	}
	ch := make(chan discover.Event, len(f.events))
	for _, e := range f.events {
		ch <- e
	}
	close(ch)
	return ch, nil
}
func (f *fakeDiscoverer) Resolve(context.Context, string) (discover.Endpoint, error) {
	return discover.Endpoint{}, discover.ErrNotFound
}
func (f *fakeDiscoverer) Close() error { return nil }

func TestBrowseSaysSoWhenItFindsNothing(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := watchEndpoints(context.Background(), &fakeDiscoverer{}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Errorf("stdout = %q, want nothing", out.String())
	}
	line := errOut.String()
	if strings.Count(line, "\n") != 1 || !strings.Contains(line, "no network MIDI endpoints found") ||
		!strings.Contains(line, noEndpointsAdvice) {
		t.Errorf("stderr = %q, want one line that says nothing was found and what to check (%q)", line, noEndpointsAdvice)
	}
}

func TestBrowseStaysQuietOnStderrWhenItFindsSomething(t *testing.T) {
	var out, errOut bytes.Buffer
	d := &fakeDiscoverer{events: []discover.Event{{Kind: discover.Added, Endpoint: discover.Endpoint{
		Name: "Digitakt", Host: "emm.local.", Port: 5008, Addrs: []netip.Addr{netip.MustParseAddr("192.168.1.199")},
	}}}}
	if err := watchEndpoints(context.Background(), d, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"Digitakt"`) || !strings.Contains(out.String(), "192.168.1.199:5008") {
		t.Errorf("stdout = %q", out.String())
	}
	if errOut.Len() != 0 {
		t.Errorf("stderr = %q, want nothing", errOut.String())
	}
}

func TestBrowseReportsAFailedStart(t *testing.T) {
	want := errors.New("no usable interface")
	if err := watchEndpoints(context.Background(), &fakeDiscoverer{err: want}, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, want) {
		t.Errorf("error = %v, want %v", err, want)
	}
}

func TestNoEndpointsLineReadsNaturally(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want string
	}{
		{10*time.Second + 3*time.Millisecond, "in 10s."},
		{1234 * time.Millisecond, "in 1.2s."},
	} {
		if got := noEndpointsLine(c.d); !strings.Contains(got, c.want) {
			t.Errorf("noEndpointsLine(%v) = %q, want it to contain %q", c.d, got, c.want)
		}
	}
}

// The discoverer's interface and firewall lines are logged at info level; browse
// used to ask for warnings only and so hid exactly what it exists to show.
func TestBrowseLoggerShowsWhatTheDiscovererSaysAtInfo(t *testing.T) {
	var buf bytes.Buffer
	log := browseLogger(&buf)
	log.Info("mdns: querying on interface", "interface", "en0")
	log.Debug("a detail")
	if !strings.Contains(buf.String(), "querying on interface") {
		t.Errorf("the info line did not get through: %q", buf.String())
	}
	if strings.Contains(buf.String(), "a detail") || log.Enabled(context.Background(), slog.LevelDebug) {
		t.Error("debug lines should stay hidden")
	}
}
