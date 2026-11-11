package vport

import (
	"strings"
	"unicode/utf16"
)

// Name policy of the Windows (teVirtualMIDI) backend. It is portable and pure so
// that it can be tested exhaustively on any machine; the backend that applies it
// is in winport.go.
//
// Windows cannot always carry a name exactly, and the two ways it cannot are very
// different, so they are handled very differently:
//
//   - The driver refuses a handful of characters outright. There is no way to
//     create such a port, so the character is replaced (the least possible
//     change) and the caller is told, loudly.
//
//   - Windows' legacy MIDI API (WinMM: Chrome and Edge Web MIDI, most DAWs and
//     vendor tools) has room for only 31 UTF-16 code units per device name. The
//     driver is given the whole name regardless: applications that know the newer
//     Windows MIDI Services see it in full, and truncating it ourselves would
//     lose it for them too. The caller is only warned that WinMM applications
//     will see a shorter one.

const (
	// winForbiddenChars are the characters the teVirtualMIDI SDK documents as
	// off-limit in a port name: backslash, slash, '<', '>', double quote, colon,
	// '|', '?' and '*'. The SDK PDF's glyph for the double quote could not be
	// decoded when the list was researched; it is taken from the list of
	// characters Windows forbids in file names. If a test on a real machine shows
	// the driver accepts it, remove it here (and from the tests): the Bonjour name
	// is then carried unchanged. All are ASCII, which lets winEffectiveName work
	// byte by byte and leave every other byte of the name untouched, whatever it is.
	winForbiddenChars = `\/<>":|?*`

	// winReplacement stands in for each forbidden character.
	winReplacement = '-'

	// winLegacyUnits is how many UTF-16 code units of a device name WinMM keeps
	// (MIDIINCAPS.szPname is WCHAR[32], one of them the terminator).
	winLegacyUnits = 31
)

// winName is a requested port name with everything this backend needs to know
// about how Windows will treat it.
type winName struct {
	// Requested is the name the caller asked for, byte for byte.
	Requested string
	// Effective is what is handed to the driver: Requested with each forbidden
	// character replaced, and otherwise untouched. It is never shortened,
	// normalised or re-cased.
	Effective string
	// Replaced lists the distinct forbidden characters that were replaced, in
	// order of first appearance. Empty when Effective == Requested.
	Replaced string
	// Units is the length of Effective in UTF-16 code units (a character outside
	// the Basic Multilingual Plane, such as an emoji, counts as two).
	Units int
	// Legacy is what WinMM applications will show for Effective: its first 31
	// code units. A surrogate pair cut in half decodes to U+FFFD; what WinMM does
	// at that point is unknown, this is only a faithful rendering for logs.
	Legacy string
}

// winEffectiveName applies the name policy to name. It never fails and never
// panics, whatever bytes it is given (callers validate with CheckName first).
func winEffectiveName(name string) winName {
	n := winName{Requested: name, Effective: name}
	if strings.ContainsAny(name, winForbiddenChars) {
		// Byte-wise on purpose: UTF-8 never uses an ASCII byte inside a
		// multi-byte sequence, so this changes the forbidden characters and
		// nothing else, even in a string that is not valid UTF-8.
		b := []byte(name)
		for i, c := range b {
			if c < 0x80 && strings.IndexByte(winForbiddenChars, c) >= 0 {
				if !strings.ContainsRune(n.Replaced, rune(c)) {
					n.Replaced += string(rune(c))
				}
				b[i] = winReplacement
			}
		}
		n.Effective = string(b)
	}

	units := utf16.Encode([]rune(n.Effective))
	n.Units = len(units)
	if len(units) > winLegacyUnits {
		units = units[:winLegacyUnits]
	}
	n.Legacy = string(utf16.Decode(units))
	return n
}

// Altered reports whether Effective differs from Requested.
func (n winName) Altered() bool { return n.Effective != n.Requested }

// LegacyTruncated reports whether WinMM applications will see less than the
// whole name.
func (n winName) LegacyTruncated() bool { return n.Units > winLegacyUnits }

// winConflict says how two port names can get in each other's way.
type winConflict int

const (
	// winNoConflict: the names are distinguishable everywhere.
	winNoConflict winConflict = iota
	// winSameLegacy: the driver sees two different names, but WinMM applications
	// see the same one for both. Neither can be told from the other there.
	winSameLegacy
	// winSameEffective: the driver is given one and the same name twice. Names are
	// unique system-wide, so the second port cannot be created. When the requested
	// names differ, the replacement of forbidden characters made them equal.
	winSameEffective
)

// winCompare reports how a and b conflict, if they do.
func winCompare(a, b winName) winConflict {
	switch {
	case a.Effective == b.Effective:
		return winSameEffective
	case a.Legacy == b.Legacy:
		return winSameLegacy
	}
	return winNoConflict
}
