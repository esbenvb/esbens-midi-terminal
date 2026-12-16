package vport

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"testing"
	"unsafe"

	"emmterm/internal/seqevent"
)

// alsaLayoutFact is one number the kernel's uapi header decides and this package
// has to agree with.
type alsaLayoutFact struct {
	// expr is the C expression for it (sizeof, offsetof or a macro from
	// <sound/asequencer.h>), or "" for kernel-internal constants that have no
	// public header.
	expr string
	// want is what gcc printed for expr against the 6.8 headers of Ubuntu 24.04,
	// on aarch64. The research for this backend got identical numbers from clang
	// for x86-64.
	want uint64
	// got is what this package uses.
	got uint64
}

// alsaLayoutFacts lists every size, offset, constant and ioctl number the Linux
// backend depends on. The test here compares want with got on every platform;
// vport_linux_test.go additionally asks a C compiler for the values, so the
// "want" column is itself checked wherever the header is installed.
func alsaLayoutFacts() []alsaLayoutFact {
	var (
		a  alsaAddr
		ci alsaClientInfo
		pi alsaPortInfo
		cp alsaClientPool
		qs alsaQuerySubs
		ev alsaEvent
	)
	off := func(p unsafe.Pointer, base unsafe.Pointer) uint64 { return uint64(uintptr(p) - uintptr(base)) }
	var f []alsaLayoutFact
	add := func(expr string, want, got uint64) { f = append(f, alsaLayoutFact{expr, want, got}) }

	add("sizeof(struct snd_seq_addr)", 2, uint64(unsafe.Sizeof(a)))
	add("offsetof(struct snd_seq_addr, port)", 1, uint64(unsafe.Offsetof(a.Port)))

	add("sizeof(struct snd_seq_event)", 28, uint64(unsafe.Sizeof(ev)))
	add("offsetof(struct snd_seq_event, type)", 0, uint64(unsafe.Offsetof(ev.Type)))
	add("offsetof(struct snd_seq_event, flags)", 1, uint64(unsafe.Offsetof(ev.Flags)))
	add("offsetof(struct snd_seq_event, tag)", 2, uint64(unsafe.Offsetof(ev.Tag)))
	add("offsetof(struct snd_seq_event, queue)", 3, uint64(unsafe.Offsetof(ev.Queue)))
	add("offsetof(struct snd_seq_event, time)", 4, uint64(unsafe.Offsetof(ev.Time)))
	add("offsetof(struct snd_seq_event, source)", 12, uint64(unsafe.Offsetof(ev.Source)))
	add("offsetof(struct snd_seq_event, dest)", 14, uint64(unsafe.Offsetof(ev.Dest)))
	add("offsetof(struct snd_seq_event, data)", 16, uint64(unsafe.Offsetof(ev.Data)))
	add("sizeof(union snd_seq_event_data)", 12, uint64(len(ev.Data)))

	add("sizeof(struct snd_seq_client_info)", 188, uint64(unsafe.Sizeof(ci)))
	add("offsetof(struct snd_seq_client_info, client)", 0, uint64(unsafe.Offsetof(ci.Client)))
	add("offsetof(struct snd_seq_client_info, type)", 4, uint64(unsafe.Offsetof(ci.Type)))
	add("offsetof(struct snd_seq_client_info, name)", 8, uint64(unsafe.Offsetof(ci.Name)))
	add("offsetof(struct snd_seq_client_info, filter)", 72, uint64(unsafe.Offsetof(ci.Filter)))
	add("offsetof(struct snd_seq_client_info, multicast_filter)", 76, uint64(unsafe.Offsetof(ci.MulticastFilter)))
	add("offsetof(struct snd_seq_client_info, event_filter)", 84, uint64(unsafe.Offsetof(ci.EventFilter)))
	add("offsetof(struct snd_seq_client_info, num_ports)", 116, uint64(unsafe.Offsetof(ci.NumPorts)))
	add("offsetof(struct snd_seq_client_info, event_lost)", 120, uint64(unsafe.Offsetof(ci.EventLost)))
	add("offsetof(struct snd_seq_client_info, card)", 124, uint64(unsafe.Offsetof(ci.Card)))
	add("offsetof(struct snd_seq_client_info, pid)", 128, uint64(unsafe.Offsetof(ci.Pid)))
	add("offsetof(struct snd_seq_client_info, midi_version)", 132, uint64(unsafe.Offsetof(ci.MIDIVersion)))
	add("offsetof(struct snd_seq_client_info, group_filter)", 136, uint64(unsafe.Offsetof(ci.GroupFilter)))
	add("offsetof(struct snd_seq_client_info, reserved)", 140, uint64(unsafe.Offsetof(ci.Reserved)))

	add("sizeof(struct snd_seq_port_info)", 168, uint64(unsafe.Sizeof(pi)))
	add("offsetof(struct snd_seq_port_info, addr)", 0, uint64(unsafe.Offsetof(pi.Addr)))
	add("offsetof(struct snd_seq_port_info, name)", 2, uint64(unsafe.Offsetof(pi.Name)))
	add("offsetof(struct snd_seq_port_info, capability)", 68, uint64(unsafe.Offsetof(pi.Capability)))
	add("offsetof(struct snd_seq_port_info, type)", 72, uint64(unsafe.Offsetof(pi.Type)))
	add("offsetof(struct snd_seq_port_info, midi_channels)", 76, uint64(unsafe.Offsetof(pi.MIDIChannels)))
	add("offsetof(struct snd_seq_port_info, midi_voices)", 80, uint64(unsafe.Offsetof(pi.MIDIVoices)))
	add("offsetof(struct snd_seq_port_info, synth_voices)", 84, uint64(unsafe.Offsetof(pi.SynthVoices)))
	add("offsetof(struct snd_seq_port_info, read_use)", 88, uint64(unsafe.Offsetof(pi.ReadUse)))
	add("offsetof(struct snd_seq_port_info, write_use)", 92, uint64(unsafe.Offsetof(pi.WriteUse)))
	add("offsetof(struct snd_seq_port_info, kernel)", 96, uint64(unsafe.Offsetof(pi.Kernel)))
	add("offsetof(struct snd_seq_port_info, flags)", 104, uint64(unsafe.Offsetof(pi.Flags)))
	add("offsetof(struct snd_seq_port_info, time_queue)", 108, uint64(unsafe.Offsetof(pi.TimeQueue)))
	add("offsetof(struct snd_seq_port_info, direction)", 109, uint64(unsafe.Offsetof(pi.Direction)))
	add("offsetof(struct snd_seq_port_info, ump_group)", 110, uint64(unsafe.Offsetof(pi.UMPGroup)))
	add("offsetof(struct snd_seq_port_info, reserved)", 111, uint64(unsafe.Offsetof(pi.Reserved)))

	add("sizeof(struct snd_seq_client_pool)", 88, uint64(unsafe.Sizeof(cp)))
	add("offsetof(struct snd_seq_client_pool, client)", 0, off(unsafe.Pointer(&cp.Client), unsafe.Pointer(&cp)))
	add("offsetof(struct snd_seq_client_pool, output_pool)", 4, off(unsafe.Pointer(&cp.OutputPool), unsafe.Pointer(&cp)))
	add("offsetof(struct snd_seq_client_pool, input_pool)", 8, off(unsafe.Pointer(&cp.InputPool), unsafe.Pointer(&cp)))
	add("offsetof(struct snd_seq_client_pool, output_room)", 12, off(unsafe.Pointer(&cp.OutputRoom), unsafe.Pointer(&cp)))
	add("offsetof(struct snd_seq_client_pool, output_free)", 16, off(unsafe.Pointer(&cp.OutputFree), unsafe.Pointer(&cp)))
	add("offsetof(struct snd_seq_client_pool, input_free)", 20, off(unsafe.Pointer(&cp.InputFree), unsafe.Pointer(&cp)))
	add("offsetof(struct snd_seq_client_pool, reserved)", 24, off(unsafe.Pointer(&cp.Reserved), unsafe.Pointer(&cp)))

	add("sizeof(struct snd_seq_query_subs)", 88, uint64(unsafe.Sizeof(qs)))
	add("offsetof(struct snd_seq_query_subs, root)", 0, uint64(unsafe.Offsetof(qs.Root)))
	add("offsetof(struct snd_seq_query_subs, type)", 4, uint64(unsafe.Offsetof(qs.Type)))
	add("offsetof(struct snd_seq_query_subs, index)", 8, uint64(unsafe.Offsetof(qs.Index)))
	add("offsetof(struct snd_seq_query_subs, num_subs)", 12, uint64(unsafe.Offsetof(qs.NumSubs)))
	add("offsetof(struct snd_seq_query_subs, addr)", 16, uint64(unsafe.Offsetof(qs.Addr)))
	add("offsetof(struct snd_seq_query_subs, queue)", 18, uint64(unsafe.Offsetof(qs.Queue)))
	add("offsetof(struct snd_seq_query_subs, flags)", 20, uint64(unsafe.Offsetof(qs.Flags)))
	add("offsetof(struct snd_seq_query_subs, reserved)", 24, uint64(unsafe.Offsetof(qs.Reserved)))

	var ps alsaPortSubscribe
	add("sizeof(struct snd_seq_port_subscribe)", 80, uint64(unsafe.Sizeof(ps)))
	add("offsetof(struct snd_seq_port_subscribe, dest)", 2, uint64(unsafe.Offsetof(ps.Dest)))
	add("offsetof(struct snd_seq_port_subscribe, voices)", 4, uint64(unsafe.Offsetof(ps.Voices)))
	add("offsetof(struct snd_seq_port_subscribe, flags)", 8, uint64(unsafe.Offsetof(ps.Flags)))
	add("offsetof(struct snd_seq_port_subscribe, queue)", 12, uint64(unsafe.Offsetof(ps.Queue)))
	add("offsetof(struct snd_seq_port_subscribe, reserved)", 16, uint64(unsafe.Offsetof(ps.Reserved)))
	add("SNDRV_SEQ_IOCTL_SUBSCRIBE_PORT", 0x40505330, uint64(alsaIoctlSubscribePort))
	add("SNDRV_SEQ_IOCTL_UNSUBSCRIBE_PORT", 0x40505331, uint64(alsaIoctlUnsubscribePort))
	add("KERNEL_CLIENT", 2, alsaClientKernel)

	add("SNDRV_SEQ_IOCTL_PVERSION", 0x80045300, alsaIoctlPVersion)
	add("SNDRV_SEQ_IOCTL_CLIENT_ID", 0x80045301, alsaIoctlClientID)
	add("SNDRV_SEQ_IOCTL_GET_CLIENT_INFO", 0xC0BC5310, uint64(alsaIoctlGetClientInfo))
	add("SNDRV_SEQ_IOCTL_SET_CLIENT_INFO", 0x40BC5311, uint64(alsaIoctlSetClientInfo))
	add("SNDRV_SEQ_IOCTL_CREATE_PORT", 0xC0A85320, uint64(alsaIoctlCreatePort))
	add("SNDRV_SEQ_IOCTL_GET_CLIENT_POOL", 0xC058534B, uint64(alsaIoctlGetClientPool))
	add("SNDRV_SEQ_IOCTL_SET_CLIENT_POOL", 0x4058534C, uint64(alsaIoctlSetClientPool))
	add("SNDRV_SEQ_IOCTL_QUERY_SUBS", 0xC058534F, uint64(alsaIoctlQuerySubs))
	add("SNDRV_SEQ_IOCTL_QUERY_NEXT_CLIENT", 0xC0BC5351, uint64(alsaIoctlQueryNextClient))
	add("SNDRV_SEQ_IOCTL_QUERY_NEXT_PORT", 0xC0A85352, uint64(alsaIoctlQueryNextPort))

	add("SNDRV_SEQ_ADDRESS_UNKNOWN", 253, alsaAddrUnknown)
	add("SNDRV_SEQ_ADDRESS_SUBSCRIBERS", 254, alsaAddrSubscribers)
	add("SNDRV_SEQ_QUEUE_DIRECT", 253, alsaQueueDirect)
	add("SNDRV_SEQ_EVENT_LENGTH_VARIABLE", 4, alsaEvLengthVariable)
	add("SNDRV_SEQ_EVENT_LENGTH_MASK", 12, alsaEvLengthMask)
	add("SNDRV_SEQ_QUERY_SUBS_READ", 0, alsaQuerySubsRead)
	add("SNDRV_SEQ_PORT_CAP_READ", 1, alsaCapRead)
	add("SNDRV_SEQ_PORT_CAP_WRITE", 2, alsaCapWrite)
	add("SNDRV_SEQ_PORT_CAP_SUBS_READ", 32, alsaCapSubsRead)
	add("SNDRV_SEQ_PORT_CAP_SUBS_WRITE", 64, alsaCapSubsWrite)
	add("SNDRV_SEQ_PORT_CAP_NO_EXPORT", 128, alsaCapNoExport)
	add("SNDRV_SEQ_PORT_TYPE_MIDI_GENERIC", 2, alsaTypeMIDIGeneric)
	add("SNDRV_SEQ_PORT_TYPE_SYNTH", 1024, alsaTypeSynth)
	add("SNDRV_SEQ_PORT_TYPE_APPLICATION", 1<<20, alsaTypeApplication)

	// Not in the public header: include/sound/seq_kernel.h and seq_clientmgr.c.
	add("", 0xC0000000, alsaExtMask)
	add("", 2000, alsaMaxInputPool)
	add("", 63, alsaMaxName)
	return f
}

func TestAlsaLayoutMatchesTheKernelHeader(t *testing.T) {
	for _, f := range alsaLayoutFacts() {
		if f.got != f.want {
			name := f.expr
			if name == "" {
				name = "(kernel-internal constant)"
			}
			t.Errorf("%s: kernel header says %#x, this package has %#x", name, f.want, f.got)
		}
	}
}

// The ioctl number is not just a table entry: it has to be what the formula gives
// for the structure as it is defined here, so changing a struct without changing
// the number (or the reverse) cannot go unnoticed.
func TestAlsaIoctlNumbersFollowTheStructSizes(t *testing.T) {
	ioc := func(dir, nr, size uintptr) uintptr { return dir<<30 | size<<16 | 'S'<<8 | nr }
	tests := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"GET_CLIENT_INFO", alsaIoctlGetClientInfo, ioc(3, 0x10, unsafe.Sizeof(alsaClientInfo{}))},
		{"SET_CLIENT_INFO", alsaIoctlSetClientInfo, ioc(1, 0x11, unsafe.Sizeof(alsaClientInfo{}))},
		{"CREATE_PORT", alsaIoctlCreatePort, ioc(3, 0x20, unsafe.Sizeof(alsaPortInfo{}))},
		{"GET_CLIENT_POOL", alsaIoctlGetClientPool, ioc(3, 0x4B, unsafe.Sizeof(alsaClientPool{}))},
		{"SET_CLIENT_POOL", alsaIoctlSetClientPool, ioc(1, 0x4C, unsafe.Sizeof(alsaClientPool{}))},
		{"QUERY_SUBS", alsaIoctlQuerySubs, ioc(3, 0x4F, unsafe.Sizeof(alsaQuerySubs{}))},
		{"QUERY_NEXT_CLIENT", alsaIoctlQueryNextClient, ioc(3, 0x51, unsafe.Sizeof(alsaClientInfo{}))},
		{"QUERY_NEXT_PORT", alsaIoctlQueryNextPort, ioc(3, 0x52, unsafe.Sizeof(alsaPortInfo{}))},
		{"SUBSCRIBE_PORT", alsaIoctlSubscribePort, ioc(1, 0x30, unsafe.Sizeof(alsaPortSubscribe{}))},
		{"UNSUBSCRIBE_PORT", alsaIoctlUnsubscribePort, ioc(1, 0x31, unsafe.Sizeof(alsaPortSubscribe{}))},
		{"PVERSION", alsaIoctlPVersion, ioc(2, 0x00, 4)},
		{"CLIENT_ID", alsaIoctlClientID, ioc(2, 0x01, 4)},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s = %#x, formula gives %#x", tt.name, tt.got, tt.want)
		}
	}
}

func TestAlsaNames(t *testing.T) {
	long := bytes.Repeat([]byte{'x'}, 63)
	tests := []struct{ name, in string }{
		{"empty", ""},
		{"ascii", "Digitakt"},
		{"utf-8 stays bytes", "M\xc3\xbcller \xf0\x9f\x8e\xb9"},
		{"trailing space is part of the name", "Name  "},
		{"63 bytes, the most there is", string(long)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var field [64]byte
			field[63] = 0xFF // must be overwritten: the field always ends in a NUL
			alsaSetName(&field, tt.in)
			if field[63] != 0 {
				t.Error("the last byte of the field is not NUL")
			}
			if got := alsaName(field); got != tt.in {
				t.Errorf("round trip: %q -> %q", tt.in, got)
			}
		})
	}
	// Stale bytes behind a shorter name must not survive.
	var field [64]byte
	alsaSetName(&field, "a much longer name")
	alsaSetName(&field, "short")
	if !bytes.Equal(field[5:], make([]byte, 59)) {
		t.Errorf("bytes left over after a shorter name: % x", field[5:])
	}
}

// alsaNative is the byte order the kernel reads our structures in.
var alsaNative = binary.NativeEndian

func TestAlsaAppendEvent(t *testing.T) {
	// A note on, channel 3, note 60, velocity 100, from port 2, written byte by
	// byte from the kernel's struct snd_seq_event: type 6, flags 0, tag 0, queue
	// 253 (direct), time 0, source {client 0, port 2}, dest {254 (subscribers),
	// 253}, then the union: channel, note, velocity, off velocity, duration.
	got := alsaAppendEvent(nil, 2, seqevent.Event{Type: seqevent.NoteOn, Channel: 3, Note: 60, Velocity: 100})
	want := []byte{
		6, 0, 0, 253, // type, flags, tag, queue
		0, 0, 0, 0, 0, 0, 0, 0, // time
		0, 2, // source
		254, 253, // dest
		3, 60, 100, 0, 0, 0, 0, 0, 0, 0, 0, 0, // data
	}
	if !bytes.Equal(got, want) {
		t.Errorf("note on:\n got  % x\n want % x", got, want)
	}

	// A controller carries param and value in the second and third word.
	got = alsaAppendEvent(nil, 0, seqevent.Event{Type: seqevent.Controller, Channel: 1, Param: 7, Value: -1})
	want = append([]byte{10, 0, 0, 253, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 254, 253, 1, 0, 0, 0}, alsaNative.AppendUint32(alsaNative.AppendUint32(nil, 7), 0xFFFFFFFF)...)
	if !bytes.Equal(got, want) {
		t.Errorf("controller:\n got  % x\n want % x", got, want)
	}

	// SysEx: type 130, flags LENGTH_VARIABLE (4), ext.len in the first word of the
	// union with the pointer half zero, and the payload right behind the header,
	// not padded.
	got = alsaAppendEvent([]byte{0xAA}, 1, seqevent.Event{Type: seqevent.SysEx, SysEx: []byte{0xF0, 1, 2, 0xF7}})
	want = []byte{0xAA, 130, 4, 0, 253, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 254, 253}
	want = alsaNative.AppendUint32(want, 4)
	want = append(want, 0, 0, 0, 0, 0, 0, 0, 0) // the pointer half of ext
	want = append(want, 0xF0, 1, 2, 0xF7)
	if !bytes.Equal(got, want) {
		t.Errorf("sysex:\n got  % x\n want % x", got, want)
	}
}

// alsaKernelRead builds what read(2) returns for the given events: fixed events as
// they are, variable ones padded to a multiple of 28.
func alsaKernelRead(evs ...[]byte) []byte {
	var out []byte
	for _, e := range evs {
		out = append(out, e...)
		if pad := len(e) % alsaEventSize; pad != 0 && e[1]&alsaEvLengthMask == alsaEvLengthVariable {
			out = append(out, make([]byte, alsaEventSize-pad)...)
		}
	}
	return out
}

func alsaVarEvent(typ uint8, payload []byte, lenBits uint32) []byte {
	h := make([]byte, alsaEventSize)
	h[0], h[1] = typ, alsaEvLengthVariable
	alsaNative.PutUint32(h[16:], uint32(len(payload))|lenBits)
	return append(h, payload...)
}

func alsaFixedEvent(typ uint8, data ...byte) []byte {
	h := make([]byte, alsaEventSize)
	h[0] = typ
	copy(h[16:], data)
	return h
}

// alsaFrom sets the sender of an event, bytes 12 and 13 of its header.
func alsaFrom(ev []byte, client, port uint8) []byte {
	ev[12], ev[13] = client, port
	return ev
}

func TestAlsaParseEvents(t *testing.T) {
	sysex100 := bytes.Repeat([]byte{0x55}, 100)
	buf := alsaKernelRead(
		alsaFixedEvent(6, 3, 60, 100),                     // note on
		alsaFixedEvent(66, 1, 2, 3, 4),                    // PORT_SUBSCRIBED: some event with no MIDI form
		alsaVarEvent(130, sysex100, 0),                    // 100 bytes: padded to 112 in the buffer
		alsaVarEvent(130, []byte{0xF7}, 0xC0000000),       // flag bits in the length are not part of it
		alsaVarEvent(130, nil, 0),                         // empty: no padding at all
		alsaFixedEvent(36),                                // clock
		alsaVarEvent(130, bytes.Repeat([]byte{1}, 28), 0), // exactly one cell: no padding
	)
	var got []seqevent.Event
	if err := alsaParseEvents(buf, func(_ alsaAddr, e seqevent.Event) {
		e.SysEx = append([]byte(nil), e.SysEx...)
		got = append(got, e)
	}); err != nil {
		t.Fatal(err)
	}
	want := []seqevent.Event{
		{Type: seqevent.NoteOn, Channel: 3, Note: 60, Velocity: 100},
		seqevent.FromUnion(66, [seqevent.UnionSize]byte{1, 2, 3, 4}),
		{Type: seqevent.SysEx, SysEx: sysex100},
		{Type: seqevent.SysEx, SysEx: []byte{0xF7}},
		{Type: seqevent.SysEx}, // empty
		{Type: seqevent.Clock},
		{Type: seqevent.SysEx, SysEx: bytes.Repeat([]byte{1}, 28)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// The sender of every event is reported, for fixed and for variable-length ones
// alike (SysEx continuation chunks can only be put together knowing it).
func TestAlsaParseEventsReportsTheSender(t *testing.T) {
	buf := alsaKernelRead(
		alsaFrom(alsaFixedEvent(6, 3, 60, 100), 130, 0),
		alsaFrom(alsaVarEvent(130, bytes.Repeat([]byte{0x55}, 100), 0), 131, 2),
		alsaFrom(alsaFixedEvent(36), 20, 1),
		alsaFrom(alsaVarEvent(130, []byte{0xF7}, 0), 190, 7),
	)
	var got []alsaAddr
	if err := alsaParseEvents(buf, func(src alsaAddr, _ seqevent.Event) { got = append(got, src) }); err != nil {
		t.Fatal(err)
	}
	want := []alsaAddr{{130, 0}, {131, 2}, {20, 1}, {190, 7}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("senders %v, want %v", got, want)
	}
}

func TestAlsaParseEventsTruncated(t *testing.T) {
	whole := alsaKernelRead(alsaFixedEvent(6, 1, 2, 3), alsaVarEvent(130, bytes.Repeat([]byte{9}, 50), 0), alsaFixedEvent(36))
	// Cut inside the second event's header, inside its payload and inside its padding.
	for _, cut := range []int{alsaEventSize + 10, alsaEventSize + alsaEventSize + 20, alsaEventSize + alsaEventSize + 55} {
		var n int
		err := alsaParseEvents(whole[:cut], func(alsaAddr, seqevent.Event) { n++ })
		if err == nil {
			t.Errorf("cut at %d: no error", cut)
		}
		if n != 1 {
			t.Errorf("cut at %d: %d events before the damage, want 1", cut, n)
		}
	}
	// A length that claims more than the buffer holds must not read out of bounds.
	evil := alsaVarEvent(130, nil, 0)
	alsaNative.PutUint32(evil[16:], 0x3FFFFFFF)
	if err := alsaParseEvents(evil, func(alsaAddr, seqevent.Event) { t.Error("event from a corrupt buffer") }); err == nil {
		t.Error("oversized length accepted")
	}
}

// What alsaAppendEvent writes, the kernel would deliver to a reader as the same
// event once it has padded it; so writing and reading agree on the layout.
func TestAlsaEventRoundTrip(t *testing.T) {
	evs := []seqevent.Event{
		{Type: seqevent.NoteOn, Channel: 15, Note: 127, Velocity: 1},
		{Type: seqevent.Controller, Channel: 2, Param: 74, Value: 127},
		{Type: seqevent.PitchBend, Channel: 1, Value: -8192},
		{Type: seqevent.PitchBend, Channel: 1, Value: 8191},
		{Type: seqevent.SongPos, Value: 16383},
		{Type: seqevent.Clock},
		{Type: seqevent.SysEx, SysEx: append(append([]byte{0xF0}, bytes.Repeat([]byte{0x2A}, 254)...), 0xF7)},
	}
	for _, ev := range evs {
		w := alsaAppendEvent(nil, 0, ev)
		var h []byte = w
		if ev.Type == seqevent.SysEx {
			// The reader's copy differs from the writer's only by the padding.
			h = alsaKernelRead(w)
		}
		var got []seqevent.Event
		if err := alsaParseEvents(h, func(_ alsaAddr, e seqevent.Event) { got = append(got, e) }); err != nil || len(got) != 1 {
			t.Fatalf("%+v: %v, %d events", ev, err, len(got))
		}
		if !reflect.DeepEqual(got[0], ev) {
			t.Errorf("wrote %+v, read back %+v", ev, got[0])
		}
	}
}
