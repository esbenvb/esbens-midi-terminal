package hostmidi

import (
	"regexp"
	"strconv"
	"strings"
)

// PortName is what the name an operating system gives one port of a USB-MIDI
// device says about it.
type PortName struct {
	// Jack is the jack's own name, when the system put it in the port name
	// ("EMM MIDI server JT MINI" on Linux). Empty when it did not.
	Jack string
	// Cable is the port's cable number, from 1, when the name says only that
	// ("MIDIIN3 (EMM MIDI server)" on Windows, "EMM MIDI server MIDI 3" on an old
	// Linux). 0 when Jack is set.
	Cable int
	// Function is which MIDI function of the device the port belongs to, from 1:
	// Windows numbers devices of the same name "2- Name", "3- Name", ...
	Function int
}

var (
	winmmCable = regexp.MustCompile(`^MIDI(?:IN|OUT)(\d+) \((.*)\)$`)
	instance   = regexp.MustCompile(`^(\d+)- (.*)$`)
	numbered   = regexp.MustCompile(`^MIDI (\d+)$`)
)

// ParsePortName reads a port name that the system made from the USB device's
// product name, device (letter case ignored). ok is false for a port whose
// name does not come from that device.
//
// The forms known:
//
//	"EMM MIDI server JT MINI"     Linux, a kernel that names ports after jacks
//	"EMM MIDI server MIDI 2"      Linux, a kernel that does not
//	"EMM MIDI server"             Windows (WinMM), cable 1
//	"MIDIIN2 (EMM MIDI server)"   Windows, cable 2 (MIDIOUT2 for an output)
//	"2- EMM MIDI server", "MIDIIN2 (2- EMM MIDI server)"   the same, second function
func ParsePortName(name, device string) (p PortName, ok bool) {
	p.Function, p.Cable = 1, 1
	rest := name
	if m := winmmCable.FindStringSubmatch(rest); m != nil {
		p.Cable, _ = strconv.Atoi(m[1])
		rest = m[2]
		if p.Function, rest = function(rest); !strings.EqualFold(rest, device) {
			return PortName{}, false
		}
		return p, p.Cable > 0
	}
	p.Function, rest = function(rest)
	if strings.EqualFold(rest, device) {
		return p, true
	}
	if len(rest) > len(device)+1 && strings.EqualFold(rest[:len(device)], device) && rest[len(device)] == ' ' {
		tail := rest[len(device)+1:]
		if m := numbered.FindStringSubmatch(tail); m != nil {
			p.Cable, _ = strconv.Atoi(m[1])
			return p, p.Cable > 0
		}
		p.Cable, p.Jack = 0, tail
		return p, true
	}
	return PortName{}, false
}

// function strips Windows' "N- " instance prefix.
func function(s string) (int, string) {
	if m := instance.FindStringSubmatch(s); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n, m[2]
		}
	}
	return 1, s
}

// indexedJack is a jack found among numbered system ports: In and Out are the
// indices of its input and output port (-1 for none).
type indexedJack struct {
	Name    string
	In, Out int
}

// pairPorts turns the names of a system's MIDI inputs and outputs (WinMM's,
// in index order) into the device's jacks. A port named after its jack keeps
// that name; a numbered one is named from fns, the device's own descriptors
// (nil if they could not be read). An input and an output of the same name are
// one jack. unnamed counts the device's ports that could not be named.
func pairPorts(ins, outs []string, device string, fns []MIDIFunction) (jacks []indexedJack, unnamed int) {
	at := map[string][]int{} // the jacks of each name, in order
	used := map[string]int{} // outputs of each name paired so far
	add := func(names []string, out bool) {
		for i, n := range names {
			pn, ok := ParsePortName(n, device)
			if !ok {
				continue
			}
			name := pn.Jack
			if name == "" && pn.Function <= len(fns) {
				cables := fns[pn.Function-1].In
				if out {
					cables = fns[pn.Function-1].Out
				}
				if pn.Cable <= len(cables) {
					name = cables[pn.Cable-1]
				}
			}
			if name == "" {
				unnamed++
				continue
			}
			if out { // the k-th output of a name goes with the k-th input of that name
				if k := used[name]; k < len(at[name]) {
					used[name]++
					jacks[at[name][k]].Out = i
					continue
				}
				used[name]++
			}
			jacks = append(jacks, indexedJack{Name: name, In: -1, Out: -1})
			at[name] = append(at[name], len(jacks)-1)
			if out {
				jacks[len(jacks)-1].Out = i
			} else {
				jacks[len(jacks)-1].In = i
			}
		}
	}
	add(ins, false)
	add(outs, true)
	return jacks, unnamed
}
