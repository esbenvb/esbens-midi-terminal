package namematrix

import (
	"testing"
	"unicode/utf8"
)

// The matrix is only useful if it holds what it claims to hold.
func TestMatrixIsWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for _, n := range Names {
		if !utf8.ValidString(n) {
			t.Errorf("%q is not valid UTF-8", n)
		}
		if len(n) == 0 || len(n) > 63 {
			t.Errorf("%q has %d bytes, want 1..63", n, len(n))
		}
		if seen[n] {
			t.Errorf("%q appears twice", n)
		}
		seen[n] = true
	}
	// Guard the two entries that exist to catch normalisation.
	if !seen["Müller Synth"] || !seen["Müller Synth NFD"] {
		t.Error("NFC and NFD entries must both be present")
	}
	if len("Müller Synth NFD") == len("Müller Synth NFD") {
		t.Error("NFD entry is not actually decomposed")
	}
}
