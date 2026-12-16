// Package hostmidi reads and writes the MIDI ports of a hardware device that is
// plugged into this computer, as the operating system presents them: here the
// USB-MIDI interface of Esben's MIDI Server, whose jacks each carry the name of
// the instrument forwarded through them.
//
// Only macOS (CoreMIDI) is implemented. CoreMIDI shows every jack of a USB-MIDI
// device as one entity of that device, with a source and/or a destination named
// after the jack's string descriptor. Other platforms return ErrUnsupported.
package hostmidi

import "errors"

// ErrUnsupported is returned by New on platforms that have no implementation.
var ErrUnsupported = errors.New("hostmidi: not supported on this platform")

// Jack is one port of the device: a source (MIDI from the device), a
// destination (MIDI to the device), or both. A zero Source or Dest means the
// jack has no such side. The refs are the system's own handles; they are only
// meaningful to the System that listed them.
type Jack struct {
	Name   string // the jack's own name, e.g. "JT MINI"
	Source uint32
	Dest   uint32
}

// Link is an open jack.
type Link interface {
	// Send passes MIDI bytes (whole messages or SysEx fragments, in order) to the
	// jack's destination. A jack without a destination drops them.
	Send(b []byte) error
	// Close stops receiving and releases the link. Safe to call more than once.
	Close() error
}

// System is the computer's MIDI setup, seen through one client.
type System interface {
	// List returns the online jacks of every device whose name equals device
	// (letter case ignored), in the system's order.
	List(device string) ([]Jack, error)
	// Changes signals (coalesced) that the MIDI setup changed: devices or
	// endpoints added, removed, renamed, or going offline.
	Changes() <-chan struct{}
	// Open starts delivering what the jack's source sends to recv (from a
	// single goroutine, in order; recv may block briefly) and returns a Link for
	// sending to its destination.
	Open(j Jack, recv func(b []byte)) (Link, error)
	// DeviceNames lists the names of every MIDI device the system knows, online
	// or not (for diagnostics: a --device that matches nothing).
	DeviceNames() []string
	Close() error
}
