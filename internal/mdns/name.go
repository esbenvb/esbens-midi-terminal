package mdns

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// name is a DNS name held as its list of raw labels. A label is arbitrary
// bytes (kept in a Go string so names can be compared and used as map keys);
// it is never escaped, split on dots, or normalised. That is the whole point of
// this package: a DNS-SD instance label may contain dots ("Prophet 6.1"),
// backslashes, quotes and any UTF-8, and libraries that round-trip names through
// presentation strings corrupt exactly those.
type name []string

// maxLabel is the longest label DNS can carry.
const maxLabel = 63

// maxName is the longest name, counting the length octets and the root, as it
// is on the wire without compression (RFC 1035 section 2.3.4).
const maxName = 255

// svcLabels are the labels after the instance label of every service this
// package browses for: _apple-midi._udp.local.
var svcLabels = name{"_apple-midi", "_udp", "local"}

// foldByte lowercases ASCII letters only. RFC 6762 section 16: names are
// compared case-insensitively for the ASCII letters A-Z and byte-exactly for
// everything else, so "Ü" and "ü" are different names.
func foldByte(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

// foldString returns s with ASCII upper case folded to lower case.
func foldString(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; 'A' <= c && c <= 'Z' {
			b := []byte(s)
			for ; i < len(b); i++ {
				b[i] = foldByte(b[i])
			}
			return string(b)
		}
	}
	return s
}

// asciiEqual compares two labels under RFC 6762 section 16.
func asciiEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if foldByte(a[i]) != foldByte(b[i]) {
			return false
		}
	}
	return true
}

// key returns a string that is equal for two names exactly when the names are
// equal under RFC 6762 section 16. Labels are length-prefixed, so the key never
// depends on where a dot would be: {"a.b"} and {"a","b"} differ.
func (n name) key() string {
	var b strings.Builder
	for _, l := range n {
		b.WriteByte(byte(len(l)))
		for i := 0; i < len(l); i++ {
			b.WriteByte(foldByte(l[i]))
		}
	}
	return b.String()
}

// equal reports whether two names are the same name.
func (n name) equal(o name) bool {
	if len(n) != len(o) {
		return false
	}
	for i := range n {
		if !asciiEqual(n[i], o[i]) {
			return false
		}
	}
	return true
}

// hasSuffix reports whether the last labels of n are suffix.
func (n name) hasSuffix(suffix name) bool {
	if len(n) < len(suffix) {
		return false
	}
	return n[len(n)-len(suffix):].equal(suffix)
}

// wireLen is the length of the name on the wire without compression.
func (n name) wireLen() int {
	t := 1
	for _, l := range n {
		t += 1 + len(l)
	}
	return t
}

// String renders the name for logs and for Instance.Host: labels joined with
// dots and a trailing dot, with '.' and '\' inside a label escaped as RFC 6763
// section 4.3 requires. Bytes that are not printable ASCII or valid UTF-8 are
// written as \DDD, so a mangled name is visible as such. The result is for
// people; nothing in this package parses it back.
func (n name) String() string {
	if len(n) == 0 {
		return "."
	}
	var b strings.Builder
	for _, l := range n {
		b.WriteString(escapeLabel(l))
		b.WriteByte('.')
	}
	return b.String()
}

// escapeLabel escapes one label for presentation.
func escapeLabel(l string) string {
	var b strings.Builder
	for i := 0; i < len(l); {
		c := l[i]
		switch {
		case c == '.' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
			i++
		case c < 0x20 || c == 0x7f:
			b.WriteString(decimalEscape(c))
			i++
		case c < 0x80:
			b.WriteByte(c)
			i++
		default:
			// Keep well-formed UTF-8 sequences, escape stray bytes.
			if r, size := utf8.DecodeRuneInString(l[i:]); r == utf8.RuneError && size == 1 {
				b.WriteString(decimalEscape(c))
				i++
			} else {
				b.WriteString(l[i : i+size])
				i += size
			}
		}
	}
	return b.String()
}

func decimalEscape(c byte) string {
	s := strconv.Itoa(int(c))
	return `\` + strings.Repeat("0", 3-len(s)) + s
}

// instanceLabel returns the instance label of n when n is exactly
// <instance>._apple-midi._udp.local.
func instanceLabel(n name) (string, bool) {
	if len(n) == len(svcLabels)+1 && n[1:].equal(svcLabels) {
		return n[0], true
	}
	return "", false
}

// instanceName builds <label>._apple-midi._udp.local. from a raw label.
func instanceName(label string) name {
	n := make(name, 0, len(svcLabels)+1)
	n = append(n, label)
	return append(n, svcLabels...)
}
