package vport

// Windows backend: virtual MIDI ports through Tobias Erichsen's teVirtualMIDI
// driver.
//
// All the logic lives here, written against teAPI, a Go interface over the
// functions of teVirtualMIDI.dll that are used. The real implementation (DLL
// loading, syscalls, NewBackend, ListEndpoints) is winapi_windows.go and builds
// only for windows/amd64; no ARM64 build of the driver exists. This file builds
// everywhere and is tested against a fake teAPI, so that the parts that can go
// wrong (ordering of shutdown, concurrency, name handling, error mapping) are
// exercised without a Windows machine.
//
// How the driver behaves, and what follows from it:
//
//   - Polling, not callbacks. A port is created with a NULL callback, and one
//     goroutine per port blocks in virtualMIDIGetData (one OS thread each, up to
//     the driver's limit of 256 ports). The SDK recommends this for runtimes that
//     dislike foreign threads, and it avoids a permanent syscall.NewCallback.
//
//   - PARSE_RX. The driver hands over one complete, valid MIDI command per
//     GetData call and never puts a realtime byte inside another command. It
//     silently discards a SysEx message longer than maxSysexLength (see
//     teMaxSysexLength: 0xffff0 bytes, the most the driver allows, unless the
//     driver refuses that) and any invalid command: such data never reaches us
//     and there is no way to learn about it.
//
//   - Sending is the other way round: SendData wants one whole command per call.
//     winFramer cuts the byte stream that Emit receives accordingly. PARSE_TX,
//     the driver's own parser for that, is left off because whether it keeps
//     state between calls (SysEx split over two Emits) is undocumented.
//
//   - Shutdown, join, close. virtualMIDIShutdown is the only way to abort a
//     blocked GetData, after which only ClosePort may be called; ClosePort must
//     not run while GetData is still in the DLL, and it may block while Windows
//     removes the port's name.
//
//   - Names are unique system-wide, shared with rtpMIDI, loopMIDI and every other
//     MIDI driver, and a port lives only as long as the process that created it.
//
//   - A port can die by itself (the driver is disabled, or an installer of
//     loopMIDI or rtpMIDI shuts it down). winPort then closes Done, says why in
//     Err, and fails Emit with that error, so that the engine can close the port
//     and create it again; see winPort.Done.

import (
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---- the DLL, as the rest of this file sees it ---------------------------------

// teHandle identifies a port created by the DLL (LPVM_MIDI_PORT). It is valid
// from CreatePort until ClosePort.
type teHandle uintptr

// teAPI is the part of teVirtualMIDI.dll that emmterm uses. Every method is one
// DLL function, with errors carrying the GetLastError code as a teErrno. The
// real implementation is winapi_windows.go; tests use a fake.
//
// Concurrency rules of the DLL, which the port code upholds and a fake should
// enforce: at most one GetData and at most one SendData per port at a time;
// after Shutdown only ClosePort is valid; ClosePort must not overlap a GetData.
type teAPI interface {
	// CreatePort is virtualMIDICreatePortEx2 with a NULL callback.
	CreatePort(name string, maxSysex, flags uint32) (teHandle, error)
	// ClosePort is virtualMIDIClosePort. It may block.
	ClosePort(h teHandle)
	// SendData is virtualMIDISendData. msg is one complete MIDI command, never
	// empty.
	SendData(h teHandle, msg []byte) error
	// GetData is virtualMIDIGetData: it blocks until a command is available and
	// copies it into buf, which is never empty. On success n is its length. If
	// buf is too small the call fails and n is the size needed (which is why n is
	// returned with an error too).
	GetData(h teHandle, buf []byte) (n int, err error)
	// Shutdown is virtualMIDIShutdown: it makes a blocked GetData return.
	Shutdown(h teHandle) error
	// Version is virtualMIDIGetVersion: the version of the DLL.
	Version() (teVersion, error)
	// DriverVersion is virtualMIDIGetDriverVersion: the version of the driver.
	DriverVersion() (teVersion, error)
	// Logging is virtualMIDILogging: it sets which events the DLL reports to
	// OutputDebugString (a mask of teLog* bits) and returns the previous mask.
	Logging(mask uint32) uint32
}

// Flags of virtualMIDICreatePortEx2. No TE_VM_FLAGS_INSTANTIATE_* bit is set: the
// port is bidirectional (both the public MIDI-in and MIDI-out device exist).
const (
	teFlagParseRX = 1 // TE_VM_FLAGS_PARSE_RX: GetData yields complete, valid commands
)

// Bits of virtualMIDILogging's mask.
const (
	teLogMisc = 1
	teLogRX   = 2
	teLogTX   = 4
)

// teMaxSysexLength is the maxSysexLength asked for by every port: the largest
// SysEx message the driver passes on from applications to us. A longer message
// sent by an application is discarded by the driver without any indication, so a
// patch dump above this size vanishes silently; hence the default is the most the
// driver allows, teMaxSysexLimit. The SDK's own samples use 65535, and the
// vendor's legacy API 0x1fffe; those are what a driver that refuses the limit is
// tried with (teSysexFallbacks). Setting the EMMTERM_TEVIRTUALMIDI_MAX_SYSEX
// environment variable replaces it, and then the value is used as given.
//
// The cost is a receive buffer of this size per port in this process (1 MiB at the
// default), and whatever memory the driver reserves for it, which is undocumented.
var teMaxSysexLength uint32 = teMaxSysexLimit

// teMaxSysexLimit is the upper end of the driver's documented SysEx merger
// buffer (release notes 1.1.1.24: 0x01ff0 to 0xffff0).
const teMaxSysexLimit = 0xffff0

// teSysexFallbacks are the maxSysexLength values that are tried, in turn, when the
// driver refuses a port with the larger one (see winBackend.createPort). 0x1fffe is
// the vendor's own legacy default (TE_VM_DEFAULT_BUFFER_SIZE), 65535 the SDK's
// sample value. Descending.
var teSysexFallbacks = []uint32{0x1fffe, 65535}

// Defaults of the port machinery. Each can be overridden through winConfig, which
// is how the tests avoid waiting for them.
const (
	// winRxQueue is how many received commands wait for the handler.
	winRxQueue = 8192
	// winRxBytes is how many bytes of received commands wait for the handler: the
	// count limit alone would allow 8192 SysEx messages of 1 MiB. A command that
	// does not fit is treated like one that finds the queue full. (A single command
	// is always accepted into an empty queue, whatever its size.)
	winRxBytes = 16 << 20
	// winRxGrace is how long a full queue (by count or by bytes) stalls the reader
	// before a command is dropped, and counted in Stats.RxDropped.
	winRxGrace = 200 * time.Millisecond
	// winReaderStop is how long Close waits for the reader to leave GetData after
	// Shutdown, before it gives up and leaves the port to the operating system.
	winReaderStop = 5 * time.Second
	// winSendStop is how long Close waits for an Emit that is inside SendData
	// after Shutdown, before it gives up (ClosePort is not allowed to overlap it).
	winSendStop = 5 * time.Second
	// winClosePortWait is how long Close waits for ClosePort, which blocks until
	// Windows has removed the port's name.
	winClosePortWait = 10 * time.Second
	// winDropLogEvery is the shortest time between two warnings per port about MIDI
	// data that was dropped on its way to the driver.
	winDropLogEvery = 10 * time.Second
	// winEmptyReads results of GetData that are successful but empty, within
	// winEmptyWindow, are not a quirk but a driver that answers without waiting:
	// the reader gives up instead of spinning.
	winEmptyReads  = 1000
	winEmptyWindow = time.Second
	// teMaxGetBuffer bounds how far the receive buffer grows when the driver
	// reports that a command does not fit. It equals teMaxSysexLimit plus
	// teGetHeadroom, so it never limits a command the driver was told to pass on.
	teMaxGetBuffer = 0x100000
	// teGetHeadroom is added to maxSysexLength for the receive buffer, in case the
	// driver counts the F0 and F7 differently from this program.
	teGetHeadroom = 16
)

// ---- errors ---------------------------------------------------------------------

// teErrno is a Win32 error code reported by the DLL through GetLastError.
type teErrno uint32

// The codes the DLL documents (teVirtualMIDI.h), and the ones loading it can
// produce. Values are the Win32 ones.
const (
	teErrInvalidFunction  teErrno = 1
	teErrFileNotFound     teErrno = 2
	teErrPathNotFound     teErrno = 3
	teErrAccessDenied     teErrno = 5
	teErrInvalidHandle    teErrno = 6
	teErrTooManyCmds      teErrno = 56
	teErrTooManySess      teErrno = 69
	teErrInvalidParameter teErrno = 87
	teErrInsufficientBuf  teErrno = 122
	teErrInvalidName      teErrno = 123
	teErrModNotFound      teErrno = 126
	teErrBadArguments     teErrno = 160
	teErrAlreadyExists    teErrno = 183
	teErrBadExeFormat     teErrno = 193
	teErrOldWinVersion    teErrno = 1150
	teErrRevisionMismatch teErrno = 1306
	teErrAliasExists      teErrno = 1379
)

var teErrnoNames = map[teErrno]string{
	teErrInvalidFunction:  "ERROR_INVALID_FUNCTION",
	teErrFileNotFound:     "ERROR_FILE_NOT_FOUND",
	teErrPathNotFound:     "ERROR_PATH_NOT_FOUND",
	teErrAccessDenied:     "ERROR_ACCESS_DENIED",
	teErrInvalidHandle:    "ERROR_INVALID_HANDLE",
	teErrTooManyCmds:      "ERROR_TOO_MANY_CMDS",
	teErrTooManySess:      "ERROR_TOO_MANY_SESS",
	teErrInvalidParameter: "ERROR_INVALID_PARAMETER",
	teErrInsufficientBuf:  "ERROR_INSUFFICIENT_BUFFER",
	teErrInvalidName:      "ERROR_INVALID_NAME",
	teErrModNotFound:      "ERROR_MOD_NOT_FOUND",
	teErrBadArguments:     "ERROR_BAD_ARGUMENTS",
	teErrAlreadyExists:    "ERROR_ALREADY_EXISTS",
	teErrBadExeFormat:     "ERROR_BAD_EXE_FORMAT",
	teErrOldWinVersion:    "ERROR_OLD_WIN_VERSION",
	teErrRevisionMismatch: "ERROR_REVISION_MISMATCH",
	teErrAliasExists:      "ERROR_ALIAS_EXISTS",
}

func (e teErrno) Error() string {
	if e == 0 {
		return "failed without a Windows error code"
	}
	if n, ok := teErrnoNames[e]; ok {
		return fmt.Sprintf("%s (%d)", n, uint32(e))
	}
	return fmt.Sprintf("Windows error %d", uint32(e))
}

// teErrDriverMissing means the DLL or the driver behind it is not installed.
var teErrDriverMissing = errors.New("the teVirtualMIDI driver is not installed")

// teBool interprets the return value of a DLL function declared BOOL. BOOL is
// 32 bits wide; the upper half of the 64-bit register a syscall hands back is
// undefined, so testing the whole register can report success for a failure and
// the other way round.
func teBool(r uintptr) bool { return uint32(r) != 0 }

// teOpError is a failed DLL call explained in words. It reads as one sentence
// and still lets errors.Is and errors.As reach the sentinel (ErrDuplicate,
// teErrDriverMissing) and the teErrno behind it, which a plain %w would print
// as well, repeating what the sentence already says.
type teOpError struct {
	msg   string
	wraps []error
}

func (e *teOpError) Error() string   { return e.msg }
func (e *teOpError) Unwrap() []error { return e.wraps }

// teError says what a failed DLL call means and what to do about it. The
// teErrno stays reachable with errors.As; for a name that is taken ErrDuplicate
// is reachable with errors.Is. The text carries no "vport:" prefix: the caller
// adds its own context.
func teError(op string, err error) error {
	var e teErrno
	if !errors.As(err, &e) {
		return fmt.Errorf("%s: %w", op, err)
	}
	var text string
	var sentinel error
	switch e {
	case teErrAlreadyExists, teErrAliasExists:
		text, sentinel = "a MIDI port or device with that name already exists on this computer, perhaps in rtpMIDI, "+
			"loopMIDI or another MIDI driver", ErrDuplicate
	case teErrTooManySess:
		text = "the driver's limit of 256 virtual ports is reached; it is shared by every application that uses it, " +
			"rtpMIDI and loopMIDI included"
	case teErrRevisionMismatch:
		text = "the teVirtualMIDI DLL and the installed driver are different versions; reinstall or update " +
			"loopMIDI or rtpMIDI so that both come from one installation"
	case teErrInvalidName:
		text = "the driver rejected the port name as invalid"
	case teErrPathNotFound, teErrModNotFound:
		text, sentinel = "the teVirtualMIDI driver is not installed or not running: install or repair loopMIDI or rtpMIDI",
			teErrDriverMissing
	case teErrInvalidFunction:
		text = "the driver does not support this call; it is probably too old, update loopMIDI or rtpMIDI"
	case teErrInvalidHandle:
		text = "the port is not enabled any more: it was shut down, or the driver was disabled or updated"
	case teErrTooManyCmds:
		text = "the MIDI command is too large for the driver"
	case teErrOldWinVersion:
		text = "this version of Windows is too old for dynamic virtual MIDI ports"
	case teErrBadArguments, teErrInvalidParameter:
		text = "the driver rejected the arguments"
	default:
		return fmt.Errorf("%s: %w", op, e)
	}
	wraps := []error{e}
	if sentinel != nil {
		wraps = []error{sentinel, e}
	}
	return &teOpError{msg: fmt.Sprintf("%s: %s (%v)", op, text, e), wraps: wraps}
}

// teARM64Text is what a missing driver means when this x64 build runs under
// emulation on Windows on ARM64: no ARM64 build of the driver exists, so the
// usual advice, to install loopMIDI or rtpMIDI, would send the user in circles.
const teARM64Text = "this is the x64 build of emmterm running under emulation on Windows on ARM64, and the teVirtualMIDI " +
	"driver has no ARM64 build, so installing loopMIDI or rtpMIDI will not help: virtual MIDI ports are not available " +
	"to emmterm on this computer"

// winCreateError explains why Create failed, adding what is known about the name
// and, if emulatedARM64, why a missing driver cannot be cured by installing it.
func winCreateError(wn winName, err error, emulatedARM64 bool) error {
	err = teError("virtualMIDICreatePortEx2", err)
	var e teErrno
	if !errors.As(err, &e) {
		return err
	}
	if emulatedARM64 && errors.Is(err, teErrDriverMissing) {
		return &teOpError{
			msg:   fmt.Sprintf("virtualMIDICreatePortEx2: the teVirtualMIDI driver could not be opened (%v): %s", e, teARM64Text),
			wraps: []error{teErrDriverMissing, e},
		}
	}
	if !wn.LegacyTruncated() {
		return err
	}
	switch e {
	case teErrInvalidName:
		return fmt.Errorf("%w; the name is %d UTF-16 code units long: if the driver refuses names over %d, that is why",
			err, wn.Units, winLegacyUnits)
	case teErrAlreadyExists, teErrAliasExists:
		return fmt.Errorf("%w; the name is %d UTF-16 code units long: if the driver compares only the first %d, "+
			"another port may share them", err, wn.Units, winLegacyUnits)
	}
	return err
}

// ---- versions --------------------------------------------------------------------

// teVersion is a version reported by the DLL.
type teVersion struct {
	Major, Minor, Release, Build uint16
	// Text is the DLL's own description of itself.
	Text string
}

func (v teVersion) String() string {
	s := fmt.Sprintf("%d.%d.%d.%d", v.Major, v.Minor, v.Release, v.Build)
	if v.Text != "" {
		s += " (" + v.Text + ")"
	}
	return s
}

func teVersionString(v teVersion, err error) string {
	if err != nil {
		return "unknown (" + err.Error() + ")"
	}
	return v.String()
}

// ---- finding the DLL (the plan; winapi_windows.go carries it out) ----------------

// teDLLEnv names the environment variable that points emmterm at a copy of the
// DLL in a place it does not look by itself.
const teDLLEnv = "EMMTERM_TEVIRTUALMIDI_DLL"

// dwFlags values of LoadLibraryEx.
const (
	teLoadSearchDLLLoadDir  = 0x100  // LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR
	teLoadSearchSystem32    = 0x800  // LOAD_LIBRARY_SEARCH_SYSTEM32
	teLoadSearchDefaultDirs = 0x1000 // LOAD_LIBRARY_SEARCH_DEFAULT_DIRS
)

// teDLLCandidate is one attempt at loading the DLL.
type teDLLCandidate struct {
	// Path is a file name to search for, or the absolute path from teDLLEnv.
	Path string
	// Flags is the LoadLibraryEx flag set. Always a LOAD_LIBRARY_SEARCH_* one: the
	// default search order would include the current directory.
	Flags uintptr
	// Explicit is set for the path the user named.
	Explicit bool
}

// teDLLCandidates lists where to look for the DLL, in order. The installers of
// loopMIDI and rtpMIDI do not document where they put it (the 64-bit file is
// teVirtualMIDI64.dll, a bitness-neutral teVirtualMIDI.dll also exists), so both
// names are tried, first in the system directory only, which nobody but an
// administrator can plant a DLL in, then in the standard search path (the
// directory of emmterm.exe, the system directory and user-added directories).
// A path the user names is the only candidate: a wrong setting is reported, not
// papered over.
func teDLLCandidates(override string) ([]teDLLCandidate, error) {
	if override != "" {
		if !teIsWinAbs(override) {
			msg := fmt.Sprintf(`vport: %s must be the full path of the DLL, got "%s"`, teDLLEnv, override)
			if fixed := strings.ReplaceAll(override, "/", `\`); fixed != override && teIsWinAbs(fixed) {
				msg += fmt.Sprintf(` (write it with backslashes, "%s": Windows does not accept forward slashes in the path of a DLL to load)`, fixed)
			}
			return nil, errors.New(msg)
		}
		return []teDLLCandidate{{
			Path:     override,
			Flags:    teLoadSearchDefaultDirs | teLoadSearchDLLLoadDir,
			Explicit: true,
		}}, nil
	}
	var out []teDLLCandidate
	for _, flags := range []uintptr{teLoadSearchSystem32, teLoadSearchDefaultDirs} {
		for _, name := range []string{"teVirtualMIDI64.dll", "teVirtualMIDI.dll"} {
			out = append(out, teDLLCandidate{Path: name, Flags: flags})
		}
	}
	return out, nil
}

// teIsWinAbs reports whether p is a fully qualified Windows path in the form
// LoadLibraryEx documents: a drive letter and a backslash, or a UNC path, with
// backslashes throughout. A drive-relative "C:x" is not, and neither is "C:/x":
// LoadLibraryEx wants backslashes, not forward slashes, and
// LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR needs a fully qualified path. Written out
// because path/filepath answers for the platform it runs on.
func teIsWinAbs(p string) bool {
	if strings.Contains(p, "/") {
		return false
	}
	if strings.HasPrefix(p, `\\`) {
		return true
	}
	return len(p) >= 3 && (p[0]|0x20 >= 'a' && p[0]|0x20 <= 'z') && p[1] == ':' && p[2] == '\\'
}

// teDLLAttempt is the outcome of one candidate: the error LoadLibraryEx reported.
type teDLLAttempt struct {
	Candidate teDLLCandidate
	Err       error
}

// teDLLLoadError explains why no candidate could be loaded. A candidate that is
// merely absent is the normal case and gets the installation advice; one that
// exists but cannot be loaded (a 32-bit file, no access) is reported as that,
// because installing something would not help. Likewise where no ARM64 driver
// exists, which emulatedARM64 says: this x64 build is then running on Windows on
// ARM64.
func teDLLLoadError(attempts []teDLLAttempt, emulatedARM64 bool) error {
	var broken *teDLLAttempt
	for i := range attempts {
		var e teErrno
		if errors.As(attempts[i].Err, &e) && (e == teErrFileNotFound || e == teErrPathNotFound || e == teErrModNotFound) {
			continue
		}
		broken = &attempts[i]
		break
	}
	switch {
	case broken != nil:
		return fmt.Errorf("vport: %s was found but could not be loaded: %w (this program is 64-bit and needs the "+
			"64-bit teVirtualMIDI64.dll; a 32-bit file is reported as ERROR_BAD_EXE_FORMAT)", broken.Candidate.Path, broken.Err)
	case len(attempts) == 1 && attempts[0].Candidate.Explicit:
		return fmt.Errorf(`vport: %s="%s" cannot be loaded (the file is missing, or a DLL it depends on is): %w`,
			teDLLEnv, attempts[0].Candidate.Path, attempts[0].Err)
	case emulatedARM64:
		return fmt.Errorf("vport: %w (teVirtualMIDI64.dll and teVirtualMIDI.dll were found neither in the system directory "+
			"nor next to emmterm.exe): %s", teErrDriverMissing, teARM64Text)
	}
	return fmt.Errorf("vport: %w (teVirtualMIDI64.dll and teVirtualMIDI.dll were found neither in the system directory "+
		"nor next to emmterm.exe): install loopMIDI or rtpMIDI by Tobias Erichsen (tobias-erichsen.de), which install "+
		"the teVirtualMIDI driver, and run emmterm again. emmterm cannot bring the DLL along: the teVirtualMIDI SDK "+
		"licence forbids redistributing it with other software. If it is installed somewhere else, set %s to its full path. "+
		"(ERROR_MOD_NOT_FOUND, which is what Windows reports for a missing file, also means that a DLL the library "+
		"depends on is missing.)",
		teErrDriverMissing, teDLLEnv)
}

// ---- configuration ---------------------------------------------------------------

// Environment variables that tune the backend, besides teDLLEnv.
const (
	// teMaxSysexEnv is the maxSysexLength in bytes, 2 to teMaxSysexLimit (the default
	// is teMaxSysexLimit, 1048560): the largest SysEx message that applications can
	// send to a port. A longer one is dropped by the driver without a sound. A
	// smaller value saves memory (the receive buffer of every port is this big),
	// and is used exactly as given: if the driver refuses it, creating ports fails.
	teMaxSysexEnv = "EMMTERM_TEVIRTUALMIDI_MAX_SYSEX"
	// teLogEnv switches on the DLL's own diagnostics: misc, rx, tx or all, comma
	// separated, shown by a debugger-output viewer such as DebugView.
	teLogEnv = "EMMTERM_TEVIRTUALMIDI_LOG"
)

// winConfig configures a winBackend. The zero value means the defaults.
type winConfig struct {
	// MaxSysex is the maxSysexLength of new ports. 0 means teMaxSysexLength, and
	// then a driver that refuses it is offered the teSysexFallbacks; any other value
	// (the user asked for it) is used as it is, and the driver's refusal is an error.
	MaxSysex uint32
	// LogMask turns on the DLL's own diagnostics (output goes to the debugger
	// channel, which DebugView shows); 0 leaves them as they are.
	LogMask uint32
	// Library is the path the DLL was loaded from, for the log only.
	Library string
	// EmulatedARM64 says this x64 build runs under emulation on Windows on ARM64,
	// where no driver exists: a missing driver is explained accordingly.
	EmulatedARM64 bool

	// Zero means the winRxQueue, winRxBytes, winRxGrace, winReaderStop,
	// winSendStop, winClosePortWait, winDropLogEvery, winEmptyReads and
	// winEmptyWindow constants (Now: time.Now); settable so that tests need
	// neither wait for them nor depend on the clock.
	RxQueue      int
	RxBytes      int
	RxGrace      time.Duration
	ReaderStop   time.Duration
	SendStop     time.Duration
	ClosePort    time.Duration
	DropLogEvery time.Duration
	EmptyReads   int
	EmptyWindow  time.Duration
	Now          func() time.Time
}

// winConfigFromEnv reads the tuning variables. A value that cannot be used is an
// error, not a silent fallback: someone who set it wants it to take effect.
// teMaxSysexEnv is the number of bytes for maxSysexLength (2 to teMaxSysexLimit),
// replacing the default teMaxSysexLength.
func winConfigFromEnv(getenv func(string) string) (winConfig, error) {
	var c winConfig
	if v := strings.TrimSpace(getenv(teMaxSysexEnv)); v != "" {
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil || n < 2 || n > teMaxSysexLimit {
			return c, fmt.Errorf("vport: %s=%q: want a number of bytes from 2 to %d", teMaxSysexEnv, v, teMaxSysexLimit)
		}
		c.MaxSysex = uint32(n)
	}
	if v := strings.TrimSpace(getenv(teLogEnv)); v != "" {
		for _, tok := range strings.Split(v, ",") {
			switch strings.ToLower(strings.TrimSpace(tok)) {
			case "misc":
				c.LogMask |= teLogMisc
			case "rx":
				c.LogMask |= teLogRX
			case "tx":
				c.LogMask |= teLogTX
			case "all":
				c.LogMask |= teLogMisc | teLogRX | teLogTX
			default:
				return c, fmt.Errorf("vport: %s=%q: %q is not one of misc, rx, tx, all", teLogEnv, v, tok)
			}
		}
	}
	return c, nil
}

// ---- the backend -----------------------------------------------------------------

var errPortClosed = errors.New("vport: port closed")

// winBackend creates ports through a teAPI.
type winBackend struct {
	api      teAPI
	cfg      winConfig
	infoHead string // the versions and the DLL's path, worked out once at creation

	log      atomic.Pointer[slog.Logger]
	infoOnce sync.Once

	mu     sync.Mutex
	ports  map[string]*winPort // by requested name
	closed bool

	// The maxSysexLength for the next port. It starts as cfg.MaxSysex and only
	// shrinks, when the driver refuses the value (see createPort); a value that
	// has made a port is confirmed and then never retried with a smaller one.
	maxSysex       uint32
	sysexExplicit  bool // the user asked for cfg.MaxSysex: it is not negotiable
	sysexConfirmed bool
}

var (
	_ Backend = (*winBackend)(nil)
	_ Port    = (*winPort)(nil)
)

// winNewBackend wraps api. It asks the DLL for its own and the driver's version
// right away, so that a missing or mismatched driver is visible in Info before
// the first port is created, and it switches on the DLL's diagnostics if asked.
func winNewBackend(api teAPI, cfg winConfig) *winBackend {
	explicit := cfg.MaxSysex != 0
	if cfg.MaxSysex == 0 {
		cfg.MaxSysex = teMaxSysexLength
	}
	if cfg.RxQueue <= 0 {
		cfg.RxQueue = winRxQueue
	}
	if cfg.RxBytes <= 0 {
		cfg.RxBytes = winRxBytes
	}
	if cfg.RxGrace <= 0 {
		cfg.RxGrace = winRxGrace
	}
	if cfg.ReaderStop <= 0 {
		cfg.ReaderStop = winReaderStop
	}
	if cfg.SendStop <= 0 {
		cfg.SendStop = winSendStop
	}
	if cfg.ClosePort <= 0 {
		cfg.ClosePort = winClosePortWait
	}
	if cfg.DropLogEvery <= 0 {
		cfg.DropLogEvery = winDropLogEvery
	}
	if cfg.EmptyReads <= 0 {
		cfg.EmptyReads = winEmptyReads
	}
	if cfg.EmptyWindow <= 0 {
		cfg.EmptyWindow = winEmptyWindow
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.LogMask != 0 {
		api.Logging(cfg.LogMask)
	}
	v, verr := api.Version()
	d, derr := api.DriverVersion()
	lib := cfg.Library
	if lib == "" {
		lib = "unknown"
	}
	return &winBackend{
		api:           api,
		cfg:           cfg,
		infoHead:      fmt.Sprintf("teVirtualMIDI DLL %s, driver %s, loaded from %s", teVersionString(v, verr), teVersionString(d, derr), lib),
		ports:         map[string]*winPort{},
		maxSysex:      cfg.MaxSysex,
		sysexExplicit: explicit,
	}
}

// SetLogger sets where warnings go; the default is slog.Default(). It is meant
// to be reached with a type assertion on the Backend, since the Backend
// interface has no logger.
func (b *winBackend) SetLogger(l *slog.Logger) { b.log.Store(l) }

func (b *winBackend) logger() *slog.Logger {
	if l := b.log.Load(); l != nil {
		return l
	}
	return slog.Default()
}

// Info describes the DLL and driver in use, for a log line: their versions, where
// the DLL was loaded from, and the SysEx size limit (which is lower than asked for
// once the driver has refused the larger value). The backend logs it once, at the
// first Create; a caller that wants it earlier reaches this method with a type
// assertion on the Backend.
func (b *winBackend) Info() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.infoLocked()
}

func (b *winBackend) infoLocked() string {
	return fmt.Sprintf("%s, receives SysEx up to %d bytes", b.infoHead, b.maxSysex)
}

func (b *winBackend) now() time.Time { return b.cfg.Now() }

func (b *winBackend) Create(name string) (Port, error) {
	if err := CheckName(name); err != nil {
		return nil, err
	}
	wn := winEffectiveName(name)

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errors.New("vport: backend closed")
	}
	var sameLegacy []string
	for _, o := range b.ports {
		switch winCompare(wn, o.name) {
		case winSameEffective:
			if o.name.Requested == name {
				return nil, ErrDuplicate
			}
			return nil, &teOpError{msg: winCollisionMessage(wn, o.name), wraps: []error{ErrDuplicate}}
		case winSameLegacy:
			sameLegacy = append(sameLegacy, o.name.Requested)
		}
	}

	h, sysex, err := b.createPort(wn)
	// Logged after the first attempt, not before it: createPort may have settled on
	// a lower SysEx limit than the default, and the line says which one is in use.
	b.infoOnce.Do(func() { b.logger().Info("virtual MIDI backend: teVirtualMIDI", "details", b.infoLocked()) })
	if err != nil {
		return nil, fmt.Errorf("vport: creating %q: %w", name, err)
	}
	p := &winPort{
		b:          b,
		name:       wn,
		h:          h,
		maxSysex:   sysex,
		stop:       make(chan struct{}),
		readerDone: make(chan struct{}),
		dead:       make(chan struct{}),
		q:          make(chan []byte, b.cfg.RxQueue),
		space:      make(chan struct{}, 1),
	}
	b.ports[name] = p
	go p.readLoop()
	go p.deliverLoop()

	log := b.logger()
	if wn.Altered() {
		log.Warn("port name has characters the teVirtualMIDI driver forbids; they were replaced with '-', "+
			"so applications see a different name than the network endpoint has",
			"name", wn.Requested, "effective", wn.Effective, "replaced", wn.Replaced)
	}
	if wn.LegacyTruncated() {
		log.Warn("port name is longer than 31 UTF-16 code units: the driver has the whole name, but Windows' legacy "+
			"MIDI API (WinMM: Chrome and Edge Web MIDI, most MIDI software) shows only the first 31",
			"name", wn.Requested, "units", wn.Units, "legacy_name", wn.Legacy)
	}
	if len(sameLegacy) > 0 {
		sort.Strings(sameLegacy)
		log.Warn("two ports have the same name in Windows' legacy MIDI API (WinMM), where applications cannot "+
			"tell them apart",
			"name", wn.Requested, "also", strings.Join(sameLegacy, " | "), "legacy_name", wn.Legacy)
	}
	return p, nil
}

// winCollisionMessage says why a port named n cannot be created next to the
// existing port o, when the driver would be given the same name for both: the
// replacement of forbidden characters made two requested names one. It names both
// requested names and the one driver name, and says which of them was altered.
// Which endpoint gets the driver name is a matter of which was created first; the
// port that exists is not closed to make room (it may be in use), so the exact name
// can lose to an altered one that was there first.
func winCollisionMessage(n, o winName) string {
	switch {
	case n.Altered() && o.Altered():
		return fmt.Sprintf("vport: creating %q: the driver forbids some of its characters, and with them replaced it is %q, "+
			"which the existing port %q has as well after the same replacement", n.Requested, n.Effective, o.Requested)
	case n.Altered():
		return fmt.Sprintf("vport: creating %q: the driver forbids some of its characters, and with them replaced it is %q, "+
			"the name of the existing port %q", n.Requested, n.Effective, o.Requested)
	}
	return fmt.Sprintf("vport: creating %q: the existing port %q had characters the driver forbids replaced, and so already "+
		"holds the driver name %q; which of the two names gets it depends on which was created first", n.Requested, o.Requested, o.Effective)
}

// createPort asks the driver for a port named wn.Effective, with the
// maxSysexLength the backend currently works with, and returns it with the value
// that was accepted. b.mu is held.
//
// The default, teMaxSysexLimit, is the most the driver documents but this has never
// been run against the real driver, so a refusal (ERROR_BAD_ARGUMENTS or
// ERROR_INVALID_PARAMETER) is answered with the next smaller value of
// teSysexFallbacks instead of failing every port. The value that works is
// remembered for later ports and logged, since applications' SysEx messages
// longer than it are dropped by the driver. A value the user chose is not
// negotiated: the refusal is reported, naming the variable.
func (b *winBackend) createPort(wn winName) (teHandle, uint32, error) {
	sysex := b.maxSysex
	var tried []uint32
	for {
		h, err := b.api.CreatePort(wn.Effective, sysex, teFlagParseRX)
		if err == nil {
			if sysex != b.maxSysex {
				b.logger().Warn("the teVirtualMIDI driver refused the SysEx size limit it was asked for; ports are created "+
					"with a lower one, and SysEx messages longer than that, which applications send to them, are "+
					"dropped by the driver without any notice",
					"refused", tried, "using", sysex)
			}
			b.maxSysex, b.sysexConfirmed = sysex, true
			return h, sysex, nil
		}
		var e teErrno
		refused := errors.As(err, &e) && (e == teErrBadArguments || e == teErrInvalidParameter)
		if !refused || b.sysexExplicit || b.sysexConfirmed {
			err = winCreateError(wn, err, b.cfg.EmulatedARM64)
			if refused && b.sysexExplicit {
				err = fmt.Errorf("%w; maxSysexLength was %d, as set by %s: if that is what the driver objects to, set a smaller value", err, sysex, teMaxSysexEnv)
			}
			return 0, sysex, err
		}
		next, ok := winNextSysex(sysex)
		if !ok {
			err = winCreateError(wn, err, b.cfg.EmulatedARM64)
			return 0, sysex, fmt.Errorf("%w (maxSysexLength tried: %v)", err, append(tried, sysex))
		}
		tried = append(tried, sysex)
		sysex = next
	}
}

// winNextSysex returns the largest of teSysexFallbacks that is smaller than cur.
func winNextSysex(cur uint32) (uint32, bool) {
	for _, f := range teSysexFallbacks {
		if f < cur {
			return f, true
		}
	}
	return 0, false
}

// forget removes p from the set of ports once its name is free again.
func (b *winBackend) forget(p *winPort) {
	b.mu.Lock()
	if b.ports[p.name.Requested] == p {
		delete(b.ports, p.name.Requested)
	}
	b.mu.Unlock()
}

// Close closes every port. The DLL stays loaded for the life of the process:
// there is no call to unload it, and another backend may follow.
func (b *winBackend) Close() error {
	b.mu.Lock()
	b.closed = true
	ports := make([]*winPort, 0, len(b.ports))
	for _, p := range b.ports {
		ports = append(ports, p)
	}
	b.mu.Unlock()
	var errs []error
	for _, p := range ports {
		if err := p.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ---- one port --------------------------------------------------------------------

type winPort struct {
	b        *winBackend
	name     winName
	h        teHandle
	maxSysex uint32 // the maxSysexLength the driver accepted for this port

	// sendMu serialises SendData (the DLL allows one at a time) and protects the
	// fields below it.
	sendMu    sync.Mutex
	framer    winFramer
	strayWarn winDropWarn // bytes dropped by the framer
	bigWarn   winDropWarn // SysEx messages over winMaxSysex

	stop       chan struct{} // closed when Close begins
	readerDone chan struct{} // closed when the reader has left the DLL for good

	// dead is closed, after deadErr is set, when the port has died by itself.
	dead     chan struct{}
	deadOnce sync.Once
	deadErr  error

	handler atomic.Pointer[func([]byte)]
	q       chan []byte
	dropped atomic.Uint64
	// qBytes is the number of bytes in q (and in the one command the handler may
	// have just taken off it), under qMu. space is signalled whenever the handler
	// takes a command off q, for a reader that waits for room.
	qMu    sync.Mutex
	qBytes int
	space  chan struct{}

	closeOnce sync.Once
	closeErr  error
}

// Name is the name the port was requested with.
func (p *winPort) Name() string { return p.name.Requested }

// EffectiveName is the name the driver was given, which differs from Name when
// the driver forbids characters in it. WinMM applications show at most its first
// 31 UTF-16 code units. Reached with a type assertion on the Port.
func (p *winPort) EffectiveName() string { return p.name.Effective }

func (p *winPort) Stats() Stats { return Stats{RxDropped: p.dropped.Load()} }

func (p *winPort) OnReceive(fn func([]byte)) {
	if fn == nil {
		p.handler.Store(nil)
		return
	}
	p.handler.Store(&fn)
}

func (p *winPort) stopping() bool {
	select {
	case <-p.stop:
		return true
	default:
		return false
	}
}

// Done is closed when the port has died by itself: the driver was disabled or is
// being updated, GetData failed for good, or the driver says the port does not
// exist any more. Err then says why, and Emit fails with it. A port closed by
// Close does not die in this sense. The caller (the engine) is meant to Close
// the port and create it again; Close works on a dead port. Reached with a type
// assertion on the Port.
func (p *winPort) Done() <-chan struct{} { return p.dead }

// Err is nil while the port lives, and why it died after Done is closed.
func (p *winPort) Err() error {
	select {
	case <-p.dead:
		return p.deadErr
	default:
		return nil
	}
}

var _ interface {
	Done() <-chan struct{}
	Err() error
} = (*winPort)(nil)

// die records that the port has died by itself, once. The first cause is the one
// that is kept and logged.
func (p *winPort) die(err error) {
	p.deadOnce.Do(func() {
		p.deadErr = err
		close(p.dead)
		p.b.logger().Warn("virtual MIDI port died: nothing is forwarded to or from it any more until it is closed and "+
			"created again",
			"name", p.name.Requested, "err", err,
			"hint", "if loopMIDI or rtpMIDI is being updated or disabled, that is why; emmterm cannot unload the "+
				"teVirtualMIDI DLL, so quit it before updating them or the installer may ask for a reboot")
	})
}

// Emit sends b out of the port's source. b is cut into whole commands first
// (winFramer), so a SysEx message that arrives in several Emit calls goes to the
// driver as one. Bytes that cannot belong to any command, and SysEx messages over
// the driver's limit for one call, are dropped and logged (see logDrops). On a
// port that has died (Done) it fails with Err.
func (p *winPort) Emit(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	if p.stopping() {
		return errPortClosed
	}
	if err := p.Err(); err != nil {
		return err
	}
	over := p.framer.oversize
	dropped, err := p.framer.Feed(b, func(msg []byte) error {
		serr := p.b.api.SendData(p.h, msg)
		if serr == nil {
			return nil
		}
		werr := fmt.Errorf("vport: port %q: %w", p.name.Requested, teError("virtualMIDISendData", serr))
		// The driver says the port does not exist: it was disabled or is being
		// updated, and no later call can succeed. (Not while closing: Shutdown makes
		// every call fail that way, which is no news.)
		var en teErrno
		if errors.As(serr, &en) && en == teErrInvalidHandle && !p.stopping() {
			p.die(werr)
		}
		return werr
	})
	p.logDrops(p.b.now(), uint64(dropped), uint64(p.framer.oversize-over), false)
	return err
}

// winDropWarn limits a recurring warning to one line per interval per port. The
// first event is reported at once; later ones are counted and reported with the
// next event or Emit after the interval, or at Close, so that none goes unmentioned
// for good and a burst cannot flood the log.
type winDropWarn struct {
	last    time.Time // when a line was last due; zero until then
	pending uint64    // events since then
}

// report adds n events seen at now and returns how many are to be mentioned in a
// line now: all pending ones, or 0 while the interval since the last line has
// not passed (force ends it, for Close).
func (w *winDropWarn) report(now time.Time, n uint64, every time.Duration, force bool) uint64 {
	w.pending += n
	if w.pending == 0 || (!force && !w.last.IsZero() && now.Sub(w.last) < every) {
		return 0
	}
	out := w.pending
	w.pending, w.last = 0, now
	return out
}

// logDrops reports MIDI data that did not reach the driver: bytes (that belong to
// no command, or a SysEx message that was cut short) and whole SysEx messages that
// are over winMaxSysex, the driver's limit for one call. Each kind has its own
// limit of one warning per cfg.DropLogEvery per port, mentioning how many there
// were since the last, so that a stray byte early on does not use up the warning
// that a lost patch dump deserves. Drops that are not mentioned right away are
// logged at debug level. The caller holds sendMu.
func (p *winPort) logDrops(now time.Time, nbytes, sysex uint64, force bool) {
	every := p.b.cfg.DropLogEvery
	log := p.b.logger()
	if n := p.strayWarn.report(now, nbytes, every, force); n > 0 {
		log.Warn(fmt.Sprintf("MIDI bytes were dropped instead of being sent to the virtual port: bytes that belong to no "+
			"command, or a SysEx message that was cut short; logged at most once per %v per port, with the number "+
			"dropped since the last line", every),
			"name", p.name.Requested, "dropped", n)
	} else if nbytes > 0 {
		log.Debug("MIDI bytes were dropped instead of being sent to the virtual port (not repeated as a warning yet)",
			"name", p.name.Requested, "dropped", nbytes)
	}
	if n := p.bigWarn.report(now, sysex, every, force); n > 0 {
		log.Warn(fmt.Sprintf("SysEx messages were dropped, not sent to the virtual port: the driver accepts at most %d "+
			"bytes in one call and a SysEx message cannot be split; logged at most once per %v per port, with the number "+
			"dropped since the last line", winMaxSysex, every),
			"name", p.name.Requested, "messages", n, "limit", winMaxSysex)
	} else if sysex > 0 {
		log.Debug("SysEx messages over the driver's limit were dropped (not repeated as a warning yet)",
			"name", p.name.Requested, "messages", sysex)
	}
}

// readLoop is the one goroutine per port that sits in GetData. It leaves when
// Shutdown aborts the call during Close (quietly), or when the port dies by
// itself (die: Done, Err).
func (p *winPort) readLoop() {
	defer close(p.readerDone)
	cfg := p.b.cfg
	buf := make([]byte, int(p.maxSysex)+teGetHeadroom)
	var empties int // consecutive successful GetData calls that returned nothing
	var emptiesSince time.Time
	for !p.stopping() {
		n, err := p.b.api.GetData(p.h, buf)
		if p.stopping() {
			return // aborted by Shutdown, or raced with it: either way, closing
		}
		if err != nil {
			if n > len(buf) && n <= teMaxGetBuffer {
				buf = make([]byte, n) // the command is still queued in the driver; ask again with room for it
				continue
			}
			werr := teError("virtualMIDIGetData", err)
			if n > teMaxGetBuffer {
				werr = fmt.Errorf("%w; the command it reports is %d bytes long, more than the %d this program accepts", werr, n, teMaxGetBuffer)
			}
			p.die(fmt.Errorf("vport: port %q: receiving failed: %w", p.name.Requested, werr))
			return
		}
		if n == 0 {
			// Nothing in the SDK says a successful GetData can return no data. The
			// callback interface signals a deactivated driver with an empty delivery,
			// so it may be that here, but one empty result is harmless, and a
			// deactivated driver is also reported by errors. Only a driver that keeps
			// answering at once without data would make this loop spin: that is
			// treated as the port being dead.
			now := p.b.now()
			if empties == 0 || now.Sub(emptiesSince) >= cfg.EmptyWindow {
				empties, emptiesSince = 0, now
			}
			if empties++; empties >= cfg.EmptyReads {
				p.die(fmt.Errorf("vport: port %q: virtualMIDIGetData keeps returning without data (%d times within %v): "+
					"the driver was probably deactivated or is being updated", p.name.Requested, empties, cfg.EmptyWindow))
				return
			}
			continue
		}
		empties = 0
		p.deliver(append([]byte(nil), buf[:n]...))
	}
}

// enqueue puts b on the queue if there is room for it, by count and by bytes. An
// empty queue takes any command: the byte limit must not refuse a command for
// good.
func (p *winPort) enqueue(b []byte) bool {
	p.qMu.Lock()
	defer p.qMu.Unlock()
	if p.qBytes > 0 && p.qBytes+len(b) > p.b.cfg.RxBytes {
		return false
	}
	select {
	case p.q <- b:
		p.qBytes += len(b)
		return true
	default:
		return false
	}
}

// deliver queues b for the handler, and only if the queue is full (by count or by
// bytes) waits a moment (back-pressure on the driver) before giving up on this
// command, which is then counted in Stats.RxDropped.
func (p *winPort) deliver(b []byte) {
	if p.enqueue(b) {
		return
	}
	t := time.NewTimer(p.b.cfg.RxGrace)
	defer t.Stop()
	for {
		select {
		case <-p.space:
			if p.enqueue(b) {
				return
			}
		case <-t.C:
			p.dropped.Add(1)
			return
		case <-p.stop:
			return
		}
	}
}

func (p *winPort) deliverLoop() {
	for {
		select {
		case b := <-p.q:
			p.qMu.Lock()
			p.qBytes -= len(b)
			p.qMu.Unlock()
			select {
			case p.space <- struct{}{}:
			default:
			}
			if h := p.handler.Load(); h != nil {
				(*h)(b)
			} else {
				p.dropped.Add(1)
			}
		case <-p.stop:
			return
		}
	}
}

// Close removes the port. It returns once Windows has released the name, so the
// same name can be created again right away, unless the driver does not answer in
// time (see winReaderStop, winSendStop and winClosePortWait); then it returns an
// error, the name stays reserved in this backend, and the operating system
// removes the port when the process ends. Safe to call more than once and while
// Emit runs, and on a port that has died by itself.
//
// The order is the one the SDK prescribes for polling ports: mark the port as
// closing, shut it down (which aborts the blocked GetData), wait for the reader
// to be out of the DLL, wait for an Emit that is in SendData, and only then
// ClosePort.
func (p *winPort) Close() error {
	p.closeOnce.Do(func() { p.closeErr = p.close() })
	return p.closeErr
}

func (p *winPort) close() error {
	close(p.stop)
	// A SendData that is in flight when Shutdown arrives fails (the header says
	// every call but ClosePort does after Shutdown); it cannot crash.
	shutdownErr := p.b.api.Shutdown(p.h)
	stuck := func(err error) error {
		if shutdownErr != nil {
			err = fmt.Errorf("%w (%w)", err, teError("virtualMIDIShutdown", shutdownErr))
		}
		return err
	}

	t := time.NewTimer(p.b.cfg.ReaderStop)
	defer t.Stop()
	select {
	case <-p.readerDone:
	case <-t.C:
		// ClosePort with a GetData still inside the DLL is not allowed, and the
		// handle must stay valid for it: leave the port until the process ends.
		return stuck(fmt.Errorf("vport: port %q: the driver did not release its reader within %v after shutdown",
			p.name.Requested, p.b.cfg.ReaderStop))
	}

	// ClosePort must not overlap a SendData either, and Shutdown is not documented
	// to abort one. One goroutine waits for an Emit that is inside SendData (taking
	// sendMu is the barrier: one that starts later finds p.stop closed and never
	// touches the handle, so after this the handle is ours alone) and then closes
	// the port. If that Emit does not return in time, Close gives up on the port
	// for now but the goroutine closes it as soon as the Emit does come back, which
	// frees the name.
	barrier := make(chan struct{})
	closed := make(chan struct{})
	go func() {
		p.sendMu.Lock()
		p.logDrops(p.b.now(), 0, 0, true) // whatever the rate limit has held back
		p.sendMu.Unlock()
		close(barrier)
		p.b.api.ClosePort(p.h)
		p.b.forget(p)
		close(closed)
	}()
	st := time.NewTimer(p.b.cfg.SendStop)
	defer st.Stop()
	select {
	case <-barrier:
	case <-st.C:
		return stuck(fmt.Errorf("vport: port %q: a SendData call did not return within %v after shutdown; the port is "+
			"closed when it does, until then the name stays reserved", p.name.Requested, p.b.cfg.SendStop))
	}
	ct := time.NewTimer(p.b.cfg.ClosePort)
	defer ct.Stop()
	select {
	case <-closed:
		return nil
	case <-ct.C:
		return fmt.Errorf("vport: port %q: the driver has not removed it after %v; closing continues in the background",
			p.name.Requested, p.b.cfg.ClosePort)
	}
}
