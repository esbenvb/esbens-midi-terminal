package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

func fixedHandler(buf *bytes.Buffer, level slog.Leveler) *consoleHandler {
	return &consoleHandler{
		mu: &sync.Mutex{}, w: buf, level: level,
		now: func() time.Time { return time.Date(2026, 11, 10, 3, 3, 49, 803_000_000, time.Local) },
	}
}

// fixedClock stamps every record with one instant, as slog itself would use the real clock.
type fixedClock struct {
	slog.Handler
	t time.Time
}

func (f fixedClock) Handle(ctx context.Context, r slog.Record) error {
	r.Time = f.t
	return f.Handler.Handle(ctx, r)
}
func (f fixedClock) WithAttrs(a []slog.Attr) slog.Handler {
	return fixedClock{f.Handler.WithAttrs(a), f.t}
}
func (f fixedClock) WithGroup(n string) slog.Handler { return fixedClock{f.Handler.WithGroup(n), f.t} }

func fixedLogger(buf *bytes.Buffer, level slog.Leveler) *slog.Logger {
	return slog.New(fixedClock{fixedHandler(buf, level), time.Date(2026, 11, 10, 3, 3, 49, 803_000_000, time.Local)})
}

func TestLineFormat(t *testing.T) {
	var buf bytes.Buffer
	log := fixedLogger(&buf, slog.LevelDebug)
	log.Info("session established", "name", "JT MINI", "host", "192.168.1.200", "port", 5008)
	log.Warn("lost", "err", errors.New("peer timed out"))
	log.Debug("d")
	log.Error("e")
	want := "2026-11-10 03:03:49.803 INFO  session established name=\"JT MINI\" host=192.168.1.200 port=5008\n" +
		"2026-11-10 03:03:49.803 WARN  lost err=\"peer timed out\"\n" +
		"2026-11-10 03:03:49.803 DEBUG d\n" +
		"2026-11-10 03:03:49.803 ERROR e\n"
	if got := buf.String(); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestEveryLineStartsWithATimestamp(t *testing.T) {
	var buf bytes.Buffer
	log := newLogger(&buf, slog.LevelDebug)
	log.Info("one")
	log.With("a", 1).WithGroup("g").Warn("two", "k", "v")
	re := regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}\.\d{3} (DEBUG|INFO |WARN |ERROR) `)
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines: %q", len(lines), buf.String())
	}
	for _, l := range lines {
		if !re.MatchString(l) {
			t.Errorf("line does not start with a timestamp and level: %q", l)
		}
	}
	if _, err := time.ParseInLocation(timeLayout, lines[0][:len(timeLayout)], time.Local); err != nil {
		t.Errorf("timestamp does not parse: %v", err)
	}
}

func TestRecordTimeWinsOverClock(t *testing.T) {
	var buf bytes.Buffer
	h := fixedHandler(&buf, slog.LevelInfo)
	r := slog.NewRecord(time.Date(2001, 2, 3, 4, 5, 6, 7_000_000, time.Local), slog.LevelInfo, "m", 0)
	_ = h.Handle(context.Background(), r)
	if !strings.HasPrefix(buf.String(), "2001-02-03 04:05:06.007 INFO  m") {
		t.Errorf("got %q", buf.String())
	}
}

func TestZeroRecordTimeFallsBackToTheClock(t *testing.T) {
	var buf bytes.Buffer
	_ = fixedHandler(&buf, slog.LevelInfo).Handle(context.Background(), slog.NewRecord(time.Time{}, slog.LevelInfo, "m", 0))
	if !strings.HasPrefix(buf.String(), "2026-11-10 03:03:49.803 INFO  m") {
		t.Errorf("got %q", buf.String())
	}
}

func TestLevelFilter(t *testing.T) {
	var buf bytes.Buffer
	log := fixedLogger(&buf, slog.LevelWarn)
	log.Info("quiet")
	log.Warn("loud")
	if got := buf.String(); strings.Contains(got, "quiet") || !strings.Contains(got, "loud") {
		t.Errorf("level filtering broken: %q", got)
	}
}

func TestGroupsAndWithAttrs(t *testing.T) {
	var buf bytes.Buffer
	log := fixedLogger(&buf, slog.LevelInfo).With("component", "rtpmidi").WithGroup("peer")
	log.Info("up", "name", "x", slog.Group("addr", "ip", "10.0.0.1", "port", 5004))
	want := "2026-11-10 03:03:49.803 INFO  up component=rtpmidi peer.name=x peer.addr.ip=10.0.0.1 peer.addr.port=5004\n"
	if got := buf.String(); got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// Device names must read as they are; only ambiguous or broken values get quoted.
func TestQuoting(t *testing.T) {
	cases := map[string]string{
		"Digitakt":               "Digitakt",
		"M\xc3\xbcller":          "M\xc3\xbcller", // printable non-ASCII stays as is
		"Mu\xcc\x88ller":         "Mu\xcc\x88ller",
		"Esben\xe2\x80\x99s Mac": "\"Esben\xe2\x80\x99s Mac\"", // quoted for the space only
		"L6 L6 MIDI I/O Port":    "\"L6 L6 MIDI I/O Port\"",
		"":                       `""`,
		"a=b":                    `"a=b"`,
		`back\slash`:             `"back\\slash"`,
		`say "hi"`:               `"say \"hi\""`,
		"bad\xffbytes":           `"bad\xffbytes"`, // invalid UTF-8 is made visible
		"tab\there":              `"tab\there"`,
		"\xf0\x9f\x8e\xb9":       "\xf0\x9f\x8e\xb9", // emoji
	}
	for in, want := range cases {
		if got := quoteIfNeeded(in); got != want {
			t.Errorf("quoteIfNeeded(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestConcurrentLinesDoNotInterleave(t *testing.T) {
	var buf bytes.Buffer
	log := newLogger(&buf, slog.LevelInfo)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			log.Info("line", "n", i, "pad", strings.Repeat("x", 200))
		}(i)
	}
	wg.Wait()
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 50 {
		t.Fatalf("got %d lines", len(lines))
	}
	for _, l := range lines {
		if !strings.Contains(l, " INFO  line n=") || !strings.HasSuffix(l, strings.Repeat("x", 200)) {
			t.Fatalf("interleaved or truncated line: %q", l)
		}
	}
}

func TestStampFormat(t *testing.T) {
	if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}\.\d{3}$`).MatchString(stamp()) {
		t.Errorf("stamp() = %q", stamp())
	}
}

// A repeated key is how the engine lists the ports a shutdown is stuck on: each
// name is its own quoted value, so where one ends and the next begins is plain.
func TestRepeatedAttributeKeepsNamesApart(t *testing.T) {
	var buf bytes.Buffer
	log := fixedLogger(&buf, slog.LevelDebug)
	log.Warn("shutdown is taking too long", "waited", 20*time.Second, "still_closing", "JT MINI", "still_closing", "L6 L6 MIDI I/O Port")
	want := `WARN  shutdown is taking too long waited=20s still_closing="JT MINI" still_closing="L6 L6 MIDI I/O Port"` + "\n"
	if got := buf.String(); !strings.HasSuffix(got, want) {
		t.Errorf("got %q, want it to end with %q", got, want)
	}
}
