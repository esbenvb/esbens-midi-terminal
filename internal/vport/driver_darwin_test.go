//go:build darwin && cgo

package vport

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Needs the installed driver ("emmterm driver install"), and cannot run in a
// plain "go test": EMMTERM_DRIVER_TEST=1 asks for it.
func driverBackend(t *testing.T) *cmBackend {
	t.Helper()
	if os.Getenv("EMMTERM_DRIVER_TEST") != "1" {
		t.Skip("set EMMTERM_DRIVER_TEST=1, with the driver installed")
	}
	b := newTestBackend(t).(*cmBackend)
	if b.drv == nil {
		t.Fatal(b.drvErr)
	}
	return b
}

func findByName(name string) (src, dst uint32) {
	eps, _ := ListEndpoints()
	for _, e := range eps {
		if e.Name == name {
			if e.Kind == "source" {
				src = findUID(e.UniqueID, false)
			} else {
				dst = findUID(e.UniqueID, true)
			}
		}
	}
	return src, dst
}

// app is another program's view: it finds the ports by name, and listens and sends as one.
type app struct {
	c        *drvConn // (only its ports and its send are used)
	tok      uintptr
	src, dst uint32
	p        *cmPort
	mu       sync.Mutex
	got      []byte
}

func openApp(t *testing.T, name string) *app {
	t.Helper()
	b, err := NewBackend("emmterm-vport-test-app") // a second client
	if err != nil {
		t.Fatal(err)
	}
	a := &app{c: b.(*cmBackend).drv}
	for end := time.Now().Add(3 * time.Second); a.src == 0 || a.dst == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%q did not appear", name)
		}
		a.src, a.dst = findByName(name)
	}
	a.p = &cmPort{q: make(chan []byte, 1<<16), done: make(chan struct{})}
	a.p.OnReceive(func(b []byte) { a.mu.Lock(); a.got = append(a.got, b...); a.mu.Unlock() })
	go a.p.deliverLoop()
	a.tok = nextToken.Add(1)
	registry.Store(a.tok, a.p)
	if err := a.c.connect(a.src, a.tok); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { registry.Delete(a.tok); close(a.p.done); b.Close() })
	time.Sleep(100 * time.Millisecond)
	return a
}

func (a *app) wait(n int, d time.Duration) []byte {
	for end := time.Now().Add(d); ; time.Sleep(10 * time.Millisecond) {
		a.mu.Lock()
		g := bytes.Clone(a.got)
		a.mu.Unlock()
		if len(g) >= n || time.Now().After(end) {
			return g
		}
	}
}

func TestDriverPort(t *testing.T) {
	b := driverBackend(t)
	const name = "emmterm Drv Tæst | Port 1"
	p, err := b.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if p.(*cmPort).drv == nil {
		t.Fatal("not a port of the driver")
	}
	var mu sync.Mutex
	var back []byte
	p.OnReceive(func(b []byte) {
		if bytes.HasPrefix(b, []byte{0xF0, 0x7E, 0x7F, 0x0D, 0x70}) {
			return // macOS asks a driver's devices whether they know MIDI-CI
		}
		mu.Lock()
		back = append(back, b...)
		mu.Unlock()
	})
	a := openApp(t, name)

	eps, _ := ListEndpoints()
	seen := 0
	for _, e := range eps {
		if e.Name == name {
			seen++
			want := StableUID(name, e.Kind, 0)
			if e.DisplayName != name || e.UniqueID != want {
				t.Errorf("%+v, want ID %d", e, want)
			}
		}
	}
	if _, hidden := countByName(t)["emmterm link"]; seen != 2 || hidden {
		t.Errorf("%d endpoints of that name, hidden ports visible: %v", seen, hidden)
	}

	// 5 MB at once, with notes between the messages: ten seconds' worth 50 times over
	var want []byte
	for i := 0; i < 540; i++ {
		want = append(want, cmSysEx(9383, byte(i))...)
		want = append(want, 0x90, byte(i&0x7F), 100)
	}
	for off := 0; off < len(want); off += 9386 {
		if err := p.Emit(want[off : off+9386]); err != nil {
			t.Fatal(err)
		}
	}
	if got := a.wait(len(want), 20*time.Second); !bytes.Equal(got, want) {
		t.Errorf("to the application: %d of %d bytes", len(got), len(want))
	}
	// and the other way
	up := want[:1<<20/9386*9386]
	if err := a.c.send(a.dst, up); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		mu.Lock()
		n := len(back)
		mu.Unlock()
		if n >= len(up) {
			break
		}
	}
	mu.Lock()
	if !bytes.Equal(back, up) {
		t.Errorf("from the application: %d of %d bytes", len(back), len(up))
	}
	mu.Unlock()

	// A second emmterm that wants the name gets a virtual port, not this one.
	b2, err := NewBackend("emmterm-vport-test-2")
	if err != nil {
		t.Fatal(err)
	}
	p2, err := b2.Create(name)
	if err != nil || p2.(*cmPort).drv != nil {
		t.Errorf("the second one: %v, a port of the driver: %v", err, err == nil)
	}
	b2.Close()

	p.Close()
	for end := time.Now().Add(3 * time.Second); countByName(t)[name] != [2]int{}; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("still there after Close")
		}
	}
	if p, err = b.Create(name); err != nil || p.(*cmPort).drv == nil {
		t.Fatalf("again: %v", err)
	}
	a2 := openApp(t, name)
	if err := p.Emit([]byte{0x90, 1, 2}); err != nil {
		t.Fatal(err)
	}
	if g := a2.wait(3, 3*time.Second); !bytes.Equal(g, []byte{0x90, 1, 2}) {
		t.Errorf("after it came back: % X", g)
	}
}

// greedy starts a client that connects to every source it hears of, as Chrome
// does. It returns a function that ends it and gives what it was told.
func greedy(t *testing.T) func() string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "greedy")
	if out, err := exec.Command("cc", "-w", "-o", bin, filepath.Join("testdata", "greedy.c"),
		"-framework", "CoreMIDI", "-framework", "CoreFoundation").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	cmd := exec.Command(bin)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(out)
	if l, err := r.ReadString('\n'); l != "ready\n" {
		t.Fatalf("%q %v", l, err)
	}
	said := make(chan string, 1)
	go func() {
		var b bytes.Buffer
		_, _ = b.ReadFrom(r)
		said <- b.String()
	}()
	stop := sync.OnceValue(func() string {
		_ = cmd.Process.Kill()
		s := <-said
		_ = cmd.Wait()
		return s
	})
	t.Cleanup(func() { stop() })
	return stop
}

// Other programs are never told about the hidden ports, and cannot keep a closed
// port alive. With more names than there are slots, old ones are reused.
func TestDriverPortWithGreedyClient(t *testing.T) {
	b := driverBackend(t)
	stop := greedy(t)
	for i := 0; i < 80; i++ {
		name := "emmterm Drv " + strings.Repeat("x", i)
		p, err := b.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if p.(*cmPort).drv == nil {
			t.Fatalf("number %d is not a port of the driver", i)
		}
		p.Close()
		if c := countByName(t)[name]; c != [2]int{} {
			t.Fatalf("number %d is still there after Close: %v", i, c)
		}
	}
	// a reused slot leads to its new device
	const name = "emmterm Drv last"
	p, err := b.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	a := openApp(t, name)
	if err := p.Emit([]byte{0x90, 5, 6}); err != nil {
		t.Fatal(err)
	}
	if g := a.wait(3, 3*time.Second); !bytes.Equal(g, []byte{0x90, 5, 6}) {
		t.Errorf("got % X", g)
	}
	p.Close()
	said := stop()
	if !strings.Contains(said, name) || strings.Contains(said, "private=1") {
		t.Errorf("the other program was told:\n%s", said)
	}
}
