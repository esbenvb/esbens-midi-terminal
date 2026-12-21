// Command emmterm bridges Esben's MIDI Mainframe network MIDI endpoints to
// local MIDI devices that carry exactly the same names.
//
// Every _apple-midi._udp service found on the network becomes a local MIDI
// source+destination pair named exactly like the service, wired to an
// AppleMIDI session with it, so patch and management software that looks
// devices up by name finds them.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"emmterm/internal/discover"
	"emmterm/internal/hostmidi"
	"emmterm/internal/terminal"
	"emmterm/internal/usbbridge"
	"emmterm/internal/vport"
)

func main() {
	os.Exit(exitStatus(dispatch(os.Args[1:])))
}

// dispatch runs the command args[0] names. A request for help is flag.ErrHelp
// (a clean exit, like a subcommand's -h), a missing or unknown command a usage
// error (status 2); in both the usage has been printed.
func dispatch(args []string) error {
	if len(args) < 1 {
		usage()
		return usageError{errors.New("no command given")}
	}
	switch args[0] {
	case "run":
		return run(args[1:])
	case "usb":
		return usb(args[1:])
	case "list":
		return list(args[1:])
	case "browse":
		return browse(args[1:])
	case "driver":
		return driver(args[1:])
	case "-h", "--help", "help":
		usage()
		return flag.ErrHelp
	}
	fmt.Fprintf(usageOut, "emmterm: unknown command %q\n\n", args[0])
	usage()
	return usageError{fmt.Errorf("unknown command %q", args[0])}
}

// usageError is a mistake in how a command was called. Whoever returns it has
// already told the user what was wrong and printed the command's usage, so main
// only exits (with status 2, as the flag package does).
type usageError struct{ error }

// exitStatus reports err the way main ends: 0 for none or for -h, 2 for a usage
// error (already explained), 1 for anything else (printed here).
func exitStatus(err error) int {
	var ue usageError
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.As(err, &ue):
		return 2
	}
	fmt.Fprintln(os.Stderr, "emmterm:", err)
	return 1
}

// usageOut is where flag errors and usage texts go (a variable for the tests).
var usageOut io.Writer = os.Stderr

// flagSet is a command's flag set: it reports its own errors and usage on
// usageOut and leaves ending the process to main.
func flagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(usageOut)
	fs.Usage = func() {
		flags := false
		fs.VisitAll(func(*flag.Flag) { flags = true })
		if flags {
			fmt.Fprintf(fs.Output(), "usage: emmterm %s [flags]\n", name)
			fs.PrintDefaults()
		} else {
			fmt.Fprintf(fs.Output(), "usage: emmterm %s\n", name)
		}
	}
	return fs
}

// parse parses a command's arguments. What is left over after the flags is
// refused: nothing takes positional arguments, and flag stops at the first one,
// so "run --only JT MINI" would otherwise filter on JT and drop MINI without a
// word, and "run extra" bridge everything on the network.
func parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return usageError{err} // flag has printed what was wrong, and the usage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(fs.Output(), "emmterm %s: unexpected argument %q (arguments follow a flag, and a value with spaces needs quotes, as in --only 'JT MINI')\n",
			fs.Name(), fs.Arg(0))
		fs.Usage()
		return usageError{fmt.Errorf("unexpected argument %q", fs.Arg(0))}
	}
	return nil
}

// badFlag reports an unusable flag value as a usage error.
func badFlag(fs *flag.FlagSet, format string, a ...any) error {
	msg := fmt.Sprintf(format, a...)
	fmt.Fprintf(fs.Output(), "emmterm %s: %s\n", fs.Name(), msg)
	fs.Usage()
	return usageError{errors.New(msg)}
}

// usage prints the top-level usage, where the commands' usage goes.
func usage() {
	fmt.Fprintln(usageOut, `usage: emmterm <command> [flags]

  run      bridge network MIDI endpoints to local MIDI devices of the same name
  usb      give each port of the router's USB connection a local MIDI device of its own name
  browse   print the network MIDI endpoints found on the network, as they appear
  list     print every local MIDI source and destination, as other apps see them
  driver   install, uninstall or status: the macOS driver that lets big SysEx dumps through at full speed

Run "emmterm <command> -h" for a command's flags.`)
}

// stringList is a repeatable / comma-separated flag.
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

// Set adds the non-empty items of v. A value that adds none is an error: a filter
// that was asked for and came out empty would otherwise mean "no filter" and
// bridge every endpoint on the network (--only "$DEVICES" with DEVICES unset).
// Empty items between others ("a,,b", "a,") are tolerated.
func (s *stringList) Set(v string) error {
	n := len(*s)
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			*s = append(*s, p)
		}
	}
	if len(*s) == n {
		return errors.New("needs at least one non-empty pattern")
	}
	return nil
}

// runOptions are what run's command line says.
type runOptions struct {
	only         stringList
	localName    string
	grace        time.Duration
	includeLocal bool
	noResend     bool
	level        slog.Level
}

// parseRun reads and checks run's command line. It starts nothing, so that what
// is refused can be tested without a test that goes wrong bridging the network.
func parseRun(args []string) (runOptions, error) {
	fs := flagSet("run")
	var o runOptions
	fs.Var(&o.only, "only", "bridge only endpoints whose name or host matches a glob (repeatable, comma-separated), case-insensitive, * and ? only, e.g. 'Digitakt' or 'emm*'")
	fs.StringVar(&o.localName, "local-name", "", "session name shown to the endpoints (default: this machine's host name)")
	fs.DurationVar(&o.grace, "grace", 15*time.Second, "keep the port of an endpoint that is gone from discovery this long after its session (if any) has ended, before removing it")
	fs.BoolVar(&o.includeLocal, "include-local", false, "also bridge services announced from this machine (normally ignored: e.g. this Mac's own Network MIDI session)")
	fs.BoolVar(&o.noResend, "no-resend", false, "never offer packet resend, not even to endpoints that have it (the router); a session then loses what the network loses, as with any other endpoint")
	level := fs.String("log-level", "info", "debug, info, warn or error")
	if err := parse(fs, args); err != nil {
		return o, err
	}
	if o.grace <= 0 { // the engine would quietly use its default instead
		return o, badFlag(fs, "-grace must be longer than 0 (it is %v), for example 15s", o.grace)
	}
	if err := o.level.UnmarshalText([]byte(*level)); err != nil {
		return o, badFlag(fs, "bad -log-level %q: use debug, info, warn or error", *level)
	}
	return o, nil
}

func run(args []string) error {
	o, err := parseRun(args)
	if err != nil {
		return err
	}
	log := newLogger(os.Stderr, o.level)
	accept := newAccept(o.only, o.includeLocal, log)

	slog.SetDefault(log) // so nothing logs in a different format
	vb, err := vport.NewBackend("Esben's MIDI Terminal")
	if err != nil {
		return err
	}
	defer vb.Close()
	// An optional backend extra: the Windows backend warns about names that
	// Windows will alter or cut, and says which driver it found (once, at its
	// first Create, so this does not log that as well).
	if s, ok := vb.(interface{ SetLogger(*slog.Logger) }); ok {
		s.SetLogger(log)
	}
	d, err := discover.New(log)
	if err != nil {
		return err
	}
	defer d.Close()

	eng := terminal.New(terminal.Config{
		LocalName: o.localName,
		Accept:    accept,
		Grace:     o.grace,
		NoResend:  o.noResend,
		Log:       log, // every state change is logged by the engine, with a timestamp
	}, d, vb)

	ctx, stop := interruptContext(log)
	defer stop()
	log.Info("watching for network MIDI endpoints; Ctrl-C to stop")
	err = eng.Run(ctx)
	if err != nil && ctx.Err() != nil {
		err = nil // asked to stop
	}
	return err
}

// usbOptions are what usb's command line says.
type usbOptions struct {
	device string
	only   stringList
	grace  time.Duration
	level  slog.Level
}

// parseUSB reads and checks usb's command line.
func parseUSB(args []string) (usbOptions, error) {
	fs := flagSet("usb")
	var o usbOptions
	fs.StringVar(&o.device, "device", usbbridge.DefaultDevice, "name of the USB-MIDI device whose ports are bridged (letter case ignored)")
	fs.Var(&o.only, "only", "bridge only ports whose name matches a glob (repeatable, comma-separated), case-insensitive, * and ? only")
	fs.DurationVar(&o.grace, "grace", 15*time.Second, "keep the local port of a USB port that has gone this long before removing it")
	level := fs.String("log-level", "info", "debug, info, warn or error")
	if err := parse(fs, args); err != nil {
		return o, err
	}
	if strings.TrimSpace(o.device) == "" {
		return o, badFlag(fs, "-device must not be empty")
	}
	if o.grace <= 0 {
		return o, badFlag(fs, "-grace must be longer than 0 (it is %v), for example 15s", o.grace)
	}
	if err := o.level.UnmarshalText([]byte(*level)); err != nil {
		return o, badFlag(fs, "bad -log-level %q: use debug, info, warn or error", *level)
	}
	return o, nil
}

// usb bridges the ports the router forwards over its own USB connection: each
// gets a local virtual port named exactly like it. It is an alternative to run,
// not an addition: the router announces the same instruments on the network
// under the same names, and two local devices called "JT MINI" help nobody.
func usb(args []string) error {
	o, err := parseUSB(args)
	if err != nil {
		return err
	}
	log := newLogger(os.Stderr, o.level)
	slog.SetDefault(log)

	sys, err := hostmidi.New("Esben's MIDI Terminal (USB)")
	if err != nil {
		return err
	}
	defer sys.Close()
	vb, err := vport.NewBackend("Esben's MIDI Terminal")
	if err != nil {
		return err
	}
	defer vb.Close()
	if s, ok := vb.(interface{ SetLogger(*slog.Logger) }); ok {
		s.SetLogger(log)
	}

	var accept func(string) bool
	if len(o.only) > 0 {
		accept = func(name string) bool {
			for _, p := range o.only {
				if matchGlob(p, name) {
					return true
				}
			}
			return false
		}
	}
	br := usbbridge.New(usbbridge.Config{Device: o.device, Accept: accept, Grace: o.grace, Log: log}, sys, vb)

	ctx, stop := interruptContext(log)
	defer stop()
	log.Info("bridging the USB ports of the router; Ctrl-C to stop", "device", o.device)
	err = br.Run(ctx)
	if err != nil && ctx.Err() != nil {
		err = nil // asked to stop
	}
	return err
}

// newAccept is the engine's filter, built from the flags. An endpoint that
// --only turns away is said so once, at info level: a filter that matches nothing
// (a misspelt name, a pattern with a space that was not quoted) would otherwise
// leave "run" looking like it was working while it bridges nothing.
func newAccept(only stringList, includeLocal bool, log *slog.Logger) func(discover.Endpoint) bool {
	var mu sync.Mutex
	told := map[string]bool{}
	return func(ep discover.Endpoint) bool {
		if ep.Local && !includeLocal {
			return false
		}
		if len(only) == 0 {
			return true
		}
		host := strings.TrimSuffix(ep.Host, ".")
		for _, p := range only {
			// "emm-2.local" is also selectable as plain "emm-2".
			if matchGlob(p, ep.Name) || matchGlob(p, host) || matchGlob(p, strings.TrimSuffix(host, ".local")) {
				return true
			}
		}
		mu.Lock()
		first := !told[ep.Name]
		told[ep.Name] = true
		mu.Unlock()
		if first {
			log.Info("not bridging endpoint: it does not match --only", "name", ep.Name, "host", host, "only", strings.Join(only, ","))
		}
		return false
	}
}

// list prints every MIDI source and destination the system knows, so what
// other applications will see can be checked against the endpoint names.
func list(args []string) error {
	if err := parse(flagSet("list"), args); err != nil { // no flags of its own, but -h and typos are answered
		return err
	}
	eps, err := vport.ListEndpoints()
	if err != nil {
		return err
	}
	for _, e := range eps {
		fmt.Printf("%-11s id=%-11d name=%q display=%q\n", e.Kind, e.UniqueID, e.Name, e.DisplayName)
	}
	return nil
}

// driver manages the CoreMIDI driver (internal/cmdriver).
func driver(args []string) error {
	fs := flagSet("driver")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), `usage: emmterm driver install | uninstall | status

  install     install the macOS driver for this user
  uninstall   remove it
  status      say whether it is installed and works

install and uninstall restart the Mac's MIDI server: every program that uses MIDI
loses its connection and has to be restarted.`)
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return usageError{err}
	}
	if fs.NArg() == 1 {
		switch fs.Arg(0) {
		case "install":
			return driverInstall()
		case "uninstall":
			return driverUninstall()
		case "status":
			return driverStatus()
		}
	}
	return badFlag(fs, "needs one of install, uninstall or status")
}

// browse prints what discovery reports, with names quoted so that any
// difference from what was announced is visible.
func browse(args []string) error {
	fs := flagSet("browse")
	timeout := fs.Duration("t", 10*time.Second, "how long to watch (0 = until interrupted)")
	if err := parse(fs, args); err != nil {
		return err
	}
	if *timeout < 0 {
		return badFlag(fs, "-t must not be negative (it is %v); 0 watches until interrupted", *timeout)
	}

	log := browseLogger(os.Stderr)
	ctx, stop := interruptContext(log)
	defer stop()
	if *timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *timeout)
		defer cancel()
	}
	d, err := discover.New(log)
	if err != nil {
		return err
	}
	defer d.Close()
	return watchEndpoints(ctx, d, os.Stdout, os.Stderr)
}

// browseLogger is the discoverer's logger for the browse command: at info level,
// not warnings only, because browse is the diagnostic command and what the
// discoverer says at info level is the diagnosis: which interfaces it asks on and,
// for a network that stays silent, that a firewall may be in the way (the pure-Go
// discoverer); on macOS the system's DNS-SD reports a denied Local Network
// permission as an error, which is shown at any level.
func browseLogger(w io.Writer) *slog.Logger { return newLogger(w, slog.LevelInfo) }

// watchEndpoints prints every event d reports until ctx ends. If that was
// nothing at all it says so on errOut: a silent exit looks like success, and the
// discoverer's own hint about a silent network may not have come yet (it waits
// for as long as browse's default time).
func watchEndpoints(ctx context.Context, d discover.Discoverer, out, errOut io.Writer) error {
	started := time.Now()
	events, err := d.Browse(ctx)
	if err != nil {
		return err
	}
	n := 0
	for ev := range events {
		n++
		e := ev.Endpoint
		host, _ := e.Target()
		fmt.Fprintf(out, "%s %-7s %q  %s:%d  host=%s local=%v txt=%v\n", stamp(), ev.Kind, e.Name, host, e.Port, e.Host, e.Local, e.TXT)
	}
	if n == 0 {
		fmt.Fprintln(errOut, noEndpointsLine(time.Since(started)))
	}
	return nil
}

// noEndpointsLine is what browse says when it found nothing.
func noEndpointsLine(elapsed time.Duration) string {
	if elapsed >= 2*time.Second {
		elapsed = elapsed.Round(time.Second)
	} else {
		elapsed = elapsed.Round(100 * time.Millisecond)
	}
	return fmt.Sprintf("emmterm: no network MIDI endpoints found in %v. If some should be there, %s.", elapsed, noEndpointsAdvice)
}
