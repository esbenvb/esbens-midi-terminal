package mdns

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// packet handles one datagram received on a lane. ifIdx is the interface of the
// lane-A socket it arrived on (ignored for lane B, whose datagrams are
// attributed to interfaces by source address: x/net has no per-packet interface
// information on Windows, and one rule for all platforms is easier to reason
// about than two).
func (e *engine) packet(now time.Time, lane laneID, ifIdx int, src netip.AddrPort, data []byte) {
	if lane == laneA {
		e.stats.PacketsA++
	} else {
		e.stats.PacketsB++
	}
	m, err := decode(data)
	if err != nil {
		e.stats.Malformed++
	}
	// Messages with a non-zero OPCODE or RCODE are silently ignored (RFC 6762
	// sections 18.3 and 18.11), queries too: no echo can be one.
	if m.opcode != 0 || m.rcode != 0 {
		if err == nil {
			e.reject(lane, src, fmt.Sprintf("OPCODE %d, RCODE %d: not an mDNS message", m.opcode, m.rcode))
		}
		return
	}
	if !m.response {
		if err == nil && lane == laneB {
			e.noteEcho(src, data)
		}
		return // queries are none of a browser's business
	}
	// Responses must come from the mDNS port (RFC 6762 section 6); anything else
	// is not an mDNS responder talking.
	if src.Port() != e.cfg.group.Port() {
		e.reject(lane, src, "response not from the mDNS port")
		return
	}
	var ifs []int
	switch lane {
	case laneA:
		ifc := e.ifs[ifIdx]
		// A reply is accepted only as the answer to a recent query on this very
		// socket (RFC 6762 section 6), and only from the link it was sent to.
		if ifc == nil || !ifc.aOn || !onLink(ifc, src.Addr()) {
			e.reject(lane, src, "not from this interface's link")
			return
		}
		if _, ok := ifc.ids[m.id]; !ok {
			e.reject(lane, src, fmt.Sprintf("does not answer a recent query (ID %d, %d outstanding)", m.id, len(ifc.ids)))
			return
		}
		// What was withdrawn after that question went out is not news to its reply
		// (see withdrawn.go). A question whose number is unknown is taken as asked
		// just now: nothing is discounted.
		if seq, ok := ifc.idSeq[m.id]; ok {
			e.asSeq = seq
		} else {
			e.asSeq = e.gbSeq
		}
		ifs = []int{ifIdx}
	case laneB:
		if ifs = e.attribute(src.Addr()); len(ifs) == 0 {
			e.reject(lane, src, "not from an on-link source")
			return
		}
	}
	for _, idx := range ifs {
		if ifc := e.ifs[idx]; ifc != nil {
			ifc.heard++
			// Another host's multicast got here: that, and not our own query coming
			// back, is what shows inbound multicast works (see bHealthy). A response
			// from this machine itself proves only the local stack.
			if lane == laneB && !e.isOwn(src.Addr()) {
				ifc.bForeign = now
			}
		}
	}
	e.ingest(now, lane, ifs, src.Addr(), m.records())
	e.asSeq = e.gbSeq
}

// reject counts a datagram that decoded but failed a check, and says why at
// debug level.
func (e *engine) reject(lane laneID, src netip.AddrPort, why string) {
	e.stats.Rejected++
	e.log.Debug("mdns: datagram rejected", "lane", lane.String(), "src", src, "why", why)
}

// noteEcho recognises our own multicast browse query coming back through the
// loopback, which proves the multicast path (socket, membership, routing) works.
func (e *engine) noteEcho(src netip.AddrPort, data []byte) {
	if src.Port() != e.cfg.group.Port() {
		return
	}
	for _, idx := range e.order {
		ifc := e.ifs[idx]
		if ifc.bSent != nil && bytes.Equal(data, ifc.bSent) && ifc.hasAddr(src.Addr()) {
			ifc.bEchoed = true
		}
	}
}

func (i *iface) hasAddr(a netip.Addr) bool {
	for _, p := range i.Addrs {
		if p.Addr() == a {
			return true
		}
	}
	return false
}

// flushKey identifies a set of unique records (one host's A records, say).
type flushKey struct {
	host string
	typ  rrType
}

// ingest folds the records of one accepted response into the cache. It takes
// three passes. PTR records come first, since they create instances. Then SRV
// and TXT records for instances now known, whichever section they sit in (Avahi
// puts them all in the answer section, Apple in the additional section).
// Address records come last, and only for hosts some SRV record points at, so
// that records nobody asked about cannot grow the cache.
func (e *engine) ingest(now time.Time, lane laneID, ifs []int, src netip.Addr, recs []record) {
	local := e.isOwn(src)
	var withdrawn []int
	for _, rr := range recs {
		if rr.typ == typePTR {
			withdrawn = addInts(withdrawn, e.ingestPTR(now, lane, ifs, src, local, rr))
		}
	}
	if len(withdrawn) > 0 {
		e.askPTR(now, withdrawn)
	}
	// SRV before TXT, whatever their order in the datagram: the TXT record is
	// judged against the SRV record's links (see ingestTXT).
	for _, rr := range recs {
		if rr.typ == typeSRV {
			e.ingestSRV(now, lane, ifs, local, rr)
		}
	}
	for _, rr := range recs {
		if rr.typ == typeTXT {
			e.ingestTXT(now, lane, ifs, rr)
		}
	}
	var flush map[flushKey]*hostRec
	for _, rr := range recs {
		if rr.typ != typeA && rr.typ != typeAAAA {
			continue
		}
		if h := e.ingestAddr(now, lane, ifs, src, rr); h != nil && rr.flush {
			if flush == nil {
				flush = map[flushKey]*hostRec{}
			}
			flush[flushKey{h.name.key(), rr.typ}] = h
		}
	}
	// Cache-flush (RFC 6762 section 10.2): a unique record announced with the
	// flush bit replaces the others of its name and type, except those received
	// within the last second (the rest of the same batch). They are not deleted
	// at once but given a second to live.
	//
	// The cache here is not per interface, so the flush is applied per
	// interface: an address that was also heard elsewhere survives, and a
	// multi-homed host announcing on one link does not flush its address on
	// another.
	//
	// It is also applied per source. The rule is written for one host announcing
	// its own records; but a host with two NICs on one subnet (the real Mainframe
	// Pi: eth0 and wlan0) multicasts each NIC's A record, flush bit set, from that
	// NIC's address, and each would flush the other's address, leaving the list
	// flapping. An address last received from another source (a sibling) is
	// therefore not flushed: its own deadline decides. The second NIC is not quick
	// (on the real LAN it answered from 0.1 s to 18 s after the first, on both
	// lanes), so any short timer of ours would drop an address that is still there
	// and bring it back a moment later.
	//
	// What is done is to ask for the name's addresses (at most once per idWindow
	// and interface, our own refresh questions included, so that the answers to
	// those do not set one another off), so that a live sibling says its address
	// again whenever it gets round to it. A renumbered host, whose old address
	// nobody answers for, still loses it within a bounded time: if the sibling's
	// last announcement with a genuine TTL is already more than half spent, its
	// expiry is cut to a window after the flush (long enough for a slow NIC's
	// answer), whichever lane last confirmed it. Otherwise it is left alone this
	// time, and the next flush cuts it: the host's answers to our refresh
	// questions carry the flush bit too, and come within the TTL (a host that
	// answers only the polls and says nothing when it moves keeps the old address
	// for the hold of lane A: see update). A stranger's flush cannot remove an
	// address the real host stands by.
	flushed := make([]flushKey, 0, len(flush))
	for k := range flush {
		flushed = append(flushed, k)
	}
	slices.SortFunc(flushed, func(a, b flushKey) int {
		if c := strings.Compare(a.host, b.host); c != 0 {
			return c
		}
		return int(a.typ) - int(b.typ)
	})
	for _, k := range flushed {
		h := flush[k]
		stale := false // a sibling not heard from for a while stands in doubt
		for a, m := range h.addrs {
			if (k.typ == typeA) != a.Is4() || now.Sub(m.rx) <= e.t.goodbye || !slices.ContainsFunc(ifs, func(i int) bool { return slices.Contains(m.ifs, i) }) {
				continue
			}
			if m.src.IsValid() && m.src != src {
				if now.Sub(m.rx) > e.t.siblingHold && !slices.ContainsFunc(m.ifs, func(i int) bool { return !slices.Contains(ifs, i) }) {
					stale = true
					// An address with a genuine TTL that is more than half spent is cut, whichever
					// lane last confirmed it: the question below has just gone out on both, and a
					// live sibling's answer, however late (the real Pi's second NIC is up to 18 s),
					// extends it again. (One that lane A confirmed would otherwise keep its hold
					// of up to 15 minutes, and a renumbered host would keep its old address that
					// long.)
					if m.real && now.Sub(m.stamp) > m.ttl/2 {
						if lim := now.Add(max(e.t.siblingHold, e.t.idWindow)); m.expires.After(lim) {
							m.expires = lim
						}
					}
				}
				continue
			}
			for _, i := range ifs {
				m.ifs = removeInt(m.ifs, i)
			}
			// An older lane-A reply that still lists the address must not bring it back.
			e.noteWithdrawn(now, wdKey{name: k.host, addr: a}, ifs)
			if len(m.ifs) == 0 {
				e.goodbye(m, now)
				e.touchHost(now, h)
			}
		}
		if stale {
			for _, i := range ifs {
				if ifc := e.ifs[i]; ifc != nil && now.Sub(h.asked[i]) > e.t.idWindow {
					e.askAddrs(now, ifc, h.name)
				}
			}
		}
	}
}

// update records that a record was received. A lane-B record carries its true
// TTL. A lane-A reply carries a TTL capped at 10 s whatever the announcer said,
// so it only says "alive now": the record is kept for the longer of that TTL and
// the time the interface's next three polls take plus the reply window (the next
// poll will confirm it; two may be lost), and a genuine TTL learned earlier is
// not shortened.
//
// That hold is what keeps a host alive that answers only the polls (a phone that
// multicasts once and then answers only unicast questions): the polls are five
// minutes apart once lane B is healthy, so any shorter hold would let its records
// lapse between two of them, and at the end of every genuine TTL. Such a host
// cannot be told apart from one that died right after answering a poll, so the
// price is that a host that dies without a goodbye then is believed for up to the
// whole hold (15.5 minutes with both lanes up and the polls five minutes apart).
// Usually it is not: lane B's refresh questions renew the record with its
// genuine TTL, which replaces the hold.
//
// It reports whether the record was withdrawn (in its one-second grace) and is
// believed again: the caller must then touch the owner, because the instance may
// have been evaluated for publication, found incomplete and left idle while the
// record was dying.
func (e *engine) update(m *recMeta, now time.Time, lane laneID, ttlSec uint32, ifs []int) (revived bool) {
	ttl := min(time.Duration(ttlSec)*time.Second, maxTTL)
	revived = m.dying
	m.ifs = addInts(m.ifs, ifs)
	m.rx = now
	m.dying = false
	if lane == laneB {
		if !m.real {
			m.jit = e.rnd.Float64() * 0.02
		}
		m.stamp, m.ttl, m.expires, m.real, m.stage, m.catchUp = now, ttl, now.Add(ttl), true, 0, time.Time{}
		return revived
	}
	// Two polls may go unanswered; the third one's reply may take up to idWindow
	// to arrive and must still find the record alive (it is processed after the
	// expiry check, so a hold of exactly the three intervals would end it a moment
	// too soon). The intervals are the ones to come, not three times the current
	// one: they double during the first minute of a series.
	hold := e.ifs[ifs[0]].aHold + e.t.idWindow
	if exp := now.Add(max(ttl, hold)); m.expires.Before(exp) {
		m.expires = exp
	}
	return revived
}

// goodbye applies a record's withdrawal (TTL 0) or flush: it is believed for one
// more second, which a re-announcement can still cancel (RFC 6762 section 10.1).
func (e *engine) goodbye(m *recMeta, now time.Time) {
	m.real, m.dying = false, true
	if lim := now.Add(e.t.goodbye); m.expires.After(lim) {
		m.expires = lim
	}
}

func (e *engine) newInst(key, label string, now time.Time) *inst {
	in := &inst{key: key, label: label, seen: map[int]*recMeta{}, firstSeen: now, fetchOn: true, fetchAt: now.Add(e.t.fetchFirst)}
	e.insts[key] = in
	return in
}

// bury remembers how far the questions about an instance that is being dropped
// unresolved had got (see tomb). The table is bounded: expired entries go first,
// then the one that would expire soonest. Every entry expires tombLife after it
// was made, so that is the order they were made in, and tombQ holds the keys in
// that order: making room costs no scan of the table (a flood of junk names that
// keeps the instance table full buries one for each name it sends).
func (e *engine) bury(in *inst, now time.Time) {
	if !in.fetchOn || in.hadSRV {
		return
	}
	if _, have := e.tombs[in.key]; !have && len(e.tombs) >= maxTombstones {
		e.makeRoomForTomb(now)
	}
	e.tombSeq++
	e.tombs[in.key] = tomb{n: in.fetchN, at: in.fetchAt, until: now.Add(e.t.tombLife), seq: e.tombSeq}
	e.tombQ = append(e.tombQ, tombRef{in.key, e.tombSeq})
	if len(e.tombQ) > 2*maxTombstones {
		// Entries of names that were exhumed or buried again are stale: drop them.
		live := e.tombQ[:0]
		for _, r := range e.tombQ {
			e.tombScans++
			if t, ok := e.tombs[r.key]; ok && t.seq == r.seq {
				live = append(live, r)
			}
		}
		e.tombQ = live
	}
}

// makeRoomForTomb drops every tombstone that has expired and, if the table is
// still full, the one that expires soonest.
func (e *engine) makeRoomForTomb(now time.Time) {
	for len(e.tombQ) > 0 {
		e.tombScans++
		head := e.tombQ[0]
		t, ok := e.tombs[head.key]
		switch {
		case !ok || t.seq != head.seq: // stale: exhumed, or buried again since
		case !now.Before(t.until):
			delete(e.tombs, head.key)
		case len(e.tombs) >= maxTombstones:
			delete(e.tombs, head.key)
		default:
			return
		}
		e.tombQ = e.tombQ[1:]
	}
}

// exhume lets a newly created instance carry on the series of questions of the
// instance of the same name that was dropped unresolved: the number of questions
// already asked, and the time the next one is due, but never later than the
// ceiling of the back-off from now.
func (e *engine) exhume(in *inst, now time.Time) {
	t, ok := e.tombs[in.key]
	if !ok {
		return
	}
	delete(e.tombs, in.key)
	if !now.Before(t.until) {
		return
	}
	in.fetchN = t.n
	due := t.at
	if lim := now.Add(e.t.fetchMax); due.After(lim) {
		due = lim
	}
	in.fetchAt = laterOf(in.fetchAt, due)
}

// askPTR asks for the service's PTR records on interfaces where one has just been
// withdrawn. The withdrawn record lingers for one second (RFC 6762 section 10.1)
// precisely so that another responder that still announces the same name can
// refresh it in that time; here records are kept per interface, not per
// responder, so a goodbye from one of two responders on a link would otherwise
// remove the instance the other still announces. A lone responder that really is
// going away does not answer, and the record ends as before. One question per
// interface per datagram, however many goodbyes it carries (a goodbye that finds
// the record already in its grace is askPTRSoon's).
func (e *engine) askPTR(now time.Time, idxs []int) {
	asked := map[int]bool{}
	for _, idx := range idxs {
		if idx == 0 { // heard from an unattributable link-local source: somewhere on-link
			for _, i := range e.order {
				asked[i] = true
			}
			continue
		}
		asked[idx] = true
	}
	for _, i := range e.order {
		if asked[i] {
			e.ask(now, e.ifs[i], question{name: svcLabels, typ: typePTR})
		}
	}
}

// askPTRSoon is askPTR for a goodbye that finds the record already in its grace (a
// second NIC of the host, or a responder that says it twice): the question that
// the first goodbye put went out before this one, so a lane-A reply to it is
// discounted for the withdrawal that has just been noted (see withdrawn.go), and
// a sibling that still announces the name would not be heard before the grace
// ends. One more question is put on lane A (a lane-B answer is not discounted, and
// the first goodbye's question has asked on lane B), after the last goodbye of
// the burst: it is due a moment from now, and a goodbye that comes before that
// is covered by it too, so a burst costs one question, however long. It must still
// be answered within the grace (until), so it is brought forward when that is
// about to end. Nothing is asked when lane A is off: there is nothing to discount.
func (e *engine) askPTRSoon(now time.Time, idx int, until time.Time) {
	if !e.cfg.laneA {
		return
	}
	due := now.Add(e.t.goodbyeAsk)
	if lim := until.Add(-e.t.goodbyeAsk); lim.Before(due) {
		due = laterOf(lim, now)
	}
	targets := []int{idx}
	if idx == 0 { // heard from an unattributable link-local source: somewhere on-link
		targets = e.order
	}
	for _, i := range targets {
		if ifc := e.ifs[i]; ifc != nil && (ifc.reaskAt.IsZero() || due.Before(ifc.reaskAt)) {
			ifc.reaskAt = due
		}
	}
}

// ingestPTR takes one PTR record for the browsed service type. It returns the
// interfaces on which a live record has just been withdrawn.
func (e *engine) ingestPTR(now time.Time, lane laneID, ifs []int, src netip.Addr, local bool, rr record) (withdrawn []int) {
	if !rr.name.equal(svcLabels) || rr.class != classIN {
		return nil
	}
	if lane == laneA {
		e.stats.PTRsA++
	} else {
		e.stats.PTRsB++
	}
	label, ok := instanceLabel(rr.ptr)
	if !ok {
		return nil
	}
	// Everything downstream (port names, logs) needs UTF-8; an instance that is
	// not is skipped, loudly, once.
	if !utf8.ValidString(label) {
		e.warnPeer(now, slog.LevelWarn, "utf8:"+label, "mdns: skipping a service whose instance name is not valid UTF-8",
			"name", label)
		return nil
	}
	key := foldString(label)
	in := e.insts[key]
	if rr.ttl == 0 {
		// Noted even when nothing is known of the instance (it may have been deleted
		// since the question that an older reply still answers).
		e.noteWithdrawn(now, wdKey{name: key}, ifs)
		if in == nil {
			return nil
		}
		// The source no longer announces the instance, in whatever case.
		in.announcers = slices.DeleteFunc(in.announcers, func(a announcer) bool { return a.src == src })
		for idx, m := range in.seen {
			if slices.Contains(ifs, idx) || slices.Contains(ifs, 0) {
				if !m.dying {
					withdrawn = append(withdrawn, idx)
				} else {
					e.askPTRSoon(now, idx, m.expires)
				}
				e.goodbye(m, now)
			}
		}
		return withdrawn
	}
	if e.predatesWithdrawal(lane, ifs, wdKey{name: key}) {
		return nil
	}
	if in == nil {
		if len(e.insts) >= maxInstances && !e.evictOne(now) {
			e.warnOnce(slog.LevelWarn, "instance-cap", "mdns: too many service instances on the network; ignoring new ones",
				"limit", maxInstances)
			return nil
		}
		in = e.newInst(key, label, now)
		e.exhume(in, now)
		e.touch(in, now)
	} else if in.label != label {
		if !e.respell(in, label, src, now) {
			return nil
		}
	}
	until := now
	for _, idx := range ifs {
		m := in.seen[idx]
		if m == nil {
			m = &recMeta{}
			in.seen[idx] = m
			e.touch(in, now)
		}
		if e.update(m, now, lane, rr.ttl, []int{idx}) {
			e.touch(in, now)
		}
		until = laterOf(until, m.expires)
	}
	e.noteAnnouncer(in, src, until, now)
	if in.local != local {
		in.local = local
		e.touch(in, now)
	}
	return nil
}

// evictOne makes room in a full instance table by dropping an instance that was
// announced but never reported to anybody and that no lookup waits for: the
// oldest one that never produced an SRV record first, then the oldest one that
// never became complete. Such instances are what a stranger can create with
// single PTR records (a hundred in a datagram, believed for up to two hours);
// without this they would hold every slot and nothing real could be discovered
// any more. An instance that has been reported is never evicted: whoever wants
// those gone has to withdraw or outlive them. It reports whether it made room.
func (e *engine) evictOne(now time.Time) bool {
	var victim *inst
	worse := func(a, b *inst) bool { // is a a better victim than b?
		if (a.srv == nil) != (b.srv == nil) {
			return a.srv == nil
		}
		if !a.firstSeen.Equal(b.firstSeen) {
			return a.firstSeen.Before(b.firstSeen)
		}
		return a.key < b.key
	}
	for _, in := range e.insts {
		if in.emitted != nil || in.refs > 0 {
			continue
		}
		if victim == nil || worse(in, victim) {
			victim = in
		}
	}
	if victim == nil {
		return false
	}
	e.log.Debug("mdns: dropped an unresolved instance to make room", "name", victim.label)
	e.bury(victim, now)
	delete(e.insts, victim.key)
	return true
}

// maxAnnouncers bounds the sources remembered per instance name.
const maxAnnouncers = 4

// noteAnnouncer records that src announces the instance (under its current
// spelling) until the given time. A full list gives up an entry that has lapsed
// or that is no longer an address of the host (see strayed), or else does not
// grow.
func (e *engine) noteAnnouncer(in *inst, src netip.Addr, until, now time.Time) {
	for i := range in.announcers {
		if in.announcers[i].src == src {
			in.announcers[i].until = laterOf(in.announcers[i].until, until)
			return
		}
	}
	if len(in.announcers) >= maxAnnouncers {
		i := slices.IndexFunc(in.announcers, func(a announcer) bool { return !now.Before(a.until) || e.strayed(in, a.src) })
		if i < 0 {
			return
		}
		in.announcers = slices.Delete(in.announcers, i, i+1)
	}
	in.announcers = append(in.announcers, announcer{src, until})
}

// respell decides what happens when a PTR record spells an instance's name
// differently (ASCII case only: the identity is the casefolded label) from the
// spelling the instance has. Consumers key on the exact name, so the spelling
// must not change on a whim: another host announcing a case variant (or two
// hosts with two spellings) would otherwise make the reported name flip with
// every announcement. The rule is that the spelling first seen stands for as long
// as anybody but the source of the variant still announces it: a different
// spelling is taken when no other source has announced the current one and not
// withdrawn it or let it lapse (a host renamed its service, with or without a
// goodbye; Avahi says goodbye, then announces the new name inside the second), or
// when nobody has announced the name (it was created by a lookup). A source that
// is no longer an address of the host (see strayed) does not count: a NIC that
// went away, or the old address of a host that was renumbered, must not hold the
// old spelling for the 75 minutes its PTR record would last.
//
// Merely having announced the current spelling does not entitle a source to
// rename it: a stranger can do that too, and a goodbye of the name from a
// stranger only puts the record into its grace, during which the real host's
// answer to the question that goodbye causes restores it. Nor does being one of
// the addresses of the SRV host: any host can put an address record for that
// name on the link, and no packet tells a host's second NIC from a stranger that
// does. So two NICs of one host that rename the service without saying goodbye
// refuse each other's new spelling until the old announcements lapse (see
// doc.go); with goodbyes, which Avahi and mDNSResponder send on every interface,
// the rename goes through as soon as the last of them has been heard. A taken
// respelling is reported as the old name being removed and the new one added (see
// publish). A refused one is ignored altogether, the record too, so the
// variant's announcer cannot keep the instance alive either.
func (e *engine) respell(in *inst, label string, src netip.Addr, now time.Time) bool {
	for _, a := range in.announcers {
		if a.src == src || !now.Before(a.until) || e.strayed(in, a.src) {
			continue
		}
		e.warnPeer(now, slog.LevelInfo, "spelling:"+in.key,
			"mdns: another host announces a service name that differs from a name in use only in letter case; keeping the first spelling",
			"name", in.label, "variant", label, "from", src)
		return false
	}
	in.label = label
	in.announcers = nil
	e.touch(in, now)
	return true
}

// strayed reports whether a source that announced the instance is no longer one
// of the addresses of the host its SRV record points at, when those are known:
// the host has been renumbered or the NIC is gone, and its address record has
// lapsed. When no address of the host is known (the SRV record is not resolved
// yet, or its addresses expired) nothing is known of the source either way, and
// it counts. (A source that never was an address of the host, such as an mDNS
// reflector's, counts as strayed too; behind a reflector every host has the same
// source, and the rule of the same source applies instead.)
func (e *engine) strayed(in *inst, src netip.Addr) bool {
	if in.srv == nil {
		return false
	}
	h := e.hosts[in.srv.tkey]
	return h != nil && len(h.addrs) > 0 && h.addrs[src] == nil
}

// instanceFor returns the cached instance a record's owner name refers to.
func (e *engine) instanceFor(rr record) *inst {
	if rr.class != classIN {
		return nil
	}
	label, ok := instanceLabel(rr.name)
	if !ok {
		return nil
	}
	return e.insts[foldString(label)]
}

func (e *engine) ingestSRV(now time.Time, lane laneID, ifs []int, local bool, rr record) {
	in := e.instanceFor(rr)
	if in == nil {
		return
	}
	// Port 0 with the root as target is how DNS-SD says "no such service"
	// (RFC 2782), the same as a goodbye. A goodbye withdraws the record it names
	// (RFC 6762 section 10.1: records match on their data), so one for another
	// host's SRV of the same name is not ours to act on.
	if rr.ttl == 0 || len(rr.target) == 0 {
		if s := in.srv; s != nil && (len(rr.target) == 0 || rr.target.key() == s.tkey) {
			e.withdrawOn(in, &s.recMeta, ifs, now)
		}
		return
	}
	if e.predatesWithdrawal(lane, ifs, wdKey{name: in.key}) {
		return // an older reply than the withdrawal of the instance
	}
	tkey := rr.target.key()
	// One instance name announced by two different hosts on different links: the
	// one announced first stays while it is alive, the other takes over only when
	// it goes (its SRV expires or is withdrawn, and the SRV is then asked for on
	// the links the PTR was heard on). Otherwise whichever reply came last would
	// decide and the reported host would alternate with every refresh. A SRV for
	// another host on the same link as the cached one is taken as a change of the
	// host (the responder moved), as is a change of port on the same host.
	if s := in.srv; s != nil && s.alive(now) && s.tkey != tkey && !overlap(s.ifs, ifs) {
		e.warnPeer(now, slog.LevelInfo, "srv2:"+in.key,
			"mdns: another host on another link announces the same service name; keeping the first",
			"name", in.label, "keeping", s.target.String(), "ignoring", rr.target.String())
		return
	}
	switch {
	case in.srv == nil || in.srv.port != rr.port || in.srv.tkey != tkey:
		in.srv = &srvRec{port: rr.port, target: rr.target, tkey: tkey}
		in.hadSRV = true
		in.fetchAt = now // the host's addresses are the next thing to ask for, without waiting
		e.touch(in, now)
	case !slices.Equal(in.srv.target, rr.target): // same host, different letter case
		in.srv.target = rr.target
		e.touch(in, now)
	}
	if e.update(&in.srv.recMeta, now, lane, rr.ttl, ifs) {
		e.touch(in, now)
	}
	if e.hosts[tkey] == nil {
		e.hosts[tkey] = &hostRec{name: rr.target, addrs: map[netip.Addr]*recMeta{}}
	}
	if in.local != local {
		in.local = local
		e.touch(in, now)
	}
}

func (e *engine) ingestTXT(now time.Time, lane laneID, ifs []int, rr record) {
	in := e.instanceFor(rr)
	if in == nil {
		return
	}
	// A goodbye withdraws the record it names (RFC 6762 section 10.1: records
	// match on their data), as for SRV: the TXT goodbye of another host that
	// announces the same instance name is none of the cached record's business.
	if rr.ttl == 0 {
		if t := in.txt; t != nil && bytes.Equal(t.raw, rr.txt) {
			e.withdrawOn(in, &t.recMeta, ifs, now)
		}
		return
	}
	if e.predatesWithdrawal(lane, ifs, wdKey{name: in.key}) {
		return
	}
	if len(rr.txt) > maxTXT {
		e.warnPeer(now, slog.LevelWarn, "txt:"+in.key, "mdns: ignoring an oversized TXT record", "name", in.label, "bytes", len(rr.txt), "limit", maxTXT)
		return
	}
	// The TXT record follows the SRV record's host: a different TXT from a link
	// the cached SRV was not heard on is the other host's (see ingestSRV).
	if s, t := in.srv, in.txt; s != nil && t != nil && s.alive(now) && t.alive(now) && !bytes.Equal(t.raw, rr.txt) && !overlap(s.ifs, ifs) {
		return
	}
	if in.txt == nil || !bytes.Equal(in.txt.raw, rr.txt) {
		in.txt = &txtRec{raw: rr.txt}
		e.touch(in, now)
	}
	if e.update(&in.txt.recMeta, now, lane, rr.ttl, ifs) {
		e.touch(in, now)
	}
}

// withdrawOn applies a goodbye of an SRV or TXT record that was heard on the given
// links: the record is withdrawn only when no other link still stands for it (a
// host that is on two links says goodbye on each). Index 0, "on-link somewhere",
// matches every link.
func (e *engine) withdrawOn(in *inst, m *recMeta, ifs []int, now time.Time) {
	if !overlap(m.ifs, ifs) {
		return
	}
	if slices.Contains(ifs, 0) || slices.Contains(m.ifs, 0) {
		m.ifs = nil
	}
	for _, i := range ifs {
		m.ifs = removeInt(m.ifs, i)
	}
	if len(m.ifs) == 0 {
		e.goodbye(m, now)
		e.touch(in, now)
	}
}

// overlap reports whether two interface sets share an interface. Index 0 stands
// for "on-link, somewhere", which could be anywhere: it overlaps everything.
func overlap(a, b []int) bool {
	return slices.ContainsFunc(a, func(i int) bool { return i == 0 || slices.Contains(b, i) || slices.Contains(b, 0) })
}

// validAddr screens out addresses that cannot be dialled or would mislead: the
// unspecified and multicast addresses, and a loopback address announced by some
// other machine (it would make us connect to ourselves).
func validAddr(a, src netip.Addr) bool {
	switch {
	case !a.IsValid(), a.IsUnspecified(), a.IsMulticast(), a.Is4In6():
		return false
	case a.Is4() && a == netip.AddrFrom4([4]byte{255, 255, 255, 255}):
		return false
	case a.IsLoopback() && !src.IsLoopback():
		return false
	}
	return true
}

// ingestAddr stores an A or AAAA record for a host some SRV points at and
// returns that host, or nil when the record was not taken.
func (e *engine) ingestAddr(now time.Time, lane laneID, ifs []int, src netip.Addr, rr record) *hostRec {
	h := e.hosts[rr.name.key()]
	if h == nil || rr.class != classIN {
		return nil
	}
	a := rr.addr
	if !validAddr(a, src) {
		return nil
	}
	if a.Is6() && a.IsLinkLocalUnicast() {
		// A link-local address is meaningless without the interface it is on.
		zone := ""
		for _, idx := range ifs {
			if ifc := e.ifs[idx]; ifc != nil {
				zone = ifc.Name
				break
			}
		}
		if zone == "" {
			return nil
		}
		a = a.WithZone(zone)
	}
	m := h.addrs[a]
	if rr.ttl == 0 {
		e.noteWithdrawn(now, wdKey{name: h.name.key(), addr: a}, ifs)
		if m != nil {
			e.goodbye(m, now)
			e.touchHost(now, h)
		}
		return nil
	}
	if e.predatesWithdrawal(lane, ifs, wdKey{name: h.name.key(), addr: a}) {
		return nil
	}
	if m == nil {
		if len(h.addrs) >= maxAddrs {
			e.warnPeer(now, slog.LevelWarn, "addrs:"+h.name.key(), "mdns: a host announces too many addresses; ignoring the rest",
				"host", h.name.String(), "limit", maxAddrs)
			return nil
		}
		m = &recMeta{}
		h.addrs[a] = m
		e.touchHost(now, h)
	}
	if e.update(m, now, lane, rr.ttl, ifs) {
		e.touchHost(now, h)
	}
	m.src = src
	return h
}
