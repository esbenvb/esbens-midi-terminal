package hostmidi

import (
	"reflect"
	"testing"
)

func TestParsePortName(t *testing.T) {
	const dev = "EMM MIDI server"
	for _, c := range []struct {
		name string
		want PortName
		ok   bool
	}{
		{"EMM MIDI server JT MINI", PortName{Jack: "JT MINI", Function: 1}, true},
		{"EMM MIDI server H4MIDI-WC 1", PortName{Jack: "H4MIDI-WC 1", Function: 1}, true},
		{"emm midi server Müller’s 🎹", PortName{Jack: "Müller’s 🎹", Function: 1}, true},
		{"EMM MIDI server MIDI 3", PortName{Cable: 3, Function: 1}, true},
		{"EMM MIDI server", PortName{Cable: 1, Function: 1}, true},
		{"MIDIIN2 (EMM MIDI server)", PortName{Cable: 2, Function: 1}, true},
		{"MIDIOUT12 (EMM MIDI server)", PortName{Cable: 12, Function: 1}, true},
		{"2- EMM MIDI server", PortName{Cable: 1, Function: 2}, true},
		{"MIDIIN4 (2- EMM MIDI server)", PortName{Cable: 4, Function: 2}, true},
		{"JT MINI", PortName{}, false},
		{"EMM MIDI serverX", PortName{}, false},
		{"MIDIIN2 (Other)", PortName{}, false},
		{"EMM log", PortName{}, false},
	} {
		got, ok := ParsePortName(c.name, dev)
		if ok != c.ok || got != c.want {
			t.Errorf("%q: %+v %v, want %+v %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

// routerFunction builds one MIDI function the way the router's
// src/hw/usbfwd_logic.c midi_function() does (IAD, Audio Control, MS interface,
// four jacks per cable all named by string firstStr+cable-1, two endpoints).
func routerFunction(itf uint8, ncables int, firstStr, epOut, epIn uint8) []byte {
	msTotal := 7 + ncables*30 + 2*(9+4+ncables)
	b := []byte{
		8, 0x0B, itf, 2, 0x01, 0x00, 0x00, 0,
		9, 0x04, itf, 0, 0, 0x01, 0x01, 0x00, 0,
		9, 0x24, 0x01, 0x00, 0x01, 0x09, 0x00, 1, itf + 1,
		9, 0x04, itf + 1, 0, 2, 0x01, 0x03, 0x00, 0,
		7, 0x24, 0x01, 0x00, 0x01, byte(msTotal), byte(msTotal >> 8),
	}
	for c := 1; c <= ncables; c++ {
		s := firstStr + uint8(c-1)
		inEmb := uint8((c-1)*4 + 1)
		b = append(b,
			6, 0x24, 0x02, 0x01, inEmb, s,
			6, 0x24, 0x02, 0x02, inEmb+1, s,
			9, 0x24, 0x03, 0x01, inEmb+2, 1, inEmb+1, 1, s,
			9, 0x24, 0x03, 0x02, inEmb+3, 1, inEmb, 1, s)
	}
	b = append(b, 9, 0x05, epOut, 0x02, 64, 0, 0, 0, 0, byte(4+ncables), 0x25, 0x01, byte(ncables))
	for c := 1; c <= ncables; c++ {
		b = append(b, byte((c-1)*4+1))
	}
	b = append(b, 9, 0x05, epIn, 0x02, 64, 0, 0, 0, 0, byte(4+ncables), 0x25, 0x01, byte(ncables))
	for c := 1; c <= ncables; c++ {
		b = append(b, byte((c-1)*4+3))
	}
	return b
}

func TestParseMIDIConfigRouterLayout(t *testing.T) {
	names := map[uint8]string{10: "JT MINI", 11: "H4MIDI-WC 1", 12: "DIN 1", 13: "H4MIDI-WC 2", 14: "H4MIDI-WC 3"}
	str := func(i uint8) string { return names[i] }

	cfg := []byte{9, 0x02, 0, 0, 5, 1, 0, 0x80, 250} // configuration header
	// A CDC function first, with class-specific descriptors of its own (0x24) that must be ignored.
	cfg = append(cfg, 8, 0x0B, 0, 2, 2, 2, 0, 0,
		9, 0x04, 0, 0, 1, 2, 2, 0, 4,
		5, 0x24, 0x00, 0x20, 0x01,
		5, 0x24, 0x01, 0x00, 0x01,
		7, 0x05, 0x81, 0x03, 8, 0, 16)
	cfg = append(cfg, routerFunction(3, 3, 10, 0x03, 0x83)...)
	cfg = append(cfg, routerFunction(5, 2, 13, 0x04, 0x84)...)
	cfg = append(cfg, 9, 0x04, 7, 0, 0, 0xFF, 0, 1, 5) // the vendor reset interface

	got := ParseMIDIConfig(cfg, str)
	want := []MIDIFunction{
		{Out: []string{"JT MINI", "H4MIDI-WC 1", "DIN 1"}, In: []string{"JT MINI", "H4MIDI-WC 1", "DIN 1"}},
		{Out: []string{"H4MIDI-WC 2", "H4MIDI-WC 3"}, In: []string{"H4MIDI-WC 2", "H4MIDI-WC 3"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

// A device that names only its external jacks still gets names.
func TestParseMIDIConfigExternalJackNames(t *testing.T) {
	cfg := []byte{
		9, 0x04, 1, 0, 2, 0x01, 0x03, 0, 0,
		6, 0x24, 0x02, 0x01, 1, 0, // embedded IN, no name
		6, 0x24, 0x02, 0x02, 2, 7, // external IN "Synth"
		9, 0x24, 0x03, 0x01, 3, 1, 2, 1, 0, // embedded OUT <- external IN, no name
		9, 0x24, 0x03, 0x02, 4, 1, 1, 1, 7, // external OUT <- embedded IN, "Synth"
		9, 0x05, 0x01, 2, 64, 0, 0, 0, 0, 5, 0x25, 0x01, 1, 1,
		9, 0x05, 0x81, 2, 64, 0, 0, 0, 0, 5, 0x25, 0x01, 1, 3,
	}
	got := ParseMIDIConfig(cfg, func(i uint8) string {
		if i == 7 {
			return "Synth"
		}
		return ""
	})
	want := []MIDIFunction{{Out: []string{"Synth"}, In: []string{"Synth"}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestParseMIDIConfigGarbage(t *testing.T) {
	for _, cfg := range [][]byte{nil, {0}, {1, 2, 3}, {9, 4, 0, 0, 0, 1, 3, 0, 0, 200}, {4, 0x25, 1, 9}} {
		ParseMIDIConfig(cfg, func(uint8) string { return "" }) // must not panic
	}
}

func TestPairPortsWinMMLegacyNames(t *testing.T) {
	fns := []MIDIFunction{
		{Out: []string{"H4MIDI-WC 1", "JT MINI", "DIN 1"}, In: []string{"H4MIDI-WC 1", "JT MINI", "DIN 1"}},
		{Out: []string{"H4MIDI-WC 2"}, In: []string{"H4MIDI-WC 2"}},
	}
	ins := []string{"Microsoft GS Wavetable Synth", "EMM MIDI server", "MIDIIN2 (EMM MIDI server)", "MIDIIN3 (EMM MIDI server)", "2- EMM MIDI server", "JT MINI"}
	outs := []string{"EMM MIDI server", "MIDIOUT2 (EMM MIDI server)", "MIDIOUT3 (EMM MIDI server)", "2- EMM MIDI server", "MIDIOUT9 (EMM MIDI server)"}
	got, unnamed := pairPorts(ins, outs, "EMM MIDI server", fns)
	want := []indexedJack{
		{"H4MIDI-WC 1", 1, 0}, {"JT MINI", 2, 1}, {"DIN 1", 3, 2}, {"H4MIDI-WC 2", 4, 3},
	}
	if !reflect.DeepEqual(got, want) || unnamed != 1 {
		t.Errorf("got %+v (unnamed %d)\nwant %+v (unnamed 1)", got, unnamed, want)
	}
	// Without descriptors nothing numbered can be named.
	if got, unnamed := pairPorts(ins, outs, "EMM MIDI server", nil); len(got) != 0 || unnamed != 9 {
		t.Errorf("without descriptors: %+v, unnamed %d", got, unnamed)
	}
}

func TestPairPortsNamedPortsAndDuplicates(t *testing.T) {
	ins := []string{"EMM MIDI server Synth", "EMM MIDI server Synth", "EMM MIDI server Drums"}
	outs := []string{"EMM MIDI server Synth", "EMM MIDI server Synth"}
	got, _ := pairPorts(ins, outs, "EMM MIDI server", nil)
	want := []indexedJack{{"Synth", 0, 0}, {"Synth", 1, 1}, {"Drums", 2, -1}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}
