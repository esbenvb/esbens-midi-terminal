package rtx

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
)

// The vectors of docs/rtp-resend-wire.md in the box repo, byte for byte. The
// box's C tests check the same bytes; if one changes, change the document first.

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const (
	vecRTP = "80 E1 01 03 00 00 27 10 A1 B2 C3 D4 03 90 3C 64"
	vec1IN = "FF FF 49 4E 00 00 00 02 11 22 33 44 A1 B2 C3 D4 43 69 72 63 75 69 74 20 54 72 61 63 6B 73 00 45 4D 58 01 01 00 02 00"
	vec2OK = "FF FF 4F 4B 00 00 00 02 11 22 33 44 5E 6F 70 81 43 69 72 63 75 69 74 20 54 72 61 63 6B 73 00 45 4D 58 01 02 00 00 00"
	vec3IN = "FF FF 49 4E 00 00 00 02 11 22 33 44 A1 B2 C3 D4 43 69 72 63 75 69 74 20 54 72 61 63 6B 73 00"
	vec3OK = "FF FF 4F 4B 00 00 00 02 11 22 33 44 5E 6F 70 81 43 69 72 63 75 69 74 20 54 72 61 63 6B 73 00"
	vec4a  = "FF FF 58 52 5E 6F 70 81 01 02 01 03 00 00 01 00"
	vec4b  = "FF FF 58 52 5E 6F 70 81 01 10 01 11 00 00 00 00"
	vec5   = "FF FF 58 54 A1 B2 C3 D4 01 10 FF 11 00 00 00 00"
	vec6a  = "FF FF 49 4E 00 00 00 02 11 22 33 44 A1 B2 C3 D4 43 69 72 63 75 69 74 20 54 72 61 63 6B 73 00 45 4D 59 01 01 00 02 00"
	vec6b  = "FF FF 49 4E 00 00 00 02 11 22 33 44 A1 B2 C3 D4 43 69 72 63 75 69 74 20 54 72 61 63 6B 73 00 45 4D 58 01 01 00 02"
	vec6c  = "FF FF 49 4E 00 00 00 02 11 22 33 44 A1 B2 C3 D4 43 69 72 63 75 69 74 20 54 72 61 63 6B 73 00 45 4D 58 00 01 00 02 00"

	vec7IN = "FF FF 49 4E 00 00 00 02 11 22 33 44 A1 B2 C3 D4 43 69 72 63 75 69 74 20 54 72 61 63 6B 73 00 45 4D 58 01 03 00 02 00"
	vec8OK = "FF FF 4F 4B 00 00 00 02 11 22 33 44 5E 6F 70 81 43 69 72 63 75 69 74 20 54 72 61 63 6B 73 00 45 4D 58 01 03 00 00 0B"
	vec9a  = "FF FF 58 52 A1 B2 C3 D4 00 41 00 42 00 07 00 00"
	vec9b  = "FF FF 58 52 A1 B2 C3 D4 00 41 00 4C 00 02 00 00"
	vec9c  = "FF FF 58 52 A1 B2 C3 D4 01 08 01 09 00 00 01 00"
	vec9d  = "FF FF 58 52 A1 B2 C3 D4 00 4F 00 50 00 00 00 00"
	vec10a = "FF FF 58 54 5E 6F 70 81 01 10 01 06 00 00 00 00"
	vec10b = "FF FF 58 54 5E 6F 70 81 00 4F 00 45 00 00 00 00"
	vec11  = "80 61 00 42 00 00 27 10 5E 6F 70 81 03 90 3C 64"
)

func TestWireTrailerVectors(t *testing.T) {
	in, ok := WithTrailer(unhex(t, vec3IN), Trailer{Flags: FlagSend, Hist: 512})
	if !ok || !bytes.Equal(in, unhex(t, vec1IN)) {
		t.Errorf("IN with trailer:\n got % X\nwant %s", in, vec1IN)
	}
	ok2, ok := WithTrailer(unhex(t, vec3OK), Trailer{Flags: FlagRecv})
	if !ok || !bytes.Equal(ok2, unhex(t, vec2OK)) {
		t.Errorf("OK with trailer:\n got % X\nwant %s", ok2, vec2OK)
	}
	if tr, ok := ParseTrailer(unhex(t, vec1IN)); !ok || tr != (Trailer{Flags: FlagSend, Hist: 512}) {
		t.Errorf("vector 1: %+v %v", tr, ok)
	}
	if tr, ok := ParseTrailer(unhex(t, vec2OK)); !ok || tr != (Trailer{Flags: FlagRecv, Hist: 0}) {
		t.Errorf("vector 2: %+v %v", tr, ok)
	}
	if got := StripTrailer(unhex(t, vec2OK)); !bytes.Equal(got, unhex(t, vec3OK)) {
		t.Errorf("stripped OK:\n got % X\nwant %s", got, vec3OK)
	}
	for name, v := range map[string]string{"3a": vec3IN, "3b": vec3OK, "6a": vec6a, "6b": vec6b, "6c": vec6c} {
		b := unhex(t, v)
		if _, ok := ParseTrailer(b); ok {
			t.Errorf("vector %s: a trailer was found", name)
		}
		if got := StripTrailer(b); !bytes.Equal(got, b) {
			t.Errorf("vector %s: StripTrailer changed a packet without a valid trailer", name)
		}
	}
	// A higher version reads as version 1, and bytes after the 8 are ignored.
	b := append(unhex(t, vec1IN), 0xAA, 0xBB)
	b[34] = 7
	if tr, ok := ParseTrailer(b); !ok || tr.Flags != FlagSend || tr.Hist != 512 {
		t.Errorf("version 7 with extra bytes: %+v %v", tr, ok)
	}
	// Other flag bits are ignored.
	b = unhex(t, vec1IN)
	b[35] = 0xFD
	if tr, _ := ParseTrailer(b); tr.Flags != FlagSend {
		t.Errorf("flags 0xFD read as %#x, want SEND only", tr.Flags)
	}
	// The trailer replaces whatever followed the NUL; a packet with no NUL is left alone.
	if got, _ := WithTrailer(unhex(t, vec1IN), Trailer{Flags: FlagSend, Hist: 512}); !bytes.Equal(got, unhex(t, vec1IN)) {
		t.Errorf("trailer added twice: % X", got)
	}
	noNUL := unhex(t, vec3IN)
	noNUL = noNUL[:len(noNUL)-1]
	if got, ok := WithTrailer(noNUL, Trailer{Flags: FlagSend}); ok || !bytes.Equal(got, noNUL) {
		t.Errorf("an IN without its NUL was changed: % X", got)
	}
}

func TestWireXRXTVectors(t *testing.T) {
	x4a := XR{SSRC: 0x5E6F7081, Ack: 0x0102, First: 0x0103, Flags: XRToEnd}
	if got := x4a.Marshal(); !bytes.Equal(got, unhex(t, vec4a)) {
		t.Errorf("4a:\n got % X\nwant %s", got, vec4a)
	}
	x4b := XR{SSRC: 0x5E6F7081, Ack: 0x0110, First: 0x0111}
	if got := x4b.Marshal(); !bytes.Equal(got, unhex(t, vec4b)) {
		t.Errorf("4b:\n got % X\nwant %s", got, vec4b)
	}
	if x, ok := ParseXR(unhex(t, vec4a)); !ok || x != x4a || x.AckOnly() {
		t.Errorf("parse 4a: %+v %v", x, ok)
	}
	if x, ok := ParseXR(unhex(t, vec4b)); !ok || x != x4b || !x.AckOnly() {
		t.Errorf("parse 4b: %+v %v", x, ok)
	}
	x5 := XT{SSRC: 0xA1B2C3D4, Last: 0x0110, Oldest: 0xFF11}
	if got := x5.Marshal(); !bytes.Equal(got, unhex(t, vec5)) {
		t.Errorf("5:\n got % X\nwant %s", got, vec5)
	}
	if x, ok := ParseXT(unhex(t, vec5)); !ok || x != x5 {
		t.Errorf("parse 5: %+v %v", x, ok)
	}
	if d := SeqDiff(0x0110, 0xFF11); d != 511 {
		t.Errorf("0x0110 - 0xFF11 = %d, want 511 (512 packets across the wrap)", d)
	}

	// TO_END: count is ignored; reserved bits and bytes after the 16th too.
	b := append(unhex(t, vec4a), 1, 2, 3)
	b[12], b[13], b[14], b[15] = 0x00, 0x09, 0xFF, 0x77
	if x, ok := ParseXR(b); !ok || x != x4a {
		t.Errorf("4a with count 9, other flag bits and a tail: %+v %v", x, ok)
	}
	// Shorter than 16: dropped. The other kind: not taken for this one.
	if _, ok := ParseXR(unhex(t, vec4a)[:15]); ok {
		t.Error("a 15-byte XR was accepted")
	}
	if _, ok := ParseXT(unhex(t, vec4a)); ok {
		t.Error("an XR was read as XT")
	}
	if _, ok := ParseXR(unhex(t, vec5)); ok {
		t.Error("an XT was read as XR")
	}
	if !IsXRorXT(unhex(t, vec4a)[:4]) || !IsXRorXT(unhex(t, vec5)) || IsXRorXT(unhex(t, vec3IN)) {
		t.Error("IsXRorXT")
	}
}

func TestWireRTPPeek(t *testing.T) {
	seq, ssrc, ok := RTPPeek(unhex(t, vecRTP))
	if !ok || seq != 0x0103 || ssrc != 0xA1B2C3D4 {
		t.Errorf("seq %#x ssrc %#x ok %v", seq, ssrc, ok)
	}
	if _, _, ok := RTPPeek(unhex(t, vec4a)); ok {
		t.Error("an AppleMIDI command was read as RTP")
	}
	if realtimeOnly(unhex(t, vecRTP)) {
		t.Error("a Note On counted as realtime only")
	}
}

func TestSeqDiffAcrossTheWrap(t *testing.T) {
	cases := []struct {
		a, b uint16
		want int
	}{
		{0x0001, 0xFFFE, 3},
		{0xFFFE, 0x0001, -3},
		{5, 5, 0},
		{0x8000, 0, -32768}, // exactly half way counts as before
	}
	for _, c := range cases {
		if got := SeqDiff(c.a, c.b); got != c.want {
			t.Errorf("SeqDiff(%#x, %#x) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestRealtimeOnly(t *testing.T) {
	hdr := unhex(t, "80 E1 00 01 00 00 00 00 A1 B2 C3 D4")
	pkt := func(sec ...byte) []byte { return append(append([]byte(nil), hdr...), sec...) }
	cases := []struct {
		name string
		pkt  []byte
		want bool
	}{
		{"one clock", pkt(0x01, 0xF8), true},
		{"clock, delta, start", pkt(0x03, 0xF8, 0x00, 0xFA), true},
		{"Z: delta first", pkt(0x22, 0x00, 0xFE), true},
		{"empty list", pkt(0x00), true},
		{"clock then note", pkt(0x05, 0xF8, 0x00, 0x90, 0x3C, 0x64), false},
		{"SysEx", pkt(0x03, 0xF0, 0x7E, 0xF7), false},
		{"long header", pkt(0x80, 0x01, 0xF8), true},
		{"cut short", pkt(0x04, 0xF8), false},
		{"no section", hdr, false},
	}
	for _, c := range cases {
		if got := realtimeOnly(c.pkt); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// Sections 7 to 11: both directions.
func TestWirePhase2Vectors(t *testing.T) {
	both := Trailer{Flags: FlagSend | FlagRecv, Hist: HistPackets}
	if in, ok := WithTrailer(unhex(t, vec3IN), both); !ok || !bytes.Equal(in, unhex(t, vec7IN)) {
		t.Errorf("7:\n got % X\nwant %s", in, vec7IN)
	}
	if tr, ok := ParseTrailer(unhex(t, vec7IN)); !ok || tr != both {
		t.Errorf("parse 7: %+v %v", tr, ok)
	}
	if tr, ok := ParseTrailer(unhex(t, vec8OK)); !ok || tr != (Trailer{Flags: FlagSend | FlagRecv, Hist: 11}) {
		t.Errorf("parse 8: %+v %v", tr, ok)
	}
	if got := StripTrailer(unhex(t, vec8OK)); !bytes.Equal(got, unhex(t, vec3OK)) {
		t.Errorf("8 without its trailer: % X", got)
	}
	for name, c := range map[string]struct {
		vec string
		x   XR
	}{
		"9a": {vec9a, XR{SSRC: testSSRC, Ack: 0x41, First: 0x42, Count: 7}},
		"9b": {vec9b, XR{SSRC: testSSRC, Ack: 0x41, First: 0x4C, Count: 2}},
		"9c": {vec9c, XR{SSRC: testSSRC, Ack: 0x108, First: 0x109, Flags: XRToEnd}},
		"9d": {vec9d, XR{SSRC: testSSRC, Ack: 0x4F, First: 0x50}},
	} {
		if got := c.x.Marshal(); !bytes.Equal(got, unhex(t, c.vec)) {
			t.Errorf("%s:\n got % X\nwant %s", name, got, c.vec)
		}
		if x, ok := ParseXR(unhex(t, c.vec)); !ok || x != c.x {
			t.Errorf("parse %s: %+v %v", name, x, ok)
		}
	}
	for name, c := range map[string]struct {
		vec string
		x   XT
	}{
		"10a": {vec10a, XT{SSRC: boxSSRC, Last: 0x110, Oldest: 0x106}},
		"10b": {vec10b, XT{SSRC: boxSSRC, Last: 0x4F, Oldest: 0x45}},
	} {
		if x, ok := ParseXT(unhex(t, c.vec)); !ok || x != c.x {
			t.Errorf("parse %s: %+v %v", name, x, ok)
		}
	}
	if seq, ssrc, ok := RTPPeek(unhex(t, vec11)); !ok || seq != 0x42 || ssrc != boxSSRC {
		t.Errorf("11: seq %#x ssrc %#x ok %v", seq, ssrc, ok)
	}
}
