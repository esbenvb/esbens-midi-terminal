//go:build windows && amd64

package vport

// Tests that need a real Windows machine. They are compiled but never run by the
// development checks on macOS, so they are kept small and double as the probe
// that settles the open questions about names (see TestWinDriverNamesAsWinMMSeesThem).
// The ones that need the driver skip themselves when teVirtualMIDI is not
// installed.
//
// Run on Windows, with loopMIDI or rtpMIDI installed:
//
//	go test -v -count=1 -run 'TestWin' ./internal/vport
//
// or build the test binary on another machine and copy it over:
//
//	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go test -c -o vport.test.exe ./internal/vport
//	vport.test.exe -test.v -test.run TestWin
//
// WinMM is never asked in the process that owns the ports. The driver's release
// notes (1.2.10.40) say its own use of the MME APIs was removed because they
// "lock the ports for process and thus not allow fast re-instantiation", and a
// process that has asked WinMM for its device list may not see later changes to
// it. Either would make these tests fail for reasons that are not the backend's,
// at the moments they care about: right after a Close, and while ports are open.
// So every enumeration runs in a child process, a fresh copy of the test binary
// (TestWinWinMMChild) that lists the devices, prints them and exits; its output
// is parsed by winParseEndpoints. That also means that TestWinListEndpoints and the
// port tests can safely run in one go test invocation.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"emmterm/internal/namematrix"
)

// winProbeSysex is the maxSysexLength the probes give the driver where the value
// is not what they are asking about: the SDK's own sample value, which every
// driver version accepts, so that the probes do not depend on what it says about
// teMaxSysexLength.
const winProbeSysex = 65535

// winmmChildEnv marks a run of the test binary as the child that lists WinMM's
// devices (TestWinWinMMChild).
const winmmChildEnv = "EMMTERM_WINMM_CHILD"

// TestWinWinMMChild is not a test: it is what the child process runs, see
// winEndpointsInChild. It lists WinMM's devices on standard output.
func TestWinWinMMChild(t *testing.T) {
	if os.Getenv(winmmChildEnv) == "" {
		t.Skip("only run by winEndpointsInChild, as a child process")
	}
	eps, err := ListEndpoints()
	if err != nil {
		fmt.Println(winFormatEndpointsError(err))
		t.Fatal(err)
	}
	for _, e := range eps {
		fmt.Println(winFormatEndpoint(e))
	}
	fmt.Println(winmmEnd)
}

// winEndpointsInChild returns what WinMM lists, asked in a fresh process.
func winEndpointsInChild(t *testing.T) []Endpoint {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// os.Args[0] is the name as typed ("vport.test.exe"): exec would look it up
	// through LookPath and refuse a hit in the current directory (ErrDot). The
	// absolute path of this very executable has no such problem.
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("cannot find this test executable to run the WinMM child process: %v", err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestWinWinMMChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), winmmChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	// The run error first: a child that never started leaves no output, and the
	// parse error that follows would hide why.
	if err != nil {
		t.Fatalf("the child process %s that lists WinMM failed: %v\n%s", exe, err, out)
	}
	eps, perr := winParseEndpoints(string(out))
	if perr != nil {
		t.Fatalf("listing WinMM in a child process: %v\n%s", perr, out)
	}
	return eps
}

// winRealBackend returns a backend on the installed driver, or skips the test.
func winRealBackend(t *testing.T) Backend {
	t.Helper()
	b, err := NewBackend("emmterm-vport-test")
	if errors.Is(err, teErrDriverMissing) {
		t.Skipf("teVirtualMIDI is not installed: %v", err)
	}
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}

// winmmCounts returns how many WinMM sources (index 0) and destinations (index 1)
// carry each name.
func winmmCounts(t *testing.T) map[string][2]int {
	t.Helper()
	m := map[string][2]int{}
	for _, e := range winEndpointsInChild(t) {
		c := m[e.Name]
		if e.Kind == "source" {
			c[0]++
		} else {
			c[1]++
		}
		m[e.Name] = c
	}
	return m
}

func TestWinListEndpoints(t *testing.T) {
	eps := winEndpointsInChild(t) // ListEndpoints itself runs in the child
	t.Logf("WinMM reports %d MIDI ports", len(eps))
	for _, e := range eps {
		t.Logf("%-11s index=%-3d name=%q", e.Kind, e.UniqueID, e.Name)
		if e.Kind != "source" && e.Kind != "destination" {
			t.Errorf("endpoint %+v has an unknown kind", e)
		}
		if e.DisplayName != e.Name {
			t.Errorf("endpoint %+v: display name differs from name", e)
		}
		if n := len(utf16.Encode([]rune(e.Name))); n > winLegacyUnits {
			t.Errorf("endpoint %q is %d UTF-16 units long, but WinMM keeps %d", e.Name, n, winLegacyUnits)
		}
	}
}

// winHold is how long the probing tests keep their ports open at the end, so that
// another program can be pointed at them: the value of EMMTERM_TEST_HOLD, such as
// "90s". Zero (not set) means do not wait.
func winHold() time.Duration {
	d, _ := time.ParseDuration(os.Getenv("EMMTERM_TEST_HOLD"))
	return d
}

// TestWinDriverNamesAsWinMMSeesThem creates a port for every name of the name
// matrix, and a few more that probe the driver's limits, and checks that WinMM
// (which is what Chrome and Edge Web MIDI and most MIDI software use) reports
// each as the policy predicts: the effective name, cut to 31 UTF-16 units. A
// failure here is not a bug to fix blindly: it is the answer to an open question
// (does the driver accept more than 31 units? does it accept the double quote?
// how does it cut an emoji?), and the log lists what WinMM saw.
func TestWinDriverNamesAsWinMMSeesThem(t *testing.T) {
	b := winRealBackend(t)
	if i, ok := b.(interface{ Info() string }); ok {
		t.Log(i.Info())
	}

	names := append([]string(nil), namematrix.Names...)
	names = append(names,
		`every\forbidden/character<is>here":|?*`,
		strings.Repeat("0123456789", 6)+"abc", // 63 units, like a long Bonjour name
		strings.Repeat("a", 31),
		strings.Repeat("a", 32),
		strings.Repeat("a", 30)+"\U0001F3B9", // an emoji straddling the 31 unit limit
	)

	before := winmmCounts(t)
	want := map[string]int{} // the name WinMM should show -> how many ports we made with it
	var made []Port
	for _, n := range names {
		p, err := b.Create(n)
		switch {
		case errors.Is(err, ErrDuplicate):
			t.Logf("%q: not created, the name is already in use on this machine: %v", n, err)
			continue
		case err != nil:
			t.Errorf("Create(%q): %v", n, err)
			continue
		}
		made = append(made, p)
		wn := winEffectiveName(n)
		if p.(*winPort).EffectiveName() != wn.Effective {
			t.Errorf("Create(%q): effective name %q, policy says %q", n, p.(*winPort).EffectiveName(), wn.Effective)
		}
		want[wn.Legacy]++
	}

	// Ports show up in WinMM a moment after they are created.
	var after map[string][2]int
	deadline := time.Now().Add(10 * time.Second)
	for {
		after = winmmCounts(t)
		complete := true
		for name, n := range want {
			if after[name][0] < before[name][0]+n || after[name][1] < before[name][1]+n {
				complete = false
			}
		}
		if complete || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	for name, n := range want {
		for i, kind := range []string{"source", "destination"} {
			if got := after[name][i] - before[name][i]; got != n {
				t.Errorf("WinMM shows %d new %s(s) named %q (% x), want %d", got, kind, name, name, n)
			}
		}
	}
	if t.Failed() {
		for _, e := range winEndpointsInChild(t) {
			t.Logf("WinMM lists: %-11s %q", e.Kind, e.Name)
		}
	}
	if d := winHold(); d > 0 {
		t.Logf("holding %d ports open for %v: look at them now (Chrome Web MIDI, regedit, ...)", len(made), d)
		time.Sleep(d)
	}

	for _, p := range made {
		if err := p.Close(); err != nil {
			t.Errorf("Close(%q): %v", p.Name(), err)
		}
	}
	// Closed ports are gone from WinMM again.
	deadline = time.Now().Add(10 * time.Second)
	for {
		gone := true
		now := winmmCounts(t)
		for name := range want {
			if now[name] != before[name] {
				gone = false
			}
		}
		if gone {
			break
		}
		if time.Now().After(deadline) {
			t.Error("closed ports are still listed by WinMM after 10 s")
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestWinDriverProbe asks the driver directly, bypassing the name policy, what
// it accepts, and logs what WinMM then shows. It asserts nothing about the
// driver; it exists to answer, in one run with -v, the questions the policy rests
// on: which of the characters the SDK lists as forbidden are really refused
// (above all the double quote, whose glyph in the SDK text could not be read),
// how long a name may be, how the name is cut, whether two names that share their
// first 31 units can coexist, and whether names are compared case-insensitively.
func TestWinDriverProbe(t *testing.T) {
	api, _, err := teLoad(os.Getenv(teDLLEnv))
	if errors.Is(err, teErrDriverMissing) {
		t.Skipf("teVirtualMIDI is not installed: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}

	// shown lists what WinMM reports for the probe ports (all names contain "probe").
	shown := func() []string {
		deadline := time.Now().Add(2 * time.Second)
		var names []string
		for {
			names = names[:0]
			for _, e := range winEndpointsInChild(t) {
				if strings.Contains(e.Name, "probe") {
					names = append(names, e.Kind[:3]+":"+e.Name)
				}
			}
			if len(names) > 0 || time.Now().After(deadline) {
				return names
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	units := func(s string) int { return len(utf16.Encode([]rune(s))) }

	probe := func(label string, names ...string) {
		var handles []teHandle
		for _, n := range names {
			h, err := api.CreatePort(n, winProbeSysex, teFlagParseRX)
			if err != nil {
				t.Logf("%-26s %2d units %q: REFUSED: %v", label, units(n), n, err)
				continue
			}
			t.Logf("%-26s %2d units %q: created", label, units(n), n)
			handles = append(handles, h)
		}
		if len(handles) > 0 {
			t.Logf("%-26s WinMM shows %q", label, shown())
		}
		for _, h := range handles {
			api.ClosePort(h)
		}
	}

	for _, c := range winForbiddenChars {
		probe("forbidden "+string(c), "probe "+string(c)+" end")
	}
	for _, n := range []int{31, 32, 40, 63, 64, 100, 255} {
		probe(fmt.Sprintf("length %d", n), "probe"+strings.Repeat("x", n-5))
	}
	probe("emoji across unit 31", "probe"+strings.Repeat("a", 25)+"\U0001F3B9")
	probe("NFD", "probe Müller")
	probe("same first 31 units", "probe "+strings.Repeat("q", 25)+"-A", "probe "+strings.Repeat("q", 25)+"-B")
	probe("names differing in case", "probe CASE x", "probe case x")

	// Which maxSysexLength values does the driver take? teMaxSysexLength is the
	// documented maximum, 0xffff0, which no sample uses; the backend falls back to
	// 0x1fffe and 65535 if the driver refuses it, and this says whether it needs to.
	// Values outside 0x01ff0..0xffff0 show whether the driver refuses them (a clamp
	// cannot be seen from here: only "created" is reported).
	for i, v := range []uint32{teMaxSysexLimit, 0x1fffe, 65535, 0x01ff0, 0x01fef, 2, 0, teMaxSysexLimit + 1, 0x7fffffff} {
		h, err := api.CreatePort(fmt.Sprintf("probe sysex %d", i), v, teFlagParseRX)
		if err != nil {
			t.Logf("maxSysexLength %#8x (%d): REFUSED: %v", v, v, err)
			continue
		}
		t.Logf("maxSysexLength %#8x (%d): created", v, v)
		api.ClosePort(h)
	}
}

// TestWinProbeParseTX settles whether the driver's own parser for outgoing data
// (TE_VM_FLAGS_PARSE_TX) keeps a SysEx message together when it arrives in two
// SendData calls. emmterm does not depend on the answer, since it cuts the stream
// into whole commands itself and leaves PARSE_TX off; it matters only if that
// framer is ever to be removed. A person has to watch: run with EMMTERM_TEST_HOLD=40s,
// then within that time open a MIDI monitor on the port "probe parsetx" (for
// example the Web MIDI snippet in the manual test plan). It sends F0 01 02 03, and
// half a second later 04 05 F7. One message "f0 01 02 03 04 05 f7" means the driver
// reassembles; an error from SendData, fragments, or nothing means it does not.
func TestWinProbeParseTX(t *testing.T) {
	hold := winHold()
	if hold <= 0 {
		t.Skip("set EMMTERM_TEST_HOLD (for example 40s) to leave time to open a MIDI monitor on the port")
	}
	api, _, err := teLoad(os.Getenv(teDLLEnv))
	if errors.Is(err, teErrDriverMissing) {
		t.Skipf("teVirtualMIDI is not installed: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	const flagParseTX = 2 // TE_VM_FLAGS_PARSE_TX
	h, err := api.CreatePort("probe parsetx", winProbeSysex, teFlagParseRX|flagParseTX)
	if err != nil {
		t.Fatalf("CreatePort with PARSE_TX: %v", err)
	}
	defer api.ClosePort(h)
	t.Logf(`port "probe parsetx" created; open a MIDI monitor on it, sending starts in %v`, hold)
	time.Sleep(hold)
	for _, part := range [][]byte{{0xF0, 1, 2, 3}, {4, 5, 0xF7}} {
		t.Logf("SendData(% x) = %v", part, api.SendData(h, part))
		time.Sleep(500 * time.Millisecond)
	}
	time.Sleep(2 * time.Second)
}
