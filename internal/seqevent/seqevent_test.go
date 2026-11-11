package seqevent

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/rand"
	"reflect"
	"testing"
)

// feed runs bytes through a fresh encoder and returns every event it produced,
// with SysEx payloads copied (they alias the encoder's buffer).
func feed(chunk int, in []byte) []Event {
	enc := NewEncoder(chunk)
	return feedWith(enc, in)
}

func feedWith(enc *Encoder, in []byte) []Event {
	var out []Event
	for _, c := range in {
		if ev, ok := enc.Feed(c); ok {
			ev.SysEx = append([]byte(nil), ev.SysEx...)
			if ev.Type != SysEx {
				ev.SysEx = nil
			}
			out = append(out, ev)
		}
	}
	return out
}

func sx(b ...byte) Event { return Event{Type: SysEx, SysEx: b} }

func TestEncodeVectors(t *testing.T) {
	note := func(t Type, ch, n, v uint8) Event { return Event{Type: t, Channel: ch, Note: n, Velocity: v} }
	cc := func(ch uint8, p uint32, v int32) Event {
		return Event{Type: Controller, Channel: ch, Param: p, Value: v}
	}
	val := func(t Type, ch uint8, v int32) Event { return Event{Type: t, Channel: ch, Value: v} }
	rt := func(t Type) Event { return Event{Type: t} }

	tests := []struct {
		name  string
		chunk int // 0 means 256
		in    []byte
		want  []Event
	}{
		// Channel messages. Traced by hand from the MIDI 1.0 message table.
		{name: "note on", in: []byte{0x90, 0x40, 0x7F}, want: []Event{note(NoteOn, 0, 0x40, 0x7F)}},
		{name: "note on, channel 16", in: []byte{0x9F, 0x3C, 0x64}, want: []Event{note(NoteOn, 15, 0x3C, 0x64)}},
		{name: "note off", in: []byte{0x83, 0x3C, 0x40}, want: []Event{note(NoteOff, 3, 0x3C, 0x40)}},
		{name: "polyphonic key pressure", in: []byte{0xA5, 0x3C, 0x10}, want: []Event{note(KeyPress, 5, 0x3C, 0x10)}},
		{name: "controller", in: []byte{0xB3, 0x07, 0x64}, want: []Event{cc(3, 7, 100)}},
		{name: "program change has one data byte", in: []byte{0xC1, 0x05}, want: []Event{val(PgmChange, 1, 5)}},
		{name: "channel pressure has one data byte", in: []byte{0xD0, 0x7F}, want: []Event{val(ChanPress, 0, 127)}},
		// The quirk that matters for drum machines: nothing turns note-on velocity 0 into a note-off.
		{name: "note on velocity 0 stays a note on", in: []byte{0x90, 0x3C, 0x00}, want: []Event{note(NoteOn, 0, 0x3C, 0)}},

		// Pitch bend: value = MSB*128 + LSB - 8192, so 00 40 is the centre.
		{name: "pitch bend centre", in: []byte{0xE0, 0x00, 0x40}, want: []Event{val(PitchBend, 0, 0)}},
		{name: "pitch bend minimum", in: []byte{0xE0, 0x00, 0x00}, want: []Event{val(PitchBend, 0, -8192)}},
		{name: "pitch bend maximum", in: []byte{0xE0, 0x7F, 0x7F}, want: []Event{val(PitchBend, 0, 8191)}},
		{name: "pitch bend LSB only", in: []byte{0xE0, 0x01, 0x40}, want: []Event{val(PitchBend, 0, 1)}},
		{name: "pitch bend one below centre", in: []byte{0xE0, 0x7F, 0x3F}, want: []Event{val(PitchBend, 0, -1)}},
		{name: "pitch bend channel 3, 0x41*128+1-8192", in: []byte{0xE2, 0x01, 0x41}, want: []Event{val(PitchBend, 2, 129)}},

		// Running status.
		{name: "running status repeats a note on", in: []byte{0x90, 0x3C, 0x64, 0x3E, 0x64, 0x40, 0x00},
			want: []Event{note(NoteOn, 0, 0x3C, 0x64), note(NoteOn, 0, 0x3E, 0x64), note(NoteOn, 0, 0x40, 0)}},
		{name: "running status with one-byte messages", in: []byte{0xC0, 0x01, 0x02, 0x03},
			want: []Event{val(PgmChange, 0, 1), val(PgmChange, 0, 2), val(PgmChange, 0, 3)}},
		{name: "a new status replaces running status", in: []byte{0x90, 0x3C, 0x64, 0x80, 0x3C, 0x00, 0x3E, 0x00},
			want: []Event{note(NoteOn, 0, 0x3C, 0x64), note(NoteOff, 0, 0x3C, 0), note(NoteOff, 0, 0x3E, 0)}},
		{name: "real time bytes do not disturb a message or running status",
			in:   []byte{0x90, 0x3C, 0xF8, 0x64, 0x3E, 0xF8, 0x64},
			want: []Event{rt(Clock), note(NoteOn, 0, 0x3C, 0x64), rt(Clock), note(NoteOn, 0, 0x3E, 0x64)}},

		// Bytes with nothing to attach to.
		{name: "stray data bytes are swallowed", in: []byte{0x3C, 0x64, 0x00}, want: nil},
		{name: "stray data after a completed system message", in: []byte{0xF3, 0x05, 0x06, 0x07}, want: []Event{val(SongSel, 0, 5)}},
		{name: "system common ends running status", in: []byte{0x90, 0x3C, 0x64, 0xF6, 0x3E, 0x64}, want: []Event{note(NoteOn, 0, 0x3C, 0x64), rt(TuneRequest)}},
		{name: "invalid status bytes are ignored", in: []byte{0xF4, 0xF5, 0xF7, 0x01, 0x02}, want: nil},
		{name: "an invalid status byte aborts a message", in: []byte{0x90, 0x3C, 0xF4, 0x64}, want: nil},
		{name: "a status byte aborts an unfinished message", in: []byte{0x90, 0x3C, 0x80, 0x3C, 0x00}, want: []Event{note(NoteOff, 0, 0x3C, 0)}},

		// System messages.
		{name: "MTC quarter frame", in: []byte{0xF1, 0x15}, want: []Event{val(QFrame, 0, 0x15)}},
		{name: "song position is MSB*128+LSB", in: []byte{0xF2, 0x01, 0x02}, want: []Event{val(SongPos, 0, 257)}},
		{name: "song select", in: []byte{0xF3, 0x7F}, want: []Event{val(SongSel, 0, 127)}},
		{name: "tune request", in: []byte{0xF6}, want: []Event{rt(TuneRequest)}},
		{name: "every real time byte", in: []byte{0xF8, 0xF9, 0xFA, 0xFB, 0xFC, 0xFD, 0xFE, 0xFF},
			want: []Event{rt(Clock), rt(Start), rt(Continue), rt(Stop), rt(Sensing), rt(Reset)}},

		// SysEx.
		{name: "sysex", in: []byte{0xF0, 0x7E, 0x7F, 0x09, 0x01, 0xF7}, want: []Event{sx(0xF0, 0x7E, 0x7F, 0x09, 0x01, 0xF7)}},
		{name: "empty sysex", in: []byte{0xF0, 0xF7}, want: []Event{sx(0xF0, 0xF7)}},
		{name: "sysex aborted by a channel message is dropped", in: []byte{0xF0, 0x01, 0x02, 0x90, 0x3C, 0x7F}, want: []Event{note(NoteOn, 0, 0x3C, 0x7F)}},
		{name: "sysex aborted by another sysex", in: []byte{0xF0, 0x01, 0x02, 0xF0, 0x03, 0xF7}, want: []Event{sx(0xF0, 0x03, 0xF7)}},
		{name: "real time inside sysex is its own event", in: []byte{0xF0, 0x01, 0xF8, 0x02, 0xF7}, want: []Event{rt(Clock), sx(0xF0, 0x01, 0x02, 0xF7)}},
		{name: "sysex data with no start is swallowed", in: []byte{0x01, 0x02, 0xF7}, want: nil},
		{name: "a second end of sysex is stray", in: []byte{0xF0, 0x01, 0xF7, 0xF7}, want: []Event{sx(0xF0, 0x01, 0xF7)}},
		{name: "unfinished sysex produces nothing yet", in: []byte{0xF0, 0x01, 0x02}, want: nil},

		// SysEx chunking. With chunk size 4: the buffer fills at the fourth byte.
		{name: "chunk: first chunk has F0, later ones do not", chunk: 4, in: []byte{0xF0, 1, 2, 3, 4, 5, 0xF7},
			want: []Event{sx(0xF0, 1, 2, 3), sx(4, 5, 0xF7)}},
		{name: "chunk: a message that fills a chunk exactly ends with a lone F7", chunk: 4, in: []byte{0xF0, 1, 2, 3, 0xF7},
			want: []Event{sx(0xF0, 1, 2, 3), sx(0xF7)}},
		{name: "chunk: one byte short of full", chunk: 4, in: []byte{0xF0, 1, 2, 0xF7}, want: []Event{sx(0xF0, 1, 2, 0xF7)}},
		{name: "chunk: three chunks", chunk: 4, in: []byte{0xF0, 1, 2, 3, 4, 5, 6, 7, 8, 0xF7},
			want: []Event{sx(0xF0, 1, 2, 3), sx(4, 5, 6, 7), sx(8, 0xF7)}},
		{name: "chunk: an aborted continuation is dropped", chunk: 4, in: []byte{0xF0, 1, 2, 3, 4, 0x90, 0x3C, 0x7F},
			want: []Event{sx(0xF0, 1, 2, 3), note(NoteOn, 0, 0x3C, 0x7F)}},
		{name: "chunk: real time between chunks", chunk: 4, in: []byte{0xF0, 1, 2, 3, 0xF8, 4, 0xF7},
			want: []Event{sx(0xF0, 1, 2, 3), rt(Clock), sx(4, 0xF7)}},
		{name: "chunk sizes below the minimum are raised to it", chunk: 1, in: []byte{0x90, 0x3C, 0x64, 0xF0, 1, 2, 0xF7},
			want: []Event{note(NoteOn, 0, 0x3C, 0x64), sx(0xF0, 1, 2), sx(0xF7)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chunk := tt.chunk
			if chunk == 0 {
				chunk = 256
			}
			got := feed(chunk, tt.in)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("% x\n got  %+v\n want %+v", tt.in, got, tt.want)
			}
		})
	}
}

// A long message comes out in chunks of at most 256 bytes that, put together,
// are the message.
func TestEncodeLongSysEx(t *testing.T) {
	for _, n := range []int{0, 1, 254, 255, 256, 257, 510, 511, 512, 3000, 8000} {
		msg := []byte{0xF0}
		for i := 0; i < n; i++ {
			msg = append(msg, byte(i%128))
		}
		msg = append(msg, 0xF7)

		evs := feed(256, msg)
		var joined []byte
		for i, ev := range evs {
			if ev.Type != SysEx {
				t.Fatalf("n=%d: event %d is type %d", n, i, ev.Type)
			}
			if len(ev.SysEx) == 0 || len(ev.SysEx) > 256 {
				t.Fatalf("n=%d: chunk %d has %d bytes", n, i, len(ev.SysEx))
			}
			if (i == 0) != (ev.SysEx[0] == 0xF0) {
				t.Errorf("n=%d: chunk %d starts with %#x", n, i, ev.SysEx[0])
			}
			if last := i == len(evs)-1; last != (ev.SysEx[len(ev.SysEx)-1] == 0xF7) {
				t.Errorf("n=%d: chunk %d of %d ends with %#x", n, i, len(evs), ev.SysEx[len(ev.SysEx)-1])
			}
			joined = append(joined, ev.SysEx...)
		}
		if !bytes.Equal(joined, msg) {
			t.Errorf("n=%d: the chunks do not add up to the message", n)
		}
		// F0, n data bytes and F7 make n+2 bytes. F7 always lands in the chunk that
		// is being filled, unless the chunk is already full when it arrives.
		if want := (n + 2 + 255) / 256; len(evs) != want {
			t.Errorf("n=%d: %d chunks, want %d", n, len(evs), want)
		}
	}
}

// SysEx state lives in the encoder, not in the call: a message may arrive in
// pieces that split it anywhere.
func TestEncoderStateSurvivesAnySplit(t *testing.T) {
	in := []byte{0x90, 0x3C, 0x64, 0x3E, 0x64, 0xF0, 1, 2, 0xF8, 3, 4, 5, 0xF7, 0xE0, 0x00, 0x40, 0x01, 0x41, 0xC2, 9, 8}
	want := feed(4, in)
	if len(want) < 8 {
		t.Fatalf("test input only makes %d events", len(want))
	}
	for split := 0; split <= len(in); split++ {
		enc := NewEncoder(4)
		got := append(feedWith(enc, in[:split]), feedWith(enc, in[split:])...)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("split at %d: got %+v want %+v", split, got, want)
		}
	}
}

func TestEncoderReset(t *testing.T) {
	enc := NewEncoder(256)
	feedWith(enc, []byte{0x90, 0x3C, 0x64, 0xF0, 0x01})
	enc.Reset()
	// With the state gone, neither running status nor the SysEx tail mean anything.
	if got := feedWith(enc, []byte{0x3E, 0x64, 0x02, 0xF7}); got != nil {
		t.Errorf("after Reset got %+v", got)
	}
}

func TestDecodeVectors(t *testing.T) {
	tests := []struct {
		name string
		ev   Event
		want []byte
	}{
		{"note on", Event{Type: NoteOn, Channel: 3, Note: 60, Velocity: 100}, []byte{0x93, 60, 100}},
		{"note on velocity 0 stays a note on", Event{Type: NoteOn, Note: 60}, []byte{0x90, 60, 0}},
		{"note off", Event{Type: NoteOff, Channel: 15, Note: 1, Velocity: 2}, []byte{0x8F, 1, 2}},
		{"key pressure", Event{Type: KeyPress, Channel: 1, Note: 5, Velocity: 6}, []byte{0xA1, 5, 6}},
		{"controller", Event{Type: Controller, Channel: 2, Param: 74, Value: 99}, []byte{0xB2, 74, 99}},
		{"program change", Event{Type: PgmChange, Channel: 9, Value: 127}, []byte{0xC9, 127}},
		{"channel pressure", Event{Type: ChanPress, Value: 1}, []byte{0xD0, 1}},
		{"pitch bend centre", Event{Type: PitchBend}, []byte{0xE0, 0x00, 0x40}},
		{"pitch bend minimum", Event{Type: PitchBend, Value: -8192}, []byte{0xE0, 0x00, 0x00}},
		{"pitch bend maximum", Event{Type: PitchBend, Value: 8191}, []byte{0xE0, 0x7F, 0x7F}},
		{"pitch bend plus one", Event{Type: PitchBend, Value: 1}, []byte{0xE0, 0x01, 0x40}},
		{"pitch bend minus one", Event{Type: PitchBend, Value: -1}, []byte{0xE0, 0x7F, 0x3F}},
		{"quarter frame", Event{Type: QFrame, Value: 0x15}, []byte{0xF1, 0x15}},
		{"song position", Event{Type: SongPos, Value: 257}, []byte{0xF2, 0x01, 0x02}},
		{"song select", Event{Type: SongSel, Value: 9}, []byte{0xF3, 9}},
		{"tune request", Event{Type: TuneRequest}, []byte{0xF6}},
		{"clock", Event{Type: Clock}, []byte{0xF8}},
		{"start", Event{Type: Start}, []byte{0xFA}},
		{"continue", Event{Type: Continue}, []byte{0xFB}},
		{"stop", Event{Type: Stop}, []byte{0xFC}},
		{"active sensing", Event{Type: Sensing}, []byte{0xFE}},
		{"reset", Event{Type: Reset}, []byte{0xFF}},
		{"sysex is verbatim", sx(0xF0, 0x7E, 0x7F, 0xF7), []byte{0xF0, 0x7E, 0x7F, 0xF7}},
		{"a sysex continuation has no F0", sx(4, 5, 0xF7), []byte{4, 5, 0xF7}},

		// Out-of-range values are masked, not refused.
		{"values are masked to 7 bits and the channel to 4", Event{Type: NoteOn, Channel: 0x1F, Note: 0xFF, Velocity: 0x80}, []byte{0x9F, 0x7F, 0x00}},

		// Compound controllers.
		{"14-bit controller 1, value 0x1234", Event{Type: Control14, Channel: 2, Param: 1, Value: 0x1234},
			[]byte{0xB2, 0x01, 0x24, 0xB2, 0x21, 0x34}},
		{"14-bit controller 31 uses 63 for the LSB", Event{Type: Control14, Param: 31, Value: 0x3FFF},
			[]byte{0xB0, 31, 0x7F, 0xB0, 63, 0x7F}},
		{"14-bit controller at or above 32 is a plain controller", Event{Type: Control14, Param: 40, Value: 5},
			[]byte{0xB0, 40, 5}},
		{"NRPN 130 = 1:2, value 3", Event{Type: NonRegParam, Channel: 1, Param: 130, Value: 3},
			[]byte{0xB1, 0x63, 1, 0xB1, 0x62, 2, 0xB1, 0x06, 0, 0xB1, 0x26, 3}},
		{"RPN 0 (pitch bend range), value 2 semitones", Event{Type: RegParam, Param: 0, Value: 2 << 7},
			[]byte{0xB0, 0x65, 0, 0xB0, 0x64, 0, 0xB0, 0x06, 2, 0xB0, 0x26, 0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Decode(nil, tt.ev)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, tt.want) {
				t.Errorf("got % x want % x", got, tt.want)
			}
		})
	}
}

func TestDecodeAppendsAndRefusesNonMIDI(t *testing.T) {
	prefix := []byte{1, 2, 3}
	got, err := Decode(prefix, Event{Type: Clock})
	if err != nil || !bytes.Equal(got, []byte{1, 2, 3, 0xF8}) {
		t.Errorf("append: got % x, %v", got, err)
	}
	// 5 is SNDRV_SEQ_EVENT_NOTE, 66/67 are PORT_(UN)SUBSCRIBED, 63 PORT_START,
	// 130+ are the variable-length types of which only 130 is SysEx.
	for _, typ := range []Type{0, 1, 5, 9, 17, 23, 33, 41 + 10, 60, 63, 66, 67, 90, 131, 135, 139, 140, 200, None} {
		got, err := Decode(prefix, Event{Type: typ, Channel: 1, Note: 2, Value: 3})
		if !errors.Is(err, ErrNotMIDI) {
			t.Errorf("type %d: err = %v, want ErrNotMIDI", typ, err)
		}
		if !bytes.Equal(got, prefix) {
			t.Errorf("type %d: dst changed to % x", typ, got)
		}
	}
}

func TestUnion(t *testing.T) {
	le := func(v uint32) []byte { return binary.NativeEndian.AppendUint32(nil, v) }
	cat := func(parts ...[]byte) (u [UnionSize]byte) {
		copy(u[:], bytes.Join(parts, nil))
		return u
	}
	tests := []struct {
		name string
		ev   Event
		want [UnionSize]byte
	}{
		{"note: channel, note, velocity, then zeros", Event{Type: NoteOn, Channel: 2, Note: 60, Velocity: 100},
			cat([]byte{2, 60, 100, 0}, le(0), le(0))},
		{"controller: channel, 3 unused, param, value", Event{Type: Controller, Channel: 1, Param: 7, Value: -2},
			cat([]byte{1, 0, 0, 0}, le(7), le(0xFFFFFFFE))},
		{"program change: value in the third word", Event{Type: PgmChange, Channel: 4, Value: 9},
			cat([]byte{4, 0, 0, 0}, le(0), le(9))},
		{"song position: value only", Event{Type: SongPos, Value: 257}, cat([]byte{0, 0, 0, 0}, le(0), le(257))},
		{"clock: nothing", Event{Type: Clock}, [UnionSize]byte{}},
		{"sysex: nothing (its bytes are not in the union)", sx(1, 2, 3), [UnionSize]byte{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.ev.Union()
			if got != tt.want {
				t.Errorf("Union() = % x, want % x", got, tt.want)
			}
			if tt.ev.Type != SysEx {
				if back := FromUnion(tt.ev.Type, got); !reflect.DeepEqual(back, tt.ev) {
					t.Errorf("FromUnion(Union()) = %+v, want %+v", back, tt.ev)
				}
			}
		})
	}
}

// randomEvent makes an event the encoder could have produced.
func randomEvent(r *rand.Rand) Event {
	ch := uint8(r.Intn(16))
	d := func() int32 { return int32(r.Intn(128)) }
	switch r.Intn(14) {
	case 0:
		return Event{Type: NoteOn, Channel: ch, Note: uint8(d()), Velocity: uint8(d())}
	case 1:
		return Event{Type: NoteOff, Channel: ch, Note: uint8(d()), Velocity: uint8(d())}
	case 2:
		return Event{Type: KeyPress, Channel: ch, Note: uint8(d()), Velocity: uint8(d())}
	case 3:
		return Event{Type: Controller, Channel: ch, Param: uint32(d()), Value: d()}
	case 4:
		return Event{Type: PgmChange, Channel: ch, Value: d()}
	case 5:
		return Event{Type: ChanPress, Channel: ch, Value: d()}
	case 6:
		return Event{Type: PitchBend, Channel: ch, Value: int32(r.Intn(16384)) - 8192}
	case 7:
		return Event{Type: QFrame, Value: d()}
	case 8:
		return Event{Type: SongPos, Value: int32(r.Intn(16384))}
	case 9:
		return Event{Type: SongSel, Value: d()}
	default:
		return Event{Type: []Type{Clock, Start, Continue, Stop, Sensing, Reset, TuneRequest}[r.Intn(7)]}
	}
}

// What Decode writes, Feed reads back as the same event; and what Feed makes of
// a canonical stream, Decode writes back as the same bytes.
func TestEncodeDecodeRoundTrip(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	for i := 0; i < 20000; i++ {
		ev := randomEvent(r)
		b, err := Decode(nil, ev)
		if err != nil {
			t.Fatalf("%+v: %v", ev, err)
		}
		got := feed(256, b)
		if len(got) != 1 || !reflect.DeepEqual(got[0], ev) {
			t.Fatalf("%+v -> % x -> %+v", ev, b, got)
		}
	}

	// A stream of events written one after another (each with its own status
	// byte, so without running status) survives the trip through the encoder.
	for i := 0; i < 500; i++ {
		var evs []Event
		var stream []byte
		for k := r.Intn(20); k >= 0; k-- {
			ev := randomEvent(r)
			if r.Intn(8) == 0 {
				ev = sx(append(append([]byte{0xF0}, bytes.Repeat([]byte{byte(r.Intn(128))}, r.Intn(5))...), 0xF7)...)
			}
			evs = append(evs, ev)
			b, _ := Decode(nil, ev)
			stream = append(stream, b...)
		}
		var back []byte
		for _, ev := range feed(256, stream) {
			b, err := Decode(nil, ev)
			if err != nil {
				t.Fatal(err)
			}
			back = append(back, b...)
		}
		if !bytes.Equal(back, stream) {
			t.Fatalf("stream % x came back as % x", stream, back)
		}
	}
}

// Whatever bytes arrive, the encoder makes only events Decode accepts, SysEx
// chunks never exceed the chunk size and never contain a real-time byte, and an
// event that has a byte form survives being written and read again.
func FuzzEncoder(f *testing.F) {
	f.Add([]byte{0x90, 0x3C, 0x64, 0x3E, 0x64}, 8)
	f.Add([]byte{0xF0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 0xF7}, 4)
	f.Add([]byte{0xF0, 1, 0xF8, 2, 0xF0, 0x90, 0xF7, 0xF7}, 3)
	f.Add([]byte{0xF4, 0xF5, 0xF9, 0xFD, 0x00, 0xFF}, 256)
	f.Fuzz(func(t *testing.T, in []byte, chunk int) {
		if chunk < 0 || chunk > 1024 {
			chunk %= 1024
			if chunk < 0 {
				chunk = -chunk
			}
		}
		enc := NewEncoder(chunk)
		max := chunk
		if max < MinSysExChunk {
			max = MinSysExChunk
		}
		for _, c := range in {
			ev, ok := enc.Feed(c)
			if !ok {
				continue
			}
			b, err := Decode(nil, ev)
			if err != nil {
				t.Fatalf("encoder made %+v, which does not decode: %v", ev, err)
			}
			if ev.Type == SysEx {
				if len(ev.SysEx) == 0 || len(ev.SysEx) > max {
					t.Fatalf("sysex chunk of %d bytes, limit %d", len(ev.SysEx), max)
				}
				for _, x := range ev.SysEx[1:] {
					if x >= 0x80 && x != 0xF7 {
						t.Fatalf("sysex chunk % x contains status byte %#x", ev.SysEx, x)
					}
				}
				continue
			}
			again := feed(256, b)
			if len(again) != 1 || !reflect.DeepEqual(again[0], ev) {
				t.Fatalf("%+v -> % x -> %+v", ev, b, again)
			}
		}
	})
}
