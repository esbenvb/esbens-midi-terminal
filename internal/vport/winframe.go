package vport

// MIDI stream framer for the Windows (teVirtualMIDI) backend.
//
// virtualMIDISendData wants exactly one complete, valid MIDI command per call:
// SysEx must not be split across calls and realtime bytes must not sit inside
// another command. Port.Emit, on the other hand, is given a byte stream: several
// commands at once from the RTP-MIDI layer, possibly with a SysEx message that
// arrives in pieces. winFramer sits between the two. It is portable and pure so
// that it can be tested without the driver.

const (
	// winMaxSysex is the largest MIDI command virtualMIDISendData accepts: the
	// SDK header documents "the current limit is 512kb" per call. A SysEx message
	// cannot be split, so a longer one cannot be sent at all and is dropped (the
	// framer counts these, see oversize, and the port warns about them).
	winMaxSysex = 512 << 10

	// winFrameKeep is the largest SysEx buffer kept for reuse after a message is
	// sent; a larger one is given back to the garbage collector.
	winFrameKeep = 64 << 10
)

// winFramer splits a MIDI byte stream into the commands teVirtualMIDI accepts.
// It keeps state between Feed calls, so a command or SysEx message that is split
// over several calls comes out whole. The zero value is ready to use. Not safe
// for concurrent use.
//
// Rules, in the order they matter:
//
//   - Realtime bytes (F8, FA, FB, FC, FE, FF) are sent at once, each as a call of
//     its own, wherever they occur, even inside a command or a SysEx message
//     (which is how MIDI defines them); the interrupted command is not disturbed.
//     F9 and FD are undefined and dropped.
//
//   - A SysEx message, from F0 to F7, is held back until it is complete and then
//     sent in one call. A status byte other than F7 ends it unfinished: the
//     partial message is dropped, because sending half of a SysEx message would
//     be invalid and the receiver would wait for an F7 that never comes.
//
//   - Channel and system common messages are sent once all their data bytes are
//     there. Running status is not expected (the RTP-MIDI layer hands over
//     explicit status bytes) but is tolerated: a data byte that follows a
//     completed channel message starts another message with the same status,
//     which is sent in full with its status byte.
//
//   - Anything else, such as a data byte with no status to belong to, an F7 with
//     no SysEx open, or the undefined F4 and F5, is dropped.
type winFramer struct {
	// maxSysex is the largest SysEx message that is sent, F0 and F7 included. It
	// is a field only so that tests can lower it; below 2 it means winMaxSysex.
	maxSysex int

	status byte    // status of the command in progress, or the running status; 0 for none
	need   int     // data bytes that command takes
	have   int     // data bytes collected so far
	data   [2]byte // collected data bytes
	open   bool    // a command has started and is not complete

	inSysex bool
	sysex   []byte // the SysEx message so far, starting with F0

	// oversize counts, over the life of the framer, the SysEx messages dropped for
	// being longer than the limit. They are also part of the bytes Feed reports as
	// dropped, but a whole message lost is worth a mention of its own.
	oversize int
}

// winDataLen returns the number of data bytes that follow a status byte below
// F8, or -1 for those that are not commands (F4 and F5 are undefined; F0 and F7
// are handled by the caller).
func winDataLen(status byte) int {
	switch {
	case status >= 0xC0 && status <= 0xDF: // program change, channel pressure
		return 1
	case status >= 0x80 && status <= 0xEF: // the other channel messages
		return 2
	}
	switch status {
	case 0xF1, 0xF3: // MTC quarter frame, song select
		return 1
	case 0xF2: // song position pointer
		return 2
	case 0xF6: // tune request
		return 0
	}
	return -1
}

// winRealtime reports whether b is a defined realtime message.
func winRealtime(b byte) bool {
	switch b {
	case 0xF8, 0xFA, 0xFB, 0xFC, 0xFE, 0xFF:
		return true
	}
	return false
}

// Feed processes b, calling send once for every complete command, in order. The
// slice given to send is only valid during the call: send must copy it if it
// keeps it. A failed send does not stop the rest of b from being processed (the
// framer must stay in step with the stream); the first error is returned.
// dropped counts the bytes that could not be part of any command.
func (f *winFramer) Feed(b []byte, send func(msg []byte) error) (dropped int, err error) {
	emit := func(msg []byte) {
		if e := send(msg); e != nil && err == nil {
			err = e
		}
	}
	for _, c := range b {
		switch {
		case c >= 0xF8:
			if winRealtime(c) {
				emit([]byte{c})
			} else {
				dropped++
			}

		case c < 0x80 && f.inSysex:
			dropped += f.sysexByte(c)

		case c < 0x80:
			dropped += f.dataByte(c, emit)

		case c == 0xF7 && f.inSysex:
			f.sysex = append(f.sysex, c)
			emit(f.sysex)
			f.endSysex()

		default:
			// Any other status byte ends whatever was in progress, and cancels
			// running status, before it starts something of its own.
			dropped += f.abandon()
			dropped += f.statusByte(c, emit)
		}
	}
	return dropped, err
}

// abandon drops the unfinished command or SysEx message and forgets the running
// status, returning the number of bytes thrown away.
func (f *winFramer) abandon() (dropped int) {
	if f.inSysex {
		dropped = len(f.sysex)
		f.endSysex()
	}
	if f.open {
		dropped += 1 + f.have
	}
	f.status, f.have, f.open = 0, 0, false
	return dropped
}

// statusByte starts a message with status byte c (below F8, and not an F7 that
// closes an open SysEx message).
func (f *winFramer) statusByte(c byte, emit func([]byte)) (dropped int) {
	switch c {
	case 0xF0:
		f.inSysex = true
		f.sysex = append(f.sysex[:0], c)
		return 0
	case 0xF7: // there is no SysEx message to close
		return 1
	}
	need := winDataLen(c)
	switch need {
	case -1: // F4, F5
		return 1
	case 0: // F6 is complete on its own
		emit([]byte{c})
		return 0
	}
	f.status, f.need, f.have, f.open = c, need, 0, true
	return 0
}

// dataByte adds data byte c to the command in progress, or starts a message of
// the running status, and sends the message once it is complete.
func (f *winFramer) dataByte(c byte, emit func([]byte)) (dropped int) {
	switch {
	case f.open:
	case f.status != 0: // running status: the last channel message's status applies again
		f.have, f.open = 0, true
	default:
		return 1
	}
	f.data[f.have] = c
	f.have++
	if f.have < f.need {
		return 0
	}
	cmd := [3]byte{f.status, f.data[0], f.data[1]}
	emit(cmd[:1+f.need])
	f.open, f.have = false, 0
	if f.status >= 0xF0 { // system common messages do not carry running status
		f.status = 0
	}
	return 0
}

// sysexByte adds data byte c to the open SysEx message. A message that would
// outgrow the limit is dropped; its remaining bytes then arrive with no status
// to belong to and are dropped too, up to and including the closing F7.
func (f *winFramer) sysexByte(c byte) (dropped int) {
	limit := f.maxSysex
	if limit < 2 {
		limit = winMaxSysex
	}
	if len(f.sysex)+2 > limit { // this byte and the F7 that must follow it would not fit
		dropped = len(f.sysex) + 1
		f.endSysex()
		f.oversize++
		return dropped
	}
	f.sysex = append(f.sysex, c)
	return 0
}

// endSysex closes the SysEx message. Its buffer is kept for the next one unless
// it has grown large.
func (f *winFramer) endSysex() {
	f.inSysex = false
	if cap(f.sysex) > winFrameKeep {
		f.sysex = nil
		return
	}
	f.sysex = f.sysex[:0]
}
