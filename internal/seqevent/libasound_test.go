package seqevent

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The reference for this package is libasound, whose snd_midi_event_* functions
// every ALSA application links. This test runs the same inputs through the real
// library (via a small C program, so the package itself stays free of cgo) and
// through this package and demands identical output: the same events for the same
// byte streams, the same bytes for the same events.
//
// It needs gcc and the libasound development files, so it only runs where they
// are installed (Debian/Ubuntu: apt install gcc libasound2-dev) and is skipped
// everywhere else. The stream count defaults to something quick; set
// SEQEVENT_DIFF_STREAMS (and SEQEVENT_DIFF_SEED) for a long run.

const diffStreamsDefault = 3000

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return def
}

// buildReference compiles the C side, or skips the test if this machine cannot.
func buildReference(t *testing.T) string {
	t.Helper()
	gcc, err := exec.LookPath("gcc")
	if err != nil {
		t.Skip("gcc not installed: cannot build the libasound reference")
	}
	exe := filepath.Join(t.TempDir(), "libasound_diff")
	out, err := exec.Command(gcc, "-O1", "-Wall", "-o", exe, filepath.Join("testdata", "libasound_diff.c"), "-lasound").CombinedOutput()
	if err != nil {
		if bytes.Contains(out, []byte("alsa/asoundlib.h")) || bytes.Contains(out, []byte("-lasound")) {
			t.Skip("libasound development files not installed (apt install libasound2-dev)")
		}
		t.Fatalf("building the libasound reference: %v\n%s", err, out)
	}
	return exe
}

// runReference feeds the corpus to the reference and splits its answer into one
// block of lines per corpus line.
func runReference(t *testing.T, exe string, corpus []string) []string {
	t.Helper()
	cmd := exec.Command(exe)
	cmd.Stdin = strings.NewReader(strings.Join(corpus, "\n") + "\n")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("reference program: %v", err)
	}
	var blocks []string
	var cur strings.Builder
	for _, l := range strings.Split(strings.TrimSuffix(string(out), "\n"), "\n") {
		switch {
		case strings.HasPrefix(l, "S "):
			cur.Reset()
		case l == ".":
			blocks = append(blocks, cur.String())
		default:
			cur.WriteString(l + "\n")
		}
	}
	if len(blocks) != len(corpus) {
		t.Fatalf("reference answered %d of %d corpus lines", len(blocks), len(corpus))
	}
	return blocks
}

// goEncode is what this package makes of a byte stream, in the reference's
// output format.
func goEncode(chunk int, in []byte) string {
	enc := NewEncoder(chunk)
	var sb strings.Builder
	for _, c := range in {
		ev, ok := enc.Feed(c)
		switch {
		case !ok:
		case ev.Type == SysEx:
			fmt.Fprintf(&sb, "X %d 1 %x\n", ev.Type, ev.SysEx)
		default:
			u := ev.Union()
			fmt.Fprintf(&sb, "E %d 0 %x\n", ev.Type, u[:])
		}
	}
	return sb.String()
}

// goDecode is what this package makes of an event, in the reference's output
// format. libasound's -ENOENT is ErrNotMIDI.
func goDecode(typ uint8, variable bool, union [UnionSize]byte, payload []byte) string {
	ev := FromUnion(Type(typ), union)
	if variable {
		ev = Event{Type: Type(typ), SysEx: payload}
	}
	b, err := Decode(nil, ev)
	if err != nil {
		return "R -2\nB \n"
	}
	return fmt.Sprintf("R %d\nB %x\n", len(b), b)
}

func TestLibasoundEncode(t *testing.T) {
	exe := buildReference(t)
	n := envInt("SEQEVENT_DIFF_STREAMS", diffStreamsDefault)
	seed := int64(envInt("SEQEVENT_DIFF_SEED", 1))
	r := rand.New(rand.NewSource(seed))
	t.Logf("%d random streams, seed %d", n, seed)

	type stream struct {
		chunk int
		in    []byte
	}
	streams := make([]stream, n)
	corpus := make([]string, n)
	for i := range streams {
		s := stream{chunk: diffChunks[r.Intn(len(diffChunks))]}
		s.in = genStream(r, s.chunk)
		streams[i] = s
		corpus[i] = fmt.Sprintf("enc %d %x", s.chunk, s.in)
		if len(s.in) == 0 {
			corpus[i] = fmt.Sprintf("enc %d -", s.chunk)
		}
	}
	ref := runReference(t, exe, corpus)

	bad := 0
	for i, s := range streams {
		if got := goEncode(s.chunk, s.in); got != ref[i] {
			if bad++; bad <= 10 {
				t.Errorf("stream %d (chunk %d) % x\n libasound:\n%s this package:\n%s", i, s.chunk, s.in, ref[i], got)
			}
		}
	}
	if bad > 0 {
		t.Fatalf("%d of %d streams differ from libasound", bad, n)
	}

	// An agreement is only worth something if the streams exercised the codec:
	// every event type it can make, and the chunk shapes of long SysEx.
	if n < 1000 {
		return
	}
	seen := map[string]int{}
	for _, block := range ref {
		for _, l := range strings.Split(block, "\n") {
			f := strings.Fields(l)
			switch {
			case len(f) >= 2 && f[0] == "E":
				seen["type "+f[1]]++
			case len(f) == 4 && f[0] == "X" && strings.HasPrefix(f[3], "f0"):
				seen["sysex chunk starting with F0"]++
			case len(f) == 4 && f[0] == "X" && f[3] == "f7":
				seen["sysex chunk that is just F7"]++
			case len(f) == 4 && f[0] == "X" && strings.HasSuffix(f[3], "f7"):
				seen["sysex chunk ending with F7, not starting with F0"]++
			case len(f) == 4 && f[0] == "X":
				seen["sysex chunk with neither F0 nor F7"]++
			}
		}
	}
	for _, typ := range []Type{NoteOn, NoteOff, KeyPress, Controller, PgmChange, ChanPress, PitchBend,
		QFrame, SongPos, SongSel, TuneRequest, Clock, Start, Continue, Stop, Sensing, Reset} {
		if seen[fmt.Sprintf("type %d", typ)] == 0 {
			t.Errorf("no stream produced an event of type %d", typ)
		}
	}
	for _, shape := range []string{"sysex chunk starting with F0", "sysex chunk that is just F7",
		"sysex chunk ending with F7, not starting with F0", "sysex chunk with neither F0 nor F7"} {
		if seen[shape] == 0 {
			t.Errorf("no stream produced a %s", shape)
		}
	}
	t.Logf("coverage: %v", seen)
}

func TestLibasoundDecode(t *testing.T) {
	exe := buildReference(t)
	r := rand.New(rand.NewSource(int64(envInt("SEQEVENT_DIFF_SEED", 1))))

	type item struct {
		typ      uint8
		variable bool
		union    [UnionSize]byte
		payload  []byte
	}
	var items []item
	var corpus []string
	add := func(it item) {
		items = append(items, it)
		v, p := 0, "-"
		if it.variable {
			v = 1
			if len(it.payload) > 0 {
				p = fmt.Sprintf("%x", it.payload)
			}
		}
		corpus = append(corpus, fmt.Sprintf("dec %d %d %x %s", it.typ, v, it.union[:], p))
	}
	// Every event type, with the payload values that matter at their edges and
	// with payload bytes no sane sender would use.
	for typ := 0; typ < 256; typ++ {
		for k := 0; k < 40; k++ {
			it := item{typ: uint8(typ)}
			if typ >= 130 && typ <= 139 { // the kernel's variable-length types
				it.variable = true
				it.payload = make([]byte, r.Intn(700))
				r.Read(it.payload)
				if k == 0 {
					it.payload = nil
				}
			} else {
				it.union = genUnion(r, k)
			}
			add(it)
		}
	}
	ref := runReference(t, exe, corpus)

	bad := 0
	for i, it := range items {
		if got := goDecode(it.typ, it.variable, it.union, it.payload); got != ref[i] {
			if bad++; bad <= 10 {
				t.Errorf("type %d union % x\n libasound:\n%s this package:\n%s", it.typ, it.union, ref[i], got)
			}
		}
	}
	if bad > 0 {
		t.Fatalf("%d of %d events decode differently from libasound", bad, len(items))
	}

	// Every type libasound turns into bytes must have been tried and have worked,
	// and every other type must have been refused.
	decoded := map[uint8]int{}
	for i, it := range items {
		if strings.HasPrefix(ref[i], "R -") {
			continue
		}
		decoded[it.typ]++
	}
	hasBytes := []Type{NoteOn, NoteOff, KeyPress, Controller, PgmChange, ChanPress, PitchBend, Control14, NonRegParam,
		RegParam, SongPos, SongSel, QFrame, Start, Continue, Stop, Clock, TuneRequest, Reset, Sensing, SysEx}
	for typ := 0; typ < 256; typ++ {
		want := false
		for _, h := range hasBytes {
			want = want || int(h) == typ
		}
		if got := decoded[uint8(typ)] > 0; got != want {
			t.Errorf("type %d: libasound decodes it = %v, expected %v", typ, got, want)
		}
	}
}

// diffChunks are SysEx chunk sizes: the kernel's 256, and tiny ones that put
// chunk boundaries everywhere.
var diffChunks = []int{3, 4, 5, 7, 8, 16, 64, 256}

// genUnion makes the 12 payload bytes of a fixed-length event. Round k cycles
// through the values that sit on the edges of the conversions.
func genUnion(r *rand.Rand, k int) (u [UnionSize]byte) {
	edge := []uint32{0, 1, 0x7f, 0x80, 0xff, 0x3fff, 0x4000, 8191, 8192, 8193, 16383, 16384,
		0xffffffff, 0xffffe000, 0xffffdfff, 0x7fffffff, 0x80000000}
	r.Read(u[:])
	put := func(off int, v uint32) {
		for i := 0; i < 4; i++ {
			u[off+i] = byte(v >> (8 * i)) // little endian; the test is for the host the C side runs on
		}
	}
	switch k % 4 {
	case 0:
		put(4, edge[r.Intn(len(edge))])
		put(8, edge[r.Intn(len(edge))])
	case 1:
		u[0] &= 0x0f
		put(4, uint32(r.Intn(130)))
		put(8, uint32(r.Intn(16400)))
	case 2:
		u[0] &= 0x0f
		u[1], u[2] = byte(r.Intn(128)), byte(r.Intn(128))
		put(4, uint32(r.Intn(4)))
		put(8, edge[r.Intn(len(edge))])
	}
	return u
}

// genStream makes a byte stream weighted towards what real MIDI looks like, with
// the damage real links do to it.
func genStream(r *rand.Rand, chunk int) []byte {
	var b []byte
	data := func() byte { return byte(r.Intn(128)) }
	switch r.Intn(10) {
	case 0: // anything at all
		for i := r.Intn(64); i > 0; i-- {
			b = append(b, byte(r.Intn(256)))
		}
	case 1: // dense in status bytes, short data runs
		for i := r.Intn(48); i > 0; i-- {
			if r.Intn(10) < 6 {
				b = append(b, byte(0x80+r.Intn(128)))
			} else {
				b = append(b, data())
			}
		}
	default: // a few well-formed messages in a row
		for k := 1 + r.Intn(8); k > 0; k-- {
			b = appendMessage(b, r, chunk)
		}
	}
	if r.Intn(3) == 0 && len(b) > 0 { // real-time bytes anywhere, even inside messages
		for i := 1 + r.Intn(4); i > 0; i-- {
			at := r.Intn(len(b) + 1)
			rt := []byte{0xF8, 0xFA, 0xFB, 0xFC, 0xFE, 0xFF, 0xF9, 0xFD}[r.Intn(8)]
			b = append(b[:at], append([]byte{rt}, b[at:]...)...)
		}
	}
	switch r.Intn(8) {
	case 0: // cut off
		b = b[:r.Intn(len(b)+1)]
	case 1: // lose a byte
		if len(b) > 0 {
			at := r.Intn(len(b))
			b = append(b[:at], b[at+1:]...)
		}
	case 2: // gain a byte
		at := r.Intn(len(b) + 1)
		b = append(b[:at], append([]byte{byte(r.Intn(256))}, b[at:]...)...)
	}
	return b
}

func appendMessage(b []byte, r *rand.Rand, chunk int) []byte {
	data := func() byte { return byte(r.Intn(128)) }
	switch k := r.Intn(12); {
	case k < 5: // channel message, possibly with running status
		st := byte(0x80 + r.Intn(0x70))
		n := map[byte]int{0x80: 2, 0x90: 2, 0xA0: 2, 0xB0: 2, 0xC0: 1, 0xD0: 1, 0xE0: 2}[st&0xF0]
		b = append(b, st)
		for rep := 1 + r.Intn(3); rep > 0; rep-- {
			for i := 0; i < n; i++ {
				b = append(b, data())
			}
		}
	case k < 7: // system common
		switch r.Intn(4) {
		case 0:
			b = append(b, 0xF1, data())
		case 1:
			b = append(b, 0xF2, data(), data())
		case 2:
			b = append(b, 0xF3, data())
		case 3:
			b = append(b, 0xF6)
		}
	case k == 7: // bytes that are not MIDI, and data with nothing to belong to
		b = append(b, []byte{0xF4, 0xF5, 0xF7, 0xF9, 0xFD}[r.Intn(5)])
		for i := r.Intn(3); i > 0; i-- {
			b = append(b, data())
		}
	default: // SysEx: complete, or never finished
		lens := []int{0, 1, 2, chunk - 2, chunk - 1, chunk, chunk + 1, 2*chunk - 2, 2 * chunk, 2*chunk + 1, r.Intn(3*chunk + 5)}
		b = append(b, 0xF0)
		for i := lens[r.Intn(len(lens))]; i > 0; i-- {
			if i > 0 && r.Intn(30) == 0 {
				b = append(b, byte(0xF8+r.Intn(8))) // real time inside SysEx
			}
			b = append(b, data())
		}
		if r.Intn(5) != 0 {
			b = append(b, 0xF7)
		}
	}
	return b
}
