package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestFirstInterruptReleasesTheSignalsAndEndsTheContext(t *testing.T) {
	var buf bytes.Buffer
	sigs := make(chan os.Signal, 1)
	var released atomic.Int32
	releasedWhenDone := make(chan int32, 1)
	var ctx context.Context
	ctx, cancel := watchSignals(context.Background(), fixedLogger(&buf, slog.LevelDebug), sigs, func() { released.Add(1) })
	defer cancel()
	go func() {
		<-ctx.Done()
		releasedWhenDone <- released.Load()
	}()

	sigs <- syscall.SIGTERM
	select {
	case n := <-releasedWhenDone:
		// Released before the context ended: by the time anything reacts to the
		// shutdown, a second Ctrl-C already has its default effect.
		if n != 1 {
			t.Errorf("signals released %d times by the time the context ended, want 1", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the context did not end on a signal")
	}
	if out := buf.String(); !strings.Contains(out, "shutting down") || !strings.Contains(out, "Ctrl-C again") {
		t.Errorf("log %q does not say that shutdown began and that a second Ctrl-C forces an exit", out)
	}
}

func TestSignalsAreReleasedWhenTheCallerEndsFirst(t *testing.T) {
	released := make(chan struct{})
	_, cancel := watchSignals(context.Background(), fixedLogger(&bytes.Buffer{}, slog.LevelDebug), make(chan os.Signal), func() { close(released) })
	cancel()
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("the signal handler stayed installed after the context ended")
	}
}

// Both answers of "was SIGHUP ignored at the start", without touching the
// process: signal.Ignore and signal.Reset cannot be undone in-process, and a test
// that did would break every later test and child that inherits the disposition.
func TestShutdownSignalsIncludeSighupUnlessItIsIgnored(t *testing.T) {
	has := func(sigs []os.Signal, want os.Signal) bool {
		for _, s := range sigs {
			if s == want {
				return true
			}
		}
		return false
	}
	free := shutdownSignals(func(os.Signal) bool { return false })
	if !has(free, syscall.SIGHUP) {
		t.Error("SIGHUP is not among the shutdown signals")
	}
	askedAbout := map[os.Signal]bool{}
	nohup := shutdownSignals(func(s os.Signal) bool { askedAbout[s] = true; return s == syscall.SIGHUP })
	if has(nohup, syscall.SIGHUP) {
		t.Error("SIGHUP is caught although it is ignored: that would undo nohup")
	}
	if len(askedAbout) != 1 || !askedAbout[syscall.SIGHUP] {
		t.Errorf("asked about %v, want SIGHUP only: Ctrl-C and SIGTERM are always caught", askedAbout)
	}
	for _, sigs := range [][]os.Signal{free, nohup} {
		if !has(sigs, os.Interrupt) || !has(sigs, syscall.SIGTERM) {
			t.Errorf("shutdown signals %v lack Ctrl-C or SIGTERM", sigs)
		}
	}
}
