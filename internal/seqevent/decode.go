package seqevent

import "errors"

// ErrNotMIDI is returned by Decode for an event that has no MIDI byte form:
// port subscription announcements, queue control, user events, SNDRV_SEQ_EVENT_NOTE
// (a note with a duration, which the kernel never delivers to a subscriber) and
// so on. Callers skip such events; it is the normal answer, not a failure.
// libasound reports the same condition as -ENOENT.
var ErrNotMIDI = errors.New("seqevent: event has no MIDI byte form")

// Decode appends the MIDI bytes of ev to dst, with a status byte on every
// message. It is snd_midi_event_decode (alsa-lib, identical in the kernel) with
// the library's "no status" option switched on, which is what makes Decode
// stateless: every channel and system message stands alone and can be forwarded
// on its own, with no running status for a receiver that joined the stream late
// to miss. A SysEx event is copied verbatim, so continuation chunks (which have
// no 0xF0) decode to exactly their bytes, and those do NOT stand alone: they are
// bare data bytes that any byte parser downstream takes for the data of a
// running-status message as soon as another status byte has come between.
// Whoever receives events must therefore put SysEx back together per sender
// before forwarding it (the Linux backend does, in vport/alsa_sysex.go).
//
// Data values are masked to 7 bits and the channel to 4, as the library does,
// rather than rejected.
func Decode(dst []byte, ev Event) ([]byte, error) {
	ch := ev.Channel & 0x0F
	switch ev.Type {
	case NoteOff:
		return append(dst, 0x80|ch, ev.Note&0x7F, ev.Velocity&0x7F), nil
	case NoteOn:
		return append(dst, 0x90|ch, ev.Note&0x7F, ev.Velocity&0x7F), nil
	case KeyPress:
		return append(dst, 0xA0|ch, ev.Note&0x7F, ev.Velocity&0x7F), nil
	case Controller:
		return append(dst, 0xB0|ch, byte(ev.Param)&0x7F, byte(ev.Value)&0x7F), nil
	case PgmChange:
		return append(dst, 0xC0|ch, byte(ev.Value)&0x7F), nil
	case ChanPress:
		return append(dst, 0xD0|ch, byte(ev.Value)&0x7F), nil
	case PitchBend:
		v := ev.Value + 8192
		return append(dst, 0xE0|ch, byte(v)&0x7F, byte(v>>7)&0x7F), nil
	case QFrame:
		return append(dst, 0xF1, byte(ev.Value)&0x7F), nil
	case SongPos:
		return append(dst, 0xF2, byte(ev.Value)&0x7F, byte(ev.Value>>7)&0x7F), nil
	case SongSel:
		return append(dst, 0xF3, byte(ev.Value)&0x7F), nil
	case TuneRequest:
		return append(dst, 0xF6), nil
	case Clock:
		return append(dst, 0xF8), nil
	case Start:
		return append(dst, 0xFA), nil
	case Continue:
		return append(dst, 0xFB), nil
	case Stop:
		return append(dst, 0xFC), nil
	case Sensing:
		return append(dst, 0xFE), nil
	case Reset:
		return append(dst, 0xFF), nil
	case SysEx:
		return append(dst, ev.SysEx...), nil
	case Control14:
		return decodeControl14(dst, ev, ch), nil
	case NonRegParam:
		return decodeXRPN(dst, ev, ch, [4]byte{0x63, 0x62, 0x06, 0x26}), nil
	case RegParam:
		return decodeXRPN(dst, ev, ch, [4]byte{0x65, 0x64, 0x06, 0x26}), nil
	}
	return dst, ErrNotMIDI
}

// decodeControl14 writes a 14-bit controller as the MSB on controller n and the
// LSB on controller n+32 (MIDI's convention for controllers 0..31). Numbers of
// 32 and above have no such partner and are sent as one ordinary control change.
func decodeControl14(dst []byte, ev Event, ch byte) []byte {
	cmd := 0xB0 | ch
	if ev.Param < 32 {
		return append(dst,
			cmd, byte(ev.Param), byte(ev.Value>>7)&0x7F,
			cmd, byte(ev.Param+32), byte(ev.Value)&0x7F)
	}
	return append(dst, cmd, byte(ev.Param)&0x7F, byte(ev.Value)&0x7F)
}

// decodeXRPN writes a (non-)registered parameter as the four control changes
// that select the parameter (MSB, LSB) and set its value (MSB, LSB); ctl holds
// the four controller numbers.
func decodeXRPN(dst []byte, ev Event, ch byte, ctl [4]byte) []byte {
	cmd := 0xB0 | ch
	p, v := int32(ev.Param), ev.Value
	data := [4]byte{byte((p & 0x3F80) >> 7), byte(p & 0x7F), byte((v & 0x3F80) >> 7), byte(v & 0x7F)}
	for i := range ctl {
		dst = append(dst, cmd, ctl[i], data[i])
	}
	return dst
}
