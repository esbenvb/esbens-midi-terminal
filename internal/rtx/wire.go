// Package rtx adds packet resend to an RTP-MIDI session with an endpoint that
// offers it (the router, Esben's MIDI Server: TXT key emx=1). It is an extension
// only this program and the router speak ("EMX"); the wire format is in the
// router's repo (../esbens-midi-server), docs/rtp-resend-wire.md, and
// wire_test.go checks its vectors byte for byte.
//
// The session code (internal/rtpmidi) is a verbatim copy and is not changed.
// Instead a Relay sits between the unchanged rtpmidi.Client and the endpoint,
// on loopback: it adds the capability trailer to the Client's invitations,
// keeps what the Client sends in a history, and sends packets again when the
// endpoint asks (XR) or when its probe (XT) finds the endpoint missed the tail
// of a burst (sender.go). In the other direction it asks the endpoint for the
// packets that are missing, and holds what comes after them until they are there
// or given up, so that the Client gets every packet unchanged and in order
// (receiver.go). Each direction is on only if the endpoint's OK says so. If the OK
// has no trailer, the relay only passes packets through.
package rtx

import (
	"bytes"
	"encoding/binary"
)

// Capability flags in the trailer.
const (
	// FlagSend: I keep a history, answer XR and send XT probes.
	FlagSend = 0x01
	// FlagRecv: I hold gaps and send XR, and answer XT.
	FlagRecv = 0x02
)

const (
	trailerVersion = 1
	// TrailerLen is the size of the capability trailer after the name's NUL.
	TrailerLen = 8
	// PacketLen is the size of XR and XT.
	PacketLen = 16
	// XRToEnd asks for everything from first to the last seq sent.
	XRToEnd = 0x01
)

var magic = [3]byte{'E', 'M', 'X'}

// Trailer is the capability trailer of an IN or OK.
type Trailer struct {
	Flags uint8
	Hist  uint16 // packets kept for resend; only logged
}

// AppendTo appends the 8 trailer bytes.
func (t Trailer) AppendTo(b []byte) []byte {
	b = append(b, magic[0], magic[1], magic[2], trailerVersion, t.Flags&(FlagSend|FlagRecv), 0)
	return binary.BigEndian.AppendUint16(b, t.Hist)
}

// isInvitation reports whether b is an AppleMIDI IN or OK, the two that carry a
// name (and so the trailer).
func isInvitation(b []byte) bool {
	return len(b) >= 16 && b[0] == 0xFF && b[1] == 0xFF &&
		((b[2] == 'I' && b[3] == 'N') || (b[2] == 'O' && b[3] == 'K'))
}

// nameEnd is the offset of the NUL that ends the name of an IN or OK, or -1.
func nameEnd(b []byte) int {
	if !isInvitation(b) {
		return -1
	}
	i := bytes.IndexByte(b[16:], 0)
	if i < 0 {
		return -1
	}
	return 16 + i
}

// ParseTrailer reads the trailer of an IN or OK. ok is false when there is no
// valid one: no NUL after the name, fewer than 8 bytes after it, another magic,
// or version 0. A higher version is read as version 1; bytes after the 8 are
// ignored.
func ParseTrailer(b []byte) (t Trailer, ok bool) {
	z := nameEnd(b)
	if z < 0 {
		return Trailer{}, false
	}
	x := b[z+1:]
	if len(x) < TrailerLen || x[0] != magic[0] || x[1] != magic[1] || x[2] != magic[2] || x[3] < 1 {
		return Trailer{}, false
	}
	return Trailer{Flags: x[4] & (FlagSend | FlagRecv), Hist: binary.BigEndian.Uint16(x[6:])}, true
}

// WithTrailer returns a copy of the IN or OK b, cut after the NUL that ends its
// name, with t added. ok is false (and b is returned as it is) when b is not an
// IN or OK with a NUL-terminated name.
func WithTrailer(b []byte, t Trailer) (out []byte, ok bool) {
	z := nameEnd(b)
	if z < 0 {
		return b, false
	}
	out = make([]byte, 0, z+1+TrailerLen)
	out = append(out, b[:z+1]...)
	return t.AppendTo(out), true
}

// StripTrailer returns b without a valid trailer (cut after the name's NUL);
// anything else is returned as it is.
func StripTrailer(b []byte) []byte {
	if _, ok := ParseTrailer(b); !ok {
		return b
	}
	return b[:nameEnd(b)+1]
}

// XR is a resend request and acknowledgement, from the data receiver to the
// data sender.
type XR struct {
	SSRC  uint32 // the data receiver's
	Ack   uint16 // every seq up to and including this one has been delivered
	First uint16 // the first seq wanted
	Count uint16 // the number wanted; 0 with Flags 0 is an acknowledgement only
	Flags uint8  // XRToEnd: from First to the last seq sent; Count is then 0 and ignored
}

// Marshal returns the 16 bytes of x.
func (x XR) Marshal() []byte {
	b := make([]byte, PacketLen)
	b[0], b[1], b[2], b[3] = 0xFF, 0xFF, 'X', 'R'
	binary.BigEndian.PutUint32(b[4:], x.SSRC)
	binary.BigEndian.PutUint16(b[8:], x.Ack)
	binary.BigEndian.PutUint16(b[10:], x.First)
	binary.BigEndian.PutUint16(b[12:], x.Count)
	b[14] = x.Flags & XRToEnd
	return b
}

// AckOnly reports whether x asks for nothing.
func (x XR) AckOnly() bool { return x.Flags&XRToEnd == 0 && x.Count == 0 }

// ParseXR reads an XR. Bytes after the 16th and reserved bits are ignored.
func ParseXR(b []byte) (XR, bool) {
	if len(b) < PacketLen || !isExt(b, 'R') {
		return XR{}, false
	}
	x := XR{
		SSRC:  binary.BigEndian.Uint32(b[4:]),
		Ack:   binary.BigEndian.Uint16(b[8:]),
		First: binary.BigEndian.Uint16(b[10:]),
		Count: binary.BigEndian.Uint16(b[12:]),
		Flags: b[14] & XRToEnd,
	}
	if x.Flags&XRToEnd != 0 {
		x.Count = 0
	}
	return x, true
}

// XT is a tail probe, or a "no longer held", from the data sender to the data
// receiver.
type XT struct {
	SSRC   uint32 // the data sender's
	Last   uint16 // the last seq I sent you
	Oldest uint16 // the oldest seq I can still resend
}

// Marshal returns the 16 bytes of x.
func (x XT) Marshal() []byte {
	b := make([]byte, PacketLen)
	b[0], b[1], b[2], b[3] = 0xFF, 0xFF, 'X', 'T'
	binary.BigEndian.PutUint32(b[4:], x.SSRC)
	binary.BigEndian.PutUint16(b[8:], x.Last)
	binary.BigEndian.PutUint16(b[10:], x.Oldest)
	return b
}

// ParseXT reads an XT. Bytes after the 16th and reserved bytes are ignored.
func ParseXT(b []byte) (XT, bool) {
	if len(b) < PacketLen || !isExt(b, 'T') {
		return XT{}, false
	}
	return XT{
		SSRC:   binary.BigEndian.Uint32(b[4:]),
		Last:   binary.BigEndian.Uint16(b[8:]),
		Oldest: binary.BigEndian.Uint16(b[10:]),
	}, true
}

func isExt(b []byte, kind byte) bool {
	return len(b) >= 4 && b[0] == 0xFF && b[1] == 0xFF && b[2] == 'X' && b[3] == kind
}

// IsXRorXT reports whether b is an XR or XT of any length: the commands of this
// extension, which the relay consumes and never forwards.
func IsXRorXT(b []byte) bool { return isExt(b, 'R') || isExt(b, 'T') }

// RTPPeek reads the sequence number and SSRC of an RTP packet (version 2).
func RTPPeek(b []byte) (seq uint16, ssrc uint32, ok bool) {
	if len(b) < 12 || b[0]>>6 != 2 {
		return 0, 0, false
	}
	return binary.BigEndian.Uint16(b[2:]), binary.BigEndian.Uint32(b[8:]), true
}

// SeqDiff is a - b as a signed 16-bit difference: greater than 0 when a is
// after b, across the wrap.
func SeqDiff(a, b uint16) int { return int(int16(a - b)) }

// realtimeOnly reports whether the RTP packet b carries nothing but System
// Real-Time messages (MIDI clock and the like), or nothing at all. Those need no
// probe: a lost clock tick is not worth the probes.
func realtimeOnly(b []byte) bool {
	if len(b) < 12 || b[0]>>6 != 2 {
		return false
	}
	i := 12 + 4*int(b[0]&0x0F)
	if b[0]&0x10 != 0 { // header extension
		if len(b) < i+4 {
			return false
		}
		i += 4 + 4*int(binary.BigEndian.Uint16(b[i+2:]))
	}
	if len(b) <= i {
		return false
	}
	h := b[i]
	n := int(h & 0x0F)
	i++
	if h&0x80 != 0 { // B: a 12-bit length
		if len(b) <= i {
			return false
		}
		n = n<<8 | int(b[i])
		i++
	}
	if len(b) < i+n {
		return false
	}
	list := b[i : i+n]
	delta := h&0x20 != 0 // Z: the first command has a delta time too
	for p := 0; p < len(list); {
		if delta {
			for k := 0; ; k++ { // a delta time: up to 4 bytes, the last below 0x80
				if p >= len(list) || k == 4 {
					return false
				}
				c := list[p]
				p++
				if c < 0x80 {
					break
				}
			}
			if p >= len(list) {
				return false
			}
		}
		if list[p] < 0xF8 {
			return false
		}
		p++
		delta = true
	}
	return true
}
