#!/usr/bin/env bash
# Copies the RTP-MIDI protocol code from the mainframe repo into this one.
#
# The mainframe (server) and this terminal (client) must speak exactly the same
# AppleMIDI / RTP-MIDI, including SysEx segmentation, so there is one
# implementation: the mainframe's. Until it is extracted into a module both
# repos import, this script is how the client gets it. Never edit the copies:
# fix upstream, then re-run this.
#
#   scripts/sync-rtpmidi.sh [path-to-mainframe-checkout]     (default ../esbens-midi-mainframe)
set -euo pipefail

here="$(cd "$(dirname "$0")/.." && pwd)"
src="$(cd "${1:-$here/../esbens-midi-mainframe}" && pwd)"

if ! git -C "$src" diff --quiet HEAD -- internal/rtpmidi internal/midi; then
	echo "refusing: $src has uncommitted changes in internal/rtpmidi or internal/midi" >&2
	exit 1
fi
commit="$(git -C "$src" rev-parse --short HEAD)"

# Everything except Manager and the tests that need it: Manager pulls in the
# router, which the client has no use for. (announce.go is server-side but stands
# alone, and hardening_test.go tests it, so it comes along.)
proto=(announce.go client.go journal.go limits.go link.go midilist.go packet.go rtp.go server.go)
tests=(announce_test.go hardening_test.go limits_test.go midilist_test.go packet_test.go server_test.go util_test.go)

rm -rf "$here/internal/rtpmidi" "$here/internal/midi"
mkdir -p "$here/internal/rtpmidi" "$here/internal/midi"
for f in "${proto[@]}" "${tests[@]}"; do
	cp "$src/internal/rtpmidi/$f" "$here/internal/rtpmidi/$f"
done
cp "$src/internal/midi/midi.go" "$src/internal/midi/midi_test.go" "$here/internal/midi/"

# The only import that changes: the module name.
perl -pi -e 's{"emm/internal/midi"}{"emmterm/internal/midi"}' "$here"/internal/rtpmidi/*.go

for d in rtpmidi midi; do
	cat >"$here/internal/$d/PROVENANCE.md" <<EOF
# Copied code: do not edit here

Copied from esbens-midi-mainframe \`internal/$d\` at commit \`$commit\` by
\`scripts/sync-rtpmidi.sh\`. The only change is the import path of \`internal/midi\`.
Fix problems upstream and re-run the script.
EOF
done

echo "synced rtpmidi + midi from $src @ $commit"
