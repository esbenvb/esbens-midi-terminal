# Testing emmterm on Windows (x64)

The Windows backend (`internal/vport/win*.go`, `internal/discover` + `internal/mdns`) has **never
been run on Windows**. It was written against the vendor header and manual and tested here only
against a fake of the driver DLL; the Windows-only files are compiled and vetted, nothing more.
This is the plan for the first real test, in the order that finds the most important unknowns
first. Every step says what it settles and what to report back.

Needed: a Windows 10 or 11 **x64** machine (not ARM: there is no ARM64 driver), administrator
rights once, and a Chrome or Edge for the Web MIDI checks.

## Preparation

1. Install **loopMIDI** (tobias-erichsen.de/software/loopmidi.html) or **rtpMIDI**. Either
   installs the teVirtualMIDI driver and DLL. The loopMIDI program itself need not run. Do not
   create loopMIDI/rtpMIDI ports with the names used below: the namespace is system-wide.
2. Find the DLL: in `cmd`
   ```
   dir /s /b "%SystemRoot%\System32\teVirtualMIDI*.dll" "%SystemRoot%\SysWOW64\teVirtualMIDI*.dll"
   dir /s /b "%SystemRoot%\System32\DriverStore\FileRepository\tevirtualmidi*"
   ```
   Note every path and whether `teVirtualMIDI64.dll`, `teVirtualMIDI.dll` or both exist. If
   `emmterm` cannot find it, set `EMMTERM_TEVIRTUALMIDI_DLL` to its **full path with
   backslashes** (forward slashes are refused).
3. Build on any machine with Go (no Go is needed on the Windows box), from the repo root:
   ```
   make cross                                             # dist\emmterm-windows-amd64.exe
   GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go test -c -o vport.test.exe ./internal/vport
   ```
   Copy both to e.g. `C:\emmterm-test`. Steps 1 to 4 need only `vport.test.exe`.

## Step 1: smoke test and versions

```
vport.test.exe -test.v -test.run "TestWinListEndpoints|TestWinDriverNamesAsWinMMSeesThem"
```
Expect PASS. The names test logs one INFO line like `teVirtualMIDI DLL <ver>, driver <ver>,
loaded from <path>, receives SysEx up to 1048560 bytes`. **Report** both versions (1.3.0.43 is
expected; a DLL/driver mismatch shows as `ERROR_REVISION_MISMATCH` 1306) and the path. A SKIP
saying "teVirtualMIDI is not installed" means the DLL was not found: the message names the
likely causes. Also check the error wording: `set EMMTERM_TEVIRTUALMIDI_DLL=C:\nowhere\x.dll`
then `vport.test.exe -test.v -test.run TestWinDriverProbe` must FAIL naming the variable, and a
relative path must say "must be the full path".

## Step 2: what the driver really accepts

```
vport.test.exe -test.v -test.run TestWinDriverProbe > probe.txt
```
(one to two minutes). Read `probe.txt`:

- **`forbidden X` lines**: REFUSED with `ERROR_INVALID_NAME` (123) or created. The manual says
  all nine of `\ / < > " : | ? *` are refused; the double quote is the unconfirmed one. A
  character reported *created* must be removed from `winForbiddenChars` in `winnames.go` (and
  its test rows) so that it is carried verbatim.
- **`length N` lines** (31, 32, 40, 63, 64, 100, 255): created or REFUSED, and what WinMM shows.
  Expected: up to 31 shown in full; above 31 either refused or created and shown cut to 31
  units. **If names over 31 (63 matters: it is the Bonjour limit) are REFUSED, `emmterm` cannot
  carry long names** and a loud fallback (cut to 31, log WARN) must be added: report back.
- **`emoji across unit 31`**: what WinMM shows (cut before the emoji, a lone surrogate,
  U+FFFD). **`NFD`**: expect unchanged.
- **`same first 31 units`**: if the second is REFUSED with `ERROR_ALREADY_EXISTS` or
  `ERROR_ALIAS_EXISTS` the driver compares truncated names (two long names sharing 31
  characters cannot coexist); if both are created WinMM shows two identical names.
- **`names differing in case`**: both created = case-sensitive; the second REFUSED =
  case-insensitive (then a case-insensitive collision check is needed). The engine copes
  either way when an endpoint is renamed (alias changed on the mainframe, e.g. `JT MINI` to
  `Jt Mini`): it closes the old port one `--grace` after the rename and retries the new one at
  once, so a case-insensitive driver ends with the new spelling only. Check that too in
  step 5.
- **`maxSysexLength` lines**: whether the default 1048560 (0xffff0) was accepted, or which
  fallback (131070, then 65535) was used. Also look for the WARN "refused the SysEx size limit"
  in the first `emmterm` log.

## Step 3: names through the real backend, and what Chrome shows

```
vport.test.exe -test.v -test.run TestWinDriverNamesAsWinMMSeesThem
```
Expect PASS: WinMM lists, per created port, exactly one new source and one new destination named
as the policy predicts (the first 31 UTF-16 units of the name, forbidden characters as `-`).
Expected WARN lines: replaced characters (`back\slash` to `back-slash`, `quote"d`, `Test I/O
Port` to `Test I-O Port`), names over 31 units, and one look-alike warning (two names sharing
their first 31 units). A FAIL prints what WinMM listed instead.

**Browser check.** `set EMMTERM_TEST_HOLD=180s`, run the same test, and while it holds the ports
open, open Chrome (and Edge) on any https page, F12, Console:
```js
navigator.requestMIDIAccess({sysex:true}).then(a=>{for(const p of [...a.inputs.values(),...a.outputs.values()])console.log(p.type,JSON.stringify(p.name),p.name.length)})
```
Allow MIDI and SysEx. Expect each name to be the 31-unit name. If Chrome shows more than 31,
record it (the WinRT backend is in use).

**Registry check** (is the full name stored anywhere?), in a second `cmd` while ports are held:
```
reg query "HKLM\SYSTEM\CurrentControlSet\Control\MediaCategories" /s /f 56789abc /d
```
A hit with a `Name` value holding the full 63 characters means NameGuid-aware apps could show the
full name; "0 match(es) found" means it is not stored there.

## Step 4: does PARSE_TX reassemble SysEx across calls?

`emmterm` does not depend on the answer (it frames MIDI itself); this settles whether the framer
could be simpler. `set EMMTERM_TEST_HOLD=40s`, `vport.test.exe -test.v -test.run
TestWinProbeParseTX`, and within 40 s in Chrome's console:
```js
navigator.requestMIDIAccess({sysex:true}).then(a=>{for(const i of a.inputs.values()) i.onmidimessage=e=>console.log(i.name,[...e.data].map(b=>b.toString(16).padStart(2,'0')).join(' '))})
```
The test sends `F0 01 02 03` and, half a second later, `04 05 F7`. One logged message
`f0 01 02 03 04 05 f7` means the driver reassembles across calls; an error, two fragments or
nothing means it does not.

## Step 5: end to end with the mainframe (or its simulator)

- `emmterm.exe list`: per network endpoint one source and one destination, named like the
  endpoint's effective name (at most 31 units); `id=` is the WinMM index.
- `emmterm.exe run --log-level debug`: the first port creation logs one INFO line with the DLL
  and driver versions; one "endpoint appeared; local MIDI port created" per endpoint; WARN lines
  for altered or long names. **Windows Firewall may ask once: allow private networks** (discovery
  uses UDP port 5353; see the README).
- **Data path.** Receive with the snippet from step 4; send a 3002-byte SysEx to a port:
  ```js
  navigator.requestMIDIAccess({sysex:true}).then(a=>{const o=[...a.outputs.values()].find(p=>p.name==='<31-unit name>'); const d=new Uint8Array(3002).fill(0x2a); d[0]=0xf0; d[3001]=0xf7; o.send(d)})
  ```
  Expect one 3002-byte message at the mainframe, and whole SysEx messages arriving in the page.
- **Large SysEx.** Repeat with 70000 and 300000 bytes: both must arrive (the default limit is
  1048560). Then `set EMMTERM_TEVIRTUALMIDI_MAX_SYSEX=65535`, restart `emmterm`, send 70000
  again: it must silently *not* arrive (the driver drops it; this proves the limit is real).
  `EMMTERM_TEVIRTUALMIDI_LOG=all` plus Sysinternals DebugView shows the DLL's own diagnostics.
- **Duplicates.** Start a second `emmterm.exe run`: each endpoint logs one ERROR "cannot create
  local MIDI port ... already exists" (183 or 1379), later ones in short form, then retries
  quietly. Same with a loopMIDI port created under an endpoint's exact name.
- **Shutdown.** Ctrl-C with a Chrome page holding a port open. Time until exit (`ClosePort` may
  block; `Close` waits at most 5 s for the reader and 10 s for `ClosePort`, and the whole
  shutdown is capped at 20 s). A second Ctrl-C must exit at once. Record whether the port
  vanishes or goes inactive afterwards. Also kill `emmterm.exe` in Task Manager and record
  whether the ports disappear (crash cleanup).
- **Driver goes away.** While running, disable or update loopMIDI/rtpMIDI. Expect a WARN
  "the local MIDI port died; closing it and creating it again" and recovery when the driver is
  back (the DLL stays loaded, so the installer may ask for a reboot: quit `emmterm` first).

## Step 6: Windows 11 MIDI Services (Microsoft issue 1275)

On Windows 11 with Windows MIDI Services installed and running (record `winver`): start
`emmterm` with endpoint A present; open A's port in the Chrome receive snippet; then make
endpoint B appear (start a second simulated instrument) so that B's port is created while A is
open; send MIDI both ways on B. If B is listed but silent in both directions until every app
closes its teVirtualMIDI ports or the MIDI service is restarted, the issue is reproduced; then
the strategy "create ports before any app opens them" or legacy API mode has to be documented or
decided. Repeat with B present before the page opens A (expected to work), and on Windows 10 as
the control.

## What to report back

| Question | Settled by |
|---|---|
| 31-character behaviour, long names accepted or refused | steps 2, 3 and Chrome |
| Forbidden characters (the double quote) | step 2 |
| Is the full name stored in the registry (NameGuid) | step 3 `reg query` |
| Case sensitivity, duplicates sharing 31 characters | step 2 |
| PARSE_TX across calls | step 4 |
| DLL location and versions | preparation 2 and step 1 |
| Is 0xffff0 accepted as the SysEx limit | step 2 and 5 |
| Windows firewall behaviour for discovery | step 5 |
| Windows 11 issue 1275 | step 6 |
