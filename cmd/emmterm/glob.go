package main

import "strings"

// matchGlob reports whether s matches pattern, case-insensitively. Only two
// wildcards exist: * (any run of characters, including none and including "/")
// and ? (exactly one character). Everything else, brackets and parentheses and
// slashes included, matches itself, because real device names contain all of
// them ("L6 L6 MIDI I/O Port", "Roland JV-1080 (2)") and path.Match would
// refuse a slash for *.
func matchGlob(pattern, s string) bool {
	p, t := []rune(strings.ToLower(pattern)), []rune(strings.ToLower(s))
	pi, ti := 0, 0
	star, mark := -1, 0
	for ti < len(t) {
		switch {
		case pi < len(p) && p[pi] == '*':
			star, mark = pi, ti
			pi++
		case pi < len(p) && (p[pi] == '?' || p[pi] == t[ti]):
			pi++
			ti++
		case star >= 0:
			pi = star + 1
			mark++
			ti = mark
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}
