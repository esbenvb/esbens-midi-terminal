//go:build darwin

// Package cmdriver carries emmterm's CoreMIDI driver (plugin/driver.c) inside the
// emmterm binary and installs it for the current user. What the driver is for is
// told at the top of driver.c; emmterm talks to it in ../vport/driver_darwin.go.
package cmdriver

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed all:built
var built embed.FS

const (
	bundle   = "emmterm.plugin"
	driverID = "dk.vonbuchwald.emmterm.driver" // in plugin/Info.plist
	server   = "/System/Library/Frameworks/CoreMIDI.framework/MIDIServer"
)

// ErrNotBuilt: a plain "go build" was used.
var ErrNotBuilt = errors.New(`this emmterm was built without the driver: build it with "make build" on a Mac`)

// Dir is where macOS looks for a user's MIDI drivers.
func Dir() (string, error) {
	home, err := os.UserHomeDir()
	return filepath.Join(home, "Library", "Audio", "MIDI Drivers"), err
}

// State of the files on disk.
type State int

const (
	Missing State = iota
	Different
	Same
)

func embedded() (fs.FS, error) {
	sub, err := fs.Sub(built, path.Join("built", bundle))
	if err != nil {
		return nil, err
	}
	if _, err := fs.Stat(sub, "Contents/MacOS/emmterm"); err != nil {
		return nil, ErrNotBuilt
	}
	return sub, nil
}

// Installed compares the driver in dir with the one in this binary.
func Installed(dir string) (State, error) {
	at := filepath.Join(dir, bundle)
	if _, err := os.Stat(at); errors.Is(err, fs.ErrNotExist) {
		return Missing, nil
	} else if err != nil {
		return Missing, err
	}
	src, err := embedded()
	if err != nil {
		return Different, err
	}
	st := Same
	err = fs.WalkDir(src, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		want, err := fs.ReadFile(src, p)
		if err != nil {
			return err
		}
		if got, err := os.ReadFile(filepath.Join(at, filepath.FromSlash(p))); err != nil || !bytes.Equal(got, want) {
			st = Different
		}
		return nil
	})
	return st, err
}

// Install puts the driver into dir, in place of an older one. The MIDI server
// only loads it when it starts.
func Install(dir string) error {
	src, err := embedded()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Written next to it and moved: the running server may have the old file mapped.
	tmp, err := os.MkdirTemp(dir, ".emmterm-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	fresh := filepath.Join(tmp, bundle)
	err = fs.WalkDir(src, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		to := filepath.Join(fresh, filepath.FromSlash(p))
		if d.IsDir() {
			return os.MkdirAll(to, 0o755)
		}
		b, err := fs.ReadFile(src, p)
		if err != nil {
			return err
		}
		return os.WriteFile(to, b, 0o755)
	})
	if err != nil {
		return err
	}
	at := filepath.Join(dir, bundle)
	if err := os.Rename(at, filepath.Join(tmp, "old")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Rename(fresh, at)
}

// Uninstall removes the driver's files, and dir if nothing else is in it.
func Uninstall(dir string) error {
	if err := os.RemoveAll(filepath.Join(dir, bundle)); err != nil {
		return err
	}
	_ = os.Remove(dir) // (fails if it is not empty, as it should)
	return nil
}

// serverPIDs finds this user's MIDI server. The iOS simulators run programs of
// the same name from other places: those are left alone.
func serverPIDs() ([]int, error) {
	out, err := exec.Command("/bin/ps", "-x", "-o", "pid=,comm=", "-U", strconv.Itoa(os.Getuid())).Output()
	if err != nil {
		return nil, fmt.Errorf("ps: %w", err)
	}
	return parsePS(string(out)), nil
}

func parsePS(out string) (pids []int) {
	for _, l := range strings.Split(out, "\n") {
		id, comm, _ := strings.Cut(strings.TrimSpace(l), " ")
		if pid, err := strconv.Atoi(id); err == nil && strings.TrimSpace(comm) == server {
			pids = append(pids, pid)
		}
	}
	return pids
}

// StopServer ends the Mac's MIDI server, if it runs, and waits until it is gone.
// macOS starts it again when a program next uses MIDI. Programs that use MIDI now
// lose their connection; most have to be restarted.
func StopServer() error {
	for i := 0; i < 50; i++ {
		pids, err := serverPIDs()
		if err != nil || len(pids) == 0 {
			return err
		}
		if i == 0 {
			for _, p := range pids {
				if err := syscall.Kill(p, syscall.SIGTERM); err != nil && err != syscall.ESRCH {
					return fmt.Errorf("stopping the MIDI server: %w", err)
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
		if next, _ := serverPIDs(); len(next) > 0 && next[0] != pids[0] {
			return nil // a program has already started a new one
		}
	}
	return errors.New("the MIDI server does not end")
}

// Forgotten reports whether the Mac's saved MIDI settings do not mention the
// driver (any more).
func Forgotten() bool {
	out, err := exec.Command("/usr/bin/defaults", "-currentHost", "read", "com.apple.MIDI").Output()
	return err != nil || !bytes.Contains(out, []byte(driverID))
}
