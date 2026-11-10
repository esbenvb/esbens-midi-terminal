// Package vport creates virtual MIDI port pairs that other applications on this
// machine see as ordinary MIDI devices, under a name we choose exactly.
//
// A "port" here is one source plus one destination that share a name, the way a
// software synth or a hardware interface presents itself: apps read from the
// source and write to the destination. Everything platform specific lives
// behind Backend; the engine never sees CoreMIDI, ALSA or Windows MIDI Services.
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

// Stats are per-port counters.
type Stats struct {
	// RxDropped counts chunks from applications that were discarded because the
	// receive handler could not keep up (or none was set).
	RxDropped uint64
	// SourceUID and DestinationUID are the CoreMIDI-style unique IDs of the two
	// endpoints (0 if the platform has no such concept).
	SourceUID, DestinationUID int32
}

// Backend creates ports.
type Backend interface {
	// Create makes a port named exactly name. The name is used verbatim for both
	// the source and the destination: no prefix, suffix, trimming or Unicode
	// normalisation.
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
