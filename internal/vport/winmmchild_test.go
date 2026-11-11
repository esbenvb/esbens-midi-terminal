package vport

import (
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// The line protocol between the Windows tests and the child process in which they
// ask WinMM for its devices (see the comment at the top of winapi_windows_test.go
// for why that is a child process). It is here, in a file that builds on every
// platform, so that it is tested wherever the tests run.
//
// The child prints one line per device,
//
//	winmm <TAB> kind <TAB> id <TAB> quoted name <TAB> quoted display name
//
// and "winmm-end" last: an empty list is an answer too, so only the end marker
// tells a complete answer from a child that died halfway. A failure is one line,
// "winmm-error <TAB> quoted message". The names are Go-quoted because a device name
// can contain anything. Every other line (the test binary's own "PASS") is ignored.

const (
	winmmLine  = "winmm"
	winmmError = "winmm-error"
	winmmEnd   = "winmm-end"
)

// winFormatEndpoint renders e as one line of the protocol.
func winFormatEndpoint(e Endpoint) string {
	return strings.Join([]string{winmmLine, e.Kind, strconv.Itoa(int(e.UniqueID)), strconv.Quote(e.Name), strconv.Quote(e.DisplayName)}, "\t")
}

// winFormatEndpointsError renders a failure to list the devices as one line.
func winFormatEndpointsError(err error) string {
	return winmmError + "\t" + strconv.Quote(err.Error())
}

// winParseEndpoints reads the output of the child process.
func winParseEndpoints(out string) ([]Endpoint, error) {
	var eps []Endpoint
	ended := false
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		f := strings.Split(line, "\t")
		switch f[0] {
		case winmmLine:
			if len(f) != 5 {
				return nil, fmt.Errorf("malformed line %q", line)
			}
			id, err := strconv.ParseInt(f[2], 10, 32)
			if err != nil {
				return nil, fmt.Errorf("malformed id in %q: %w", line, err)
			}
			name, err1 := strconv.Unquote(f[3])
			display, err2 := strconv.Unquote(f[4])
			if err := errors.Join(err1, err2); err != nil {
				return nil, fmt.Errorf("malformed name in %q: %w", line, err)
			}
			eps = append(eps, Endpoint{Kind: f[1], Name: name, DisplayName: display, UniqueID: int32(id)})
		case winmmError:
			msg := ""
			if len(f) == 2 {
				msg, _ = strconv.Unquote(f[1])
			}
			return nil, fmt.Errorf("ListEndpoints failed in the child process: %s", msg)
		case winmmEnd:
			ended = true
		}
	}
	if !ended {
		return nil, errors.New("the child process did not finish its list")
	}
	return eps, nil
}

func TestWinParseEndpoints(t *testing.T) {
	odd := []Endpoint{
		{Kind: "source", Name: "Digitakt", DisplayName: "Digitakt", UniqueID: 0},
		{Kind: "destination", Name: "tab\there \"quoted\" back\\slash", DisplayName: "tab\there \"quoted\" back\\slash", UniqueID: 7},
		{Kind: "source", Name: "line\nbreak\r\n and \u00e9 \U0001F3B9", DisplayName: "x", UniqueID: -1},
		{Kind: "source", Name: "", DisplayName: "", UniqueID: 12},
	}
	var out strings.Builder
	out.WriteString("some noise first\n")
	for _, e := range odd {
		out.WriteString(winFormatEndpoint(e) + "\r\n") // Windows line endings
	}
	out.WriteString(winmmEnd + "\r\nPASS\n")
	got, err := winParseEndpoints(out.String())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, odd) {
		t.Errorf("round trip: got %+v, want %+v", got, odd)
	}

	t.Run("no devices is an answer", func(t *testing.T) {
		got, err := winParseEndpoints(winmmEnd + "\n")
		if err != nil || len(got) != 0 {
			t.Errorf("%v, %v", got, err)
		}
	})
	t.Run("a child that died halfway is not an answer", func(t *testing.T) {
		if _, err := winParseEndpoints(winFormatEndpoint(odd[0]) + "\n"); err == nil {
			t.Error("a list without the end marker was accepted")
		}
		if _, err := winParseEndpoints(""); err == nil {
			t.Error("no output at all was accepted")
		}
	})
	t.Run("a failure is passed on", func(t *testing.T) {
		_, err := winParseEndpoints(winFormatEndpointsError(errors.New("winmm.dll: boom")) + "\n" + winmmEnd + "\n")
		if err == nil || !strings.Contains(err.Error(), "winmm.dll: boom") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("malformed lines", func(t *testing.T) {
		for _, line := range []string{
			"winmm\tsource\t1\t\"only a name\"",
			"winmm\tsource\tx\t\"n\"\t\"n\"",
			"winmm\tsource\t1\tunquoted\t\"n\"",
		} {
			if _, err := winParseEndpoints(line + "\n" + winmmEnd + "\n"); err == nil {
				t.Errorf("%q was accepted", line)
			}
		}
	})
}
