//go:build windows && amd64

package vport

// Windows (amd64) backend, the part that touches Windows: loading
// teVirtualMIDI64.dll without cgo, the syscalls behind teAPI, NewBackend, and
// ListEndpoints through winmm. Everything else is in winport.go, winframe.go and
// winnames.go, which build and are tested on every platform.
//
// This file is deliberately thin because it is the one part that cannot be run
// on a development Mac. The decisions that can be unit tested (which DLL names
// and search flags to try, how errors read, what BOOL means) are made in
// winport.go and only carried out here.
//
// Windows on ARM64 is not served: no ARM64 build of the driver exists, and a
// native arm64 process cannot load the x64 DLL. vport_stub.go covers it. This x64
// build does run there, under emulation, which is the only binary an ARM64 user
// can get; it cannot work (the driver is kernel mode, and emulation does not
// cover that), so a missing driver is explained as that (teHostIsARM64) instead of
// with the advice to install one.

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// NewBackend loads teVirtualMIDI.dll, which the driver's installers (loopMIDI,
// rtpMIDI) put on the machine, and returns a backend that makes ports through
// it. clientName is not used: the driver has no notion of an owning client, a
// port is simply owned by the process.
//
// The returned Backend also has Info() string (DLL and driver versions) and
// SetLogger(*slog.Logger), reached with a type assertion; its ports have
// EffectiveName() string, the name the driver was given.
func NewBackend(clientName string) (Backend, error) {
	cfg, err := winConfigFromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	api, lib, err := teLoad(os.Getenv(teDLLEnv))
	if err != nil {
		return nil, err
	}
	cfg.Library = lib
	cfg.EmulatedARM64 = teHostIsARM64()
	return winNewBackend(api, cfg), nil
}

// imageFileMachineARM64 is IMAGE_FILE_MACHINE_ARM64, what IsWow64Process2 reports
// as the machine's architecture on Windows on ARM64.
const imageFileMachineARM64 = 0xAA64

// teHostIsARM64 reports whether this x64 process runs on an ARM64 computer, that
// is, under emulation. IsWow64Process2 (Windows 10 1709 and later) names the
// native machine whatever the process is; where it is missing, the variable
// PROCESSOR_ARCHITEW6432, which Windows sets for emulated processes, is the
// second opinion. Wrong in neither direction matters much: it only changes the
// wording of an error about a missing driver.
func teHostIsARM64() bool {
	var process, native uint16
	if err := windows.IsWow64Process2(windows.CurrentProcess(), &process, &native); err == nil {
		return native == imageFileMachineARM64
	}
	return strings.EqualFold(os.Getenv("PROCESSOR_ARCHITEW6432"), "ARM64")
}

// teWinAPI is teAPI on the real DLL: the addresses of the functions it exports.
type teWinAPI struct {
	createPortEx2, closePort, sendData, getData, shutdown uintptr
	getVersion, getDriverVersion, logging                 uintptr
}

var _ teAPI = (*teWinAPI)(nil)

// teErrnoOf turns the error of a Windows call into a teErrno where it is a Win32
// error code.
func teErrnoOf(err error) error {
	var e syscall.Errno
	if errors.As(err, &e) {
		return teErrno(e)
	}
	return err
}

// teLoad finds and loads the DLL, as planned by teDLLCandidates, and looks up
// its functions. It returns the path the DLL was loaded from.
//
// LoadLibraryEx with LOAD_LIBRARY_SEARCH_* flags is used instead of
// syscall.NewLazyDLL, which searches the current directory too and so can be made
// to load a planted DLL. The DLL is never unloaded.
func teLoad(override string) (*teWinAPI, string, error) {
	cands, err := teDLLCandidates(override)
	if err != nil {
		return nil, "", err
	}
	var attempts []teDLLAttempt
	var h windows.Handle
	for _, c := range cands {
		var lerr error
		if h, lerr = windows.LoadLibraryEx(c.Path, 0, c.Flags); lerr == nil {
			break
		}
		attempts = append(attempts, teDLLAttempt{Candidate: c, Err: teErrnoOf(lerr)})
	}
	if h == 0 {
		return nil, "", teDLLLoadError(attempts, teHostIsARM64())
	}
	path := teModulePath(h)

	a := &teWinAPI{}
	for _, f := range []struct {
		name string
		dst  *uintptr
	}{
		{"virtualMIDICreatePortEx2", &a.createPortEx2},
		{"virtualMIDIClosePort", &a.closePort},
		{"virtualMIDISendData", &a.sendData},
		{"virtualMIDIGetData", &a.getData},
		{"virtualMIDIShutdown", &a.shutdown},
		{"virtualMIDIGetVersion", &a.getVersion},
		{"virtualMIDIGetDriverVersion", &a.getDriverVersion},
		{"virtualMIDILogging", &a.logging},
	} {
		addr, perr := windows.GetProcAddress(h, f.name)
		if perr != nil {
			_ = windows.FreeLibrary(h)
			return nil, "", fmt.Errorf("vport: %s does not export %s (%w): it is probably too old, update "+
				"loopMIDI or rtpMIDI", path, f.name, teErrnoOf(perr))
		}
		*f.dst = addr
	}
	return a, path, nil
}

// teModulePath returns the file a loaded DLL came from, or "" if Windows will
// not say.
func teModulePath(h windows.Handle) string {
	for size := windows.MAX_PATH; size <= 32768; size *= 2 {
		buf := make([]uint16, size)
		n, err := windows.GetModuleFileName(h, &buf[0], uint32(len(buf)))
		if err != nil {
			return ""
		}
		if int(n) < len(buf) { // a path that does not fit is truncated and fills the buffer
			return windows.UTF16ToString(buf[:n])
		}
	}
	return ""
}

func (a *teWinAPI) CreatePort(name string, maxSysex, flags uint32) (teHandle, error) {
	w, err := windows.UTF16PtrFromString(name) // fails on an embedded NUL
	if err != nil {
		return 0, teErrInvalidName
	}
	// A NULL callback selects polling with virtualMIDIGetData.
	h, _, e := syscall.SyscallN(a.createPortEx2, uintptr(unsafe.Pointer(w)), 0, 0, uintptr(maxSysex), uintptr(flags))
	runtime.KeepAlive(w)
	if h == 0 {
		return 0, teErrno(e)
	}
	return teHandle(h), nil
}

func (a *teWinAPI) ClosePort(h teHandle) {
	syscall.SyscallN(a.closePort, uintptr(h))
}

func (a *teWinAPI) SendData(h teHandle, msg []byte) error {
	r, _, e := syscall.SyscallN(a.sendData, uintptr(h), uintptr(unsafe.Pointer(&msg[0])), uintptr(len(msg)))
	runtime.KeepAlive(msg)
	if !teBool(r) {
		return teErrno(e)
	}
	return nil
}

func (a *teWinAPI) GetData(h teHandle, buf []byte) (int, error) {
	// The length is in/out: the size of buf going in, the size of the command (or,
	// if it did not fit, the size it needs) coming out. On the heap, because the
	// call blocks for as long as no MIDI arrives.
	n := new(uint32)
	*n = uint32(len(buf))
	r, _, e := syscall.SyscallN(a.getData, uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(n)))
	runtime.KeepAlive(buf)
	if !teBool(r) {
		return int(*n), teErrno(e)
	}
	return int(*n), nil
}

func (a *teWinAPI) Shutdown(h teHandle) error {
	r, _, e := syscall.SyscallN(a.shutdown, uintptr(h))
	if !teBool(r) {
		return teErrno(e)
	}
	return nil
}

func (a *teWinAPI) Version() (teVersion, error)       { return teReadVersion(a.getVersion) }
func (a *teWinAPI) DriverVersion() (teVersion, error) { return teReadVersion(a.getDriverVersion) }

// teReadVersion calls virtualMIDIGetVersion or virtualMIDIGetDriverVersion: both
// fill four WORDs and return a pointer to a static, NUL-terminated wide string
// owned by the DLL.
func teReadVersion(fn uintptr) (teVersion, error) {
	n := new([4]uint16)
	r, _, _ := syscall.SyscallN(fn,
		uintptr(unsafe.Pointer(&n[0])), uintptr(unsafe.Pointer(&n[1])),
		uintptr(unsafe.Pointer(&n[2])), uintptr(unsafe.Pointer(&n[3])))
	runtime.KeepAlive(n)
	if r == 0 {
		return teVersion{}, errors.New("the DLL returned no version")
	}
	// r is an address in the DLL's own memory, not in the Go heap, so it is made a
	// pointer by reading the bits of the variable that holds it. Converting the
	// integer, unsafe.Pointer(r), is what go vet's unsafeptr check rightly distrusts.
	text := windows.UTF16PtrToString((*uint16)(*(*unsafe.Pointer)(unsafe.Pointer(&r))))
	return teVersion{Major: n[0], Minor: n[1], Release: n[2], Build: n[3], Text: text}, nil
}

func (a *teWinAPI) Logging(mask uint32) uint32 {
	r, _, _ := syscall.SyscallN(a.logging, uintptr(mask))
	return uint32(r)
}

// ---- ListEndpoints: what WinMM applications see ----------------------------------

// winMIDIInCaps and winMIDIOutCaps are MIDIINCAPSW and MIDIOUTCAPSW from
// mmeapi.h. Only the name is read, but the size is passed to the API, so the
// layout must be exact (checked at compile time below).
type winMIDIInCaps struct {
	Mid, Pid      uint16
	DriverVersion uint32
	Pname         [32]uint16 // MAXPNAMELEN: 31 characters and the terminator
	Support       uint32
}

type winMIDIOutCaps struct {
	Mid, Pid                            uint16
	DriverVersion                       uint32
	Pname                               [32]uint16
	Technology, Voices, Notes, ChanMask uint16
	Support                             uint32
}

// A wrong size is a compile error: the index is out of range unless the
// difference is exactly zero.
var (
	_ = [1]struct{}{}[unsafe.Sizeof(winMIDIInCaps{})-76]
	_ = [1]struct{}{}[unsafe.Sizeof(winMIDIOutCaps{})-84]
)

var (
	winmmDLL                = windows.NewLazySystemDLL("winmm.dll")
	winmmMidiInGetNumDevs   = winmmDLL.NewProc("midiInGetNumDevs")
	winmmMidiInGetDevCapsW  = winmmDLL.NewProc("midiInGetDevCapsW")
	winmmMidiOutGetNumDevs  = winmmDLL.NewProc("midiOutGetNumDevs")
	winmmMidiOutGetDevCapsW = winmmDLL.NewProc("midiOutGetDevCapsW")
)

// mmsyscBadDeviceID is MMSYSERR_BADDEVICEID: the device is gone.
const mmsyscBadDeviceID = 2

// ListEndpoints returns every MIDI input (a "source") and output (a
// "destination") that WinMM reports, with the names WinMM gives them. That is
// what Chrome and Edge Web MIDI and most other Windows MIDI software see, so
// names are cut to 31 UTF-16 code units here even if the driver has more. The
// UniqueID is the device's index, which WinMM may reassign when devices come and
// go.
func ListEndpoints() ([]Endpoint, error) {
	var in winMIDIInCaps
	srcs, err := winmmEndpoints("source", winmmMidiInGetNumDevs, winmmMidiInGetDevCapsW,
		unsafe.Sizeof(in), unsafe.Pointer(&in), &in.Pname)
	if err != nil {
		return nil, err
	}
	var out winMIDIOutCaps
	dsts, err := winmmEndpoints("destination", winmmMidiOutGetNumDevs, winmmMidiOutGetDevCapsW,
		unsafe.Sizeof(out), unsafe.Pointer(&out), &out.Pname)
	if err != nil {
		return nil, err
	}
	return append(srcs, dsts...), nil
}

// winmmEndpoints lists one direction of WinMM devices. caps is a buffer of
// size bytes whose name field is pname; the API fills it for each device in turn.
func winmmEndpoints(kind string, numDevs, devCaps *windows.LazyProc, size uintptr, caps unsafe.Pointer, pname *[32]uint16) ([]Endpoint, error) {
	for _, p := range []*windows.LazyProc{numDevs, devCaps} {
		if err := p.Find(); err != nil {
			return nil, fmt.Errorf("vport: winmm.dll: %w", err)
		}
	}
	count, _, _ := numDevs.Call()
	var eps []Endpoint
	for i := 0; i < int(uint32(count)); i++ {
		*pname = [32]uint16{}
		r, _, _ := devCaps.Call(uintptr(i), uintptr(caps), size)
		switch mm := uint32(r); mm {
		case 0:
		case mmsyscBadDeviceID:
			continue // the device went away between counting and asking
		default:
			return nil, fmt.Errorf("vport: winmm %s device %d: MMRESULT %d", kind, i, mm)
		}
		name := windows.UTF16ToString(pname[:])
		eps = append(eps, Endpoint{Kind: kind, Name: name, DisplayName: name, UniqueID: int32(i)})
	}
	return eps, nil
}
