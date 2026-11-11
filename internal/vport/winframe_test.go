package vport

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

// winHex parses "90 3C 7F" into bytes.
func winHex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		t.Fatalf("bad hex %q: %v", s, err)
	}
	return b
}

// winFeedAll feeds the chunks one Feed call each and returns the messages sent
// (copied, since the framer reuses its buffer) and the bytes dropped.
func winFeedAll(f *winFramer, chunks ...[]byte) (msgs [][]byte, dropped int, err error) {
	for _, c := range chunks {
		d, e := f.Feed(c, func(m []byte) error {
			msgs = append(msgs, append([]byte(nil), m...))
			return nil
		})
		dropped += d
		if e != nil && err == nil {
			err = e
		}
	}
	return msgs, dropped, err
}

func TestWinFramer(t *testing.T) {
	tests := []struct {
		name        string
		chunks      []string // one Feed call each, as hex
		want        []string // messages, in order, as hex
		wantDropped int
		maxSysex    int // 0 = default
	}{
		{name: "note on", chunks: []string{"90 3C 7F"}, want: []string{"90 3C 7F"}},
		{name: "several commands in one call", chunks: []string{"90 3C 7F 80 3C 00 B0 07 64"}, want: []string{"90 3C 7F", "80 3C 00", "B0 07 64"}},
		{name: "one data byte commands", chunks: []string{"C1 05 D2 40"}, want: []string{"C1 05", "D2 40"}},
		{name: "pitch bend and poly pressure", chunks: []string{"E0 00 40 A0 3C 20"}, want: []string{"E0 00 40", "A0 3C 20"}},
		{name: "command split over calls", chunks: []string{"90 3C", "7F"}, want: []string{"90 3C 7F"}},
		{name: "command split after the status byte", chunks: []string{"90", "3C 7F"}, want: []string{"90 3C 7F"}},
		{name: "command split one byte at a time", chunks: []string{"90", "3C", "7F"}, want: []string{"90 3C 7F"}},
		{name: "empty calls change nothing", chunks: []string{"", "90 3C", "", "7F", ""}, want: []string{"90 3C 7F"}},

		// Running status is tolerated, and always sent with its status byte.
		{name: "running status", chunks: []string{"90 3C 7F 3E 00 40 10"}, want: []string{"90 3C 7F", "90 3E 00", "90 40 10"}},
		{name: "running status across calls", chunks: []string{"90 3C 7F", "3E 00"}, want: []string{"90 3C 7F", "90 3E 00"}},
		{name: "running status for one data byte commands", chunks: []string{"C0 01 02 03"}, want: []string{"C0 01", "C0 02", "C0 03"}},
		{name: "running status with a half message at the end", chunks: []string{"90 3C 7F 3E"}, want: []string{"90 3C 7F"}},
		{name: "a new status replaces running status", chunks: []string{"90 3C 7F 80 3C 00 3E 00"}, want: []string{"90 3C 7F", "80 3C 00", "80 3E 00"}},
		{name: "system common cancels running status", chunks: []string{"90 3C 7F F6 3E 00"}, want: []string{"90 3C 7F", "F6"}, wantDropped: 2},
		{name: "system common data does not run", chunks: []string{"F3 01 02"}, want: []string{"F3 01"}, wantDropped: 1},
		{name: "end of exclusive cancels running status", chunks: []string{"90 3C 7F F7 3E 00"}, want: []string{"90 3C 7F"}, wantDropped: 3},

		// System common.
		{name: "quarter frame, song position, song select, tune request", chunks: []string{"F1 25 F2 10 20 F3 05 F6"},
			want: []string{"F1 25", "F2 10 20", "F3 05", "F6"}},
		{name: "song position split", chunks: []string{"F2 10", "20"}, want: []string{"F2 10 20"}},

		// Realtime is sent at once and never inside another command.
		{name: "realtime alone", chunks: []string{"F8 FA FB FC FE FF"}, want: []string{"F8", "FA", "FB", "FC", "FE", "FF"}},
		{name: "realtime inside a command", chunks: []string{"90 F8 3C F8 7F"}, want: []string{"F8", "F8", "90 3C 7F"}},
		{name: "realtime between status and data across calls", chunks: []string{"90", "F8", "3C 7F"}, want: []string{"F8", "90 3C 7F"}},
		{name: "realtime inside running status", chunks: []string{"90 3C F8 7F 3E F8 00"}, want: []string{"F8", "90 3C 7F", "F8", "90 3E 00"}},
		{name: "realtime does not end running status", chunks: []string{"90 3C 7F F8 3E 00"}, want: []string{"90 3C 7F", "F8", "90 3E 00"}},
		{name: "realtime inside sysex", chunks: []string{"F0 01 F8 02 F7"}, want: []string{"F8", "F0 01 02 F7"}},
		{name: "undefined realtime is dropped", chunks: []string{"F9 FD"}, want: nil, wantDropped: 2},
		{name: "a data byte after realtime has nothing to belong to", chunks: []string{"F8 3C"}, want: []string{"F8"}, wantDropped: 1},

		// SysEx is held back until it is whole.
		{name: "sysex", chunks: []string{"F0 43 12 00 F7"}, want: []string{"F0 43 12 00 F7"}},
		{name: "empty sysex", chunks: []string{"F0 F7"}, want: []string{"F0 F7"}},
		{name: "sysex in two calls", chunks: []string{"F0 43 12", "00 F7"}, want: []string{"F0 43 12 00 F7"}},
		{name: "sysex in three calls", chunks: []string{"F0 01 02", "03 04", "05 F7"}, want: []string{"F0 01 02 03 04 05 F7"}},
		{name: "sysex split just before the F7", chunks: []string{"F0 01 02", "F7"}, want: []string{"F0 01 02 F7"}},
		{name: "sysex split just after the F0", chunks: []string{"F0", "01 F7"}, want: []string{"F0 01 F7"}},
		{name: "sysex and notes in one call", chunks: []string{"90 3C 7F F0 01 F7 80 3C 00"}, want: []string{"90 3C 7F", "F0 01 F7", "80 3C 00"}},
		{name: "sysex finished, then data bytes with no status", chunks: []string{"F0 01 F7 02 03"}, want: []string{"F0 01 F7"}, wantDropped: 2},
		{name: "two sysex messages", chunks: []string{"F0 01 F7 F0 02 F7"}, want: []string{"F0 01 F7", "F0 02 F7"}},
		{name: "unfinished sysex is dropped when a status byte arrives", chunks: []string{"F0 01 02 90 3C 7F"}, want: []string{"90 3C 7F"}, wantDropped: 3},
		{name: "unfinished sysex is dropped when a new one starts", chunks: []string{"F0 01 F0 02 F7"}, want: []string{"F0 02 F7"}, wantDropped: 2},
		{name: "unfinished sysex dropped by a later call", chunks: []string{"F0 01 02", "C0 05"}, want: []string{"C0 05"}, wantDropped: 3},
		{name: "a stray F7 is dropped", chunks: []string{"F7"}, want: nil, wantDropped: 1},
		{name: "a second F7 is dropped", chunks: []string{"F0 01 F7 F7"}, want: []string{"F0 01 F7"}, wantDropped: 1},

		// Garbage.
		{name: "data bytes with no status", chunks: []string{"3C 7F"}, want: nil, wantDropped: 2},
		{name: "undefined system common", chunks: []string{"F4 F5"}, want: nil, wantDropped: 2},
		{name: "an interrupted command is dropped", chunks: []string{"90 3C", "80 3C 00"}, want: []string{"80 3C 00"}, wantDropped: 2},
		{name: "a lone status byte is dropped when another follows", chunks: []string{"90 80 3C 00"}, want: []string{"80 3C 00"}, wantDropped: 1},

		// The size limit (lowered to 6 here).
		{name: "sysex that just fits", chunks: []string{"F0 01 02 03 04 F7"}, want: []string{"F0 01 02 03 04 F7"}, maxSysex: 6},
		{name: "sysex one byte too long is dropped whole", chunks: []string{"F0 01 02 03 04 05 F7"}, want: nil, wantDropped: 7, maxSysex: 6},
		{name: "a message follows an oversized sysex", chunks: []string{"F0 01 02 03 04 05 06 07 F7 90 3C 7F"}, want: []string{"90 3C 7F"}, wantDropped: 9, maxSysex: 6},
		{name: "realtime still passes inside an oversized sysex", chunks: []string{"F0 01 02 03 04 05 F8 06 F7"}, want: []string{"F8"}, wantDropped: 8, maxSysex: 6},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &winFramer{maxSysex: tc.maxSysex}
			var chunks [][]byte
			for _, c := range tc.chunks {
				chunks = append(chunks, winHex(t, c))
			}
			got, dropped, err := winFeedAll(f, chunks...)
			if err != nil {
				t.Fatal(err)
			}
			var gotHex []string
			for _, m := range got {
				gotHex = append(gotHex, strings.ToUpper(hex.EncodeToString(m)))
			}
			var wantHex []string
			for _, w := range tc.want {
				wantHex = append(wantHex, strings.ToUpper(strings.ReplaceAll(w, " ", "")))
			}
			if !reflect.DeepEqual(gotHex, wantHex) {
				t.Errorf("messages = %v, want %v", gotHex, wantHex)
			}
			if dropped != tc.wantDropped {
				t.Errorf("dropped = %d, want %d", dropped, tc.wantDropped)
			}
		})
	}
}

// The error of a failed send is reported, but the stream is still processed: the
// framer has to stay in step with the bytes.
func TestWinFramerSendError(t *testing.T) {
	boom := errors.New("boom")
	var f winFramer
	var sent int
	dropped, err := f.Feed(winHex(t, "90 3C 7F 80 3C 00 F8"), func(m []byte) error {
		sent++
		if sent == 1 {
			return boom
		}
		return errors.New("second failure must not replace the first")
	})
	if !errors.Is(err, boom) {
		t.Errorf("err = %v, want the first failure", err)
	}
	if sent != 3 || dropped != 0 {
		t.Errorf("sent %d messages and dropped %d, want 3 and 0", sent, dropped)
	}
}

// A SysEx message that never ends must not grow without bound, and must not
// hold the framer hostage afterwards.
func TestWinFramerUnterminatedSysexIsBounded(t *testing.T) {
	var f winFramer
	chunk := bytes.Repeat([]byte{0x11}, 64<<10)
	total := 1 // the F0
	if _, d, err := winFeedAll(&f, []byte{0xF0}); err != nil || d != 0 {
		t.Fatalf("F0: dropped %d, err %v", d, err)
	}
	var dropped int
	for i := 0; i < 20; i++ { // 1.25 MiB, well past the 512 KiB limit
		msgs, d, err := winFeedAll(&f, chunk)
		if err != nil || len(msgs) != 0 {
			t.Fatalf("round %d: messages %d, err %v", i, len(msgs), err)
		}
		dropped += d
		total += len(chunk)
		if len(f.sysex) > winMaxSysex {
			t.Fatalf("round %d: %d bytes buffered, above the %d byte limit", i, len(f.sysex), winMaxSysex)
		}
	}
	msgs, d, _ := winFeedAll(&f, []byte{0xF7}, winHex(t, "90 3C 7F"))
	dropped += d
	if len(msgs) != 1 || !bytes.Equal(msgs[0], winHex(t, "90 3C 7F")) {
		t.Errorf("after the runaway SysEx, messages = %x, want the note", msgs)
	}
	if want := total + 1; dropped != want { // everything, F7 included
		t.Errorf("dropped %d bytes, want %d", dropped, want)
	}
}

// Every SysEx message dropped for being over the limit is counted once, however
// many bytes of it follow, so that the port can say a whole message was lost. A
// message that is merely cut short, or fits, does not count.
func TestWinFramerCountsOversizeSysex(t *testing.T) {
	f := winFramer{maxSysex: 8}
	feed := func(s string) {
		t.Helper()
		if _, _, err := winFeedAll(&f, winHex(t, s)); err != nil {
			t.Fatal(err)
		}
	}
	feed("F0 01 02 03 04 05 06 F7") // 8 bytes: exactly the limit, sent
	feed("F0 01 02 03 04 05 06 07 08 09 0A 0B F7")
	feed("90 3C 7F")
	feed("F0 01 02 03 04 05 06 07 F7")                         // 9 bytes: over by one
	feed("F0 01 02 90 3C 7F")                                  // cut short by a status byte, small: not an oversize
	feed("F0 11 12 13 14 15 16 17 18 19 1A 1B 1C 1D 1E 1F F7") // over, in one call
	feed("F0 11 12 13 14 15 16 17")
	feed("18 19 1A 1B 1C F7") // over, split across calls
	if f.oversize != 4 {
		t.Errorf("oversize = %d, want 4", f.oversize)
	}
}

func TestWinFramerLargeSysex(t *testing.T) {
	var f winFramer
	body := bytes.Repeat([]byte{0x55}, 300<<10)
	msg := append(append([]byte{0xF0}, body...), 0xF7)
	// Fed in uneven pieces, as the network layer might.
	var chunks [][]byte
	for rest := msg; len(rest) > 0; {
		n := 1 + len(rest)/3
		if n > len(rest) {
			n = len(rest)
		}
		chunks = append(chunks, rest[:n])
		rest = rest[n:]
	}
	got, dropped, err := winFeedAll(&f, chunks...)
	if err != nil || dropped != 0 {
		t.Fatalf("dropped %d, err %v", dropped, err)
	}
	if len(got) != 1 || !bytes.Equal(got[0], msg) {
		t.Fatalf("got %d messages, first of %d bytes; want the one 300 KiB message", len(got), len(got[0]))
	}
	if f.sysex != nil {
		t.Errorf("a %d byte buffer was kept after the message was sent", cap(f.sysex))
	}
}

// ---- properties --------------------------------------------------------------------

// winRandomStream returns a stream of valid commands with realtime bytes inserted
// at random places (inside commands too), and the messages a correct framer must
// send for it, in order. Realtime bytes are sent when they arrive, a command when
// its last byte has arrived.
func winRandomStream(r *rand.Rand, commands int) (stream []byte, want [][]byte) {
	realtime := []byte{0xF8, 0xFA, 0xFB, 0xFC, 0xFE, 0xFF}
	maybeRealtime := func() {
		for r.Intn(5) == 0 {
			b := realtime[r.Intn(len(realtime))]
			stream = append(stream, b)
			want = append(want, []byte{b})
		}
	}
	data := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(r.Intn(0x80))
		}
		return b
	}
	for i := 0; i < commands; i++ {
		var cmd []byte
		switch r.Intn(6) {
		case 0: // note off, note on, poly pressure
			cmd = append([]byte{0x80 + byte(r.Intn(3))<<4 + byte(r.Intn(16))}, data(2)...)
		case 1: // program change, channel pressure
			cmd = append([]byte{0xC0 + byte(r.Intn(2))<<4 + byte(r.Intn(16))}, data(1)...)
		case 2: // control change, pitch bend
			cmd = append([]byte{0xB0 + byte(r.Intn(2))*0x30 + byte(r.Intn(16))}, data(2)...)
		case 3: // quarter frame, song select
			cmd = append([]byte{[]byte{0xF1, 0xF3}[r.Intn(2)]}, data(1)...)
		case 4: // song position
			cmd = append([]byte{0xF2}, data(2)...)
		default:
			cmd = append(append([]byte{0xF0}, data(r.Intn(40))...), 0xF7)
		}
		for j, b := range cmd {
			if j > 0 { // a realtime byte may also come before a status byte, but then it is simply between commands
				maybeRealtime()
			}
			stream = append(stream, b)
		}
		want = append(want, cmd)
		if r.Intn(8) == 0 {
			stream = append(stream, 0xF6)
			want = append(want, []byte{0xF6})
		}
		maybeRealtime()
	}
	return stream, want
}

// However the stream is cut into Emit calls, the messages are the same.
func TestWinFramerStreamProperty(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for iter := 0; iter < 300; iter++ {
		stream, want := winRandomStream(r, 1+r.Intn(30))

		// Whole.
		got, dropped, err := winFeedAll(&winFramer{}, stream)
		if err != nil || dropped != 0 {
			t.Fatalf("iter %d: dropped %d, err %v\nstream % x", iter, dropped, err, stream)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("iter %d: messages differ\nstream % x\n got %x\nwant %x", iter, stream, got, want)
		}

		// Cut at random places, including one byte at a time.
		for _, mode := range []string{"random", "bytes"} {
			var chunks [][]byte
			for rest := stream; len(rest) > 0; {
				n := 1
				if mode == "random" {
					n = 1 + r.Intn(9)
				}
				if n > len(rest) {
					n = len(rest)
				}
				chunks = append(chunks, rest[:n])
				rest = rest[n:]
			}
			got2, dropped2, err := winFeedAll(&winFramer{}, chunks...)
			if err != nil || dropped2 != 0 {
				t.Fatalf("iter %d (%s): dropped %d, err %v", iter, mode, dropped2, err)
			}
			if !reflect.DeepEqual(got2, want) {
				t.Fatalf("iter %d (%s): cut stream gives different messages\nstream % x\n got %x\nwant %x", iter, mode, stream, got2, want)
			}
		}
	}
}

// Whatever bytes arrive, every message sent is one complete valid command, no
// byte is lost without being counted, and cutting the stream differently changes
// nothing.
func TestWinFramerGarbageProperty(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	for iter := 0; iter < 500; iter++ {
		stream := make([]byte, r.Intn(200))
		for i := range stream {
			if r.Intn(3) == 0 {
				stream[i] = 0xF0 + byte(r.Intn(16)) // system bytes, realtime included
			} else if r.Intn(2) == 0 {
				stream[i] = 0x80 + byte(r.Intn(0x70))
			} else {
				stream[i] = byte(r.Intn(0x80))
			}
		}
		// The final F6 is a complete message of its own, and ends any command or
		// SysEx message that was still in progress, so after it nothing is held.
		stream = append(stream, 0xF6)
		got, dropped, _ := winFeedAll(&winFramer{maxSysex: 8}, stream)
		for _, m := range got {
			if err := winValidCommand(m); err != nil {
				t.Fatalf("iter %d: %v\nstream % x", iter, err, stream)
			}
		}
		// Every byte is either part of a message or counted as dropped. Running
		// status makes a message longer than the bytes it was made from, never
		// shorter, so the sum can exceed the input but must not fall below it.
		var sent int
		for _, m := range got {
			sent += len(m)
		}
		if sent+dropped < len(stream) {
			t.Fatalf("iter %d: %d bytes in, but only %d sent and %d dropped\nstream % x", iter, len(stream), sent, dropped, stream)
		}

		var chunks [][]byte
		for rest := stream; len(rest) > 0; {
			n := 1 + r.Intn(5)
			if n > len(rest) {
				n = len(rest)
			}
			chunks = append(chunks, rest[:n])
			rest = rest[n:]
		}
		got2, dropped2, _ := winFeedAll(&winFramer{maxSysex: 8}, chunks...)
		if !reflect.DeepEqual(got, got2) || dropped != dropped2 {
			t.Fatalf("iter %d: cutting the stream changed the outcome\nstream % x\n whole %x (dropped %d)\n  cut %x (dropped %d)",
				iter, stream, got, dropped, got2, dropped2)
		}
	}
}

// winValidCommand checks that m is exactly one MIDI command that
// virtualMIDISendData may be given.
func winValidCommand(m []byte) error {
	if len(m) == 0 {
		return errors.New("empty message")
	}
	s := m[0]
	switch {
	case winRealtime(s):
		if len(m) != 1 {
			return fmt.Errorf("realtime byte %x sent with other bytes: % x", s, m)
		}
		return nil
	case s == 0xF0:
		if len(m) < 2 || m[len(m)-1] != 0xF7 {
			return fmt.Errorf("sysex does not end in F7: % x", m)
		}
		for _, b := range m[1 : len(m)-1] {
			if b >= 0x80 {
				return fmt.Errorf("sysex has a status byte %x inside: % x", b, m)
			}
		}
		return nil
	}
	n := winDataLen(s)
	if n < 0 || s == 0xF7 {
		return fmt.Errorf("%x is not a command: % x", s, m)
	}
	if len(m) != 1+n {
		return fmt.Errorf("command %x has %d data bytes, want %d: % x", s, len(m)-1, n, m)
	}
	for _, b := range m[1:] {
		if b >= 0x80 {
			return fmt.Errorf("status byte %x inside command: % x", b, m)
		}
	}
	return nil
}
