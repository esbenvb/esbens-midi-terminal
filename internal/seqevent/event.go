// Package seqevent converts between MIDI 1.0 byte streams and ALSA sequencer
// events, the way libasound's snd_midi_event_* functions and the kernel's own
// seq_midi_event.c do.
//
// The Linux virtual-port backend needs this because /dev/snd/seq does not carry
// MIDI bytes: applications hand the kernel typed events ("note on, channel 3,
// note 60, velocity 100") and read typed events back. Whatever the rest of the
// system does with those events (hardware drivers, other applications, the
// kernel's own MIDI bridge) assumes the usual conversion, so this package
// reproduces it byte for byte rather than inventing a friendlier one. That
// includes the quirks: a note-on with velocity 0 stays a note-on, a stray data
// byte is swallowed, any status byte aborts a half-received message, and a long
// SysEx is cut into chunks of which only the first starts with 0xF0.
//
// The package is plain Go with no operating-system dependence, so it is
// tested everywhere. On Linux it is additionally compared against the real
// libasound (see libasound_test.go).
package seqevent

import "encoding/binary"

// Type is an ALSA sequencer event type (SNDRV_SEQ_EVENT_* in
// include/uapi/sound/asequencer.h). Only the types that have a MIDI byte form
// are named; everything else the kernel can deliver (port announcements,
// queue control, user events) is "not MIDI" to this package.
type Type uint8

// Event types with a MIDI 1.0 byte form.
const (
	NoteOn      Type = 6
	NoteOff     Type = 7
	KeyPress    Type = 8 // polyphonic aftertouch
	Controller  Type = 10
	PgmChange   Type = 11
	ChanPress   Type = 12 // channel aftertouch
	PitchBend   Type = 13
	Control14   Type = 14 // 14-bit controller: a pair of control changes (MSB, then LSB)
	NonRegParam Type = 15 // NRPN: four control changes
	RegParam    Type = 16 // RPN: four control changes
	SongPos     Type = 20
	SongSel     Type = 21
	QFrame      Type = 22 // MTC quarter frame
	Start       Type = 30
	Continue    Type = 31
	Stop        Type = 32
	Clock       Type = 36
	TuneRequest Type = 40
	Reset       Type = 41
	Sensing     Type = 42 // active sensing
	SysEx       Type = 130

	// None is "no event": the parser's answer to a byte that is ignored.
	None Type = 255
)

// UnionSize is the size of the kernel's union snd_seq_event_data.
const UnionSize = 12

// Event is one sequencer event in the "legacy" form every ALSA application
// understands. Which fields are meaningful depends on Type:
//
//	NoteOn, NoteOff, KeyPress   Channel, Note, Velocity
//	Controller                  Channel, Param (controller number), Value
//	PgmChange, ChanPress        Channel, Value (program or pressure)
//	PitchBend                   Channel, Value (-8192..8191, 0 is the centre)
//	Control14                   Channel, Param (0..31 or higher), Value (14 bit)
//	NonRegParam, RegParam       Channel, Param (14 bit number), Value (14 bit)
//	QFrame, SongSel             Value (the data byte)
//	SongPos                     Value (14 bit: MSB*128 + LSB)
//	Clock, Start, Continue,
//	Stop, TuneRequest,
//	Sensing, Reset              no fields
//	SysEx                       SysEx
//
// Fields a type does not use are zero.
type Event struct {
	Type     Type
	Channel  uint8 // 0..15
	Note     uint8
	Velocity uint8
	Param    uint32
	Value    int32
	// SysEx is the message bytes of a SysEx event, verbatim: a whole message
	// 0xF0 .. 0xF7, or one chunk of a longer one (only the first chunk starts
	// with 0xF0, only the last ends with 0xF7). From Encoder.Feed it aliases the
	// encoder's buffer and is valid until the next Feed.
	SysEx []byte
}

func (e Event) isNote() bool { return e.Type == NoteOn || e.Type == NoteOff || e.Type == KeyPress }

// Union returns the event's fixed-size payload as the kernel lays it out
// (union snd_seq_event_data, native byte order):
//
//	note events:  channel@0 note@1 velocity@2 (off velocity@3 and duration@4 stay zero)
//	all others:   channel@0 param@4 value@8   (struct snd_seq_ev_ctrl)
//
// A SysEx event has no fixed payload (its bytes travel behind the event
// header), so its union is all zero.
func (e Event) Union() (u [UnionSize]byte) {
	if e.Type == SysEx {
		return u
	}
	u[0] = e.Channel
	if e.isNote() {
		u[1], u[2] = e.Note, e.Velocity
		return u
	}
	binary.NativeEndian.PutUint32(u[4:8], e.Param)
	binary.NativeEndian.PutUint32(u[8:12], uint32(e.Value))
	return u
}

// FromUnion is the inverse of Union for a fixed-length event: it reads the
// fields Type uses out of the kernel's payload. Unknown types are read as
// control events, which is harmless because Decode refuses them anyway.
func FromUnion(t Type, u [UnionSize]byte) Event {
	e := Event{Type: t, Channel: u[0]}
	if e.isNote() {
		e.Note, e.Velocity = u[1], u[2]
		return e
	}
	e.Param = binary.NativeEndian.Uint32(u[4:8])
	e.Value = int32(binary.NativeEndian.Uint32(u[8:12]))
	return e
}
