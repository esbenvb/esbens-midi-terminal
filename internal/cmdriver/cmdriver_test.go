//go:build darwin

package cmdriver

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

func TestProtoC(t *testing.T) {
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no cc:", err)
	}
	bin := filepath.Join(t.TempDir(), "proto_test")
	if out, err := exec.Command(cc, "-std=c11", "-Wall", "-Wextra", "-Werror", "-g", "-fsanitize=address,undefined",
		"-fno-sanitize-recover=all", "-o", bin, filepath.Join("plugin", "proto_test.c")).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := exec.Command(bin).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

// Into a temporary directory: the real one is not touched by tests.
func TestInstallAndUninstall(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "MIDI Drivers")
	want := func(w State) {
		t.Helper()
		if st, err := Installed(dir); err != nil || st != w {
			t.Fatalf("state %v, %v, want %v", st, err, w)
		}
	}
	want(Missing)
	if err := Install(dir); errors.Is(err, ErrNotBuilt) {
		t.Skip(err)
	} else if err != nil {
		t.Fatal(err)
	}
	want(Same)
	if out, err := exec.Command("/usr/bin/codesign", "--verify", "--strict", filepath.Join(dir, bundle)).CombinedOutput(); err != nil {
		t.Errorf("the signature did not survive: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(dir, bundle, "Contents", "MacOS", "emmterm"), []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	want(Different)
	if err := Install(dir); err != nil {
		t.Fatal(err)
	}
	want(Same)
	if es, _ := os.ReadDir(dir); len(es) != 1 {
		t.Errorf("left behind: %v", es)
	}
	other := filepath.Join(dir, "other.plugin")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(dir); err != nil {
		t.Fatal(err)
	}
	want(Missing)
	if _, err := os.Stat(other); err != nil {
		t.Error("another driver was removed:", err)
	}
}

func TestParsePS(t *testing.T) {
	got := parsePS("  12 /sbin/launchd\n 345 " + server + "\n 346 /Library/Sim/RuntimeRoot" + server + "\n 347 " + server + "X\n\n")
	if !reflect.DeepEqual(got, []int{345}) {
		t.Error(got)
	}
}
