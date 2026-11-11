package vport

import (
	"bytes"
	"encoding/hex"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"

	"emmterm/internal/seqevent"
)

// alsaRxHarness feeds a reassembler and records what it emits, with a clock.
type alsaRxHarness struct {
	r       *alsaSysExRx
	now     time.Time
	out     [][]byte
	dropped int
}

func newAlsaRxHarness() *alsaRxHarness {
	return &alsaRxHarness{r: newAlsaSysExRx(), now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (h *alsaRxHarness) chunk(src alsaAddr, hexs string) {
	h.dropped += h.r.chunk(src, alsaRxHex(hexs), h.now, func(b []byte) { h.out = append(h.out, append([]byte(nil), b...)) })
}

func (h *alsaRxHarness) emitted() []string {
	var s []string
	for _, o := range h.out {
		s = append(s, string(alsaHex(o)))
	}
	return s
}

// alsaRxHex reads a literal like "f0 01 f7".
func alsaRxHex(s string) []byte {
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		panic(err)
	}
	return b
}

func alsaHex(b []byte) []byte {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, 2*len(b))
	for _, c := range b {
		out = append(out, digits[c>>4], digits[c&15])
	}
	return out
}

var (
	alsaSrcA = alsaAddr{Client: 130, Port: 0}
	alsaSrcB = alsaAddr{Client: 131, Port: 0}
)

func TestAlsaSysExRxWholeMessage(t *testing.T) {
	h := newAlsaRxHarness()
	h.chunk(alsaSrcA, "f0 7e 7f 09 01 f7")
	if got, want := h.emitted(), []string{"f07e7f0901f7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if len(h.r.open) != 0 || h.dropped != 0 {
		t.Errorf("state left behind: %d open, %d dropped", len(h.r.open), h.dropped)
	}
}

// The chunks of a dump as the kernel cuts them: only the first has the F0, and a
// message whose data fills the last chunk exactly ends in a chunk that is only F7.
func TestAlsaSysExRxChunksAreJoinedAtTheEnd(t *testing.T) {
	h := newAlsaRxHarness()
	h.chunk(alsaSrcA, "f0 01 02")
	h.chunk(alsaSrcA, "03 04")
	if len(h.out) != 0 {
		t.Fatalf("an incomplete message was handed on: %v", h.emitted())
	}
	h.chunk(alsaSrcA, "05")
	h.chunk(alsaSrcA, "f7")
	if got, want := h.emitted(), []string{"f00102030405f7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if h.dropped != 0 {
		t.Errorf("%d dropped", h.dropped)
	}
}

// Two senders write to the one port at the same time, which is what the kernel
// allows: their chunks interleave, and each message must come out whole.
func TestAlsaSysExRxTwoSendersInterleaved(t *testing.T) {
	h := newAlsaRxHarness()
	h.chunk(alsaSrcA, "f0 21 22")
	h.chunk(alsaSrcB, "f0 31 32")
	h.chunk(alsaSrcA, "23 24")
	h.chunk(alsaSrcB, "33")
	h.chunk(alsaSrcB, "34 f7")
	h.chunk(alsaSrcA, "f7")
	if got, want := h.emitted(), []string{"f031323334f7", "f021222324f7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if h.dropped != 0 || len(h.r.open) != 0 {
		t.Errorf("%d dropped, %d open", h.dropped, len(h.r.open))
	}
}

// What the old code did with this: B's chunks, not A's, are the ones a byte parser
// downstream would have taken for the status of A's tail. Now a message ends at its
// own F7 and cannot be broken by someone else.
func TestAlsaSysExRxOtherSendersMessagesDoNotBreakIt(t *testing.T) {
	h := newAlsaRxHarness()
	h.chunk(alsaSrcA, "f0 21 22")
	// B plays a note: a channel message, which does not go through chunk at all, and
	// in the port ends B's SysEx, if it had one, not A's.
	if d := h.r.interrupt(alsaSrcB); d != 0 {
		t.Errorf("B had nothing open, %d dropped", d)
	}
	h.chunk(alsaSrcA, "23 24 f7")
	if got, want := h.emitted(), []string{"f021222324f7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// A sender's own channel message ends its SysEx, as the MIDI standard says and as
// libasound's encoder does: the rest is orphaned, and counted once.
func TestAlsaSysExRxOwnChannelMessageEndsTheSysEx(t *testing.T) {
	h := newAlsaRxHarness()
	h.chunk(alsaSrcA, "f0 21 22")
	h.dropped += h.r.interrupt(alsaSrcA)
	if h.dropped != 1 {
		t.Errorf("dropped %d, want 1", h.dropped)
	}
	h.chunk(alsaSrcA, "23 24 f7")
	if len(h.out) != 0 {
		t.Errorf("the tail of an interrupted message came out: %v", h.emitted())
	}
	if h.dropped != 2 { // the orphaned tail
		t.Errorf("dropped %d, want 2", h.dropped)
	}
}

// The chunks of a message whose start was lost (the port did not exist yet, the
// kernel dropped it, it timed out) are dropped, once however many there are, and the
// next message is not affected.
func TestAlsaSysExRxContinuationWithoutAStartIsDropped(t *testing.T) {
	h := newAlsaRxHarness()
	h.chunk(alsaSrcA, "21 22 23")
	h.chunk(alsaSrcA, "24 25")
	h.chunk(alsaSrcA, "26 27 f7")
	if len(h.out) != 0 {
		t.Errorf("orphans came out: %v", h.emitted())
	}
	if h.dropped != 1 {
		t.Errorf("the lost message was counted %d times, want 1", h.dropped)
	}
	if len(h.r.open) != 0 {
		t.Errorf("the F7 did not end the discarding")
	}
	h.chunk(alsaSrcA, "f0 01 f7")
	if got, want := h.emitted(), []string{"f001f7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the next message: got %v, want %v", got, want)
	}
	// A lone F7 with nothing open is noise, not a loss.
	before := h.dropped
	h.chunk(alsaSrcB, "f7")
	if h.dropped != before || len(h.out) != 1 {
		t.Errorf("a stray F7: dropped %d more, %d messages", h.dropped-before, len(h.out))
	}
}

// A new F0 before the F7 abandons the first message.
func TestAlsaSysExRxNewStartAbandonsTheOpenMessage(t *testing.T) {
	h := newAlsaRxHarness()
	h.chunk(alsaSrcA, "f0 01 02")
	h.chunk(alsaSrcA, "f0 05 f7")
	if got, want := h.emitted(), []string{"f005f7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if h.dropped != 1 {
		t.Errorf("dropped %d, want 1 (the abandoned message)", h.dropped)
	}
}

// Real-time bytes may come anywhere, also inside SysEx, and pass at once without
// ending the message or becoming part of it.
func TestAlsaSysExRxRealTimeInsideSysEx(t *testing.T) {
	h := newAlsaRxHarness()
	h.chunk(alsaSrcA, "f0 01 f8 02")
	h.chunk(alsaSrcA, "fe 03 f7")
	if got, want := h.emitted(), []string{"f8", "fe", "f0010203f7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if h.dropped != 0 {
		t.Errorf("dropped %d", h.dropped)
	}
}

// Any other status byte inside a SysEx event ends it without an F7.
func TestAlsaSysExRxStatusByteInsideSysEx(t *testing.T) {
	h := newAlsaRxHarness()
	h.chunk(alsaSrcA, "f0 01 02 90 3c 40 f7")
	if len(h.out) != 0 {
		t.Errorf("a SysEx that a note cut short was handed on: %v", h.emitted())
	}
	if h.dropped != 1 {
		t.Errorf("dropped %d, want 1", h.dropped)
	}
	if len(h.r.open) != 0 {
		t.Error("state left after the F7")
	}
}

// A message that outgrows the bound is dropped, once, and its remaining chunks are
// swallowed up to its F7.
func TestAlsaSysExRxTooLong(t *testing.T) {
	h := newAlsaRxHarness()
	h.r.max = 100
	h.chunk(alsaSrcA, "f0"+string(bytes.Repeat([]byte("11"), 60)))
	h.chunk(alsaSrcA, string(bytes.Repeat([]byte("22"), 60))) // 121 bytes: over
	h.chunk(alsaSrcA, string(bytes.Repeat([]byte("33"), 60)))
	h.chunk(alsaSrcA, "44 f7")
	if len(h.out) != 0 || h.dropped != 1 {
		t.Errorf("%d messages out, %d dropped; want 0 and 1", len(h.out), h.dropped)
	}
	h.chunk(alsaSrcA, "f0 01 f7")
	if len(h.out) != 1 {
		t.Error("the next message did not get through")
	}
}

// What a sender leaves unfinished is dropped when it has been idle for the
// timeout, and counted; what is still within it is kept.
func TestAlsaSysExRxIdleTimeout(t *testing.T) {
	h := newAlsaRxHarness()
	h.chunk(alsaSrcA, "f0 01")
	h.now = h.now.Add(3 * time.Second)
	h.chunk(alsaSrcB, "f0 02") // B's message begins later
	h.now = h.now.Add(alsaSysExIdle - 3*time.Second)
	h.dropped += h.r.expire(h.now)
	if h.dropped != 1 {
		t.Fatalf("after A's timeout: %d dropped, want 1", h.dropped)
	}
	if _, ok := h.r.open[alsaSrcA]; ok {
		t.Error("A's message is still there")
	}
	if _, ok := h.r.open[alsaSrcB]; !ok {
		t.Error("B's message, 2 s old, was dropped")
	}
	// A message that keeps growing is not idle however long it is.
	h2 := newAlsaRxHarness()
	h2.chunk(alsaSrcA, "f0 01")
	for i := 0; i < 20; i++ {
		h2.now = h2.now.Add(time.Second)
		h2.chunk(alsaSrcA, "01")
		h2.dropped += h2.r.expire(h2.now)
	}
	h2.chunk(alsaSrcA, "f7")
	if len(h2.out) != 1 || h2.dropped != 0 {
		t.Errorf("a slow message: %d out, %d dropped", len(h2.out), h2.dropped)
	}
	// The remains of a discarded message time out without counting again.
	h3 := newAlsaRxHarness()
	h3.chunk(alsaSrcA, "21")
	d := h3.dropped
	h3.now = h3.now.Add(time.Minute)
	h3.dropped += h3.r.expire(h3.now)
	if h3.dropped != d || len(h3.r.open) != 0 {
		t.Errorf("discard state: %d more dropped, %d open", h3.dropped-d, len(h3.r.open))
	}
}

// Events were lost (ENOSPC): whatever is in progress may be missing a chunk, so every open
// message is dropped, and the tail of one that arrives afterwards is an orphan.
func TestAlsaSysExRxReset(t *testing.T) {
	h := newAlsaRxHarness()
	h.chunk(alsaSrcA, "f0 01")
	h.chunk(alsaSrcB, "f0 02")
	h.chunk(alsaAddr{Client: 132, Port: 1}, "21") // an orphan, already counted when it came
	if h.dropped != 1 {
		t.Fatalf("setup: %d dropped, want 1", h.dropped)
	}
	if n := h.r.reset(); n != 2 { // A's and B's; the orphan is not counted again
		t.Errorf("reset dropped %d, want the 2 open messages", n)
	}
	if len(h.r.open) != 0 {
		t.Error("state left after reset")
	}
	h.chunk(alsaSrcA, "02 f7") // the tail of A's message
	if len(h.out) != 0 {
		t.Errorf("the tail of a message that was cut by an overflow came out: %v", h.emitted())
	}
}

// The same sender on two ports is two senders.
func TestAlsaSysExRxPortsAreSeparateSenders(t *testing.T) {
	h := newAlsaRxHarness()
	p0, p1 := alsaAddr{Client: 130, Port: 0}, alsaAddr{Client: 130, Port: 1}
	h.chunk(p0, "f0 01")
	h.chunk(p1, "f0 02")
	h.chunk(p0, "03 f7")
	h.chunk(p1, "04 f7")
	if got, want := h.emitted(), []string{"f00103f7", "f00204f7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// From the kernel's wire format to the handler: events from two senders in one read(2),
// with their padding, a channel message in the middle, and a real-time byte.
func TestAlsaSysExRxFromAKernelRead(t *testing.T) {
	r := newAlsaSysExRx()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var out [][]byte
	var interrupts int
	buf := alsaKernelRead(
		alsaFrom(alsaVarEvent(130, alsaRxHex("f0 21 22 23"), 0), 130, 0),
		alsaFrom(alsaVarEvent(130, alsaRxHex("f0 31 32"), 0), 131, 0),
		alsaFrom(alsaFixedEvent(6, 0, 60, 100), 131, 0), // B's note on ends B's SysEx
		alsaFrom(alsaFixedEvent(36), 130, 0),            // a clock: nothing to do with SysEx
		alsaFrom(alsaVarEvent(130, alsaRxHex("24 25 f7"), 0), 130, 0),
		alsaFrom(alsaVarEvent(130, alsaRxHex("33 f7"), 0), 131, 0), // B's orphaned tail
	)
	dropped := 0
	err := alsaParseEvents(buf, func(src alsaAddr, ev seqevent.Event) {
		if ev.Type == seqevent.SysEx {
			dropped += r.chunk(src, ev.SysEx, now, func(b []byte) { out = append(out, append([]byte(nil), b...)) })
			return
		}
		if b, _ := seqevent.Decode(nil, ev); len(b) > 0 && b[0] < 0xF8 {
			interrupts++
			dropped += r.interrupt(src)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	want := [][]byte{alsaRxHex("f0 21 22 23 24 25 f7")}
	if !reflect.DeepEqual(out, want) {
		t.Errorf("got % x, want % x", out, want)
	}
	if interrupts != 1 || dropped != 2 { // B's message cut off, and B's tail orphaned
		t.Errorf("%d interrupts, %d dropped; want 1 and 2", interrupts, dropped)
	}
}

// ---- the memory bounds ---------------------------------------------------------

// chunkBytes is chunk for bytes that are not written as hex.
func (h *alsaRxHarness) chunkBytes(src alsaAddr, b []byte) {
	h.dropped += h.r.chunk(src, b, h.now, func(m []byte) { h.out = append(h.out, append([]byte(nil), m...)) })
}

// checkInvariants compares what the reassembler has counted with what it holds.
func (h *alsaRxHarness) checkInvariants(t *testing.T) {
	t.Helper()
	r := h.r
	total := 0
	by := map[uint8]*alsaHold{}
	for src, st := range r.open {
		if st.held != cap(st.buf) {
			t.Fatalf("%v: counted %d bytes, holds %d", src, st.held, cap(st.buf))
		}
		total += cap(st.buf)
		if by[src.Client] == nil {
			by[src.Client] = &alsaHold{}
		}
		by[src.Client].bytes += cap(st.buf)
		by[src.Client].n++
	}
	if int(r.total.Load()) != total {
		t.Fatalf("total counted %d, held %d", r.total.Load(), total)
	}
	if !reflect.DeepEqual(r.held, by) {
		t.Fatalf("per-client counts %v, want %v", r.held, by)
	}
}

// One process can write as any source PORT it likes (the kernel only fixes the client
// number), so it is up to 256 senders. Each may hold a megabyte; there was no limit on
// all of them: 64 sources of 1 MiB were held for as long as the sender kept them alive,
// measured as 104 MiB of heap in 4.4 s and no drop. Now a client holds at most its share,
// in its own messages, and the rest of the system is not touched.
func TestAlsaSysExRxOneClientCannotHoldMoreThanItsShare(t *testing.T) {
	h := newAlsaRxHarness()
	h.r.clientMax, h.r.totalMax = 64<<10, 1<<20
	legit := alsaAddr{Client: 130, Port: 0}
	h.chunkBytes(legit, append([]byte{0xF0}, bytes.Repeat([]byte{0x11}, 3000)...))

	for round := 0; round < 4; round++ {
		for port := 0; port < 256; port++ {
			h.chunkBytes(alsaAddr{Client: 140, Port: uint8(port)}, append([]byte{0xF0}, bytes.Repeat([]byte{0x22}, 3000)...))
			h.now = h.now.Add(time.Millisecond)
			if got := h.r.held[140].bytes; got > h.r.clientMax+8<<10 {
				t.Fatalf("round %d port %d: the client holds %d bytes, its share is %d", round, port, got, h.r.clientMax)
			}
		}
	}
	h.checkInvariants(t)
	if peak := h.r.peak.Load(); peak > 64<<10+3000+16<<10 {
		t.Errorf("the most that was ever held is %d bytes", peak)
	}
	if h.dropped < 4*256-30 { // nearly every one of the hostile messages was given up on, and counted
		t.Errorf("only %d dropped", h.dropped)
	}
	if n, c := h.r.takeEvicted(); n != h.dropped || c != 140 {
		t.Errorf("%d evictions of client %d reported, want %d of client 140", n, c, h.dropped)
	}
	if n, _ := h.r.takeEvicted(); n != 0 {
		t.Errorf("the evictions were reported twice")
	}
	// The other client's dump, half received all along, is whole.
	h.chunkBytes(legit, append(bytes.Repeat([]byte{0x11}, 100), 0xF7))
	if len(h.out) != 1 || len(h.out[0]) != 1+3000+100+1 || h.out[0][0] != 0xF0 {
		t.Fatalf("the legitimate message did not survive: %d messages", len(h.out))
	}
	h.checkInvariants(t)
}

// Many clients together: the one that holds the most gives up its oldest message
// first, so a flood from a few cannot push out the dump of another.
func TestAlsaSysExRxTheGreediestClientGivesUpFirst(t *testing.T) {
	h := newAlsaRxHarness()
	h.r.clientMax, h.r.totalMax = 100<<10, 300<<10
	legit := alsaAddr{Client: 130, Port: 0}
	h.chunkBytes(legit, append([]byte{0xF0}, bytes.Repeat([]byte{0x11}, 20000)...)) // 20 KB of a dump
	// Ten clients with 60 KB each in a few messages: 600 KB, twice the whole.
	for c := 140; c < 150; c++ {
		for port := 0; port < 3; port++ {
			h.now = h.now.Add(time.Millisecond)
			h.chunkBytes(alsaAddr{Client: uint8(c), Port: uint8(port)}, append([]byte{0xF0}, bytes.Repeat([]byte{0x33}, 20000)...))
		}
		h.checkInvariants(t)
		if got := h.r.total.Load(); got > int64(h.r.totalMax)+40<<10 {
			t.Fatalf("after client %d: %d bytes held, the bound is %d", c, got, h.r.totalMax)
		}
	}
	if h.dropped == 0 {
		t.Error("nothing was dropped for 600 KB against a bound of 300 KB")
	}
	if _, ok := h.r.open[legit]; !ok {
		t.Fatal("the small, quiet client's message was the one given up")
	}
	h.chunkBytes(legit, []byte{0x12, 0xF7})
	if len(h.out) != 1 || len(h.out[0]) != 1+20000+1+1 {
		t.Errorf("the legitimate message: %d messages out", len(h.out))
	}
	h.checkInvariants(t)
}

// A message that is the one growing past the bound is not the victim: it is the
// others, those that have been idle longest, that go.
func TestAlsaSysExRxTheMessageThatGrowsIsKept(t *testing.T) {
	h := newAlsaRxHarness()
	h.r.clientMax, h.r.totalMax = 1<<20, 50<<10
	a := alsaAddr{Client: 130, Port: 0}
	h.chunkBytes(a, []byte{0xF0, 0x01})
	for i := 0; i < 5; i++ {
		h.now = h.now.Add(time.Second)
		h.chunkBytes(alsaAddr{Client: uint8(131 + i), Port: 0}, append([]byte{0xF0}, bytes.Repeat([]byte{0x44}, 9000)...))
	}
	for i := 0; i < 20; i++ { // A grows, in chunks, to 100 KB: more than the whole bound
		h.now = h.now.Add(time.Second)
		h.chunkBytes(a, bytes.Repeat([]byte{0x55}, 5000))
	}
	h.chunkBytes(a, []byte{0xF7})
	if len(h.out) != 1 || len(h.out[0]) != 2+100000+1 {
		t.Fatalf("the growing message did not come out whole: %d messages", len(h.out))
	}
	if h.dropped != 5 {
		t.Errorf("%d dropped, want the five idle ones", h.dropped)
	}
	h.checkInvariants(t)
}

// The number of open messages is bounded as well: the client with the most of them gives up the oldest.
func TestAlsaSysExRxBoundsTheNumberOfOpenMessages(t *testing.T) {
	h := newAlsaRxHarness()
	h.r.sources = 40
	legit := alsaAddr{Client: 130, Port: 0}
	h.chunk(legit, "f0 01")
	for port := 0; port < 256; port++ {
		h.now = h.now.Add(time.Millisecond)
		h.chunk(alsaAddr{Client: 140, Port: uint8(port)}, "f0 02") // 256 senders, kernel-wise one client
		if len(h.r.open) > h.r.sources {
			t.Fatalf("%d messages open, the bound is %d", len(h.r.open), h.r.sources)
		}
	}
	h.chunk(legit, "03 f7")
	if got, want := h.emitted(), []string{"f00103f7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the legitimate message: got %v, want %v", got, want)
	}
	if h.dropped != 256-39 { // all but the 39 that fit beside the legitimate one were abandoned
		t.Errorf("%d dropped, want %d", h.dropped, 256-39)
	}
	h.checkInvariants(t)
}

// A message that was given up on for memory is dropped, and counted, and what comes after it is counted
// as a tail whose start was lost, once: it is not forwarded as bare data bytes.
func TestAlsaSysExRxAnEvictedMessageNeverReachesTheHandler(t *testing.T) {
	h := newAlsaRxHarness()
	h.r.clientMax = 8 << 10
	a, b := alsaAddr{Client: 140, Port: 0}, alsaAddr{Client: 140, Port: 1}
	h.chunkBytes(a, append([]byte{0xF0}, bytes.Repeat([]byte{0x11}, 5000)...))
	h.now = h.now.Add(time.Second)
	h.chunkBytes(b, append([]byte{0xF0}, bytes.Repeat([]byte{0x22}, 5000)...)) // over the share: A, the older, goes
	if h.dropped != 1 {
		t.Fatalf("%d dropped, want 1", h.dropped)
	}
	h.chunkBytes(a, []byte{0x13, 0x14})
	h.chunkBytes(a, []byte{0x15, 0xF7})
	if len(h.out) != 0 {
		t.Errorf("the rest of an evicted message came out: % x", h.out)
	}
	if h.dropped != 2 {
		t.Errorf("%d dropped, want the evicted message and its orphaned tail, once", h.dropped)
	}
	h.checkInvariants(t)
}

// Whatever happens, what is counted is what is held, and everything is given back at the end.
func TestAlsaSysExRxAccountingSurvivesAnything(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	h := newAlsaRxHarness()
	h.r.max, h.r.clientMax, h.r.totalMax, h.r.sources = 6000, 10<<10, 24<<10, 12
	for i := 0; i < 20000; i++ {
		h.now = h.now.Add(time.Duration(rng.Intn(300)) * time.Millisecond)
		src := alsaAddr{Client: uint8(130 + rng.Intn(6)), Port: uint8(rng.Intn(5))}
		switch rng.Intn(12) {
		case 0:
			h.dropped += h.r.interrupt(src)
		case 1:
			h.dropped += h.r.reset()
		case 2:
			h.dropped += h.r.expire(h.now)
		default:
			var b []byte
			for n := rng.Intn(4); n >= 0; n-- {
				switch rng.Intn(8) {
				case 0:
					b = append(b, 0xF0)
				case 1:
					b = append(b, 0xF7)
				case 2:
					b = append(b, 0xF8)
				case 3:
					b = append(b, 0x90, 60, 100)
				default:
					b = append(b, bytes.Repeat([]byte{0x20}, rng.Intn(3000))...)
				}
			}
			h.chunkBytes(src, b)
		}
		h.checkInvariants(t)
		if len(h.r.open) > h.r.sources {
			t.Fatalf("step %d: %d messages open", i, len(h.r.open))
		}
		for c, hold := range h.r.held {
			// the bound, plus one message that was just made to grow past it
			if hold.bytes > h.r.clientMax+2*h.r.max {
				t.Fatalf("step %d: client %d holds %d bytes", i, c, hold.bytes)
			}
		}
		if got := int(h.r.total.Load()); got > h.r.totalMax+2*h.r.max {
			t.Fatalf("step %d: %d bytes held, the bound is %d", i, got, h.r.totalMax)
		}
	}
	h.r.reset()
	if h.r.total.Load() != 0 || len(h.r.held) != 0 || len(h.r.open) != 0 {
		t.Errorf("after reset: %d bytes, %d clients, %d messages still counted", h.r.total.Load(), len(h.r.held), len(h.r.open))
	}
}
