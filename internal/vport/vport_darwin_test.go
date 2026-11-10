//go:build darwin && cgo

package vport

import (
	"errors"
	"testing"

	"emmterm/internal/namematrix"
)

func newTestBackend(t *testing.T) Backend {
	t.Helper()
	b, err := NewBackend("emmterm-vport-test")
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}

// countByName returns how many sources and destinations the system reports per name.
func countByName(t *testing.T) map[string][2]int {
	t.Helper()
	eps, err := ListEndpoints()
	if err != nil {
		t.Fatal(err)
	}
	m := map[string][2]int{}
	for _, e := range eps {
		c := m[e.Name]
		if e.Kind == "source" {
			c[0]++
		} else {
			c[1]++
		}
		m[e.Name] = c
	}
	return m
}

func TestNamesAreVerbatim(t *testing.T) {
	b := newTestBackend(t)
	// A real device may already carry one of these names (a Circuit Tracks on the
	// desk, say), so measure what we add rather than assume the system is empty.
	before := countByName(t)
	for _, n := range namematrix.Names {
		p, err := b.Create(n)
		if err != nil {
			t.Fatalf("Create(%q): %v", n, err)
		}
		if p.Name() != n {
			t.Errorf("Port.Name() = %q, want %q", p.Name(), n)
		}
	}

	eps, err := ListEndpoints()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range namematrix.Names {
		var src, dst int
		for _, e := range eps {
			if e.Name != n {
				continue
			}
			if e.DisplayName != n {
				t.Errorf("%s %q: display name %q differs from name", e.Kind, n, e.DisplayName)
			}
			switch e.Kind {
			case "source":
				src++
			case "destination":
				dst++
			}
		}
		if want := before[n]; src != want[0]+1 || dst != want[1]+1 {
			t.Errorf("name %q (% x): system reports %d sources and %d destinations, want %d and %d",
				n, n, src, dst, want[0]+1, want[1]+1)
		}
	}
}

func TestUniqueIDsAreStableAcrossRecreation(t *testing.T) {
	b := newTestBackend(t)
	const name = "Stable Synth"
	p1, err := b.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	s1 := p1.Stats()
	if s1.SourceUID != StableUID(name, "source", 0) || s1.DestinationUID != StableUID(name, "destination", 0) {
		t.Errorf("unique IDs %d/%d are not the stable ones %d/%d", s1.SourceUID, s1.DestinationUID,
			StableUID(name, "source", 0), StableUID(name, "destination", 0))
	}
	if s1.SourceUID == s1.DestinationUID {
		t.Errorf("source and destination share unique ID %d", s1.SourceUID)
	}
	p1.Close()

	p2, err := b.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if s2 := p2.Stats(); s2.SourceUID != s1.SourceUID || s2.DestinationUID != s1.DestinationUID {
		t.Errorf("after re-creation IDs are %d/%d, want %d/%d", s2.SourceUID, s2.DestinationUID, s1.SourceUID, s1.DestinationUID)
	}

	// The system must report the same IDs it was given.
	eps, _ := ListEndpoints()
	var seen int
	for _, e := range eps {
		if e.Name == name && (e.UniqueID == s1.SourceUID || e.UniqueID == s1.DestinationUID) {
			seen++
		}
	}
	if seen != 2 {
		t.Errorf("system reports the stable IDs on %d of 2 endpoints", seen)
	}
}

func TestDuplicateAndBadNames(t *testing.T) {
	b := newTestBackend(t)
	if _, err := b.Create("Twice"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Create("Twice"); !errors.Is(err, ErrDuplicate) {
		t.Errorf("second Create(\"Twice\") = %v, want ErrDuplicate", err)
	}
	for _, bad := range []string{"", "nul\x00byte", "bad\xffutf8"} {
		if _, err := b.Create(bad); err == nil {
			t.Errorf("Create(%q) succeeded, want an error", bad)
		}
	}
}

func TestClosedPortDisappears(t *testing.T) {
	b := newTestBackend(t)
	p, err := b.Create("Short Lived")
	if err != nil {
		t.Fatal(err)
	}
	p.Close()
	p.Close() // idempotent
	eps, _ := ListEndpoints()
	for _, e := range eps {
		if e.Name == "Short Lived" {
			t.Errorf("%s %q still listed after Close", e.Kind, e.Name)
		}
	}
	if err := p.Emit([]byte{0x90, 0x40, 0x7f}); err == nil {
		t.Error("Emit on a closed port succeeded")
	}
}
