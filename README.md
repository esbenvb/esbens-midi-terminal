# Esben's MIDI Terminal (`emmterm`)

The client for [Esben's MIDI Mainframe](../esbens-midi-mainframe). The mainframe
exposes every instrument on a Raspberry Pi as its own RTP-MIDI (AppleMIDI)
endpoint. `emmterm` finds those endpoints and gives each one a **local MIDI
device with exactly the same name**, so patch and management software that looks
devices up by name finds them as if the instruments were plugged into this
computer.

```sh
make build                               # macOS; Linux and Windows: see Platforms
bin/emmterm run                          # bridge every network endpoint found
bin/emmterm run --only 'Hydrasynth*'     # only some (name or host glob; * and ? only)
bin/emmterm browse                       # what is on the network, names quoted
bin/emmterm list                         # what other apps on this computer see
bin/emmterm usb                          # the router's USB ports, each as a device of its own name
bin/emmterm driver install               # macOS, once: big SysEx dumps at full speed
```

`run` flags: `--only`, `--local-name` (the session name the Pi shows for us),
`--grace` (how long the port of an endpoint that is gone from discovery is kept once no
session to it is up, default 15 s), `--include-local` (also bridge services announced from
this computer, normally skipped: this Mac's own Network MIDI session, a locally running
`emmd`), `--no-resend` (never offer packet resend to the router, see "Packet resend with the
router"), `--log-level`. Every log line starts with a timestamp. `run`, `browse` and `list`
reject arguments after the flags with the usage text and exit status 2 (`--only JT MINI`
must be `--only 'JT MINI'`), and so does an `--only` with nothing in it (`--only ''`, which
would otherwise mean "no filter"); with `--only`, each endpoint it turns away is logged once
at info level. `emmterm -h` and `emmterm <command> -h` print the usage and exit 0.

## Platforms

| | macOS (arm64, amd64) | Linux (amd64, arm64) | Windows (amd64) |
|---|---|---|---|
| Virtual MIDI ports | CoreMIDI | ALSA sequencer, `/dev/snd/seq` | teVirtualMIDI driver |
| Discovery | the system's DNS-SD | pure-Go mDNS (`internal/mdns`) | pure-Go mDNS |
| Build | `make build`, on a Mac (cgo) | `make cross`, no cgo | `make cross`, no cgo |
| Needs | nothing (a driver of its own for fast big dumps, see below) | read/write access to `/dev/snd/seq` | **loopMIDI or rtpMIDI installed** |
| Tested | against the simulator and a real Pi | in a VM (Ubuntu 24.04, kernel 6.8, arm64) against the simulator | **not run**: compiled, vetted and tested against a fake of the driver |

`make cross` writes `dist/emmterm-linux-amd64`, `-linux-arm64` and
`-windows-amd64.exe`. **Windows on ARM64 is not supported**: the driver has no ARM64
build (the x64 build starts there but cannot create ports, and says so). 32-bit
Linux and Windows are not supported either; `emmterm` says so instead of failing
obscurely.

**Linux.** Needs `/dev/snd/seq` (`sudo modprobe snd-seq`; usually loaded already) and
membership of the `audio` group (`usermod -aG audio $USER`, or `SupplementaryGroups=audio`
in a systemd unit). The kernel allows 64 user clients system-wide, and `emmterm` uses
one per endpoint (shared with every `aconnect`, Chrome or PipeWire client).

**Windows.** There is no public virtual-MIDI API without a driver, so `emmterm` uses the
teVirtualMIDI driver that **loopMIDI** or **rtpMIDI** (Tobias Erichsen) installs. It cannot
bundle it: the SDK licence forbids that. Environment variables (rarely needed):
`EMMTERM_TEVIRTUALMIDI_DLL` (full path, with backslashes), `EMMTERM_TEVIRTUALMIDI_MAX_SYSEX`
(bytes, 2 to 1048560; default 1048560, the driver's maximum; larger SysEx is silently
discarded by the driver), `EMMTERM_TEVIRTUALMIDI_LOG` (`misc,rx,tx,all`, the DLL's own
diagnostics for DebugView). Updating or disabling loopMIDI/rtpMIDI while `emmterm` runs
makes its ports die; `emmterm` recreates them, but it keeps the DLL loaded, so quit it
before updating those programs. [docs/WINDOWS-TESTING.md](docs/WINDOWS-TESTING.md) is the
plan for the first real test on a Windows machine.

## macOS: the driver

macOS (27.2) lets a *virtual* MIDI source send about 100 KB per ten seconds. Beyond that it silently
throws away everything the port sends, for as long as more keeps coming. Ports that belong to a
driver do not have this limit, so `emmterm` brings a small CoreMIDI driver of its own:

```sh
bin/emmterm driver install       # or: uninstall, status
```

- It goes into `~/Library/Audio/MIDI Drivers` (no administrator password). `install` and `uninstall`
  restart the Mac's MIDI server: **quit the programs that use MIDI first**, and start them, and
  `emmterm`, again afterwards.
- `run` and `usb` use it by themselves and say so in the log. Names and unique IDs are the same as
  without it. Each port is a device of its own, online while `emmterm` runs (also after `kill -9` it
  goes offline); up to 64 at a time. Audio MIDI Setup may show the offline ones greyed out, until the MIDI server next starts, and an
  empty device "emmterm", whose ports are hidden.
- Without it, or if a second `emmterm` wants a name that is in use, the port is a virtual one: the
  first 16 KB of a dump go out at once and the rest at 7.9 KB/s (`internal/vport/cm_pace.go`), so a
  5 MB Circuit Tracks pack takes about eleven minutes. Notes and clock do not wait for it.
- macOS asks a driver's devices whether they know MIDI-CI, as it asks USB devices; that SysEx
  (`F0 7E 7F 0D 70 ...`) is passed on to the instrument.
- The driver is code inside the Mac's MIDI server (`internal/cmdriver/plugin/driver.c`); it only passes
  bytes on. It is built by `make build` (a plain `go build` leaves it out) and signed ad hoc, which the
  Mac it was built on accepts. **An `emmterm` downloaded to another Mac is not tested.**
- `EMMTERM_DRIVER_TEST=1 go test ./internal/vport ./internal/hostmidi` tests against the installed driver.

## How it works

1. **Browse** Bonjour for `_apple-midi._udp`.
2. For each service create a **local virtual MIDI source + destination** (one ALSA client,
   one teVirtualMIDI port), named exactly the service's instance name.
3. Run an **AppleMIDI session** per service and pump bytes both ways, SysEx
   included. If the session drops it is redialled (re-resolving the name first,
   since a host can change address), and the local port stays, so apps never lose it.
   The port of an endpoint that has gone from discovery is kept for as long as its
   session is up (the session proves the endpoint is there). `--grace` is counted from the
   moment the endpoint is gone and no session to it is up, and starts again in full when a
   session ends. Exception: if the same address and control port is announced under
   another name (the alias was changed on the mainframe), the old name is not kept: its
   port and session end after `--grace`, and the new name gets its own port.

macOS's built-in Network MIDI session cannot do this: CoreMIDI documents it as a
singleton representing *one* source/destination pair, named by Apple (on this
Mac: "Network RTP Session 2 …").

Other behaviour worth knowing:

- Notes still held when a session ends (the Pi says goodbye or goes silent, redial, the
  endpoint is removed, Ctrl-C) are switched off locally with Note Off, so nothing sticks in
  a local synth. (A lost Note Off *inside* a live session is not covered: see "What has not".)
- A local port that cannot be created (driver busy, name still in use while Windows
  finishes closing the old port, …) is retried every 0.5 to 10 s while the endpoint is
  announced; the first failure is logged at error level, repeats at debug. A port whose
  operating-system side dies (driver unloaded, sequencer gone) is recreated automatically.
- Ctrl-C, SIGTERM and SIGHUP (closing the terminal window, a dropped ssh session) close the
  ports concurrently, with a 20 s limit, and say goodbye to the endpoints; a second Ctrl-C or
  SIGTERM exits at once, and a second SIGHUP is ignored (a closing terminal often sends two).
  SIGHUP is left alone if `emmterm` was started with it ignored (`nohup emmterm run &`
  survives its terminal, and then ends only on SIGINT or SIGTERM). A background job of a
  non-interactive shell starts with SIGINT ignored; there only SIGTERM and the 20 s limit end
  the shutdown.
- SysEx from local applications goes to the network in pieces of at most 16 KiB, each with
  its own write deadline, so a large dump survives a slow link. A send that still fails is
  counted (`Status.RxDropped`) and logged as a warning: the first at once, then at most one
  line per 10 s with the count.
- `cannot connect` is a warning for the first failed attempt of a run, later repeats are
  debug lines, plus one reminder every 10 minutes while the endpoint stays listed but dead.
- **Renaming an endpoint** (changing its alias on the mainframe) shows up as a new port; the
  old name's port is removed after `--grace`. Two endpoints that swap names are followed
  too: the session that now goes to the endpoint carrying the other name is ended (the log
  says "session ended: the endpoint it went to is announced under another name now") and
  each name dials its own endpoint again, so MIDI never goes to the wrong instrument through
  a port that carries the right name. On Linux and Windows a name keeps the spelling it
  was first seen with while its announcers still announce it: a rename that only changes
  letter case is taken at once when the host says goodbye to the old name first (Avahi
  does), and otherwise, for a host with two network cards that renames without a goodbye on
  either, only when the old announcement lapses (up to 75 minutes, or restart `emmterm`).
  On macOS a rename that only changes upper and
  lower case (`JT MINI` to `Jt Mini`) is **not noticed**: the system DNS-SD keeps the old
  spelling (also after `emmterm` is restarted). Rename the alias to something else, wait a
  few seconds, then to the spelling you want. Linux and Windows treat it as an ordinary rename.

### Packet resend with the router

Wi-Fi loses a packet now and then. A packet lost in the middle of a SysEx dump makes the
receiver drop the whole dump, and a lost last packet is not noticed at all until the next one
comes, so a librarian that waits for an answer times out.

The router (Esben's MIDI Server, `../esbens-midi-server`) announces `emx=1` in the TXT record
of each of its endpoints. To such an endpoint `emmterm` runs the session through a relay on
127.0.0.1 (`internal/rtx`), which offers resend in the invitation. The router's answer says for
each direction whether it agrees. The extension's bytes are in the router's repo,
`docs/rtp-resend-wire.md`.

**To the router** (uploads): the relay keeps the last 512 packets it sent (at most 1 MiB) and
sends a packet again when the router asks for it (at most 16 per request, the first 4 at once,
then 2 ms apart). A probe 20 ms after the last packet (then 60, 140, 300 and 620 ms after it,
then every 640 ms for about 10 s, until the router confirms it) catches a lost tail. The router
holds a gap for up to 600 ms and then gives up as it always did. A loss typically costs one round
trip, a lost tail 20 ms more.

**From the router** (downloads): when a packet is missing, the relay asks for it at once, and
again after 50, 100 and 200 ms. What comes after it waits in the relay, so applications get
everything in order. The router probes for a lost tail in the same way. A packet that has not
come after 600 ms, or that the router no longer has, is given up: what waited is passed on, and a
SysEx message the packet was part of is dropped, as before. At most 128 packets or 256 KB wait
(600 ms of a 35 KB/s dump and MIDI clock are about 90 packets and 25 KB); more than that gives up
the oldest gap early. While nothing is missing nothing waits. The router keeps only about 0.17 s
of a dump, so on a Wi-Fi link with a round trip of 50 ms or more the first packets of a long
loss can be gone already.

- Every other endpoint (a Mac, rtpMIDI, the mainframe, a router without it) has no `emx=1` and
  gets no relay: the same bytes as before. A router that only receives with resend sends as it
  always did, and what it sends is passed on at once.
- The session line in the log says `resend=on` or `resend=off` for what goes to the router, and
  `resend_in=on` or `off` for what comes from it. Packets sent again and packets recovered are
  logged at info level (with the slowest recovery of the session), packets that were lost after
  all as a warning; each at most once per 10 s, with the count. `Status.ResendOn`,
  `Status.ResendInOn` and `Status.Resend` have the counters. A packet that was only overtaken by
  another counts as recovered too.
- `--no-resend` switches it off.
- The first packet of a session cannot be recovered: the receiver does not know it is missing.
- For tests only, `EMMTERM_LOSS` makes the relay lose packets on their way to the router and
  `EMMTERM_LOSS_IN` packets on their way from it, for example
  `EMMTERM_LOSS=pct:2,tail:8/20 EMMTERM_LOSS_IN=pct:1,burst:7 bin/emmterm run`: `pct:N` percent at
  random, `burst:N` in a row per loss, `tail:N/MS` the last N data packets before every pause of
  MS ms, `drop:SEQ` the first sending of one RTP seq, `seed:N` (see `internal/rtx/loss.go`). Each
  session with resend offered logs it as a warning.

## The router's USB ports (`usb`)

Esben's MIDI Server (`../esbens-midi-server`) also forwards its instruments over its own
micro-USB port: the computer sees one USB-MIDI device, "EMM MIDI server", with one port per
instrument, named after it. Apps show those as ports *of* "EMM MIDI server", so software
that looks for a device called "JT MINI" does not find it. `emmterm usb` gives each of those
ports a local virtual source + destination named exactly like the port ("JT MINI") (on macOS
with a stable unique ID), wired to it both ways (SysEx included).

Flags: `--device` (default `EMM MIDI server`, letter case ignored), `--only` (globs on the
port names, as for `run`), `--grace` (default 15 s), `--log-level`.

- **Use `usb` or `run`, not both.** The router also announces every instrument on the network
  under the same name, so both would make a "JT MINI".
- The original "EMM MIDI server" ports stay visible (another driver's ports cannot be
  hidden). Software that opens *every* port sees the instrument twice; software that picks a
  device by name finds ours.
- Software that recognises a device by its USB vendor/product ID rather than by name or a
  SysEx identity reply will still not recognise it.
- The router fixes its port names when the USB link comes up. A port that goes (cable pulled,
  **Reconnect** on the router's Computer tab) loses its link at once and its local port after
  `--grace`; if it comes back in time, under new endpoints or not, the local port is kept.
  Notes still held through a port that goes are switched off locally.
- Changes in the MIDI setup are found by looking once a second, so a new port takes up to a
  second to appear.
- Two ports with the same name: only the first is bridged (logged). Give the instruments
  distinct names on the router.

Per platform (the local ports themselves are made as for `run`, see Platforms):

| | where the port names come from | notes |
|---|---|---|
| macOS | CoreMIDI names each port after its USB jack | |
| Linux | the card's ALSA sequencer ports, `EMM MIDI server JT MINI`; the prefix is dropped | needs a kernel that names USB-MIDI ports after their jacks; one that names them `MIDI 1`, `MIDI 2` is refused with a message. Receives by subscribing, sends directly to the card's port and waits (up to 10 s per event) while its output buffer is full, so a dump to a slow DIN instrument is not cut |
| Windows | WinMM numbers them (`EMM MIDI server`, `MIDIIN2 (EMM MIDI server)`, `2- EMM MIDI server` for the second interface); `emmterm` reads the jack names from the device's own USB descriptors through its hub (standard GET_DESCRIPTOR requests, no driver, no administrator) and maps cable *n* to them | Windows' USB-MIDI driver gives a port to one program at a time: while `usb` runs, only our ports can be opened. Ports named `EMM MIDI server <jack>` (a driver that does that) are taken as they are |

## How names stay exact

| Risk | What happens |
|---|---|
| mDNS libraries mangle names | A pure-Go library returned only 10 of 15 test names intact: non-ASCII and backslashes were corrupted (`Müller` became `M195188ller`). So macOS uses the system's DNS-SD, and Linux and Windows use `internal/mdns`, which keeps every DNS label as raw bytes: all 18 names of `internal/namematrix` came out byte-for-byte against a real Avahi. |
| Normalisation, truncation, decoration | The Bonjour instance name goes to the port unmodified: no prefix, trimming or Unicode normalisation (NFC and NFD forms both survive). |
| Apps lose the device after a restart | macOS: each endpoint gets a deterministic `kMIDIPropertyUniqueID` derived from its name, so DAWs that store a reference find it again. Linux and Windows have no such identity; apps match by name. |
| mDNS flaps | An endpoint that has gone from discovery keeps its port as long as its session is up, and for `--grace` after that (not if it was renamed). |
| Two services with one name | Bonjour/Avahi rename the second (`Name (2)` / `Name #2`), after which the name on the wire is no longer the intended one. `emmterm` logs a warning when a name ends like that. The real fix is unique names on the mainframe (its per-port alias). |
| Names the platform cannot carry | See below. These are limits of the operating system, not of `emmterm`; USB devices are subject to the same ones. |

**Linux.** The ALSA client name and its single port are both the endpoint name. A name over
63 bytes is refused (never truncated). `aconnect -l` pads *port* names to 16 characters for
display. Wine and PipeWire's ALSA bridge rewrite port names by design (Wine shows
`Name - Name` or the port name cut to 31 bytes, PipeWire replaces `.` and non-ASCII
characters): that is those programs, not the port.

**Windows.** The legacy Windows MIDI API (WinMM, used by most MIDI software and by
Chrome/Edge Web MIDI) stores a device name in 31 UTF-16 code units. A longer name is cut
for those programs, **for every MIDI driver including USB devices**; software written for
Windows therefore already sees the same cut name for a long-named USB synth. `emmterm`
hands the driver the full name (programs using the newer APIs see it) and logs a WARN
with the name WinMM will show. Two endpoints whose first 31 units are equal look identical
to WinMM programs (logged). The characters `\ / < > " : | ? *` cannot appear in a driver
port name and are replaced with `-` (logged); two names that become identical that way
cannot both have a port (the second is refused with an error naming both).

`internal/namematrix` is the list of names every hop is tested against
(composed and decomposed umlauts, typographic apostrophe, emoji, backslash, slash,
the 63-byte DNS-SD limit, …).

## Discovery and firewalls

The pure-Go discoverer asks in two ways at once, because each can be blocked on its own:
legacy-unicast queries from an ephemeral port (answered straight back to us; blocked by
a default-deny inbound firewall, as on Linux with `ufw`, unless UDP source port 5353 is
allowed) and ordinary multicast on UDP port 5353 (blocked by the default Windows
Firewall until you allow `emmterm` on private networks; it asks once). Either one is enough
to find endpoints; with only the first, new endpoints are noticed within about 30 s and silent
departures after about 2 minutes, and Avahi cuts such replies at 512 bytes, so a very long
list may be incomplete (15 or 16 of the 18 test names). With both, an endpoint whose host
disappears without saying goodbye (power cut, cable pulled) is usually reported gone within
about 2 minutes, but can stay for up to about 15 minutes when the host died right after
answering one of the five-minute polls of the first way: that long hold is what keeps a host
that only answers those polls (an iPhone's Network MIDI session, say) from dropping out
between two of them. A host that was away longer than its records live is reported gone
(after `--grace` its port closes) and is looked for every 30 s, so it comes back within about
30 s of being reachable; adding or removing an interface alias or secondary address does not
interrupt any endpoint. The Mainframe's second network card answers late on the real LAN, so
an endpoint is reported once more when its second address arrives; a renumbered host's old
address can stay in the address list for up to about 2 minutes (up to about 15 minutes if the
host answers only the polls and does not announce its move). A host that answers only the
polls but also announces itself on multicast without answering multicast questions can be
reported gone for up to about 3 minutes now and then; that is not what hosts that follow the
protocol do. At most 512 instances are tracked at a time (junk announced by a hostile host
cannot fill the memory). A host's addresses are listed IPv4 on the subnet of the interface it
was heard on first (the address `emmterm` dials), then its other IPv4 addresses, then IPv6.
`emmterm browse` shows which interfaces are asked and says so on stderr
if nothing answered. IPv4 only. On Linux a process can join the multicast group on at most
`net.ipv4.igmp_max_memberships` (default 20) interfaces; beyond that an interface is served
by the first way only (logged, naming the sysctl). Adding an interface alias is harmless on
Linux and macOS; on Windows, NetBSD, OpenBSD and DragonFly BSD, where the group is joined by
address, the first address of an interface changing makes the discoverer rejoin it.

## What has been verified

- **The macOS driver** (macOS 27.2, arm64): 5 MB of SysEx with notes in between, sent at once, arrived
  complete at a second CoreMIDI client; 1 MB the other way. `emmterm run` against the router's own RTP
  code (`rtpsim`, an echo): 40 of 40 blocks of 9383 bytes at 17 KB/s, where a virtual port lost all
  after the 11th. `kill -9`, install and uninstall leave nothing behind. A whole Circuit
  Tracks pack (83 files, 5 MB) came from the router over the network in six minutes, every checksum
  right, recorded at the port. An attempt before that failed; it was not recorded, so why is not known.
- **macOS, `usb`: a device that is plugged in, or comes back, while it runs** is noticed (tested with a
  device of the driver, not yet with the router). Before, `usb` only saw what was there at its start.
- **macOS, against the mainframe simulator**, observed by an independent CoreMIDI client:
  all four simulated instruments appeared with names identical to the network names; a
  keyboard arpeggio and drum pattern arrived on the virtual sources; a note sent into
  "Sim Synth" came back as the simulator's CC 74 reply; a 3002-byte SysEx sent to
  "Sim Sampler" arrived at the mainframe as one message, none dropped.
- **macOS, against a real Pi** (`emm-2.local`): its endpoints were discovered with correct
  names, addresses and ports, appeared as local ports with identical names, and all
  sessions established. No MIDI was sent to the real instruments.
- **Linux, in a VM** (Ubuntu 24.04, kernel 6.8, arm64, real ALSA sequencer and Avahi) against
  the simulator: pure-Go discovery found the four endpoints; they appeared as ALSA clients
  named exactly like the endpoints (`/proc/asound/seq/clients`, `aconnect -l`, `aseqdump`);
  notes, a control change and SysEx of 3000, 8000 and 40000 bytes arrived byte-identical in
  both directions (routed through the mainframe from one port to another); the ports vanish
  on Ctrl-C and on `kill -9`; after the simulator restarts the sessions redial and the
  ports stay. A subscriber that stopped reading does not stop the others.
- **Pure-Go discovery** against a real network: this Mac's LAN (same seven services as
  the system discoverer and `dns-sd`, with mDNSResponder sharing port 5353) and Avahi
  (all 18 matrix names, found in about a second, removed one second after a goodbye).
- Unit and loopback tests (`make check`, race detector on): name fidelity, the engine against
  a real RTP-MIDI server on loopback, the mDNS state machine against a fake network and
  clock (fuzzed decoder; hostile-input, wake-from-sleep, interface-change and firewall
  scenarios), the ALSA wire layouts and MIDI codec against the C compiler and libasound
  (800,000 random streams), the Windows port logic against a fake driver DLL.

## What has not

- **Packet resend from the real router** (downloads). `internal/rtx` is tested against the wire
  document's byte vectors, against a model of the router on a fake clock (bursts, lost tails, lost
  requests, random loss, reordering and duplicates), and on loopback against the same model in
  front of an unchanged RTP-MIDI server: 9383-byte SysEx blocks both ways at once with packets
  lost at random and at the end of every burst, and a 35 KB/s download that loses 7 and 5 packets
  in a row, all intact; a router that only receives with resend; and an unchanged server alone
  (pass-through, nothing of the extension sent). The sending side (uploads) has run against the
  real router over Wi-Fi: an 11.8 MB pack upload with 1 % loss, 1184
  recovered and none given up. The receiving side has not.
- **`emmterm usb` against the real router**, on every platform. Built and host-tested:
  `internal/usbbridge` against fakes (names, both directions, SysEx, grace, endpoints changing
  under one name, held notes, retries, dead ports); the port-name forms of Linux and WinMM;
  the descriptor parser against the router's own descriptor code (`src/hw/usbfwd_logic.c`,
  built with `cc`); the ALSA subscribe ioctl's layout and number; the USB hub request
  layouts. On macOS it ran with the router unplugged: it found the remembered, offline
  "EMM MIDI server" device, bridged nothing and waited, as it should. Not yet seen anywhere:
  the ports appearing with the router plugged in, MIDI through them, a Reconnect, a
  management program recognising the device. The Linux and Windows halves have never run
  (Linux: the subscription, direct sending and the ENOMEM wait; Windows: the hub requests,
  WinMM input buffers and callbacks, which `2- ` name the second interface really gets).
- **Anything on Windows at run time.** That the DLL exports what the code calls, that the
  driver accepts the largest SysEx limit and long names, what Chrome shows, the firewall
  behaviour: all unverified. The Windows-only code is compiled and vetted for `windows/amd64`
  only. The first real test is [docs/WINDOWS-TESTING.md](docs/WINDOWS-TESTING.md).
- Linux on amd64 (compiled and vetted, never executed) and kernels other than 6.8;
  no third-party application (Chrome, RtMidi, JUCE, Ardour, Wine, PipeWire) was run against
  the Linux ports. The copied mainframe test `internal/rtpmidi`
  `TestClientCloseReturnsQueuedSysexBudget` fails on Linux when the process runs on one CPU
  (`GOMAXPROCS=1`): its burst of twelve 20 KB messages overflows the default UDP receive
  buffer of 208 KB. It is the mainframe's code, left as copied; fix it there.
- A real iPhone or iPad Network MIDI session was not seen by the pure-Go discoverer (a model
  of one, answering only the polls, is tested against a fake clock). Windows, NetBSD, OpenBSD
  and DragonFly BSD, which join the multicast group by address, were only compiled.
- **Real vendor patch/librarian software.** This is the actual goal and the real
  acceptance test. It also tells which kind of tool each one is:
  - Tools that enumerate OS MIDI ports and match by name will work.
  - Tools that talk to the USB device directly (vendor driver, libusb) **can never
    see a virtual port.**
- Names the Pi derives (e.g. `L6 L6 MIDI I/O Port`) may differ from the name the OS
  would give the same instrument over USB. If a tool expects a different name, set
  the port's alias on the mainframe; `emmterm` mirrors whatever it is called.
- A real instrument plugged into this computer **and** bridged from the Pi appears twice
  under one name. Use `--only` to choose.
- macOS 15+ Local Network privacy may block Bonjour for a bare binary running under
  `launchd`. From Terminal it works. If a launch agent is blocked, wrap the binary in a
  minimal `.app` with `NSLocalNetworkUsageDescription` and `NSBonjourServices = [_apple-midi._udp]`.
- The mainframe has no RTP-MIDI recovery journal, and the copied client does not release
  notes when a UDP packet is lost: a lost Note Off inside a live session can stick, and a
  lost packet drops the SysEx dump it was part of (the receiver never passes a damaged one on).
  Use wired Ethernet for patch transfers. With the router a lost packet is sent again
  instead (see "Packet resend with the router"); with every other endpoint it is lost as
  described.
  (Upstream fix, for the mainframe repo: in `rtpmidi.Dial` set `c.l.releaseOnLoss =
  cfg.ReleaseNotesOnLoss`, and deliver the notes released at shutdown through `OnMIDI`.)
- **Without the macOS driver, big SysEx dumps to applications are slow on macOS** (7.9 KB/s): see
  "macOS: the driver".
- **A restart of the Mac's MIDI server** (`emmterm driver install`, `killall MIDIServer`) takes the
  ports of a running `emmterm` away, with and without the driver, and it does not notice: restart it.
- The virtual ports exist only while `emmterm run` is running.
- A GUI.

### Linux limits worth knowing

- **Output towards applications is paced.** Before each 256-byte SysEx chunk, and before
  plain events whenever an application's input queue is getting full (a burst, or events
  right behind a dump), the port checks that every subscribed application has room and waits
  for it. A reader that keeps up never waits. A reader that is slow but keeps reading is
  waited for, chunk after chunk: the 30 s limit is **per write** (one SysEx message, one
  event), not per stream, so a sustained stream is throttled to the speed of the slowest
  reader that is still alive, and while a write waits, later MIDI for that instrument, to
  every subscriber, and the end of the session wait too (a 40 KB dump to a reader that needs
  3 ms per UMP event holds the port for 21 s; 600 MIDI clocks 12.5 ms apart to a reader that
  frees one cell per 100 ms took 43 s). When the 30 s of one write run out the log says so
  and the rest of that write is sent without waiting (what the application cannot take is
  lost). An application that has stopped reading is waited for 3 s once for SysEx or a burst,
  250 ms for a single live event, then skipped (looked at again after 30 s, or as soon as it
  reads). A burst of plain events skips an application that live events have already given
  up on at once, so it loses that burst; only SysEx keeps the 3 s for it. A shutdown or a
  redial waits at most 10 s for a write that is being paced, then closes the port anyway,
  which ends the wait. Applications that opt into UMP (JUCE 8, PipeWire with UMP,
  `aseqdump -u`) need about four times the queue space; that is accounted for.
- The pacing is blind to other ports: an application has one input queue for all its
  subscriptions, so plain events from another port (or any other client) arriving during a
  dump can still overflow it, and the kernel then discards the whole queue. A few cells of
  headroom and a look every 8 events while a queue is nearly full reduce this; an application
  that was not yet known to the port (it connected a moment ago) is protected from the next
  64 events on.
- Subscribers that are kernel clients are not paced, and neither is anything behind them.
  Hardware MIDI interface bridges and `snd-virmidi` have a 4096-byte buffer that overflows
  silently, so a SysEx dump over about 4 KB routed to one with `aconnect` arrives truncated.
  `Midi Through` itself has no buffer, but it forwards unpaced into whatever is subscribed to
  it, so an application reached through Midi Through is not paced and can lose a dump even if
  it reads fast; subscribe such applications directly to the `emmterm` port.
- **SysEx from applications** is reassembled per sender and forwarded as a whole `F0 … F7`
  message when the `F7` arrives (up to 1 MiB; an unfinished message is dropped after 5 s
  idle). Unfinished messages are also bounded in memory: 4 MiB per sending client (the kernel
  verifies the client number but not the port number, so one client can look like 256
  senders), 32 MiB and 256 messages in total; beyond that the oldest unfinished message of
  the client holding the most is dropped, counted in `RxDropped`, with at most one log
  warning per 10 s. A single SysEx *event* sent to a port is limited by the kernel to 55,972
  bytes (applications must cut larger messages into several events; RtMidi does).
- Drops of events a subscriber could not take are visible only in the log (one WARN at the
  first, then at most one per 10 s with the count).

## Layout

```
cmd/emmterm            thin main: flags, logging, signals
internal/terminal      the engine: per-endpoint bridge, redial, retry, grace period; no UI, no platform code
internal/rtx           packet resend with the router: a relay between the RTP-MIDI client and the endpoint
internal/discover      Discoverer interface; macOS: system DNS-SD (cgo); elsewhere: adapter for internal/mdns
internal/mdns          pure-Go mDNS/DNS-SD browser (Linux, Windows; macOS without cgo)
internal/vport         Backend/Port interfaces; CoreMIDI, ALSA sequencer, teVirtualMIDI; a stub for the rest
internal/hostmidi      a hardware MIDI device's ports (CoreMIDI, ALSA via vport, WinMM + USB descriptors), for `usb`
internal/usbbridge     `usb`: one local port per port of the router's USB device; no platform code
internal/seqevent      MIDI bytes <-> ALSA sequencer events (checked against libasound)
internal/namematrix    names every hop must carry verbatim
internal/rtpmidi, midi COPIED from the mainframe (see below); do not edit
docs/                  WINDOWS-TESTING.md
```

The platform seams are `internal/discover` and `internal/vport`; both select the
implementation by build constraints, so a plain `go build` on each OS needs no tags.
A GUI is another front end over `internal/terminal` (an in-process toolkit
or a separate process over a local API); none of the engine changes.

## Development

```sh
make check            # gofmt, vet for every platform, race-detector tests
make cross            # release binaries for Linux and Windows into dist/
make vet-cross        # static checks of all platforms from one machine
make sync-rtpmidi     # refresh the copied protocol code from ../esbens-midi-mainframe
```

`make vet-cross` is what keeps the Linux and Windows code compiling when only a Mac is at
hand; it cannot run it. Linux tests that talk to the real ALSA sequencer and compare against
libasound need a Linux box with `gcc`, `libasound2-dev` and `alsa-utils` (they skip
otherwise). `make check` on a Mac also runs the pure-Go discovery tests without cgo, which
the cgo build skips. The tests that create real CoreMIDI endpoints take a lock
(`$TMPDIR/emmterm-vport-test.lock`) so that two test processes at once cannot see each
other's ports; the signal tests skip themselves when the signal was inherited as ignored
(`nohup`, a background job); `TestCitedTestNamesExist` checks that every test named in a
comment or document exists, in the project's own files (not `vendor/`, `testdata/` or a nested
module). The real-network tests (`EMMTERM_NET_TESTS=1`, against Avahi or this machine's LAN)
publish services on the network they run on, so do not run two such runs at once on one LAN.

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
