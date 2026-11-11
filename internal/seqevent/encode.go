package seqevent

// Encoder turns a MIDI byte stream into sequencer events, one byte at a time.
// It is a port of snd_midi_event_encode_byte (alsa-lib src/seq/seq_midi_event.c,
// identical in the kernel).
//
// An Encoder is stateful on purpose and a port must keep ONE for its whole life,
// feeding it every byte in order, whatever the size of the writes the bytes
// arrive in: running status, a half-received message and a SysEx in progress all
// survive from one call to the next. The behaviour to know about:
//
//   - A data byte with no status to attach to is swallowed.
//   - Status 0x80..0xEF starts a message; later data bytes with no new status
//     repeat it (running status). Any system common status (0xF0..0xF7) ends
//     running status.
//   - Real-time bytes (0xF8..0xFF) produce an event at once and disturb nothing,
//     not even a SysEx in progress; 0xF9 and 0xFD are not MIDI and are ignored.
//   - Any other status byte aborts an unfinished message, including a partial
//     SysEx, whose bytes are discarded. 0xF4, 0xF5 and a stray 0xF7 make no event
//     of their own, but they abort too.
//   - SysEx is collected until 0xF7, or until the chunk is full: an event with
//     the bytes so far is emitted and collection goes on, so a long message
//     comes out as several events, only the first starting with 0xF0 and only
//     the last ending with 0xF7. If the bytes before the 0xF7 fill the last
//     chunk exactly, the message ends with a chunk that is just 0xF7.
//
// Not an Encoder behaviour: a note-on with velocity 0 is NOT turned into a
// note-off. Neither the library nor the kernel does it; applications decide.
type Encoder struct {
	buf   []byte // the message being assembled; for SysEx, the current chunk
	read  int    // bytes in buf
	qlen  int    // data bytes still missing; SysEx never counts down
	state int    // index into table
}

// Parser states are the index into table: 0..6 are the channel messages
// 0x8n..0xEn (status>>4 & 7), 7 means "no message in progress", and 8..23 are
// the system messages 0xF0..0xFF.
const (
	stInvalid = 7
	stSpecial = 8
	stSysEx   = stSpecial // 0xF0
)

// table says, per state, which event a message produces and how many data bytes
// it needs (-1: the status byte is not valid MIDI here).
var table = [...]struct {
	ev   Type
	qlen int
}{
	{NoteOff, 2}, {NoteOn, 2}, {KeyPress, 2}, {Controller, 2}, {PgmChange, 1}, {ChanPress, 1}, {PitchBend, 2},
	{None, -1},
	{SysEx, 1}, {QFrame, 1}, {SongPos, 2}, {SongSel, 1}, // F0..F3
	{None, -1}, {None, -1}, {TuneRequest, 0}, {None, -1}, // F4..F7
	{Clock, 0}, {None, -1}, {Start, 0}, {Continue, 0}, // F8..FB
	{Stop, 0}, {None, -1}, {Sensing, 0}, {Reset, 0}, // FC..FF
}

// MinSysExChunk is the smallest chunk size an Encoder accepts: the longest
// non-SysEx message (three bytes) has to fit in the buffer.
const MinSysExChunk = 3

// NewEncoder returns an encoder that cuts SysEx into events of at most
// sysexChunk bytes (values below MinSysExChunk are raised to it). 256 is what
// the kernel's hardware MIDI bridge uses, and so what every application already
// copes with.
func NewEncoder(sysexChunk int) *Encoder {
	if sysexChunk < MinSysExChunk {
		sysexChunk = MinSysExChunk
	}
	return &Encoder{buf: make([]byte, sysexChunk), state: stInvalid}
}

// Reset forgets running status and any message in progress.
func (e *Encoder) Reset() { e.read, e.qlen, e.state = 0, 0, stInvalid }

// Feed consumes one byte and reports the event it completes, if any. For a
// SysEx event the Event's SysEx slice aliases the encoder's buffer and is valid
// until the next call.
func (e *Encoder) Feed(c byte) (Event, bool) {
	if c >= 0xF8 { // real time: an event of its own, parser state untouched
		t := table[stSpecial+int(c&0x0F)].ev
		return Event{Type: t}, t != None
	}

	switch {
	case c&0x80 != 0 && (c != 0xF7 || e.state != stSysEx): // a new status byte
		e.buf[0] = c
		if c&0xF0 == 0xF0 {
			e.state = stSpecial + int(c&0x0F)
		} else {
			e.state = int(c>>4) & 7
		}
		e.read = 1
		e.qlen = table[e.state].qlen
	case e.qlen > 0: // the rest of the current message
		e.buf[e.read] = c
		e.read++
		if e.state != stSysEx {
			e.qlen--
		}
	default: // running status; with no status at all (state 7) the byte is swallowed
		e.buf[1] = c
		e.qlen = table[e.state].qlen - 1
		e.read = 2
	}

	if e.qlen == 0 {
		ev := Event{Type: table[e.state].ev}
		b := e.buf
		switch ev.Type {
		case NoteOff, NoteOn, KeyPress:
			ev.Channel, ev.Note, ev.Velocity = b[0]&0x0F, b[1], b[2]
		case Controller:
			ev.Channel, ev.Param, ev.Value = b[0]&0x0F, uint32(b[1]), int32(b[2])
		case PgmChange, ChanPress:
			ev.Channel, ev.Value = b[0]&0x0F, int32(b[1])
		case QFrame, SongSel:
			ev.Value = int32(b[1]) // libasound leaves the channel at 0 here, unlike for channel messages
		case PitchBend:
			ev.Channel, ev.Value = b[0]&0x0F, int32(b[2])*128+int32(b[1])-8192
		case SongPos:
			ev.Value = int32(b[2])*128 + int32(b[1])
		}
		if e.state >= stSpecial {
			e.state = stInvalid // system common ends running status
		}
		return ev, true
	}

	if e.state == stSysEx && (c == 0xF7 || e.read >= len(e.buf)) {
		ev := Event{Type: SysEx, SysEx: e.buf[:e.read]}
		if c == 0xF7 {
			e.Reset()
		} else {
			e.read = 0 // chunk full: keep collecting, the next chunk has no 0xF0
		}
		return ev, true
	}
	return Event{}, false
}
