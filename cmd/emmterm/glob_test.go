package main

import "testing"

func TestMatchGlob(t *testing.T) {
	cases := []struct {
		pattern, s string
		want       bool
	}{
		{"*", "anything at all", true},
		{"*", "", true},
		{"", "", true},
		{"", "x", false},
		{"Digitakt", "Digitakt", true},
		{"digitakt", "DIGITAKT", true}, // case-insensitive
		{"Digitakt", "Digitakt MIDI 1", false},
		{"Digitakt*", "Digitakt MIDI 1", true},
		{"*MIDI 1", "Digitakt MIDI 1", true},
		{"L6*", "L6 L6 MIDI I/O Port", true}, // * must cross a slash
		{"*I/O*", "L6 L6 MIDI I/O Port", true},
		{"emm-?", "emm-2", true},
		{"emm-?", "emm-22", false},
		{"emm-?", "emm-", false},
		{"a*b*c", "aXXbYYc", true},
		{"a*b*c", "aXXbYY", false},
		{"a*a*a", "aaa", true},
		{"*abc", "xxabxabc", true}, // needs backtracking
		{"Roland JV-1080 (2)", "Roland JV-1080 (2)", true},
		{"[ab]", "a", false}, // no character classes: brackets are literal
		{"[ab]", "[ab]", true},
		{"M\xc3\xbcller*", "M\xc3\xbcller Synth", true}, // non-ASCII
		{"?", "\xf0\x9f\x8e\xb9", true},                 // ? is one character, not one byte
	}
	for _, c := range cases {
		if got := matchGlob(c.pattern, c.s); got != c.want {
			t.Errorf("matchGlob(%q, %q) = %v, want %v", c.pattern, c.s, got, c.want)
		}
	}
}
