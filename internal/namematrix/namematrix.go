// Package namematrix holds the port names every hop of the bridge must carry
// byte for byte: Bonjour instance name -> engine -> virtual MIDI port name.
//
// It exists so the discovery tests, the virtual-port tests and any future
// platform implementation are all held to the same list. The list is a set of
// names that have actually broken naive implementations: a pure-Go mDNS library
// turned "Müller" into "M195188ller" (DNS decimal escapes with the backslash
// stripped) and "back\slash" into "backslash"; Unicode normalisation would turn
// the NFD entry into the NFC one.
//
// Non-ASCII entries are written as byte escapes on purpose: a literal combining
// character in source is silently normalised by some editors and tools.
package namematrix

import "strings"

// Names must all survive verbatim. Every entry is valid UTF-8 of at most 63
// bytes (the DNS-SD instance name limit), and all are distinct.
var Names = []string{
	"Digitakt",
	"Elektron Digitakt",
	"Digitakt MIDI 1",
	"Prophet 6.1",
	"Roland JV-1080 (2)",
	"Moog Sub 37 #2",
	"M\xc3\xbcller Synth",                // u-umlaut, precomposed (NFC)
	"Mu\xcc\x88ller Synth NFD",           // u + combining diaeresis (NFD): must not be normalised
	"Esben\xe2\x80\x99s Mainframe",       // typographic apostrophe, as in "Esben’s MacBook Pro"
	"Synth \xf0\x9f\x8e\xb9 Keys",        // emoji outside the BMP
	"back\\slash",                        // backslash: DNS escape character
	"quote\"d",                           // double quote
	"dot.in.name",                        // dot: DNS label separator
	"Test I/O Port",                      // slash, like real ALSA port names
	"a",                                  // shortest
	strings.Repeat("x", 63),              // DNS-SD instance name limit, ASCII
	strings.Repeat("\xc3\xa9", 31) + "a", // 63 bytes made of 2-byte characters
	"MiniDexed (Pi Zero 2 W)",
}
