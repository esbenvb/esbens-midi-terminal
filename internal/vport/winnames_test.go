package vport

import (
	"strings"
	"testing"
	"unicode/utf8"

	"emmterm/internal/namematrix"
)

// winTestUnits counts UTF-16 code units without using package utf16, as an
// independent check of winName.Units: a character above U+FFFF takes two.
func winTestUnits(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r >= 0x10000 {
			n++
		}
	}
	return n
}

func TestWinEffectiveName(t *testing.T) {
	long63 := strings.Repeat("x", 63)
	tests := []struct {
		name         string
		in           string
		wantEff      string
		wantReplaced string
		wantUnits    int
		wantLegacy   string
	}{
		{"plain", "Digitakt", "Digitakt", "", 8, "Digitakt"},
		{"spaces and punctuation are fine", "Roland JV-1080 (2)", "Roland JV-1080 (2)", "", 18, "Roland JV-1080 (2)"},
		{"dot and hash are fine", "Moog Sub 37 #2.x", "Moog Sub 37 #2.x", "", 16, "Moog Sub 37 #2.x"},
		{"backslash", `back\slash`, "back-slash", `\`, 10, "back-slash"},
		{"slash", "Test I/O Port", "Test I-O Port", "/", 13, "Test I-O Port"},
		{"less than", "a<b", "a-b", "<", 3, "a-b"},
		{"greater than", "a>b", "a-b", ">", 3, "a-b"},
		{"double quote", `quote"d`, "quote-d", `"`, 7, "quote-d"},
		{"colon", "a:b", "a-b", ":", 3, "a-b"},
		{"bar", "a|b", "a-b", "|", 3, "a-b"},
		{"question mark", "a?b", "a-b", "?", 3, "a-b"},
		{"asterisk", "a*b", "a-b", "*", 3, "a-b"},
		{"every forbidden character", `\/<>":|?*`, "---------", `\/<>":|?*`, 9, "---------"},
		{"repeats are replaced each time, listed once", "a//b//c", "a--b--c", "/", 7, "a--b--c"},
		{"only forbidden characters are touched", "Müller/Synth", "Müller-Synth", "/", 12, "Müller-Synth"},
		{"a single dash is not a forbidden character", "a-b", "a-b", "", 3, "a-b"},
		{"exactly 31 units: nothing to warn about", strings.Repeat("y", 31), strings.Repeat("y", 31), "", 31, strings.Repeat("y", 31)},
		{"32 units: legacy apps lose one", strings.Repeat("y", 32), strings.Repeat("y", 32), "", 32, strings.Repeat("y", 31)},
		{"63 units", long63, long63, "", 63, strings.Repeat("x", 31)},
		{"cut and replaced", strings.Repeat("z", 30) + "/tail", strings.Repeat("z", 30) + "-tail", "/", 35, strings.Repeat("z", 30) + "-"},
		// An emoji is a surrogate pair: two units.
		{"emoji counts as two units", "Synth \U0001F3B9 Keys", "Synth \U0001F3B9 Keys", "", 13, "Synth \U0001F3B9 Keys"},
		{"31 units ending in an emoji", strings.Repeat("a", 29) + "\U0001F3B9", strings.Repeat("a", 29) + "\U0001F3B9", "", 31, strings.Repeat("a", 29) + "\U0001F3B9"},
		{"emoji cut in half by the 31 unit limit", strings.Repeat("a", 30) + "\U0001F3B9", strings.Repeat("a", 30) + "\U0001F3B9", "", 32, strings.Repeat("a", 30) + "�"},
		{"emoji after the limit is all cut", strings.Repeat("a", 31) + "\U0001F3B9", strings.Repeat("a", 31) + "\U0001F3B9", "", 33, strings.Repeat("a", 31)},
		{"eight emoji: 16 units", strings.Repeat("\U0001F3B9", 8), strings.Repeat("\U0001F3B9", 8), "", 16, strings.Repeat("\U0001F3B9", 8)},
		{"sixteen emoji: 32 units, 15 and a half survive", strings.Repeat("\U0001F3B9", 16), strings.Repeat("\U0001F3B9", 16), "", 32,
			strings.Repeat("\U0001F3B9", 15) + "�"},
		// Decomposed text: base letter plus combining mark are two units and must
		// not be composed.
		{"NFC umlaut is one unit", "Müller", "Müller", "", 6, "Müller"},
		{"NFD umlaut stays two units and is not composed", "Müller", "Müller", "", 7, "Müller"},
		{"two byte characters", strings.Repeat("é", 31) + "a", strings.Repeat("é", 31) + "a", "", 32, strings.Repeat("é", 31)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			n := winEffectiveName(tc.in)
			if n.Requested != tc.in {
				t.Errorf("Requested = %q, want the input %q", n.Requested, tc.in)
			}
			if n.Effective != tc.wantEff {
				t.Errorf("Effective = %q, want %q", n.Effective, tc.wantEff)
			}
			if n.Replaced != tc.wantReplaced {
				t.Errorf("Replaced = %q, want %q", n.Replaced, tc.wantReplaced)
			}
			if n.Units != tc.wantUnits {
				t.Errorf("Units = %d, want %d", n.Units, tc.wantUnits)
			}
			if n.Legacy != tc.wantLegacy {
				t.Errorf("Legacy = %q, want %q", n.Legacy, tc.wantLegacy)
			}
			if got, want := n.Altered(), tc.wantEff != tc.in; got != want {
				t.Errorf("Altered() = %v, want %v", got, want)
			}
			if got, want := n.LegacyTruncated(), tc.wantUnits > 31; got != want {
				t.Errorf("LegacyTruncated() = %v, want %v", got, want)
			}
		})
	}
}

// Every name that every hop of the bridge must carry verbatim is run through the
// policy. Names without a forbidden character must come out byte for byte; the
// others may change only at those characters.
func TestWinEffectiveNameMatrix(t *testing.T) {
	for _, in := range namematrix.Names {
		n := winEffectiveName(in)
		if !strings.ContainsAny(in, winForbiddenChars) {
			if n.Effective != in {
				t.Errorf("%q (% x) was changed to %q (% x) although it has no forbidden character", in, in, n.Effective, n.Effective)
			}
			if n.Replaced != "" || n.Altered() {
				t.Errorf("%q reported as altered: replaced=%q", in, n.Replaced)
			}
		} else {
			if len(n.Effective) != len(in) {
				t.Fatalf("%q became %q: replacement must not change the length", in, n.Effective)
			}
			for i := 0; i < len(in); i++ {
				if in[i] == n.Effective[i] {
					continue
				}
				if strings.IndexByte(winForbiddenChars, in[i]) < 0 || n.Effective[i] != '-' {
					t.Errorf("%q became %q: byte %d changed from %q to %q", in, n.Effective, i, in[i], n.Effective[i])
				}
			}
			if strings.ContainsAny(n.Effective, winForbiddenChars) {
				t.Errorf("%q still has a forbidden character: %q", in, n.Effective)
			}
		}
		if !utf8.ValidString(n.Effective) {
			t.Errorf("%q became invalid UTF-8: % x", in, n.Effective)
		}
		if want := winTestUnits(n.Effective); n.Units != want {
			t.Errorf("%q: Units = %d, want %d", in, n.Units, want)
		}
		if n.Units <= winLegacyUnits && n.Legacy != n.Effective {
			t.Errorf("%q fits 31 units but Legacy = %q, want the whole name", in, n.Legacy)
		}
		if n.Units > winLegacyUnits && (winTestUnits(n.Legacy) > winLegacyUnits || !strings.HasPrefix(n.Effective, n.Legacy)) {
			t.Errorf("%q: Legacy = %q is not a prefix of at most 31 units of %q", in, n.Legacy, n.Effective)
		}
	}

	// The cases the matrix was written for.
	want := map[string]struct {
		eff       string
		truncated bool
	}{
		"back\\slash":                 {"back-slash", false},
		"quote\"d":                    {"quote-d", false},
		"Test I/O Port":               {"Test I-O Port", false},
		"Müller Synth NFD":           {"Müller Synth NFD", false},
		"Müller Synth":                {"Müller Synth", false},
		"Synth \U0001F3B9 Keys":       {"Synth \U0001F3B9 Keys", false},
		strings.Repeat("x", 63):       {strings.Repeat("x", 63), true},
		strings.Repeat("é", 31) + "a": {strings.Repeat("é", 31) + "a", true},
	}
	for in, w := range want {
		n := winEffectiveName(in)
		if n.Effective != w.eff || n.LegacyTruncated() != w.truncated {
			t.Errorf("%q: Effective=%q truncated=%v, want %q and %v", in, n.Effective, n.LegacyTruncated(), w.eff, w.truncated)
		}
	}
}

// The matrix must stay free of conflicts under the policy, or ports for two of
// its names could not both exist: this guards both the matrix and the policy.
func TestWinMatrixHasNoConflicts(t *testing.T) {
	var names []winName
	for _, in := range namematrix.Names {
		names = append(names, winEffectiveName(in))
	}
	for i := range names {
		for j := i + 1; j < len(names); j++ {
			if c := winCompare(names[i], names[j]); c != winNoConflict {
				t.Errorf("%q and %q conflict (%d)", names[i].Requested, names[j].Requested, c)
			}
		}
	}
}

func TestWinCompare(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		want winConflict
	}{
		{"different names", "Digitakt", "Digitone", winNoConflict},
		{"identical names", "Digitakt", "Digitakt", winSameEffective},
		{"names that differ only in a forbidden character", "a/b", "a-b", winSameEffective},
		{"two different forbidden characters", "a/b", "a|b", winSameEffective},
		{"long names that differ after unit 31", strings.Repeat("p", 31) + "1", strings.Repeat("p", 31) + "2", winSameLegacy},
		{"long names that differ within 31 units", strings.Repeat("p", 30) + "1" + "tail", strings.Repeat("p", 30) + "2" + "tail", winNoConflict},
		{"a long name and its own 31 unit prefix", strings.Repeat("p", 40), strings.Repeat("p", 31), winSameLegacy},
		{"cut and replaced meet", strings.Repeat("p", 30) + "/q", strings.Repeat("p", 30) + "-r", winSameLegacy},
		{"emoji names cut mid pair meet", strings.Repeat("a", 30) + "\U0001F3B9" + "X", strings.Repeat("a", 30) + "\U0001F3B9" + "Y", winSameLegacy},
		{"emoji names cut at a boundary differ", strings.Repeat("a", 29) + "\U0001F3B9" + "X", strings.Repeat("a", 29) + "\U0001F3B8" + "Y", winNoConflict},
		{"case is a difference", "synth", "Synth", winNoConflict},
		{"NFC and NFD are different names", "Müller", "Müller", winNoConflict},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, b := winEffectiveName(tc.a), winEffectiveName(tc.b)
			if got := winCompare(a, b); got != tc.want {
				t.Errorf("winCompare(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
			}
			if got := winCompare(b, a); got != tc.want {
				t.Errorf("winCompare(%q, %q) = %d, want %d (must be symmetric)", tc.b, tc.a, got, tc.want)
			}
		})
	}
}

// Invalid UTF-8 never reaches the policy (CheckName refuses it first), but it
// must not panic or be rewritten if it does.
func TestWinEffectiveNameKeepsInvalidBytes(t *testing.T) {
	in := "bad\xff/\xc3(name"
	n := winEffectiveName(in)
	if want := "bad\xff-\xc3(name"; n.Effective != want {
		t.Errorf("Effective = % x, want % x", n.Effective, want)
	}
}
