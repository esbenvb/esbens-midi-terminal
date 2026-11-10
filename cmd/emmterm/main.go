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
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"emmterm/internal/discover"
	"emmterm/internal/terminal"
	"emmterm/internal/vport"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "run":
		err = run(os.Args[2:])
	case "list":
		err = list()
	case "browse":
		err = browse(os.Args[2:])
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "emmterm: unknown command %q\n\n", os.Args[1])
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "emmterm:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage: emmterm <command> [flags]

  run      bridge network MIDI endpoints to local MIDI devices of the same name
  browse   print the network MIDI endpoints found on the network, as they appear
  list     print every local MIDI source and destination, as other apps see them

Run "emmterm <command> -h" for a command's flags.`)
	os.Exit(2)
}

// stringList is a repeatable / comma-separated flag.
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			*s = append(*s, p)
		}
	}
	return nil
}

func run(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	var only stringList
	fs.Var(&only, "only", "bridge only endpoints whose name or host matches a glob (repeatable, comma-separated), case-insensitive, * and ? only, e.g. 'Digitakt' or 'emm*'")
	localName := fs.String("local-name", "", "session name shown to the endpoints (default: this machine's host name)")
	grace := fs.Duration("grace", 15*time.Second, "keep a vanished endpoint's port this long before removing it")
	includeLocal := fs.Bool("include-local", false, "also bridge services announced from this machine (normally ignored: e.g. this Mac's own Network MIDI session)")
	level := fs.String("log-level", "info", "debug, info, warn or error")
	_ = fs.Parse(args)

	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(*level)); err != nil {
		return fmt.Errorf("bad -log-level %q", *level)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))

	accept := func(ep discover.Endpoint) bool {
		if ep.Local && !*includeLocal {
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
		return false
	}

	vb, err := vport.NewBackend("Esben's MIDI Terminal")
	if err != nil {
		return err
	}
	defer vb.Close()
	d, err := discover.New(log)
	if err != nil {
		return err
	}
	defer d.Close()

	eng := terminal.New(terminal.Config{
		LocalName: *localName,
		Accept:    accept,
		Grace:     *grace,
		Log:       log,
		OnStatus: func(s terminal.Status) {
			detail := ""
			switch {
			case s.State == terminal.Connected:
				detail = fmt.Sprintf("  %s:%d", s.Host, s.Port)
			case s.LastError != "":
				detail = "  (" + s.LastError + ")"
			}
			fmt.Printf("%-10s %q%s\n", s.State, s.Name, detail)
		},
	}, d, vb)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Info("watching for network MIDI endpoints; Ctrl-C to stop")
	err = eng.Run(ctx)
	if err != nil && ctx.Err() != nil {
		err = nil // asked to stop
	}
	return err
}

// list prints every MIDI source and destination the system knows, so what
// other applications will see can be checked against the endpoint names.
func list() error {
	eps, err := vport.ListEndpoints()
	if err != nil {
		return err
	}
	for _, e := range eps {
		fmt.Printf("%-11s id=%-11d name=%q display=%q\n", e.Kind, e.UniqueID, e.Name, e.DisplayName)
	}
	return nil
}

// browse prints what discovery reports, with names quoted so that any
// difference from what was announced is visible.
func browse(args []string) error {
	fs := flag.NewFlagSet("browse", flag.ExitOnError)
	timeout := fs.Duration("t", 10*time.Second, "how long to watch (0 = until interrupted)")
	_ = fs.Parse(args)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *timeout)
		defer cancel()
	}
	d, err := discover.New(nil)
	if err != nil {
		return err
	}
	defer d.Close()
	events, err := d.Browse(ctx)
	if err != nil {
		return err
	}
	for ev := range events {
		e := ev.Endpoint
		host, _ := e.Target()
		fmt.Printf("%-7s %q  %s:%d  host=%s local=%v txt=%v\n", ev.Kind, e.Name, host, e.Port, e.Host, e.Local, e.TXT)
	}
	return nil
}
