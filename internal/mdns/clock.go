package mdns

import "time"

// Clock is the time source of a Browser. It exists so that tests can drive every
// timer deterministically; production code uses the system clock.
type Clock interface {
	Now() time.Time
	NewTimer(d time.Duration) Timer
}

// Timer is the part of time.Timer the run loop uses.
type Timer interface {
	C() <-chan time.Time
	Stop() bool
	Reset(d time.Duration) bool
}

type systemClock struct{}

// Now returns the wall-clock time with the monotonic reading stripped. That is
// deliberate: the monotonic clock does not advance while the machine sleeps
// (macOS, Linux), and the engine detects a wake from sleep as a jump of this
// clock between two consecutive iterations of the run loop.
func (systemClock) Now() time.Time { return time.Now().Round(0) }

func (systemClock) NewTimer(d time.Duration) Timer { return sysTimer{time.NewTimer(d)} }

type sysTimer struct{ *time.Timer }

func (t sysTimer) C() <-chan time.Time { return t.Timer.C }
