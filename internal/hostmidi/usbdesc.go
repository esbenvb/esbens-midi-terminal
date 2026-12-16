package hostmidi

// MIDIFunction is one USB-MIDI 1.0 MIDI Streaming interface of a device, with
// the name of every cable as the device describes it. Out are the cables of its
// OUT endpoint (computer to device), In those of its IN endpoint (device to
// computer), both in cable order: Out[0] is cable 1. A name is "" where the
// device gave none.
type MIDIFunction struct {
	Out, In []string
}

// Descriptor types and subtypes (USB 2.0, USB Device Class Definition for MIDI
// Devices 1.0).
const (
	dtInterface   = 0x04
	dtEndpoint    = 0x05
	dtCSInterface = 0x24
	dtCSEndpoint  = 0x25

	msMIDIInJack  = 0x02
	msMIDIOutJack = 0x03
	msGeneral     = 0x01

	jackEmbedded = 0x01
)

type jack struct {
	in       bool // a MIDI IN jack
	embedded bool
	str      uint8
	sources  []uint8 // an OUT jack's input pins: the jacks it takes from
}

// ParseMIDIConfig finds the MIDI Streaming interfaces in a configuration
// descriptor (the whole of it, as GET_DESCRIPTOR returns it) and names their
// cables. str returns string descriptor number i ("" if there is none). A
// cable is named by the iJack of the embedded jack its endpoint lists, or, if
// that has none, of the external jack wired to it.
func ParseMIDIConfig(cfg []byte, str func(i uint8) string) []MIDIFunction {
	var out []MIDIFunction
	var jacks map[uint8]jack
	inMS := false
	epIn := false
	name := func(id uint8) string {
		j, ok := jacks[id]
		if !ok {
			return ""
		}
		if j.str != 0 {
			if s := str(j.str); s != "" {
				return s
			}
		}
		// The external jack on the other side of an embedded one.
		for _, other := range jacks {
			if other.embedded || other.str == 0 {
				continue
			}
			for _, s := range other.sources {
				if s == id { // an external OUT jack fed by this embedded IN jack
					return str(other.str)
				}
			}
		}
		for _, s := range j.sources { // an embedded OUT jack fed by an external IN jack
			if src, ok := jacks[s]; ok && !src.embedded && src.str != 0 {
				return str(src.str)
			}
		}
		return ""
	}
	for len(cfg) >= 2 {
		n := int(cfg[0])
		if n < 2 || n > len(cfg) {
			break
		}
		d := cfg[:n]
		cfg = cfg[n:]
		switch d[1] {
		case dtInterface:
			inMS = n >= 9 && d[5] == 0x01 && d[6] == 0x03 // audio class, MIDI Streaming subclass
			if inMS && (d[3] == 0 || jacks == nil) {      // alternate setting 0 starts a new function
				out = append(out, MIDIFunction{})
				jacks = map[uint8]jack{}
			}
		case dtCSInterface:
			if !inMS || n < 6 {
				continue
			}
			switch d[2] {
			case msMIDIInJack:
				jacks[d[4]] = jack{in: true, embedded: d[3] == jackEmbedded, str: d[5]}
			case msMIDIOutJack:
				pins := int(d[5])
				if n < 6+2*pins+1 {
					continue
				}
				j := jack{embedded: d[3] == jackEmbedded, str: d[6+2*pins]}
				for p := 0; p < pins; p++ {
					j.sources = append(j.sources, d[6+2*p])
				}
				jacks[d[4]] = j
			}
		case dtEndpoint:
			epIn = n >= 3 && d[2]&0x80 != 0
		case dtCSEndpoint:
			if !inMS || n < 4 || d[2] != msGeneral || len(out) == 0 {
				continue
			}
			cnt := int(d[3])
			if n < 4+cnt {
				cnt = n - 4
			}
			f := &out[len(out)-1]
			for _, id := range d[4 : 4+cnt] {
				if epIn {
					f.In = append(f.In, name(id))
				} else {
					f.Out = append(f.Out, name(id))
				}
			}
		}
	}
	return out
}
