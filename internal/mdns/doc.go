// Package mdns is a pure-Go mDNS / DNS-SD browser for _apple-midi._udp, used for
// discovery on every platform that has no system DNS-SD binding (Windows,
// Linux, macOS without cgo). It reports service instances with their names
// byte for byte as announced.
//
// # Why a codec of its own
//
// An instance name is a single DNS label and may contain dots ("Prophet 6.1"),
// backslashes, quotes and any UTF-8. The two usual ways to handle DNS in Go
// break that. golang.org/x/net/dns/dnsmessage rejects any label containing a dot
// (golang/go#56246), so those announcements do not even parse. Libraries that
// give names back as presentation strings ("Prophet\ 6\.1",
// "M\195\188ller\ Synth") need an exact unescaper and a splitter that never
// splits on an escaped dot, and the ones tried before this package stripped the
// backslashes (turning "M\195\188ller" into "M195188ller"). So names here are
// lists of raw label bytes (type name): never escaped, never joined and
// re-split, compared with ASCII-only case folding as RFC 6762 section 16 says.
// The codec (wire.go) is small, hostile-input safe (compression pointers may only
// point backwards, names are capped at 255 octets, record counts are checked
// against the datagram size before anything is allocated) and fuzzed.
//
// # Two lanes, one cache
//
// Neither transport alone works everywhere, so two cooperate and feed one cache.
//
// Lane A: one socket per interface on an ephemeral port, sending legacy-unicast
// queries (RFC 6762 section 6.7) to the group and receiving the unicast replies.
// It shares nothing with the system's own mDNS responder, so it works where
// something else owns port 5353, and on Windows the default firewall admits
// replies to a multicast query. Its weaknesses: Linux default-deny firewalls (ufw,
// firewalld) drop the replies, since they never match a conntrack entry; replies
// carry a TTL of at most 10 s whatever the announcer said and no cache-flush bit;
// Avahi limits a reply to 512 bytes and drops records that do not fit, and
// ignores a legacy query that has known answers; hosts that only ever multicast
// never answer it.
//
// Lane B: one socket shared on port 5353 (SO_REUSEADDR and SO_REUSEPORT), joined
// to the group on every interface, that listens to announcements, goodbyes and
// everybody's replies and sends ordinary multicast queries (QU never set) from
// port 5353, which responders answer by multicast, which firewalls allow. On
// Unix it is bound to the group address itself (made with x/sys: the standard
// library rewrites a multicast bind address to the wildcard), so that it receives
// only what is sent to the group and never the unicast datagrams the system
// responder is waiting for. Windows cannot bind a group address, so there it is
// bound to the wildcard; because the OS then decides which of several sockets
// sharing the port gets a unicast datagram, the Browser never asks for unicast
// replies and never answers anything. Linux sends from the group-bound socket;
// macOS and the BSDs cannot (a socket bound to a multicast address has no source
// address: EADDRNOTAVAIL), so each query is sent from a short-lived socket bound
// to the interface address on the shared port (sock_bsd.go says why it is not
// kept open). If lane B cannot be had (an exclusive holder of the port) the
// Browser says so once and runs on lane A; if no interface is usable it says so.
//
// Lane A polls with growing intervals (1 s, 2 s, ... up to 30 s) and backs off to
// five minutes only while lane B hears the link both ways: our own last
// multicast query came back to us (IP_MULTICAST_LOOP, which proves the local
// stack and nothing about the network) and a multicast response from another host
// has been heard on the interface in the last five minutes (which is what shows
// inbound multicast works). With inbound multicast dead and the loopback fine,
// lane A, the only lane that works, must not be the one to slow down; a link with
// nobody else announcing anything keeps the short interval too, for two small
// packets a minute. Lane B follows RFC 6762 section 5.2: the first query after
// 20-120 ms, then doubling, with known-answer suppression and refresh queries at
// 80, 85, 90 and 95 percent of a record's TTL; refresh points that a stall (the
// machine slept) skipped are made up for by one round, a moment later, not
// sent back to back.
//
// # Structure
//
// One goroutine, the run loop (browser.go), owns all state; readers, the
// interface poller and callers talk to it through one channel, so no lock
// guards the cache. The state machine itself (engine.go, ingest.go, queries.go,
// resolve.go) is synchronous and does no I/O: it is given the time and the
// datagrams and asks a small host interface for sockets and sends, so tests drive
// it with explicit times, and the Browser with a fake clock and fake sockets.
//
// For each instance the engine keeps the PTR record per interface (the instance
// exists while one is alive), one SRV and TXT record, and the host's addresses.
// Records are taken in three passes per datagram (PTR, then SRV/TXT for known
// instances, then addresses for hosts some SRV points at) from every section,
// because Avahi puts everything in the answer section and Apple does not.
//
// An instance is reported Added once it has a port, an address and its TXT
// record (or a second has passed since it was first seen without one) and
// nothing has changed for 250 ms: its pieces arrive in separate packets, and a
// host with two interfaces answers once per interface, so a consumer should not
// be told one address only to be corrected. It is reported again whenever port,
// TXT, addresses or the Local flag change, and Removed when the last interface
// lets go of it.
//
// A goodbye (TTL 0) leaves the record alive for one second, which a
// re-announcement cancels (and which a re-announcement, however late inside the
// second, makes the owner be evaluated afresh: the instance is then reported as it
// is). Records are kept per interface, not per responder, so a PTR goodbye also
// puts one question for the PTR record on that interface: a second responder that
// still announces the name answers within the second, as RFC 6762 section 10.1
// intends, and the instance stays; a lone responder that is really leaving does
// not answer and the instance is reported Removed after the second, as before. A
// goodbye of an SRV or TXT record applies only to a cached record with the same
// data (RFC 6762 section 10.1: another host's goodbye for the same instance name
// is none of its business), and only on the links it was heard on: a host that is
// on two links says goodbye on each.
//
// A legacy-unicast (lane A) reply that was written before a withdrawal must not
// bring back what the withdrawal took. The two sockets are read by separate
// goroutines, so such a reply can be handled after the goodbye (a host that takes
// three services down together sends one goodbye after the other, and the reply
// to the question the first one caused can list the other two as alive), and a
// slow NIC answers up to 18 s late. The engine counts withdrawals (PTR goodbyes,
// address goodbyes, and addresses replaced by a cache flush) with a counter, not
// a clock: the run loop handles up to 64 queued events with one reading of the
// clock, so the question, the goodbyes and the reply can all carry the same time.
// Each lane-A question remembers the count when it was sent, and a reply to it is
// ignored for what was withdrawn on its interface after that: the PTR, SRV and TXT
// records of an instance, and an address, also when the instance has been deleted
// meanwhile. A question put after the withdrawal, such as the PTR question
// above, carries the withdrawal's own count, so that a second responder's answer
// to it still counts. A goodbye that finds the record already in its grace (the
// second NIC of a host going down with the first, a responder that says it
// twice) puts one more question on lane A after the last goodbye of the burst
// (due 50 ms later, one for the burst however many goodbyes it has), because the
// reply to the first question is discounted for it and a survivor must not be
// hidden until the next poll; lane-B answers are not discounted. The memory of
// withdrawals is bounded (1024 entries, each forgotten after two reply windows).
// Only withdrawals are tracked: a stale reply that lists the old port of a
// service whose port changed is believed until the next announcement or poll
// corrects it.
//
// A cache-flush announcement retires the other addresses of that host on that
// interface, but only those last heard from the same source address: the two
// NICs of a multi-homed host on one subnet (the real Mainframe Pi) each flush
// the other's address otherwise. An address last heard from another source (a
// sibling) is not retired by the flush itself: its own deadline decides, because
// the second NIC of the real Pi answers anywhere from 0.1 s to 18 s late and no
// timer of ours is right for it. What the flush does cause is one question for
// the name's addresses (at most once per reply window and interface, our own
// refresh questions counted), so that a live sibling says its address again when
// it gets round to it. A renumbered host, whose old address nobody answers for,
// still loses it in bounded time: a sibling address whose last genuine TTL
// (lane B) is more than half spent has its expiry cut to 30 s after the flush,
// whichever lane last confirmed it, and the question has gone out on both lanes
// by then. One that is less than half spent is left for now, and cut by the next
// flush, which comes with the host's next answer to a refresh question (those
// carry the flush bit too), within two minutes. So a host that moves to another
// address without a goodbye loses its old address within about two minutes with
// either lane or both, provided it answers multicast questions; one that answers
// only the polls (see below) and says nothing when it moves keeps the old address
// for the hold of lane A.
//
// A lane-A reply holds the records it confirms for the next three polls and the
// reply window: three poll intervals of at most 30 s (2 minutes) while lane B is
// not healthy or not there, and up to 15.5 minutes with both lanes up, when the
// polls are five minutes apart. That hold is what keeps a host alive that answers
// only the polls (a phone that multicasts once at start and then answers only
// unicast questions, or one in Wi-Fi power save): a shorter one would let its
// records lapse between two polls, and at the end of every genuine TTL (75
// minutes for the PTR record). Lane B's renewals of a record (refresh questions at
// 80 to 95 percent of its TTL, which an ordinary host answers) replace the hold
// with the genuine TTL. The price is that a host that dies without a goodbye
// right after answering one of the polls, and before lane B renewed its records,
// is believed for the rest of the hold: with both lanes up it is reported Removed
// up to about 15.5 minutes later (15 minutes 40 seconds, counting the 10 s grace
// of an instance that cannot be resolved); usually, when lane B renewed its
// records after the last poll (about 90 percent of the phases once the host has
// been up 20 minutes or more, about 80 percent before, in the test harness, whose
// records live 2 minutes), within two minutes; with one lane up
// (lane A alone, or lane B alone) within about two and a half minutes.
//
// An instance whose SRV or addresses vanish is asked about at once
// and reported Removed if that has not helped in ten seconds. Missing records
// are asked for with back-off, a round of questions per interface at a time,
// at a bounded rate per interface and per announcing host (see Hardening), and a
// round that has to wait is due again at the moment the bucket has room. An
// instance dropped for never having been resolved
// remembers its place in that back-off for ten minutes, so that announcing it
// again continues the series instead of starting it over. One that was reported
// and then lost (the host fell silent, the network was cut) while its PTR records
// live on is looked for every 30 s at most, so that it is found soon after the
// host is back.
//
// Interfaces are re-listed every five seconds: a new one is joined and queried,
// and a vanished one is dropped together with what was learned only there. One
// whose bind address changed is rebuilt (its sockets are bound to the old
// address), and so is one whose first IPv4 address, link-local ones included,
// changed, but only where the group membership is found by that address (Windows,
// NetBSD, OpenBSD and DragonFly BSD; Linux, macOS and FreeBSD join by interface
// index, so a link-local address that avahi-autoipd or NetworkManager adds in
// front of the real one leaves the interface alone there); a rebuilt interface is
// dropped with what it learned. Any other change (an alias that comes or goes,
// another prefix length) leaves the interface, its sockets and the cache alone;
// only the addresses of hosts that were reachable through a subnet the interface
// no longer has are forgotten, so that a host reachable only there is reported
// Removed after the grace of an unresolvable instance. (Records
// carry no source prefix: the PTR, SRV and TXT records of such a host are left to
// expire or be refreshed, not attributed to a subnet.) A lane that could not be
// set up on an interface (the address is listed before it can be bound, the group
// join failed) is tried again on later polls, 4 s, 8 s, ... up to a minute apart,
// and the failure is logged once per distinct error. A leave that fails (on Windows
// the membership is found by the adapter's current address) has the shared socket
// recreated, which drops every membership. A jump of the clock (the machine
// slept) gives every record, and every instance's grace period, ten seconds from
// now to prove itself, restarts the queries and has every failed lane tried again
// at once; a jump back moves every stored instant back by the same amount first,
// so that no retry, publication, lookup deadline or health proof is left waiting
// for the old time to come round.
//
// Resolve is a fresh lookup that ignores the cache: it asks on every interface
// and lane, never with known answers, and accepts only records received after it
// began. A lookup that is not answered ends in an error wrapping ErrNotFound and
// removes the instance from the cache, so browsers hear Removed; since nothing
// announces a host that was merely unreachable and is fine again, the browse
// queries then start over on every interface, and such a host is found again
// within seconds. When no interface has a working lane the error is
// ErrNoInterface, not ErrNotFound.
//
// # Names
//
// An instance is identified by its label with ASCII letter case folded (RFC 6762
// section 16) but reported under the spelling its announcer uses. Consumers key
// on that exact spelling, so it must not change by accident. The engine keeps,
// per instance, the sources that announce it under the spelling it has (up to
// four), each until its PTR record lapses. The spelling first seen stands for as
// long as any source other than the one that announces a variant is on that list
// with an unexpired record. A different spelling is taken when no other source is:
// when the host renamed its service, either with a goodbye (which takes its source
// off the list: Avahi and mDNSResponder say goodbye on every interface and then
// announce the new name, two or three times) or, for a host with one source,
// without one; or when nobody had announced the name (a lookup created it). Having
// announced the exact spelling gives a source no right to rename; a goodbye from a
// stranger only starts the record's grace; and being one of the SRV host's
// addresses does not either, because any host on the link can put an address
// record for that host's name there, and no packet tells a host's second NIC from
// a stranger that does. A source that is no longer one of the SRV host's addresses
// when those are known and there are any (a NIC that went away, the old address of
// a host that was renumbered: its address record lapses after two minutes) does
// not count either, and neither does one whose announcement lapsed, or that was
// there before a wake from sleep or a step of the clock (every announcement then
// has ten seconds to be repeated). The change of spelling is reported as Removed
// for the old spelling, then Added for the new one. A variant that is refused has
// its PTR record ignored altogether, so that its announcer cannot keep the
// instance alive either. The event queue per subscriber tells names apart by their
// exact bytes for the same reason. When two hosts on different links announce one
// instance name with different SRV records, the one announced first stays while it
// is alive and the other takes over only when it goes (a SRV for another host on
// the same link is a move and is taken); its TXT record follows it.
//
// What this guarantees, and what it cannot. A stranger that announces a case
// variant, that announces the exact spelling first, that sends a goodbye with the
// variant, or that adds an address record for the host's name from its own
// address cannot make a known instance change its spelling while the real host
// announces it and the host's addresses are known. It can, because mDNS is
// unauthenticated and the first spelling seen stands only while it is announced:
// if it forges the whole set of records of a name before the host has announced
// anything, or while the host's own address records are gone (they lapse after
// two minutes of silence, and a forged goodbye withdraws one for as long as the
// real host does not say its address again, which it does when asked, within a
// second); the stranger needs an address record of its own then. And the two
// NICs of one host that rename a service without saying goodbye on either refuse
// each other's new spelling, each looking like a stranger to the other, until the old
// announcements lapse: the old record is not refreshed meanwhile (the answers
// carry the new spelling, which is ignored), so the old name is reported Removed
// when its PTR record ends (up to 75 minutes) and the new one taken with the next
// announcement or poll. (Behind an mDNS reflector every host has the reflector's
// address as its source, and the rule of the same source applies: any of them can
// rename.)
//
// # Hardening
//
// mDNS is unauthenticated. The Browser holds at most 512 instances, 8 addresses
// per host and 1 KB of TXT, believes no TTL beyond two hours, ignores address
// records for hosts nobody's SRV names, accepts responses only from port 5353
// and on-link sources (and on lane A only as the answer to a query sent in the
// last 30 s), ignores messages with a non-zero OPCODE or RCODE (counted as
// rejected), reads datagrams of up to 9000 bytes, drops datagrams when the run
// loop is behind instead of queueing them (without copying them first), takes
// queued datagrams in batches so that a stream of them costs a fraction of a pass
// over the cache each, and merges the events a slow consumer has not read. When
// the instance table is full, an announced instance that was never reported and
// that no lookup waits for is evicted to make room (the oldest without an SRV
// record first), and one that has no SRV record 30 s after it was first seen is
// dropped (and remembered for ten minutes, bounded to 512 entries: if its name is
// announced again, its series of questions goes on where it stopped, so that a
// stranger repeating junk names costs a client a question per name and five
// minutes, not a series per announcement; a device that announces its SRV record
// with the PTR, as real ones do, is not slowed by it); an instance that has been
// reported is never evicted. What an interface asks about missing records is
// limited to 10 rounds a second, 25 at once, and stops while three quarters of its
// query IDs are outstanding; each announcing host may use of that 5 rounds a
// second and 20 at once (all 18 endpoints of the Mainframe at once, if they are
// announced by their PTR records alone), so that one that floods the link with
// names nobody backs with an SRV record cannot starve a real device: the source's
// bucket is looked at first and only charged with the interface's, and a round
// that has to wait is due when its bucket has room, the same moment for every
// instance that waits (they each woke at a phase of their own before, ten times a
// second per instance). Instances that were resolved once come before bare names
// when there are fewer tokens than rounds. The tombstones are kept in the order
// they were made, which is the order they expire in, so that making room costs no
// scan of the table. Messages about peers' names (invalid UTF-8, case
// variants, a second host for a name, oversized TXT) have a bounded set of keys of
// their own and a rate limit, so that no stranger can fill the log or wipe the
// once-only diagnostics. Instances whose name is not valid UTF-8 are skipped with
// one warning. Anyone on the link can still announce or withdraw any name.
//
// # Known limits
//
//   - Lane A alone cannot enumerate a large set from Avahi: its reply to a legacy
//     query is cut at 512 bytes, so only the first instances' PTR records fit
//     and the rest are not seen at all. (Measured against avahi-daemon with the
//     18 names of internal/namematrix, 63-byte ones included: 15 or 16 of 18.
//     What does arrive is completed with follow-up queries.) Lane B has no such
//     limit; it is the lane that makes large sets work.
//   - Lane A hears neither announcements nor goodbyes (they are multicast), so
//     with lane A alone a new service is noticed at the next poll (up to 30 s
//     later) and a host that leaves only when its records' hold, the next three
//     poll intervals and the reply window of the third, runs out (up to 120 s).
//   - A record that lane A confirms is held for the next three polls and the reply
//     window whatever its genuine TTL says (that is what keeps a host that answers
//     only the polls alive): up to 15.5 minutes while lane B is healthy and the
//     polls are five minutes apart, 2 minutes otherwise. Lane B's renewals replace
//     the hold with the genuine TTL, so a host that falls silent without a goodbye
//     is reported Removed within about two minutes when lane B renewed its records
//     after the last poll (most of the time), and up to about 15.5 minutes after
//     it fell silent (15 minutes 40 seconds) when it fell silent right after
//     answering a poll. With one lane up (lane A alone, or lane B alone) it is
//     noticed within about two and a half minutes. A host that answers only the
//     polls and moves to another address without announcing it keeps its old
//     address for the hold. Withdrawals are tracked, other changes are not: a
//     stale lane-A reply that lists the old port of a service whose port changed
//     is believed until the next announcement or poll corrects it.
//   - If both lanes are blocked (a firewall that drops inbound multicast to the
//     mDNS port and unicast from it) nothing is found. The Browser then says, per
//     interface, that it has heard nothing and what to check.
//   - One socket may hold a limited number of group memberships (Linux:
//     net.ipv4.igmp_max_memberships, default 20, taken by interfaces in ascending
//     index order, container bridges included). An interface that cannot join is
//     served by lane A alone, which the Browser says, naming the limit; it is
//     joined when a slot is freed (the join is retried) or the limit is raised.
//   - A second NIC of a host (a sibling) that stops answering without a goodbye is
//     believed until its address's own TTL ends (up to two minutes) or, when lane
//     A confirmed it after lane B last renewed it, for the hold of lane A (up to
//     15.5 minutes while lane B is healthy). A renumbered host's old address is
//     cut 30 s after a sibling's flush if its last genuine announcement is more
//     than half spent, whichever lane confirmed it since, and otherwise by the
//     next flush that the host's answers to our refresh questions bring (within
//     about two minutes). A sibling that answers later than 30 s is dropped at its
//     TTL and returns with its next answer.
//   - A host that was reported and lost is looked for every 30 s until its PTR
//     records lapse (up to 75 minutes), which costs a couple of small datagrams
//     per half minute for each such instance.
//   - A host that answers only the polls AND announces itself unsolicited on
//     multicast, yet ignores the multicast refresh questions that every compliant
//     host answers (RFC 6762 requires it), is not covered by that hold: the
//     announcement is a genuine TTL and replaces the hold, nothing renews it, and
//     its 2-minute SRV and address records lapse if the next poll is more than
//     about 2 minutes away. In the harness such a host is Removed for up to about
//     3 minutes, until the next five-minute poll brings it back, when it announces
//     in the first three minutes after a poll of a five-minute cycle. A host that
//     answers the legacy unicast refresh questions, or the multicast ones, does
//     not flap.
//   - What a hostile host can do is bounded, not prevented: the first-seen
//     spelling and the first host stand only while they are announced (see Names
//     for what the spelling rule guarantees and what it cannot), and anyone on
//     the link can still announce or withdraw any name.
//   - A hostile or buggy peer on the link that announces 512 complete instances
//     (PTR, SRV, TXT and address records) occupies the whole instance table. An
//     instance that has been reported is never evicted, so new real devices are
//     then ignored (one warning per process: "too many service instances on the
//     network") until those records lapse (their TTLs, at most two hours), or for
//     as long as the peer keeps answering the refresh questions, unless it
//     withdraws them. That is by design: evicting reported instances would turn a
//     flood into the removal of real devices.
//   - The order of Instance.Addrs is a heuristic (addresses in the subnet of an
//     interface the instance was heard on first, see Instance); it says nothing
//     of whether any of them can be reached, and a consumer that dials one should
//     try the others when it fails. The first address changes when an interface's
//     subnets do.
//   - The Windows socket code (sock_windows.go) has been compiled and vetted for
//     amd64 and arm64 but never run.
//
// # Deviations from RFC 6762
//
//   - Lane A polls continuously with intervals that stop doubling at 30 s (5
//     minutes while lane B hears the link both ways). Legacy queries are not full
//     mDNS participation, and this is what keeps lane A's records alive, since
//     their TTL is capped.
//   - Records that lane A confirms are held for the time the next three polls take
//     (their intervals: 1, 2, 4, 8, 16 s ... up to 30 s, or 5 minutes while lane
//     B hears the link both ways) plus the reply window (30 s) instead of their
//     TTL: two polls in a row may be lost, the third one's reply must still find
//     the record alive, whatever point of the ramp the last answered poll was on.
//     A renewal on lane B (a genuine TTL) replaces the hold.
//   - Known answers are cut to what fits one packet; the rest are simply
//     answered again (no TC continuation).
//   - The arrival interface is derived from the source address (on-link
//     subnet), not from IP_PKTINFO, and the IP TTL is not checked: x/net has no
//     control messages on Windows, and one rule for all platforms is easier to
//     trust. IPv4 link-local sources are on-link everywhere (RFC 3927) and are
//     attributed to no particular interface. Hosts on overlapping subnets can be
//     attributed to the wrong interface.
//   - The cache is one cache with an interface set per record, not one per
//     interface; cache-flush is applied per interface and per source address
//     (RFC 6762 section 10.2 says nothing of a multi-homed host's second NIC).
//   - Sockets are IPv4 only; AAAA records are read (link-local ones get the
//     interface as zone) but not queried over IPv6.
//   - A unicast reply is accepted for 30 s after the query, not about two: the
//     second NIC of the real Mainframe Pi answered up to 18 s late, on both lanes.
//     It is not believed for what was withdrawn after the query was sent.
//   - After a wake from sleep records are revived for ten seconds, not flushed.
//     (A clock set back is treated as a wake, after every stored instant has been
//     moved back with it.)
//   - A single SRV record per instance is kept (priority and weight are ignored),
//     and an instance without a TXT record is reported with an empty one.
//   - This is a browser only: it never answers queries, probes or announces.
package mdns
