package main

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"log/slog"
	"strings"
	"testing"

	"emmterm/internal/discover"
)

// capture sends the commands' usage output to a buffer for the length of a test.
func capture(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := usageOut
	usageOut = &buf
	t.Cleanup(func() { usageOut = old })
	return &buf
}

// refusedRun parses run's command line only. The tests of what run refuses must
// not call run: if the refusal ever failed, the test would bridge the network.
func refusedRun(args ...string) func() error {
	return func() error { _, err := parseRun(args); return err }
}

// refusedUSB parses usb's command line only, like refusedRun.
func refusedUSB(args ...string) func() error {
	return func() error { _, err := parseUSB(args); return err }
}

// Nothing takes positional arguments, and flag stops at the first one: what
// follows used to be dropped without a word ("run --only JT MINI" filtered on JT
// and ignored MINI; "run extra" bridged everything on the network).
func TestStrayArgumentsAreAUsageError(t *testing.T) {
	for _, c := range []struct {
		name string
		call func() error
		want string
	}{
		{"run --only JT MINI", refusedRun("--only", "JT", "MINI"), `unexpected argument "MINI"`},
		{"run extra args", refusedRun("extra", "args"), `unexpected argument "extra"`},
		{"browse x", func() error { return browse([]string{"x"}) }, `unexpected argument "x"`},
		{"browse -t 1s x", func() error { return browse([]string{"-t", "1s", "x"}) }, `unexpected argument "x"`},
		{"list x", func() error { return list([]string{"x"}) }, `unexpected argument "x"`},
		{"list --json", func() error { return list([]string{"--json"}) }, "flag provided but not defined"},
		{"run --nonsense", refusedRun("--nonsense"), "flag provided but not defined"},
		{"usb --only JT MINI", refusedUSB("--only", "JT", "MINI"), `unexpected argument "MINI"`},
		{"usb --nonsense", refusedUSB("--nonsense"), "flag provided but not defined"},
	} {
		t.Run(c.name, func(t *testing.T) {
			out := capture(t)
			err := c.call()
			if err == nil {
				t.Fatal("no error")
			}
			if got := exitStatus(err); got != 2 {
				t.Errorf("exit status %d, want 2 (a usage error)", got)
			}
			if text := out.String(); !strings.Contains(text, c.want) || !strings.Contains(text, "usage: emmterm") {
				t.Errorf("output %q, want %q and the usage text", text, c.want)
			}
		})
	}
}

// --only with a value that holds no pattern used to leave the filter empty, and an
// empty filter means "everything": run --only "$DEVICES" with DEVICES unset
// bridged every endpoint on the network.
func TestEmptyOnlyIsAUsageError(t *testing.T) {
	if o, err := parseRun([]string{"--only", "JT MINI", "--only", "Digitakt"}); err != nil || len(o.only) != 2 {
		t.Fatalf("two good --only flags: %v, %v", o.only, err) // the control: the helper is not simply refusing everything
	}
	for _, args := range [][]string{
		{"--only", ""},
		{"--only="},
		{"-only", " "},
		{"--only", ","},
		{"--only", " , ,"},
		{"--only", "JT MINI", "--only", ""}, // a blank one among good ones is a mistake too
	} {
		out := capture(t)
		_, err := parseRun(args)
		if exitStatus(err) != 2 {
			t.Errorf("run %q: %v (exit %d), want a usage error", args, err, exitStatus(err))
		}
		if text := out.String(); !strings.Contains(text, "non-empty pattern") || !strings.Contains(text, "-only") || !strings.Contains(text, "usage: emmterm run") {
			t.Errorf("run %q printed %q, want what is wrong with --only, and the usage", args, text)
		}
	}
}

// Empty items among others are harmless, and every non-empty one counts.
func TestOnlyToleratesEmptyItemsAmongOthers(t *testing.T) {
	for _, c := range []struct {
		value string
		want  stringList
	}{
		{"a,,b", stringList{"a", "b"}},
		{"a,", stringList{"a"}},
		{" a , b ", stringList{"a", "b"}},
		{"JT MINI", stringList{"JT MINI"}},
	} {
		var l stringList
		if err := l.Set(c.value); err != nil || l.String() != c.want.String() || len(l) != len(c.want) {
			t.Errorf("Set(%q) = %v, %v; want %v", c.value, l, err, c.want)
		}
	}
	var l stringList
	if err := l.Set("a"); err != nil || l.Set("b") != nil || len(l) != 2 {
		t.Errorf("a repeated flag: %v", l)
	}
	if err := l.Set(""); err == nil || len(l) != 2 {
		t.Errorf("a blank repetition: err %v, list %v; want an error and the list as it was", err, l)
	}
}

// The top level behaves like the commands: asking for help is not a failure, a
// missing or unknown command is. The text goes where the commands' usage goes.
func TestTopLevelHelpSucceedsAndMistakesFail(t *testing.T) {
	for _, arg := range []string{"-h", "--help", "help"} {
		out := capture(t)
		err := dispatch([]string{arg})
		if !errors.Is(err, flag.ErrHelp) || exitStatus(err) != 0 {
			t.Errorf("%s: %v (exit %d), want the help and a clean exit", arg, err, exitStatus(err))
		}
		if text := out.String(); !strings.Contains(text, "usage: emmterm <command>") || !strings.Contains(text, "browse") {
			t.Errorf("%s printed %q", arg, text)
		}
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "usage: emmterm <command>"},
		{[]string{"bogus"}, `unknown command "bogus"`},
		{[]string{"--halp"}, `unknown command "--halp"`},
	} {
		out := capture(t)
		err := dispatch(c.args)
		if exitStatus(err) != 2 {
			t.Errorf("%q: %v (exit %d), want a usage error", c.args, err, exitStatus(err))
		}
		if text := out.String(); !strings.Contains(text, c.want) || !strings.Contains(text, "usage: emmterm <command>") {
			t.Errorf("%q printed %q, want %q and the usage", c.args, text, c.want)
		}
	}
}

func TestHelpFlagPrintsUsageAndSucceeds(t *testing.T) {
	for _, c := range []struct {
		cmd  string
		call func() error
	}{
		{"run", refusedRun("-h")},
		{"usb", refusedUSB("-h")},
		{"browse", func() error { return browse([]string{"-h"}) }},
		{"list", func() error { return list([]string{"-h"}) }},
	} {
		out := capture(t)
		err := c.call()
		if !errors.Is(err, flag.ErrHelp) || exitStatus(err) != 0 {
			t.Errorf("%s -h: %v (exit %d), want the help and a clean exit", c.cmd, err, exitStatus(err))
		}
		if !strings.Contains(out.String(), "usage: emmterm "+c.cmd) {
			t.Errorf("%s -h printed %q", c.cmd, out.String())
		}
	}
}

// -grace -5s used to become 15 s without a word.
func TestUnusableFlagValuesAreRefused(t *testing.T) {
	for _, args := range [][]string{
		{"-grace", "-5s"},
		{"-grace", "0"},
		{"-log-level", "loud"},
	} {
		out := capture(t)
		_, err := parseRun(args)
		if exitStatus(err) != 2 || out.Len() == 0 {
			t.Errorf("run %v: %v, output %q; want a usage error that says what is wrong", args, err, out.String())
		}
	}
	out := capture(t)
	if err := browse([]string{"-t", "-1s"}); exitStatus(err) != 2 || !strings.Contains(out.String(), "-t") {
		t.Errorf("browse -t -1s: %v, output %q", err, out.String())
	}
}

func TestUnusableUSBFlagValuesAreRefused(t *testing.T) {
	for _, args := range [][]string{
		{"-grace", "0"},
		{"-device", " "},
		{"-only", ""},
		{"-log-level", "loud"},
	} {
		out := capture(t)
		_, err := parseUSB(args)
		if exitStatus(err) != 2 || out.Len() == 0 {
			t.Errorf("usb %v: %v, output %q; want a usage error that says what is wrong", args, err, out.String())
		}
	}
	o, err := parseUSB(nil)
	if err != nil || o.device != "EMM MIDI server" || o.grace.Seconds() != 15 {
		t.Errorf("defaults: %+v, %v", o, err)
	}
}

func TestExitStatus(t *testing.T) {
	old := usageOut
	defer func() { usageOut = old }()
	usageOut = io.Discard
	if exitStatus(nil) != 0 {
		t.Error("nil is a clean exit")
	}
	if exitStatus(errors.New("boom")) != 1 {
		t.Error("an ordinary error is status 1")
	}
}

// --only that turns an endpoint away says so once, at info level: a misquoted
// filter used to look like a program that works and bridges nothing.
func TestOnlyFilterSaysWhatItTurnsAway(t *testing.T) {
	var buf bytes.Buffer
	log := fixedLogger(&buf, slog.LevelInfo)
	accept := newAccept(stringList{"JT MINI"}, false, log)
	jt := discover.Endpoint{Name: "JT MINI", Host: "emm.local."}
	other := discover.Endpoint{Name: "Circuit Tracks", Host: "emm.local."}
	if !accept(jt) {
		t.Error("the endpoint that matches was refused")
	}
	if accept(other) || accept(other) {
		t.Error("the endpoint that does not match was accepted")
	}
	out := buf.String()
	if n := strings.Count(out, "Circuit Tracks"); n != 1 || !strings.Contains(out, "does not match --only") || !strings.Contains(out, "INFO") {
		t.Errorf("log %q, want one INFO line naming the endpoint and the filter", out)
	}
	if strings.Contains(out, "JT MINI\"") && strings.Contains(out, "not bridging endpoint: it does not match --only name=\"JT MINI\"") {
		t.Errorf("the endpoint that matched was reported as turned away: %q", out)
	}

	// This machine's own services are not worth a line: they are left out by default.
	buf.Reset()
	local := discover.Endpoint{Name: "Esben's MacBook Pro", Local: true}
	if newAccept(stringList{"JT*"}, false, log)(local) || buf.Len() != 0 {
		t.Errorf("a local endpoint was accepted or logged: %q", buf.String())
	}
	if !newAccept(nil, true, log)(local) {
		t.Error("--include-local did not include it")
	}
}

// --no-resend is the kill switch of packet resend with the box.
func TestNoResendFlag(t *testing.T) {
	if o, err := parseRun(nil); err != nil || o.noResend {
		t.Fatalf("default: noResend %v, %v; want resend offered", o.noResend, err)
	}
	if o, err := parseRun([]string{"--no-resend"}); err != nil || !o.noResend {
		t.Errorf("--no-resend: noResend %v, %v", o.noResend, err)
	}
}
