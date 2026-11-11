package main

import (
	"context"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// timeLayout is the timestamp every console line starts with: local time,
// millisecond resolution, no timezone clutter.
const timeLayout = "2006-01-02 15:04:05.000"

// stamp returns the current time in console format.
func stamp() string { return time.Now().Format(timeLayout) }

// newLogger returns a logger writing one timestamped line per record:
//
//	2026-11-10 03:03:49.803 INFO  session established name="JT MINI" host=192.168.1.200 port=5008
func newLogger(w io.Writer, level slog.Leveler) *slog.Logger {
	return slog.New(&consoleHandler{mu: &sync.Mutex{}, w: w, level: level, now: time.Now})
}

// consoleHandler is a slog.Handler for people reading a terminal: the time
// first, then the level, then the message, then key=value pairs. Values are
// printed verbatim (device names are the whole point of this program) and
// quoted only when they would otherwise be ambiguous; bytes that are not valid
// UTF-8 are escaped so that a mangled name is visible as such.
type consoleHandler struct {
	mu     *sync.Mutex
	w      io.Writer
	level  slog.Leveler
	now    func() time.Time
	prefix string // current group path, "" or "a.b."
	pre    string // attributes from WithAttrs, already formatted, each starting with a space
}

func (h *consoleHandler) Enabled(_ context.Context, l slog.Level) bool {
	return l >= h.level.Level()
}

func (h *consoleHandler) Handle(_ context.Context, r slog.Record) error {
	t := r.Time
	if t.IsZero() {
		t = h.now()
	}
	var b strings.Builder
	b.WriteString(t.Format(timeLayout))
	b.WriteByte(' ')
	lv := r.Level.String()
	b.WriteString(lv)
	for i := len(lv); i < 5; i++ {
		b.WriteByte(' ')
	}
	b.WriteByte(' ')
	b.WriteString(r.Message)
	b.WriteString(h.pre)
	r.Attrs(func(a slog.Attr) bool {
		appendAttr(&b, h.prefix, a)
		return true
	})
	b.WriteByte('\n')

	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.w, b.String())
	return err
}

func (h *consoleHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	var b strings.Builder
	b.WriteString(h.pre)
	for _, a := range attrs {
		appendAttr(&b, h.prefix, a)
	}
	c := *h
	c.pre = b.String()
	return &c
}

func (h *consoleHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	c := *h
	c.prefix = h.prefix + name + "."
	return &c
}

func appendAttr(b *strings.Builder, prefix string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	if a.Value.Kind() == slog.KindGroup {
		p := prefix
		if a.Key != "" {
			p += a.Key + "."
		}
		for _, ga := range a.Value.Group() {
			appendAttr(b, p, ga)
		}
		return
	}
	b.WriteByte(' ')
	b.WriteString(prefix)
	b.WriteString(a.Key)
	b.WriteByte('=')
	switch a.Value.Kind() {
	case slog.KindTime:
		b.WriteString(a.Value.Time().Format(timeLayout))
	case slog.KindString:
		b.WriteString(quoteIfNeeded(a.Value.String()))
	default:
		b.WriteString(quoteIfNeeded(a.Value.String()))
	}
}

// quoteIfNeeded leaves ordinary text alone, so "Müller" and "L6 L6 MIDI I/O Port"
// read as they are (the latter quoted only for its spaces), and quotes anything
// empty, containing whitespace, quotes, '=' or backslash, non-printable runes,
// or invalid UTF-8.
func quoteIfNeeded(s string) string {
	if s == "" || !utf8.ValidString(s) {
		return strconv.Quote(s)
	}
	for _, r := range s {
		if r == ' ' || r == '"' || r == '=' || r == '\\' || !unicode.IsPrint(r) {
			return strconv.Quote(s)
		}
	}
	return s
}
