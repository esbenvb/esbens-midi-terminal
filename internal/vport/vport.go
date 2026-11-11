// Package vport creates virtual MIDI port pairs that other applications on this
// machine see as ordinary MIDI devices, under a name we choose exactly.
//
// A "port" here is one source plus one destination that share a name, the way a
// software synth or a hardware interface presents itself: apps read from the
// source and write to the destination. Everything platform specific lives
// behind Backend; the engine never sees CoreMIDI, ALSA or teVirtualMIDI.
package vport

import (
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"unicode/utf8"
)

// ErrUnsupported is returned by NewBackend on platforms that have no backend yet.
var ErrUnsupported = errors.New("vport: virtual MIDI ports are not supported on this platform")

// ErrDuplicate is returned by Create when a port of that name already exists.
var ErrDuplicate = errors.New("vport: a port with that name already exists")

// Port is one virtual source/destination pair.
type Port interface {
	// Name is the exact name the port was created with.
	Name() string

	// Emit sends MIDI bytes out of the port's source, so applications that have
	// opened the port as an input receive them. Whole messages or SysEx
	// fragments, in order. Safe for one goroutine at a time.
	Emit(b []byte) error

	// OnReceive sets the function that gets bytes applications send to the
	// port's destination. fn is called from a single goroutine, in order, and
	// may block briefly (that is back-pressure, not a deadlock). Bytes that
	// arrive before OnReceive is set are discarded.
	OnReceive(fn func(b []byte))

	// Stats reports counters since creation.
	Stats() Stats

	// Close removes the port. Safe to call more than once.
	Close() error
}

// Liveness is an optional interface of a Port, found by a type assertion. A port
// implements it when the OS side of it can die without anyone closing it: the
// driver is unloaded or updated, /dev/snd/seq goes away, the reader that feeds
// OnReceive gave up. The engine then closes the port and creates a new one
// (retrying with a pause while that fails), so that the device comes back by
// itself; a port that does not implement it is trusted to stay alive.
//
// Done is closed when the port has died; Err says why (nil while it is alive).
// A port that was closed on purpose need not close Done, and Err need not stay
// set after Close.
type Liveness interface {
	Done() <-chan struct{}
	Err() error
}

// Stats are per-port counters.
type Stats struct {
	// RxDropped counts what applications sent to the port that did not reach the
	// receive handler (OnReceive). The unit and the causes differ by platform, so
	// it is a health indicator, not a message count, and it is not comparable
	// between platforms:
	//   - everywhere: a chunk or message dropped because the handler could not
	//     keep up (the queue towards it stayed full), or because none was set;
	//   - Linux: also SysEx dropped as incomplete (idle for 5 s, over 1 MiB,
	//     abandoned by a new F0 or by a message of the sender's own, cut by an
	//     overflow of the kernel's receive FIFO, or dropped to stay within the
	//     memory bound for unfinished SysEx), plus one per FIFO overflow and one
	//     per malformed read. A message lost after it has started is counted when
	//     it is given up. If its sender goes on with it, the late continuation
	//     arrives without an F0 and is counted once more, as one orphan however
	//     many chunks follow, so one lost dump can add 2 (the rest of a message
	//     that outgrew 1 MiB is swallowed without being counted again);
	//   - Windows: also a command dropped because the queue towards the handler
	//     (8192 commands or 16 MiB) was full for too long.
	// What is lost further along, on the network side, is not counted here (the
	// engine adds its own failures to the Status it reports).
	RxDropped uint64
	// SourceUID and DestinationUID are the CoreMIDI-style unique IDs of the two
	// endpoints (0 if the platform has no such concept).
	SourceUID, DestinationUID int32
}

// Backend creates ports.
type Backend interface {
	// Create makes a port named exactly name. The name is used verbatim for both
	// the source and the destination: no prefix, suffix, trimming or Unicode
	// normalisation. The engine makes one Create call at a time (it keeps the
	// queue itself, so that it can call off a Create that is no longer wanted
	// before it starts), while Close calls of other ports may run alongside.
	Create(name string) (Port, error)
	Close() error
}

// Endpoint describes one MIDI source or destination known to the system, as the
// system itself reports it (used to verify what other applications will see).
type Endpoint struct {
	Kind        string // "source" or "destination"
	Name        string
	DisplayName string
	UniqueID    int32
}

// CheckName reports whether name can be used as a port name.
func CheckName(name string) error {
	switch {
	case name == "":
		return errors.New("vport: empty port name")
	case !utf8.ValidString(name):
		return fmt.Errorf("vport: port name %q is not valid UTF-8", name)
	case strings.ContainsRune(name, 0):
		return errors.New("vport: port name contains a NUL byte")
	}
	return nil
}

// StableUID derives a positive, deterministic 31-bit ID from a port name, so a
// port keeps the same identity every time it is created (applications that
// store a reference to the port by ID, such as DAW projects, then find it again
// after a restart). role distinguishes the source from the destination and
// attempt lets a caller step to the next candidate after a collision.
func StableUID(name, role string, attempt int) int32 {
	h := fnv.New32a()
	h.Write([]byte(name))
	h.Write([]byte{0})
	h.Write([]byte(role))
	v := int64(h.Sum32()&0x7fffffff) + int64(attempt)
	v = v%0x7ffffffe + 1 // 1 … 0x7ffffffe, never 0 and never negative
	return int32(v)
}
