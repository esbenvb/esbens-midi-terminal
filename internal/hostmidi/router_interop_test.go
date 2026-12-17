package hostmidi

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// TestParseMIDIConfigAgainstRouter builds the router's own descriptor code
// (src/hw/usbfwd_logic.c of ../esbens-midi-server, or $EMM_DIR) with cc and
// checks that the cable names come out of what it generates: two devices (one
// with "all ports" on), a DIN pair and a jack that only goes out. Skipped without cc or the
// checkout, unless EMMTERM_REQUIRE_INTEROP=1.
func TestParseMIDIConfigAgainstRouter(t *testing.T) {
	skip := t.Skip
	if os.Getenv("EMMTERM_REQUIRE_INTEROP") == "1" {
		skip = t.Fatal
	}
	emm := os.Getenv("EMM_DIR")
	if emm == "" {
		emm = filepath.Join("..", "..", "..", "esbens-midi-server")
	}
	src := filepath.Join(emm, "src", "hw", "usbfwd_logic.c")
	if _, err := os.Stat(src); err != nil {
		skip("router checkout not found:", err)
	}
	cc, err := exec.LookPath("cc")
	if err != nil {
		skip("no cc:", err)
	}
	bin := filepath.Join(t.TempDir(), "routerdesc")
	cmd := exec.Command(cc, "-std=c11", "-I", filepath.Join(emm, "src", "hw"), "-I", filepath.Join(emm, "src", "config"),
		"-I", filepath.Join(emm, "boards"), `-DEMM_BOARD_HEADER="emm_board_proto_a.h"`, "-o", bin, filepath.Join("testdata", "routerdesc.c"), src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the router's descriptor code: %v\n%s", err, out)
	}
	out, err := exec.Command(bin).Output()
	if err != nil {
		t.Fatalf("running it: %v", err)
	}
	strs := map[uint8]string{}
	var desc []byte
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.SplitN(sc.Text(), " ", 3)
		switch f[0] {
		case "S":
			i, _ := strconv.Atoi(f[1])
			strs[uint8(i)] = f[2]
		case "D":
			if desc, err = hex.DecodeString(f[1]); err != nil {
				t.Fatal(err)
			}
		}
	}
	got := ParseMIDIConfig(desc, func(i uint8) string { return strs[i] })
	in := []string{"H4MIDI-WC | Port 1", "JT MINI", "DIN 1", "H4MIDI-WC | Port 2", "H4MIDI-WC | Port 3"}
	want := []MIDIFunction{{Out: append(append([]string{}, in...), "TRS OUT"), In: in}} // (no IN jack: the computer can only send to it)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}
