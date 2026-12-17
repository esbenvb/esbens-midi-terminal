//go:build darwin && cgo

package hostmidi

import (
	"os"
	"testing"
	"time"

	"emmterm/internal/vport"
)

// A device that comes and goes while the program runs is noticed. The device is
// one of the emmterm driver, which has to be installed: EMMTERM_DRIVER_TEST=1.
func TestDeviceThatComesLater(t *testing.T) {
	if os.Getenv("EMMTERM_DRIVER_TEST") != "1" {
		t.Skip("set EMMTERM_DRIVER_TEST=1, with the driver installed")
	}
	if err := vport.DriverStatus(); err != nil {
		t.Fatal(err)
	}
	const name = "emmterm hostmidi test"
	s, err := New("emmterm-hostmidi-test")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	want := func(n int) {
		t.Helper()
		select {
		case <-s.Changes():
		case <-time.After(5 * time.Second):
			t.Fatal("no change was reported")
		}
		if l, err := s.List(name); err != nil || len(l) != n {
			t.Fatalf("%v, %v, want %d", l, err, n)
		}
	}
	if l, err := s.List(name); err != nil || len(l) != 0 {
		t.Fatal(l, err)
	}
	b, err := vport.NewBackend("emmterm-hostmidi-test-ports")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	p, err := b.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	want(1)
	p.Close()
	want(0)
}
