package vport

import (
	"bytes"
	"errors"
	"math/rand"
	"testing"
	"time"
)

// cmRig is a pacer on a fake clock, sending to a fake macOS: it passes 100,000
// bytes per ten seconds and throws away what is beyond that.
type cmRig struct {
	t     *testing.T
	p     *cmPacer
	clock time.Time
	due   time.Time
	f     func()

	got   []byte // what applications heard
	sent  []cmSent
	muted int // bytes thrown away
}

type cmSent struct {
	at time.Time
	n  int
}

func newCMRig(t *testing.T) *cmRig {
	r := &cmRig{t: t, clock: time.Unix(1000, 0)}
	r.p = newCMPacer(func(b []byte) error {
		r.sent = append(r.sent, cmSent{r.clock, len(b)})
		sum := 0
		for _, s := range r.sent {
			if r.clock.Sub(s.at) < 10*time.Second {
				sum += s.n
			}
		}
		if sum > 100_000 {
			r.muted += len(b)
			return nil
		}
		r.got = append(r.got, b...)
		return nil
	})
	r.p.now = func() time.Time { return r.clock }
	r.p.after = func(d time.Duration, f func()) func() {
		if r.f != nil {
			t.Error("two timers at once")
		}
		r.due, r.f = r.clock.Add(d), f
		return func() { r.f = nil }
	}
	return r
}

// run lets the fake time pass, firing the pacer's timer when it is due.
func (r *cmRig) run(d time.Duration) {
	end := r.clock.Add(d)
	for r.f != nil && !r.due.After(end) {
		f := r.f
		r.clock, r.f = r.due, nil
		f()
	}
	r.clock = end
}

func (r *cmRig) emit(b []byte) {
	r.t.Helper()
	if err := r.p.emit(b); err != nil {
		r.t.Fatalf("emit of %d bytes: %v", len(b), err)
	}
}

func cmSysEx(n int, tag byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7+int(tag)) & 0x7F
	}
	b[0], b[n-1] = 0xF0, 0xF7
	return b
}

// A pack download as it came from the router (a block of 9383 bytes every
// 0.53 s): all of it arrives, unchanged, and without a long pause.
func TestCMPacePackDownload(t *testing.T) {
	r := newCMRig(t)
	var want []byte
	for i := 0; i < 120; i++ {
		b := cmSysEx(9383, byte(i))
		want = append(want, b...)
		r.emit(b)
		r.run(530 * time.Millisecond)
	}
	r.run(5 * time.Minute)
	if r.muted != 0 || !bytes.Equal(r.got, want) {
		t.Fatalf("got %d of %d bytes, %d thrown away", len(r.got), len(want), r.muted)
	}
	for i := 1; i < len(r.sent); i++ {
		if gap := r.sent[i].at.Sub(r.sent[i-1].at); gap > 1500*time.Millisecond {
			t.Fatalf("a pause of %v after message %d", gap, i)
		}
	}
	if took := r.sent[len(r.sent)-1].at.Sub(r.sent[0].at); took > 145*time.Second {
		t.Errorf("1.1 MB took %v", took)
	}
	if r.p.q != nil || r.p.qBytes != 0 || r.f != nil {
		t.Error("something is left behind")
	}
}

// What fits the burst goes out at once, in the caller's call.
func TestCMPaceSmallDumpAtOnce(t *testing.T) {
	r := newCMRig(t)
	for i := 0; i < 3; i++ {
		r.emit(cmSysEx(5000, 1))
	}
	if len(r.got) != 15000 || r.f != nil {
		t.Fatalf("%d bytes out at once", len(r.got))
	}
	r.run(10 * time.Second) // and again after a while
	r.emit(cmSysEx(15000, 1))
	if len(r.got) != 30000 {
		t.Fatalf("%d bytes after a pause", len(r.got))
	}
}

// Notes and clock do not wait for a dump, and never land inside a SysEx.
func TestCMPaceNotesOvertake(t *testing.T) {
	r := newCMRig(t)
	for i := 0; i < 20; i++ {
		r.emit(cmSysEx(9383, byte(i)))
	}
	before := len(r.got)
	r.emit([]byte{0x90, 60, 100})
	if !bytes.Equal(r.got[before:], []byte{0x90, 60, 100}) {
		t.Fatal("the note waited")
	}
	// one SysEx longer than the burst goes out in pieces: only realtime may go between them
	r = newCMRig(t)
	long := cmSysEx(40000, 3)
	r.emit(long)
	if len(r.got) != cmPaceBurst {
		t.Fatalf("%d bytes of the long one out", len(r.got))
	}
	r.emit([]byte{0x90, 60, 100})
	r.emit([]byte{0xF8})
	r.emit([]byte{0x80, 60, 0})
	if len(r.got) != cmPaceBurst+1 || r.got[cmPaceBurst] != 0xF8 {
		t.Fatal("realtime has to go at once, and nothing else")
	}
	r.run(time.Minute)
	want := append(append(append(bytes.Clone(long[:cmPaceBurst]), 0xF8), long[cmPaceBurst:]...), 0x90, 60, 100, 0x80, 60, 0)
	if !bytes.Equal(r.got, want) {
		t.Fatal("the notes have to follow the SysEx, in order")
	}
}

// Fragments of any size, notes between messages, realtime anywhere: every SysEx
// arrives whole and in order, every note arrives, in order, outside of a SysEx.
func TestCMPaceRandomStream(t *testing.T) {
	rnd := rand.New(rand.NewSource(7))
	for round := 0; round < 60; round++ {
		r := newCMRig(t)
		var wantSx, wantNotes []byte
		rt := 0
		for m := 0; m < 40; m++ {
			if rnd.Intn(3) == 0 {
				n := []byte{0x90, byte(m), byte(round)}
				wantNotes = append(wantNotes, n...)
				r.emit(n)
			} else {
				sx := cmSysEx(2+rnd.Intn(30000), byte(m))
				wantSx = append(wantSx, sx...)
				for len(sx) > 0 {
					n := 1 + rnd.Intn(len(sx))
					r.emit(sx[:n])
					sx = sx[n:]
					if rnd.Intn(4) == 0 {
						r.emit([]byte{0xF8})
						rt++
					}
					r.run(time.Duration(rnd.Intn(300)) * time.Millisecond)
				}
			}
		}
		r.run(10 * time.Minute)
		var sx, notes []byte
		in := false
		for _, c := range r.got {
			switch {
			case c >= 0xF8:
				rt--
			case c == 0xF0:
				if in {
					t.Fatal("a SysEx inside a SysEx")
				}
				in, sx = true, append(sx, c)
			case in:
				if c >= 0x80 && c != 0xF7 {
					t.Fatalf("%#x inside a SysEx", c)
				}
				in, sx = c != 0xF7, append(sx, c)
			default:
				notes = append(notes, c)
			}
		}
		if rt != 0 || r.muted != 0 || !bytes.Equal(sx, wantSx) || !bytes.Equal(notes, wantNotes) {
			t.Fatalf("round %d: realtime off by %d, %d muted, SysEx %d of %d, notes %d of %d", round, rt, r.muted, len(sx), len(wantSx), len(notes), len(wantNotes))
		}
	}
}

// A backlog without end is cut off at a message's end, and it recovers.
func TestCMPaceBacklogFull(t *testing.T) {
	r := newCMRig(t)
	var err error
	n := 0
	for ; err == nil && n < 2000; n++ {
		err = r.p.emit(cmSysEx(9383, 1))
	}
	if !errors.Is(err, errCMBacklog) || n < cmPaceBacklog/9383 || r.p.qBytes > cmPaceBacklog {
		t.Fatalf("err %v after %d messages, %d bytes waiting", err, n, r.p.qBytes)
	}
	// a SysEx whose beginning was taken is closed; the rest of it is dropped
	r = newCMRig(t)
	r.emit([]byte{0xF0, 1, 2})
	if err := r.p.emit(make([]byte, cmPaceBacklog+1)); !errors.Is(err, errCMBacklog) {
		t.Fatal(err)
	}
	if err := r.p.emit([]byte{3, 4}); !errors.Is(err, errCMBacklog) {
		t.Fatal(err)
	}
	if err := r.p.emit([]byte{5, 0xF7}); !errors.Is(err, errCMBacklog) {
		t.Fatal(err)
	}
	r.emit([]byte{0xF0, 9, 0xF7})
	r.emit([]byte{0x90, 1, 1})
	r.run(time.Minute)
	if want := []byte{0xF0, 1, 2, 0xF7, 0xF0, 9, 0xF7, 0x90, 1, 1}; !bytes.Equal(r.got, want) {
		t.Fatalf("got % X", r.got)
	}
}

func TestCMPaceClose(t *testing.T) {
	r := newCMRig(t)
	for i := 0; i < 10; i++ {
		r.emit(cmSysEx(9383, 1))
	}
	n := len(r.got)
	r.p.close()
	r.run(time.Minute)
	if len(r.got) != n || r.f != nil {
		t.Error("sent after close")
	}
	if err := r.p.emit([]byte{0xF8}); !errors.Is(err, errCMClosed) {
		t.Errorf("emit after close: %v", err)
	}
}
