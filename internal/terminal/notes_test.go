package terminal

import (
	"bytes"
	"testing"
)

func TestHeldNotesFollowTheStreamLikeAReceiver(t *testing.T) {
	cases := []struct {
		name   string
		stream [][]byte // chunks as handed to Emit
		want   []byte   // Note Offs, by channel then note
	}{
		{"nothing played", nil, nil},
		{"a note on", [][]byte{{0x90, 60, 100}}, []byte{0x80, 60, 0}},
		{"on then off", [][]byte{{0x90, 60, 100, 0x80, 60, 64}}, nil},
		{"on then on with velocity 0", [][]byte{{0x90, 60, 100}, {0x90, 60, 0}}, nil},
		{"running status", [][]byte{{0x92, 64, 100, 62, 100, 60, 0}}, []byte{0x82, 62, 0, 0x82, 64, 0}},
		{"running status across chunks", [][]byte{{0x91, 64, 100}, {62, 100}}, []byte{0x81, 62, 0, 0x81, 64, 0}},
		{"a message split across chunks", [][]byte{{0x90, 60}, {100}}, []byte{0x80, 60, 0}},
		{"realtime inside a message", [][]byte{{0x93, 0xF8, 65, 0xFE, 100}}, []byte{0x83, 65, 0}},
		{"realtime between running-status messages", [][]byte{{0x90, 60, 100, 0xF8, 61, 100}}, []byte{0x80, 60, 0, 0x80, 61, 0}},
		{"sysex data that looks like notes", [][]byte{{0xF0, 0x7E, 0x40, 0x7F, 0xF7}}, nil},
		{"sysex split over chunks", [][]byte{{0xF0, 0x01, 0x02}, {0x03, 0xF7, 0x90, 60, 1}}, []byte{0x80, 60, 0}},
		{"sysex cancels running status", [][]byte{{0x90, 60, 100, 0xF0, 1, 0xF7, 61, 100}}, []byte{0x80, 60, 0}},
		{"other channels do not release", [][]byte{{0x90, 60, 100, 0x81, 60, 0}}, []byte{0x80, 60, 0}},
		{"controllers and bends are not notes", [][]byte{{0xB0, 60, 100, 0xE0, 60, 100, 0xA0, 60, 100}}, nil},
		{"all channels", [][]byte{{0x9F, 127, 1, 0x90, 0, 1}}, []byte{0x80, 0, 0, 0x8F, 127, 0}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHeldNotes()
			for _, chunk := range c.stream {
				h.observe(chunk, true)
			}
			if got := h.release(); !bytes.Equal(got, c.want) {
				t.Errorf("release = % X, want % X", got, c.want)
			}
		})
	}
}

func TestHeldNotesReleaseForgetsEverything(t *testing.T) {
	h := newHeldNotes()
	h.observe([]byte{0x90, 60, 100, 0xF0, 1}, true) // and a SysEx left open
	if len(h.release()) == 0 {
		t.Fatal("the held note was not reported")
	}
	if got := h.release(); len(got) != 0 {
		t.Errorf("a second release reported % X", got)
	}
	// The open SysEx must not swallow the next session's first message.
	h.observe([]byte{0x90, 61, 100}, true)
	if got := h.release(); !bytes.Equal(got, []byte{0x80, 61, 0}) {
		t.Errorf("after a release the parser still carried state: % X", got)
	}
}

func TestHeldNotesStayHeldWhenTheNoteOffWasNotDelivered(t *testing.T) {
	h := newHeldNotes()
	h.observe([]byte{0x90, 60, 100}, true)
	h.observe([]byte{0x80, 60, 0}, false) // the port refused it: the app still hears the note
	if got := h.release(); !bytes.Equal(got, []byte{0x80, 60, 0}) {
		t.Errorf("release = % X, want the note released", got)
	}
	// A Note On that was not delivered is remembered too: a spare Note Off is harmless.
	h.observe([]byte{0x90, 61, 100}, false)
	if got := h.release(); !bytes.Equal(got, []byte{0x80, 61, 0}) {
		t.Errorf("release = % X", got)
	}
}

// Note Offs the port refused are held again, exactly as they were, so that the
// next release returns them.
func TestRestoreHoldsAgainWhatReleaseReturned(t *testing.T) {
	h := newHeldNotes()
	h.observe([]byte{0x90, 60, 100, 0x91, 61, 100, 0x9F, 127, 1}, true)
	offs := h.release()
	if len(offs) != 9 {
		t.Fatalf("release returned % X", offs)
	}
	if again := h.release(); len(again) != 0 {
		t.Fatalf("a second release returned % X: release must forget", again)
	}
	h.restore(offs)
	if got := h.release(); !bytes.Equal(got, offs) {
		t.Errorf("after restore, release returned % X, want % X", got, offs)
	}
	h.restore(nil)
	h.restore([]byte{0x80, 5}) // a truncated message is ignored, not a panic
	if got := h.release(); len(got) != 0 {
		t.Errorf("nothing should be held, release returned % X", got)
	}
}
