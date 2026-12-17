package vport

import (
	"encoding/hex"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The Go half of the driver's message format against the C half the driver is built with.
func TestDriverProtocolAgainstC(t *testing.T) {
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no cc:", err)
	}
	bin := filepath.Join(t.TempDir(), "drvecho")
	if out, err := exec.Command(cc, "-std=c11", "-I", filepath.Join("..", "cmdriver", "plugin"), "-o", bin,
		filepath.Join("testdata", "drvecho.c")).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, c := range []struct {
		op   byte
		name string
	}{{drvHello, ""}, {drvOpen, "JT MINI"}, {drvOpen, "Ærø | 🎹 Port 1"}, {drvOpen, strings.Repeat("x", drvNameMax)}} {
		src, dst := StableUID(c.name, "source", 0), StableUID(c.name, "destination", 0)
		if c.op == drvHello {
			src, dst = 0, 0
		}
		out, err := exec.Command(bin, hex.EncodeToString(drvRequest(c.op, 0x0FEDCBA, src, dst, c.name))).Output()
		if err != nil {
			t.Fatalf("%q: %v", c.name, err)
		}
		reply, name, _ := strings.Cut(string(out), " ")
		m, err := hex.DecodeString(reply)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := parseDrvAnswer(m)
		want := drvAnswer{version: drvVersion, op: c.op, status: drvBusy, req: 0x0FEDCBA, feed: -5, back: 0x7FFFFFFF, src: src, dst: dst}
		if !ok || got != want || name != c.name {
			t.Errorf("%q: got %+v %v %q\nwant %+v", c.name, got, ok, name, want)
		}
		for i := range m {
			if _, ok := parseDrvAnswer(m[:i]); ok {
				t.Errorf("%d bytes of a reply were taken for one", i)
			}
		}
	}
}
