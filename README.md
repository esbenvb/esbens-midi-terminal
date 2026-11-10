# Esben's MIDI Terminal (`emmterm`)

The client for [Esben's MIDI Mainframe](../esbens-midi-mainframe). The mainframe
exposes every instrument on a Raspberry Pi as its own RTP-MIDI (AppleMIDI)
endpoint. `emmterm` finds those endpoints and gives each one a **local MIDI
device with exactly the same name**, so patch and management software that looks
devices up by name finds them as if the instruments were plugged into this
computer.

```sh
make build
bin/emmterm run                          # bridge every network endpoint found
bin/emmterm run --only 'Hydrasynth*'     # only some (name or host glob; * and ? only)
bin/emmterm browse                       # what is on the network, names quoted
bin/emmterm list                         # what other apps on this Mac see
```

`run` flags: `--only`, `--local-name` (the session name the Pi shows for us),
`--grace` (how long a vanished endpoint's port is kept, default 15 s),
`--include-local` (also bridge services announced from this Mac, normally
skipped: this Mac's own Network MIDI session, a locally running `emmd`),
`--log-level`.

Platform: **macOS only for now.** The other platforms are two small seams away
(see Layout); nothing else is platform-specific.

## How it works

1. **Browse** Bonjour for `_apple-midi._udp`.
2. For each service create a **virtual CoreMIDI source + destination**, both named
   exactly the service's instance name.
3. Run an **AppleMIDI session** per service and pump bytes both ways, SysEx
   included. If the session drops it is redialled (re-resolving the name first,
   since a host can change address), and the local port stays, so apps never lose it.

macOS's built-in Network MIDI session cannot do this: CoreMIDI documents it as a
singleton representing *one* source/destination pair, named by Apple (on this
Mac: "Network RTP Session 2 …").

## How names stay exact

| Risk | What happens |
|---|---|
| mDNS libraries mangle names | A pure-Go library returned only 10 of 15 test names intact: non-ASCII and backslashes were corrupted (`Müller` became `M195188ller`). So discovery uses the system's own DNS-SD API, which returns raw UTF-8. |
| Normalisation, truncation, decoration | The Bonjour instance name goes to CoreMIDI unmodified: no prefix, trimming or Unicode normalisation (NFC and NFD forms both survive). |
| Apps lose the device after a restart | Each endpoint gets a deterministic `kMIDIPropertyUniqueID` derived from its name, so DAWs and tools that store a reference find it again. |
| mDNS flaps | A vanished endpoint keeps its port for `--grace`. |
| Two services with one name | Bonjour/Avahi rename the second (`Name (2)` / `Name #2`), after which the name on the wire is no longer the intended one. `emmterm` logs a warning when a name ends like that. The real fix is unique names on the mainframe (its per-port alias). |

`internal/namematrix` is the list of names every hop is tested against
(composed and decomposed umlauts, typographic apostrophe, emoji, backslash, slash,
the 63-byte DNS-SD limit, …).

## What has been verified

- **Names and data flow, against the mainframe simulator**, observed by an
  independent CoreMIDI client: all four simulated instruments appeared with
  names identical to the network names; a keyboard arpeggio and drum pattern
  arrived on the virtual sources; a note sent into "Sim Synth" came back as the
  simulator's CC 74 reply; a 3002-byte SysEx sent to "Sim Sampler" arrived at the
  mainframe as one message, 3002 bytes, none dropped.
- **Names and sessions, against a real Pi** (`emm-2.local`): its endpoints were
  discovered with correct names, addresses and ports, appeared as local ports
  with identical names, and all AppleMIDI sessions established. No MIDI was sent
  to the real instruments.
- Unit and loopback tests (`make check`, race detector on): name fidelity through
  CoreMIDI and Bonjour, the engine against a real RTP-MIDI server on loopback
  (both directions, 3000- and 5000-byte SysEx, redial after a restart, address
  refresh, grace period, shutdown).

## What has not

- **Real vendor patch/librarian software.** This is the actual goal and the real
  acceptance test. It also tells which kind of tool each one is:
  - Tools that enumerate OS MIDI ports and match by name will work.
  - Tools that talk to the USB device directly (vendor driver, libusb) **can never
    see a virtual port.**
- Names the Pi derives (e.g. `L6 L6 MIDI I/O Port`) may differ from the name macOS
  would give the same instrument over USB. If a tool expects a different name, set
  the port's alias on the mainframe; `emmterm` mirrors whatever it is called.
- A real instrument plugged into this Mac **and** bridged from the Pi appears twice
  under one name (a Circuit Tracks is both on this Mac's USB and on your Pi).
  Use `--only` to choose.
- Running under `launchd` / at login: macOS 15+ Local Network privacy may block
  Bonjour for a bare binary. From Terminal it works. If a launch agent is blocked,
  wrap the binary in a minimal `.app` with `NSLocalNetworkUsageDescription` and
  `NSBonjourServices = [_apple-midi._udp]`.
- The mainframe has no RTP-MIDI recovery journal: a lost UDP packet can corrupt a
  large SysEx dump. Use wired Ethernet for patch transfers.
- The virtual ports exist only while `emmterm run` is running.
- Windows and Linux; a GUI.

## Layout

```
cmd/emmterm            thin main: flags, logging, signals
internal/terminal      the engine: per-endpoint bridge, redial, grace period; no UI, no platform code
internal/discover      Discoverer interface; macOS implementation on the system DNS-SD API
internal/vport         VirtualBackend/Port interfaces; macOS implementation on CoreMIDI
internal/namematrix    names every hop must carry verbatim
internal/rtpmidi, midi COPIED from the mainframe (see below); do not edit
```

The platform seams are `internal/discover` and `internal/vport`; both select the
implementation by file name (`_darwin.go`, `_other.go`), so `go build` needs no
tags. A GUI is another front end over `internal/terminal` (an in-process toolkit
or a separate process over a local API); none of the engine changes.

## Development

```sh
make check            # gofmt, vet, race-detector tests
make sync-rtpmidi     # refresh the copied protocol code from ../esbens-midi-mainframe
```

**The RTP-MIDI code is copied, not shared.** Client and server must speak exactly
the same protocol, so there is one implementation, the mainframe's. `make sync-rtpmidi`
copies it (refusing if the mainframe has uncommitted changes) and records the commit in
`internal/rtpmidi/PROVENANCE.md`. Fix problems upstream and re-sync. Turning it into a
module both repos import is the intended next step.

**Toolchain note (Go 1.22.3 on current macOS):** pure-Go test binaries lack an
`LC_UUID` and are refused (`dyld: missing LC_UUID`), and `go build` leaves an invalid
signature that macOS kills silently (exit 137). The Makefile works around both
(`-ldflags=-linkmode=external` for tests, `codesign -f -s -` after build). A newer Go
makes this unnecessary.
