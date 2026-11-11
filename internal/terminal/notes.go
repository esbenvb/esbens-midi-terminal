package terminal

import "emmterm/internal/midi"

// heldNotes remembers which notes the engine has switched on at a local port
// and not yet switched off again, so that it can switch them off itself when the
// session they came from ends.
//
// This exists because rtpmidi.Client does not do it (review finding c5):
// Config.ReleaseNotesOnLoss is only honoured by the server side of the copied
// protocol code, so a Pi that loses power or says BY while a key is held leaves
// that note sounding in the local synth for good. internal/rtpmidi is a verbatim
// copy of the mainframe's and is not patched here; the engine works around it.
//
// It follows the MIDI byte stream with the shared parser, so running status,
// Note On with velocity 0, realtime bytes inside messages and SysEx are all
// handled the way a receiver would. It is not safe for concurrent use; the
// bridge holds its emit lock around every call.
type heldNotes struct {
	parser *midi.Parser
	on     [16][2]uint64 // one bit per note per channel
}

func newHeldNotes() *heldNotes { return &heldNotes{parser: midi.NewParser()} }

// observe follows what was handed to the port. delivered says whether the port
// took it: a Note On is remembered either way (an extra Note Off later is
// harmless), but a Note Off that did not get through leaves the note held.
func (h *heldNotes) observe(data []byte, delivered bool) {
	h.parser.Feed(data, func(ev midi.Event) {
		if ev.SysEx || len(ev.Data) != 3 {
			return
		}
		st, note := ev.Data[0], ev.Data[1]&0x7F
		ch := st & 0x0F
		switch st & 0xF0 {
		case 0x90:
			if ev.Data[2] != 0 {
				h.on[ch][note>>6] |= 1 << (note & 63)
				return
			}
			fallthrough // velocity 0 is a Note Off
		case 0x80:
			if delivered {
				h.on[ch][note>>6] &^= 1 << (note & 63)
			}
		}
	})
}

// release returns a Note Off message for every held note and forgets them all,
// along with any half-parsed message: the next session starts clean.
func (h *heldNotes) release() []byte {
	var out []byte
	for ch := range h.on {
		for note := 0; note < 128; note++ {
			if h.on[ch][note>>6]&(1<<(note&63)) != 0 {
				out = append(out, 0x80|byte(ch), byte(note), 0)
			}
		}
		h.on[ch] = [2]uint64{}
	}
	h.parser.Reset()
	return out
}

// restore holds again the notes that a release returned, for the ones that could
// not be switched off after all: a message in offs is a Note Off (0x80|channel,
// note, 0), as release makes them.
func (h *heldNotes) restore(offs []byte) {
	for i := 0; i+2 < len(offs); i += 3 {
		ch, note := offs[i]&0x0F, offs[i+1]&0x7F
		h.on[ch][note>>6] |= 1 << (note & 63)
	}
}
