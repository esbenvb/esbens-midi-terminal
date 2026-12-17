//go:build darwin && cgo

// Package cmrun keeps this process's view of the MIDI setup current.
//
// CoreMIDI caches the list of devices in each process and updates it from the run
// loop of the thread that made the process's first MIDI client. No Go thread runs
// a run loop, and without one MIDIGetNumberOfDevices and the rest answer for ever
// what they answered first: devices that come or go later are never noticed.
package cmrun

/*
#cgo LDFLAGS: -framework CoreMIDI -framework CoreFoundation
#include <CoreMIDI/CoreMIDI.h>
#include <CoreFoundation/CoreFoundation.h>

static void cmrunNotify(const MIDINotification *n, void *ref) {}
static void cmrunTick(CFRunLoopTimerRef t, void *info) {}

static int cmrunClient(void) {
	MIDIClientRef c = 0;
	return (int)MIDIClientCreate(CFSTR("emmterm setup"), cmrunNotify, NULL, &c);
}

static void cmrunLoop(void) {
	// (the timer keeps the loop from returning, should it have no other source)
	CFRunLoopTimerRef t = CFRunLoopTimerCreate(NULL, CFAbsoluteTimeGetCurrent() + 3600, 3600, 0, 0, cmrunTick, NULL);
	CFRunLoopAddTimer(CFRunLoopGetCurrent(), t, kCFRunLoopDefaultMode);
	CFRunLoopRun();
}
*/
import "C"

import (
	"fmt"
	"runtime"
	"sync"
)

var start = sync.OnceValue(func() error {
	ready := make(chan error)
	go func() {
		runtime.LockOSThread() // for good: the thread belongs to the loop
		if st := C.cmrunClient(); st != 0 {
			ready <- fmt.Errorf("MIDIClientCreate: OSStatus %d", int(st))
			return
		}
		ready <- nil
		C.cmrunLoop()
	}()
	return <-ready
})

// Start has to be called before anything else of CoreMIDI. Calls after the first
// do nothing.
func Start() error { return start() }
