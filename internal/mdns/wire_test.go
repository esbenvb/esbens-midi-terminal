package mdns

import (
	"bytes"
	"encoding/binary"
	"math/rand/v2"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"emmterm/internal/namematrix"
)

// hostileNames are valid UTF-8 instance labels that break naive implementations
// beyond what internal/namematrix already covers: literal escape sequences, dots
// at either end, and control bytes.
var hostileNames = []string{
	`\195\188`, // a literal backslash-decimal sequence, not a u-umlaut
	"trailing.",
	".leading",
	"..",
	" ",
	"\x01\x7f",
	`\\`,
	`\.`,
	"a.b.c.d.e",
	strings.Repeat(".", 63),
}

// invalidNames are labels that are not UTF-8: the codec must carry them
// unchanged (it does not judge), and the browser must skip them.
var invalidNames = []string{
	"\x01\x7f\xff",
	strings.Repeat("\xff", 63),
	"\xc3",            // a truncated sequence
	"\xc0\xaf",        // an overlong encoding
	"M\xfcller Synth", // Latin-1, as a legacy device might announce it
}

// matrixNames is every valid name the rest of the project is tested with plus
// the hostile ones above.
func matrixNames() []string {
	return append(append([]string(nil), namematrix.Names...), hostileNames...)
}

// allNames adds the invalid ones, for tests of the codec alone.
func allNames() []string { return append(matrixNames(), invalidNames...) }

func ptrResponse(t testing.TB, label string, ttl uint32) []byte {
	t.Helper()
	m := message{response: true, answers: []record{{name: svcLabels, typ: typePTR, ttl: ttl, ptr: instanceName(label)}}}
	b, err := m.encode()
	if err != nil {
		t.Fatalf("encode %q: %v", label, err)
	}
	return b
}

// Every name must come out of a compressed PTR response byte for byte.
func TestPTRRoundTripKeepsNamesVerbatim(t *testing.T) {
	for _, n := range allNames() {
		raw := ptrResponse(t, n, 4500)
		m, err := decode(raw)
		if err != nil {
			t.Errorf("%q: decode: %v", n, err)
			continue
		}
		if len(m.answers) != 1 {
			t.Errorf("%q: %d answers", n, len(m.answers))
			continue
		}
		got, ok := instanceLabel(m.answers[0].ptr)
		if !ok || got != n {
			t.Errorf("name % x came back as % x (ok=%v)", n, got, ok)
		}
		if !m.answers[0].name.equal(svcLabels) {
			t.Errorf("%q: owner name %v", n, m.answers[0].name)
		}
	}
}

// The SRV owner name and the question carry the instance label too.
func TestSRVAndQuestionRoundTrip(t *testing.T) {
	for _, n := range allNames() {
		in := instanceName(n)
		m := message{
			questions: []question{{name: in, typ: typeSRV}, {name: in, typ: typeTXT}},
			answers: []record{
				{name: in, typ: typeSRV, ttl: 120, flush: true, port: 5004, prio: 1, weight: 2, target: name{"emm", "local"}},
				{name: in, typ: typeTXT, ttl: 4500, txt: []byte("\x05emm=1")},
				{name: name{"emm", "local"}, typ: typeA, ttl: 120, flush: true, addr: netip.MustParseAddr("192.168.1.9")},
				{name: name{"emm", "local"}, typ: typeAAAA, ttl: 120, addr: netip.MustParseAddr("fe80::1")},
			},
		}
		raw, err := m.encode()
		if err != nil {
			t.Fatalf("%q: encode: %v", n, err)
		}
		got, err := decode(raw)
		if err != nil {
			t.Fatalf("%q: decode: %v", n, err)
		}
		if len(got.questions) != 2 || got.questions[0].name[0] != n || got.questions[1].name[0] != n {
			t.Errorf("%q: questions %+v", n, got.questions)
		}
		if len(got.answers) != 4 {
			t.Fatalf("%q: %d answers", n, len(got.answers))
		}
		srv := got.answers[0]
		if srv.name[0] != n || srv.port != 5004 || srv.prio != 1 || srv.weight != 2 || !srv.flush || srv.ttl != 120 || !srv.target.equal(name{"emm", "local"}) {
			t.Errorf("%q: SRV %+v", n, srv)
		}
		if !bytes.Equal(got.answers[1].txt, []byte("\x05emm=1")) {
			t.Errorf("%q: TXT %q", n, got.answers[1].txt)
		}
		if got.answers[2].addr != netip.MustParseAddr("192.168.1.9") || got.answers[3].addr != netip.MustParseAddr("fe80::1") {
			t.Errorf("%q: addresses %v %v", n, got.answers[2].addr, got.answers[3].addr)
		}
	}
}

// A dot inside a label must not be mistaken for a label separator, whichever
// side of the codec it passes through: "dot.in.name" is one label, not three.
func TestDotsInsideLabelsAreNotSeparators(t *testing.T) {
	raw := ptrResponse(t, "dot.in.name", 10)
	m, err := decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	n := m.answers[0].ptr
	if len(n) != 4 || n[0] != "dot.in.name" {
		t.Fatalf("labels = %q, want [dot.in.name _apple-midi _udp local]", []string(n))
	}
	if name(name{"a.b"}).key() == (name{"a", "b"}).key() {
		t.Error("keys of {a.b} and {a,b} must differ")
	}
}

// Compression must really happen (it is what real stacks send), and decoding
// must see through it.
func TestEncoderCompresses(t *testing.T) {
	const label = "Elektron Digitakt"
	raw := ptrResponse(t, label, 4500)
	// Uncompressed: header + owner(22+1) + 10 + rdata(1+17+22) ; compressed rdata ends in a pointer.
	if !bytes.Contains(raw, []byte{0xC0, headerLen}) {
		t.Errorf("no pointer to the owner name in % x", raw)
	}
	if want := headerLen + (1 + 11 + 1 + 4 + 1 + 5 + 1) + 10 + (1 + len(label) + 2); len(raw) != want {
		t.Errorf("len = %d, want %d (rdata should be the label plus a 2-byte pointer)", len(raw), want)
	}
}

// The cache-flush and QU bits live in the class field and must not leak into it.
func TestClassTopBitIsMasked(t *testing.T) {
	in := instanceName("X")
	m := message{
		questions: []question{{name: svcLabels, typ: typePTR, unicast: true}, {name: svcLabels, typ: typePTR}},
		answers: []record{
			{name: in, typ: typeSRV, flush: true, target: name{"h", "local"}},
			{name: in, typ: typeTXT, txt: []byte{0}},
		},
	}
	raw, err := m.encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !got.questions[0].unicast || got.questions[1].unicast {
		t.Errorf("QU bits = %v %v, want true false", got.questions[0].unicast, got.questions[1].unicast)
	}
	if got.answers[0].class != classIN || !got.answers[0].flush {
		t.Errorf("SRV class %d flush %v, want %d true", got.answers[0].class, got.answers[0].flush, classIN)
	}
	if got.answers[1].class != classIN || got.answers[1].flush {
		t.Errorf("TXT class %d flush %v, want %d false", got.answers[1].class, got.answers[1].flush, classIN)
	}
}

func TestHeaderFlagsAndTTL(t *testing.T) {
	m := message{id: 0xBEEF, response: true, truncated: true, answers: []record{{name: svcLabels, typ: typePTR, ttl: 0, ptr: instanceName("x")}}}
	raw, _ := m.encode()
	got, err := decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.id != 0xBEEF || !got.response || !got.truncated || got.answers[0].ttl != 0 {
		t.Errorf("got id=%#x response=%v truncated=%v ttl=%d", got.id, got.response, got.truncated, got.answers[0].ttl)
	}
	q := message{questions: []question{{name: svcLabels, typ: typePTR}}}
	raw, _ = q.encode()
	got, _ = decode(raw)
	if got.response || got.truncated || got.id != 0 {
		t.Errorf("a query decoded as id=%d response=%v truncated=%v", got.id, got.response, got.truncated)
	}
}

// msg builds a message by hand so tests can break the rules the encoder keeps.
func hdr(qd, an, ns, ar int) []byte {
	b := make([]byte, headerLen)
	binary.BigEndian.PutUint16(b[2:], flagResponse)
	binary.BigEndian.PutUint16(b[4:], uint16(qd))
	binary.BigEndian.PutUint16(b[6:], uint16(an))
	binary.BigEndian.PutUint16(b[8:], uint16(ns))
	binary.BigEndian.PutUint16(b[10:], uint16(ar))
	return b
}

// rrTail is the type/class/ttl/rdlen after a name.
func rrTail(typ, rdlen int) []byte {
	b := binary.BigEndian.AppendUint16(nil, uint16(typ))
	b = binary.BigEndian.AppendUint16(b, classIN)
	b = binary.BigEndian.AppendUint32(b, 120)
	return binary.BigEndian.AppendUint16(b, uint16(rdlen))
}

// wireName builds the wire form of a name made of 'a'-filled labels of the
// given sizes.
func wireName(sizes ...int) []byte {
	var b []byte
	for _, n := range sizes {
		b = append(b, byte(n))
		b = append(b, bytes.Repeat([]byte{'a'}, n)...)
	}
	return append(b, 0)
}

func TestReadNameRejectsHostileNames(t *testing.T) {
	cases := []struct {
		what string
		msg  []byte
		off  int
		ok   bool
	}{
		{"root", []byte{0}, 0, true},
		{"one label", []byte{3, 'a', 'b', 'c', 0}, 0, true},
		{"self pointer", []byte{0xC0, 0}, 0, false},
		{"pointer to itself later in the message", []byte{0, 0, 0xC0, 2}, 2, false},
		{"forward pointer", []byte{0xC0, 4, 0, 0, 1, 'a', 0}, 0, false},
		{"loop through a label", []byte{0, 1, 'a', 0xC0, 1}, 3, false},
		{"pointer chain that is strictly backward", []byte{1, 'a', 0, 0xC0, 0, 0xC0, 3}, 5, true},
		{"reserved 0x40 label", []byte{0x40, 0}, 0, false},
		{"reserved 0x80 label", []byte{0x80, 0}, 0, false},
		{"truncated label", []byte{5, 'a', 'b'}, 0, false},
		{"missing root", []byte{1, 'a'}, 0, false},
		{"half a pointer", []byte{0xC0}, 0, false},
		{"offset past the end", []byte{0}, 5, false},
		// 63+63+63+61 octets of label, 4 length octets and the root: 255 exactly.
		{"255 octets is the limit", wireName(63, 63, 63, 61), 0, true},
		{"256 octets is one too many", wireName(63, 63, 63, 62), 0, false},
		{"five 63-octet labels", wireName(63, 63, 63, 63, 63), 0, false},
	}
	for _, c := range cases {
		_, _, err := readName(c.msg, c.off)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.what, err, c.ok)
		}
	}
}

// A pointer chain may not expand a short encoding past 255 octets either.
func TestPointerExpansionIsCapped(t *testing.T) {
	// Each step prepends a 63-byte label to the name the pointer leads to, so the
	// expanded name outgrows 255 octets while every encoding stays tiny.
	msg := wireName(63)
	prev := 0
	for i := 0; i < 5; i++ {
		at := len(msg)
		msg = append(msg, 63)
		msg = append(msg, bytes.Repeat([]byte{'b'}, 63)...)
		msg = binary.BigEndian.AppendUint16(msg, 0xC000|uint16(prev))
		prev = at
	}
	if _, _, err := readName(msg, prev); err == nil {
		t.Error("a name that expands past 255 octets through pointers was accepted")
	}
}

func TestDecodeRejectsHostileMessages(t *testing.T) {
	name1 := []byte{1, 'a', 0}
	cases := []struct {
		what string
		msg  func() []byte
	}{
		{"empty", func() []byte { return nil }},
		{"short header", func() []byte { return make([]byte, 11) }},
		{"counts beyond the datagram", func() []byte { return hdr(0, 65535, 65535, 65535) }},
		{"one question claimed, none present", func() []byte { return hdr(1, 0, 0, 0) }},
		{"question without type and class", func() []byte { return append(hdr(1, 0, 0, 0), 1, 'a', 0, 0, 1) }},
		{"record with rdlen past the end", func() []byte {
			return append(append(hdr(0, 1, 0, 0), name1...), rrTail(int(typeTXT), 50)...)
		}},
		{"SRV shorter than its fixed part", func() []byte {
			b := append(append(hdr(0, 1, 0, 0), name1...), rrTail(int(typeSRV), 3)...)
			return append(b, 0, 0, 0)
		}},
		{"PTR whose rdata is a pointer loop", func() []byte {
			b := append(append(hdr(0, 1, 0, 0), name1...), rrTail(int(typePTR), 2)...)
			return append(b, 0xC0, byte(len(b)))
		}},
		{"SRV target pointing forward", func() []byte {
			b := append(append(hdr(0, 1, 0, 0), name1...), rrTail(int(typeSRV), 8)...)
			return append(b, 0, 0, 0, 0, 0x13, 0x8c, 0xC0, 0xFF)
		}},
	}
	for _, c := range cases {
		if _, err := decode(c.msg()); err == nil {
			t.Errorf("%s: decoded without error", c.what)
		}
	}
}

// Wrongly sized A and AAAA records and unknown types are skipped, not fatal,
// and do not disturb the records around them.
func TestDecodeSkipsWhatItDoesNotUnderstand(t *testing.T) {
	name1 := []byte{1, 'a', 0}
	b := hdr(0, 4, 0, 0)
	b = append(append(b, name1...), rrTail(int(typeA), 3)...) // A with 3 octets
	b = append(b, 1, 2, 3)
	b = append(append(b, name1...), rrTail(41, 4)...) // OPT-like unknown type
	b = append(b, 9, 9, 9, 9)
	b = append(append(b, name1...), rrTail(int(typeAAAA), 4)...) // AAAA with 4 octets
	b = append(b, 1, 2, 3, 4)
	b = append(append(b, name1...), rrTail(int(typeA), 4)...)
	b = append(b, 10, 0, 0, 7)
	m, err := decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.answers) != 1 || m.answers[0].addr != netip.MustParseAddr("10.0.0.7") {
		t.Errorf("answers = %+v, want only the well-formed A record", m.answers)
	}
}

// Records in front of a damage are still delivered.
func TestDecodeKeepsRecordsBeforeDamage(t *testing.T) {
	good := ptrResponse(t, "Digitakt", 100)
	m, _ := decode(good)
	if len(m.answers) != 1 {
		t.Fatal("setup")
	}
	// Claim two answers but supply one and a half.
	b := append([]byte(nil), good...)
	binary.BigEndian.PutUint16(b[6:], 2)
	b = append(b, 0xC0, 0x0C, 0, 12) // a name pointer and a cut-off record
	got, err := decode(b)
	if err == nil {
		t.Fatal("expected an error for the second record")
	}
	if len(got.answers) != 1 {
		t.Errorf("kept %d records, want the 1 before the damage", len(got.answers))
	}
}

func TestEncodeRefusesWhatCannotBeRepresented(t *testing.T) {
	cases := []struct {
		what string
		m    message
	}{
		{"empty label", message{questions: []question{{name: name{"", "local"}, typ: typePTR}}}},
		{"64-byte label", message{questions: []question{{name: name{strings.Repeat("x", 64), "local"}, typ: typePTR}}}},
		{"256-octet name", message{questions: []question{{name: name{strings.Repeat("a", 63), strings.Repeat("b", 63), strings.Repeat("c", 63), strings.Repeat("d", 63)}, typ: typePTR}}}},
		{"A with an IPv6 address", message{answers: []record{{name: svcLabels, typ: typeA, addr: netip.MustParseAddr("::1")}}}},
		{"AAAA with an IPv4 address", message{answers: []record{{name: svcLabels, typ: typeAAAA, addr: netip.MustParseAddr("1.2.3.4")}}}},
		{"unknown type", message{answers: []record{{name: svcLabels, typ: 99}}}},
		{"over 9000 octets", message{answers: []record{{name: svcLabels, typ: typeTXT, txt: make([]byte, 9000)}}}},
	}
	for _, c := range cases {
		if _, err := c.m.encode(); err == nil {
			t.Errorf("%s: encoded without error", c.what)
		}
	}
}

func TestNameHelpers(t *testing.T) {
	if _, ok := instanceLabel(name{"x", "_apple-midi", "_udp", "local"}); !ok {
		t.Error("plain instance name rejected")
	}
	if l, ok := instanceLabel(name{"Dig", "_APPLE-MIDI", "_Udp", "LOCAL"}); !ok || l != "Dig" {
		t.Errorf("ASCII case folding of the service type failed: %q %v", l, ok)
	}
	for _, bad := range []name{
		svcLabels, // no instance label
		{"x", "_ipp", "_tcp", "local"},
		{"x", "y", "_apple-midi", "_udp", "local"}, // an extra label
		{"x", "_apple-midi", "_udp", "local", "z"},
	} {
		if _, ok := instanceLabel(bad); ok {
			t.Errorf("%q accepted as an instance name", []string(bad))
		}
	}
	// ASCII-only folding: A-Z fold, everything else is exact.
	if !asciiEqual("MIDI", "midi") || asciiEqual("\xc3\x9c", "\xc3\xbc") || asciiEqual("a", "ab") {
		t.Error("asciiEqual does not follow RFC 6762 section 16")
	}
	if got, want := foldString("MüLLer"), "m\xc3\xbcller"; got != want {
		t.Errorf("foldString = %q, want %q", got, want)
	}
	if got := (name{"Prophet 6.1", "local"}).String(); got != `Prophet 6\.1.local.` {
		t.Errorf("String = %q", got)
	}
	if got := (name{`a\b`, "\x01\xff", "M\xc3\xbc"}).String(); got != `a\\b.\001\255.M`+"\xc3\xbc"+`.` {
		t.Errorf("String = %q", got)
	}
}

// Random garbage and random corruption of valid packets must never panic and
// never produce a name longer than DNS allows.
func TestDecodeSurvivesGarbage(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	seeds := [][]byte{
		ptrResponse(t, "Elektron Digitakt", 4500),
	}
	srv := message{response: true,
		questions: []question{{name: instanceName("A.b"), typ: typeSRV}},
		answers: []record{
			{name: instanceName("A.b"), typ: typeSRV, port: 5004, target: name{"emm", "local"}},
			{name: instanceName("A.b"), typ: typeTXT, txt: []byte("\x03a=b")},
			{name: name{"emm", "local"}, typ: typeA, addr: netip.MustParseAddr("10.1.2.3")},
		}}
	raw, err := srv.encode()
	if err != nil {
		t.Fatal(err)
	}
	seeds = append(seeds, raw)

	check := func(b []byte) {
		m, _ := decode(b)
		for _, rr := range m.records() {
			if rr.name.wireLen() > maxName || rr.ptr.wireLen() > maxName || rr.target.wireLen() > maxName {
				t.Fatalf("name over 255 octets decoded from % x", b)
			}
		}
	}
	for i := 0; i < 20000; i++ {
		b := make([]byte, rng.IntN(300))
		for j := range b {
			b[j] = byte(rng.Uint32())
		}
		check(b)
	}
	for i := 0; i < 20000; i++ {
		b := append([]byte(nil), seeds[rng.IntN(len(seeds))]...)
		for k := rng.IntN(6) + 1; k > 0; k-- {
			switch rng.IntN(3) {
			case 0:
				b[rng.IntN(len(b))] = byte(rng.Uint32())
			case 1:
				b = b[:rng.IntN(len(b)+1)]
				if len(b) == 0 {
					b = []byte{0}
				}
			case 2:
				b = append(b, byte(rng.Uint32()))
			}
		}
		check(b)
	}
	// Every truncation of every valid packet fails cleanly or decodes fewer records.
	for _, s := range seeds {
		for n := 0; n < len(s); n++ {
			check(s[:n])
		}
	}
}

// FuzzDecode runs its seed corpus under plain "go test"; "go test -fuzz
// FuzzDecode" explores from there. Whatever decode accepts must re-encode, and
// that must decode to the same message.
func FuzzDecode(f *testing.F) {
	for _, n := range allNames() {
		f.Add(ptrResponse(f, n, 120))
	}
	q := message{questions: []question{{name: svcLabels, typ: typePTR}, {name: instanceName("Digitakt"), typ: typeSRV, unicast: true}}}
	raw, _ := q.encode()
	f.Add(raw)
	f.Add(hdr(0, 65535, 65535, 65535))
	f.Add([]byte{0xC0, 0x00})
	f.Add(append(hdr(0, 1, 0, 0), 0xC0, 12, 0, 12, 0, 1, 0, 0, 0, 1, 0, 2, 0xC0, 12))
	f.Fuzz(func(t *testing.T, b []byte) {
		m, err := decode(b)
		for _, rr := range m.records() {
			if rr.name.wireLen() > maxName || rr.ptr.wireLen() > maxName || rr.target.wireLen() > maxName {
				t.Fatalf("name over 255 octets")
			}
		}
		if err != nil {
			return
		}
		re, err := m.encode()
		if err != nil {
			// Only the 9000-octet ceiling can stop a well-formed message from
			// being re-encoded (compression can expand to more than the input).
			return
		}
		back, err := decode(re)
		if err != nil {
			t.Fatalf("re-encoded message does not decode: %v", err)
		}
		if !sameMessage(m, back) {
			t.Fatalf("round trip changed the message:\n%+v\n%+v", m, back)
		}
	})
}

// sameMessage compares what a round trip must preserve. The id, the OPCODE and
// the RCODE are not carried through encode (mDNS has only zero for the last two),
// and the encoder writes class 0 as IN (so that hand-built records default to the
// Internet class), so they are normalised.
func sameMessage(a, b message) bool {
	norm := func(m message) message {
		m.id, m.opcode, m.rcode = 0, 0, 0
		for _, sec := range [][]record{m.answers, m.authority, m.additional} {
			for i := range sec {
				if sec[i].class == 0 {
					sec[i].class = classIN
				}
			}
		}
		return m
	}
	return reflect.DeepEqual(norm(a), norm(b))
}

// The header's OPCODE and RCODE are decoded (an mDNS message has neither).
func TestDecodeReadsOpcodeAndRcode(t *testing.T) {
	b := mustEncode(t, message{response: true})
	for _, tc := range []struct{ opcode, rcode uint8 }{{0, 0}, {1, 0}, {15, 0}, {0, 5}, {4, 3}} {
		c := append([]byte(nil), b...)
		c[2] |= tc.opcode << 3
		c[3] |= tc.rcode
		m, err := decode(c)
		if err != nil || m.opcode != tc.opcode || m.rcode != tc.rcode || !m.response {
			t.Errorf("opcode %d rcode %d decoded as %+v (%v)", tc.opcode, tc.rcode, m, err)
		}
	}
}
