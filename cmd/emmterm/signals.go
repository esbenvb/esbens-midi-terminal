package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

// interruptContext returns a context that ends on the first Ctrl-C, SIGTERM or
// SIGHUP (the signal a closed terminal window or a dropped ssh session sends).
//
// Unlike signal.NotifyContext it gives the signals back at that moment: shutting
// down can take a while (on Windows each virtual port may need seconds to go),
// and with the handler still installed every further Ctrl-C would be swallowed,
// leaving no way out but killing the process from outside. After the first one,
// a second Ctrl-C or SIGTERM has its default effect and ends the process at once.
// (Unless that signal was inherited as ignored, as in a background job of a
// non-interactive shell: giving the handler back restores that, so only the
// shutdown's own 20 s limit is left.)
//
// SIGHUP is the exception, in both directions. It is caught only if the process
// was not started with it ignored (nohup, a service manager): signal.Notify would
// switch that off, and a "nohup emmterm run &" would then die with its terminal.
// Left alone, SIGHUP kills the process on the spot, with no goodbye to the
// endpoints, which then keep the session for their silence timeout (90 s for the
// mainframe). And after the first one it is ignored, not given back: a closing
// terminal delivers it twice (once from the tty, once from a shell that forwards
// its own hangup to its jobs, zsh does it a millisecond later), and the second one
// would otherwise end the process in the middle of the shutdown the first began.
// Windows has no SIGHUP to speak of: its console close, logoff and shutdown events
// arrive as SIGTERM, and syscall.SIGHUP exists there only so that this compiles.
func interruptContext(log *slog.Logger) (context.Context, context.CancelFunc) {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, shutdownSignals(signal.Ignored)...)
	return watchSignals(context.Background(), log, sigs, func() { releaseSignals(sigs) })
}

// releaseSignals gives back what interruptContext took (see there): SIGINT and
// SIGTERM revert to their default, SIGHUP is ignored.
func releaseSignals(sigs chan<- os.Signal) {
	// SIGHUP first: once Stop has run it has no handler, and a hangup that comes
	// before Ignore does would take its default and end the process.
	signal.Ignore(syscall.SIGHUP)
	signal.Stop(sigs)
}

// shutdownSignals are the signals that begin a clean shutdown. ignored says
// whether the process started with a signal ignored (signal.Ignored); a parameter
// so that both answers can be tested without touching the process's dispositions,
// which cannot be undone.
func shutdownSignals(ignored func(os.Signal) bool) []os.Signal {
	sigs := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !ignored(syscall.SIGHUP) {
		sigs = append(sigs, syscall.SIGHUP)
	}
	return sigs
}

// watchSignals is interruptContext with the signal source injected: it ends the
// returned context on the first value of sigs, calling release first so that the
// next signal is no longer caught (and logging that a second one forces an
// exit), or when parent ends or the returned cancel function is called.
func watchSignals(parent context.Context, log *slog.Logger, sigs <-chan os.Signal, release func()) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	go func() {
		select {
		case s := <-sigs:
			release()
			log.Info("shutting down; press Ctrl-C again to force exit", "signal", s.String())
			cancel()
		case <-ctx.Done():
			release()
		}
	}()
	return ctx, cancel
}
