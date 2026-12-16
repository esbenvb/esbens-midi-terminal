package vport

// The kernel ABI of the ALSA sequencer (/dev/snd/seq), as far as the Linux
// backend needs it: structure layouts, constants and ioctl request numbers, plus
// the conversion between sequencer events and their on-the-wire bytes.
//
// This file has no build constraint on purpose. Nothing here touches the
// operating system, so the layout tests in alsa_layout_test.go run on every
// platform the project is built on, and a mistake in a size or an offset is
// caught on the developer's machine instead of as ENOTTY or EINVAL from a kernel
// that is only reachable in a VM. The numbers come from the uapi header
// include/uapi/sound/asequencer.h, and were checked three ways: compiled with
// gcc against that header, asserted in alsa_layout_test.go, and accepted by a
// real 6.8 kernel (the kernel matches the whole ioctl request number, size
// included, so a wrong size is refused with ENOTTY).
//
// The layouts are the 64-bit ones (linux/amd64 and linux/arm64): a 32-bit
// userland has differently sized structures and goes through the kernel's compat
// translation, which this backend does not support. The ioctl encoding is the
// generic one shared by those two architectures; mips, powerpc and sparc differ.
//
// Everything is prefixed "alsa" because package vport also holds the other
// platforms' backends.

import (
	"encoding/binary"
	"errors"
	"unsafe"

	"emmterm/internal/seqevent"
)

const (
	// alsaDevicePath is the sequencer's device node. Opening it creates a client.
	alsaDevicePath = "/dev/snd/seq"

	// The protocol version this code was written against is 1.0.x; libasound
	// refuses a kernel whose major or minor differs, and so do we.
	alsaProtocolMajor = 1
	alsaProtocolMinor = 0

	// Special addresses and the queue number for "send now" (SNDRV_SEQ_ADDRESS_*,
	// SNDRV_SEQ_QUEUE_DIRECT).
	alsaAddrUnknown     = 253
	alsaAddrSubscribers = 254
	alsaQueueDirect     = 253

	// Event flags: the low bits of the length field of an event say whether the
	// payload is the fixed 12-byte union or a variable number of bytes that follow
	// the event header.
	alsaEvLengthVariable = 1 << 2
	alsaEvLengthMask     = 3 << 2

	// alsaExtMask covers the two top bits of a variable event's length, which the
	// kernel uses for its own flags.
	alsaExtMask = 0xC0000000

	// Port capabilities (SNDRV_SEQ_PORT_CAP_*).
	alsaCapRead      = 1 << 0
	alsaCapWrite     = 1 << 1
	alsaCapSubsRead  = 1 << 5
	alsaCapSubsWrite = 1 << 6
	alsaCapNoExport  = 1 << 7

	// Port types (SNDRV_SEQ_PORT_TYPE_*). The ports made here are of the plain
	// generic application kind, not HARDWARE|PORT like a real MIDI interface's:
	// claiming to be hardware would not make a name survive Wine or PipeWire, which
	// rewrite names by design, and only changes how PipeWire classifies the port.
	alsaTypeMIDIGeneric = 1 << 1
	alsaTypeSynth       = 1 << 10
	alsaTypeApplication = 1 << 20

	// alsaMaxName is the longest client or port name: the kernel stores names in
	// char[64] and always keeps the NUL.
	alsaMaxName = 63

	// alsaEventSize is sizeof(struct snd_seq_event): a variable-length event is
	// this header followed by the payload, and the kernel pads the payload to a
	// multiple of it when it hands the event to a reader.
	alsaEventSize = 28

	// alsaQuerySubsRead asks for the subscriptions that start at a port, that is,
	// who it sends to (SNDRV_SEQ_QUERY_SUBS_READ).
	alsaQuerySubsRead = 0

	// alsaCellSize is the size of one cell of a client's input FIFO. For a client
	// that reads legacy events, an event takes one cell and a variable-length one
	// takes one more for every 28 bytes of payload. That is not so for a client
	// that has declared a UMP MIDI version, which gets a SysEx as one cell for
	// every 6 bytes: see alsaSysExCost.
	alsaCellSize = alsaEventSize

	// alsaMaxInputPool is the most cells a user client may ask for its input FIFO
	// (SNDRV_SEQ_MAX_CLIENT_EVENTS; larger requests are ignored, not clamped). The
	// default is 200, which limits one SysEx event to 199*28 = 5572 bytes; 2000
	// allows 55972, and that is a hard limit of the kernel for ANY user-space
	// client: a single SysEx event of more bytes makes its sender's write fail with
	// ENOMEM and flags an overflow of the FIFO (which readLoop finds and counts),
	// and one of 55945..55972 bytes, which needs every cell, is accepted by the
	// sender and then lost if anything else is queued, without the sender being told.
	// Senders that cut their SysEx into several events (hardware bridges, libasound's
	// buffered output, which is limited to about 16 KB per event) never get near it;
	// those that send one big event with snd_seq_event_output_direct (JUCE) can.
	alsaMaxInputPool = 2000

	// alsaReadBuf must hold the largest event a read can return, or read fails
	// with EAGAIN and a reader that waits for readiness never wakes up again: one
	// SysEx filling the whole 2000-cell pool is a header plus 1999*28 bytes.
	alsaReadBuf = 64 << 10
)

// alsaAddr is struct snd_seq_addr.
type alsaAddr struct{ Client, Port uint8 }

// alsaClientInfo is struct snd_seq_client_info (188 bytes).
type alsaClientInfo struct {
	Client          int32    // 0
	Type            int32    // 4: 1 user, 2 kernel
	Name            [64]byte // 8
	Filter          uint32   // 72
	MulticastFilter [8]byte  // 76
	EventFilter     [32]byte // 84
	NumPorts        int32    // 116
	EventLost       int32    // 120
	Card            int32    // 124
	Pid             int32    // 128
	MIDIVersion     uint32   // 132
	GroupFilter     uint32   // 136
	Reserved        [48]byte // 140
}

// alsaPortInfo is struct snd_seq_port_info (168 bytes).
type alsaPortInfo struct {
	Addr         alsaAddr // 0
	Name         [64]byte // 2
	_            [2]byte  // 66: padding before the 4-byte aligned fields
	Capability   uint32   // 68
	Type         uint32   // 72
	MIDIChannels int32    // 76
	MIDIVoices   int32    // 80
	SynthVoices  int32    // 84
	ReadUse      int32    // 88
	WriteUse     int32    // 92
	Kernel       uint64   // 96: void *kernel, which must be NULL for a user client
	Flags        uint32   // 104
	TimeQueue    uint8    // 108
	Direction    uint8    // 109
	UMPGroup     uint8    // 110
	Reserved     [57]byte // 111
}

// alsaClientPool is struct snd_seq_client_pool (88 bytes).
type alsaClientPool struct {
	Client     int32    // 0
	OutputPool int32    // 4
	InputPool  int32    // 8
	OutputRoom int32    // 12
	OutputFree int32    // 16
	InputFree  int32    // 20
	Reserved   [64]byte // 24
}

// alsaQuerySubs is struct snd_seq_query_subs (88 bytes).
type alsaQuerySubs struct {
	Root     alsaAddr // 0: the port whose subscriptions are asked for
	_        [2]byte  // 2
	Type     int32    // 4
	Index    int32    // 8: which subscription, counting from 0
	NumSubs  int32    // 12: how many the port has
	Addr     alsaAddr // 16: the other end of subscription number Index
	Queue    uint8    // 18
	_        uint8    // 19
	Flags    uint32   // 20
	Reserved [64]byte // 24
}

// alsaEvent is struct snd_seq_event (28 bytes). Its fields are single bytes and
// byte arrays, so Go adds no padding, and the 12-byte data union is kept as
// bytes because its meaning depends on the type (see seqevent.Event.Union).
type alsaEvent struct {
	Type   uint8
	Flags  uint8
	Tag    int8
	Queue  uint8
	Time   [8]byte
	Source alsaAddr
	Dest   alsaAddr
	Data   [seqevent.UnionSize]byte
}

// ioctl request numbers: _IOC(dir, 'S', nr, size) = dir<<30 | size<<16 | 'S'<<8 | nr,
// with dir 1 for "kernel reads the argument" (_IOW), 2 for "kernel writes it"
// (_IOR) and 3 for both (_IOWR). The kernel compares the whole number, so a
// request with the wrong size is not a different request, it is ENOTTY.
const (
	alsaIocW  = 1
	alsaIocR  = 2
	alsaIocRW = alsaIocR | alsaIocW

	alsaIoctlPVersion        = alsaIocR<<30 | 4<<16 | 'S'<<8 | 0x00 // int
	alsaIoctlClientID        = alsaIocR<<30 | 4<<16 | 'S'<<8 | 0x01 // int
	alsaIoctlGetClientInfo   = alsaIocRW<<30 | unsafe.Sizeof(alsaClientInfo{})<<16 | 'S'<<8 | 0x10
	alsaIoctlSetClientInfo   = alsaIocW<<30 | unsafe.Sizeof(alsaClientInfo{})<<16 | 'S'<<8 | 0x11
	alsaIoctlCreatePort      = alsaIocRW<<30 | unsafe.Sizeof(alsaPortInfo{})<<16 | 'S'<<8 | 0x20
	alsaIoctlGetClientPool   = alsaIocRW<<30 | unsafe.Sizeof(alsaClientPool{})<<16 | 'S'<<8 | 0x4B
	alsaIoctlSetClientPool   = alsaIocW<<30 | unsafe.Sizeof(alsaClientPool{})<<16 | 'S'<<8 | 0x4C
	alsaIoctlQuerySubs       = alsaIocRW<<30 | unsafe.Sizeof(alsaQuerySubs{})<<16 | 'S'<<8 | 0x4F
	alsaIoctlQueryNextClient = alsaIocRW<<30 | unsafe.Sizeof(alsaClientInfo{})<<16 | 'S'<<8 | 0x51
	alsaIoctlQueryNextPort   = alsaIocRW<<30 | unsafe.Sizeof(alsaPortInfo{})<<16 | 'S'<<8 | 0x52
	alsaIoctlSubscribePort   = alsaIocW<<30 | unsafe.Sizeof(alsaPortSubscribe{})<<16 | 'S'<<8 | 0x30
	alsaIoctlUnsubscribePort = alsaIocW<<30 | unsafe.Sizeof(alsaPortSubscribe{})<<16 | 'S'<<8 | 0x31
)

// alsaPortSubscribe is struct snd_seq_port_subscribe (80 bytes).
type alsaPortSubscribe struct {
	Sender   alsaAddr // 0
	Dest     alsaAddr // 2
	Voices   uint32   // 4
	Flags    uint32   // 8
	Queue    uint8    // 12
	_        [3]byte  // 13
	Reserved [64]byte // 16
}

// alsaClientKernel is the Type of a kernel client (a sound card's MIDI ports).
const alsaClientKernel = 2

// alsaSetName stores s in a kernel name field. The caller has checked the length.
func alsaSetName(dst *[64]byte, s string) {
	*dst = [64]byte{}
	copy(dst[:alsaMaxName], s)
}

// alsaName reads a kernel name field: the bytes up to the first NUL, untouched.
func alsaName(src [64]byte) string {
	n := 0
	for n < len(src) && src[n] != 0 {
		n++
	}
	return string(src[:n])
}

// alsaAppendEvent appends ev to dst in the form write(2) on the sequencer fd
// takes, addressed to every subscriber of port srcPort and to be delivered at
// once (not queued). The kernel fills in the source client itself. A SysEx
// payload follows the 28-byte header directly, unpadded.
func alsaAppendEvent(dst []byte, srcPort uint8, ev seqevent.Event) []byte {
	return alsaAppendEventTo(dst, srcPort, alsaAddr{Client: alsaAddrSubscribers, Port: alsaAddrUnknown}, ev)
}

// alsaAppendEventTo is alsaAppendEvent addressed to one port, dest, instead of
// the subscribers.
func alsaAppendEventTo(dst []byte, srcPort uint8, dest alsaAddr, ev seqevent.Event) []byte {
	h := alsaEvent{
		Type:   uint8(ev.Type),
		Queue:  alsaQueueDirect,
		Source: alsaAddr{Port: srcPort},
		Dest:   dest,
	}
	if ev.Type == seqevent.SysEx {
		h.Flags = alsaEvLengthVariable
		binary.NativeEndian.PutUint32(h.Data[:4], uint32(len(ev.SysEx))) // ext.len; the pointer half stays zero
	} else {
		h.Data = ev.Union()
	}
	dst = append(dst, unsafe.Slice((*byte)(unsafe.Pointer(&h)), alsaEventSize)...)
	if ev.Type == seqevent.SysEx {
		dst = append(dst, ev.SysEx...)
	}
	return dst
}

// errAlsaTruncated is what alsaParseEvents says about a buffer that ends inside
// an event. read(2) only returns whole events, so it means a bug or a kernel
// that does something this code does not know about.
var errAlsaTruncated = errors.New("vport: ALSA sequencer read ended inside an event")

// alsaParseEvents calls fn for every event in buf, which is what read(2) on the
// sequencer fd returned, together with the address of its sender. Only the
// client half of that address can be trusted: the kernel sets it to the client
// that wrote the event, but takes the port half as the writer put it, whether or
// not such a port exists, so one client can appear as any of 256 senders (see
// alsa_sysex.go for what that means for memory). A variable-length event is the header
// followed by its payload padded with zeros up to a multiple of alsaEventSize;
// the Event's SysEx aliases buf. On a malformed buffer it stops and returns an
// error after having delivered the events before the damage.
func alsaParseEvents(buf []byte, fn func(src alsaAddr, ev seqevent.Event)) error {
	for len(buf) > 0 {
		if len(buf) < alsaEventSize {
			return errAlsaTruncated
		}
		h := (*alsaEvent)(unsafe.Pointer(&buf[0]))
		if h.Flags&alsaEvLengthMask != alsaEvLengthVariable {
			fn(h.Source, seqevent.FromUnion(seqevent.Type(h.Type), h.Data))
			buf = buf[alsaEventSize:]
			continue
		}
		n := int(binary.NativeEndian.Uint32(h.Data[:4]) &^ alsaExtMask)
		padded := (n + alsaEventSize - 1) / alsaEventSize * alsaEventSize
		if len(buf)-alsaEventSize < padded {
			return errAlsaTruncated
		}
		fn(h.Source, seqevent.Event{Type: seqevent.Type(h.Type), SysEx: buf[alsaEventSize : alsaEventSize+n : alsaEventSize+n]})
		buf = buf[alsaEventSize+padded:]
	}
	return nil
}
