package mdns

import (
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// maxQuery is the size a query is kept under, so that it fits one Ethernet
// frame (RFC 6762 section 17 recommends staying within the interface MTU).
const maxQuery = 1400

// gapAfter is the interval after the (n+1)-th query of a series: 1 s, 2 s, 4 s,
// ... up to max. RFC 6762 section 5.2 requires the first interval to be at least
// one second and each later one at least double the one before.
func gapAfter(n int, max time.Duration) time.Duration {
	if n >= 20 {
		return max
	}
	return min(time.Second<<n, max)
}

// firstPollsSpan is the time the first three lane-A polls after a series' start
// take (the intervals 1, 2 and 4 s): the hold that goes with the first poll.
const firstPollsSpan = 7 * time.Second

// queries sends what is due on one interface's two lanes.
func (e *engine) queries(now time.Time, ifc *iface) {
	for id, t := range ifc.ids {
		if now.Sub(t) > e.t.idWindow {
			delete(ifc.ids, id)
			delete(ifc.idSeq, id)
		}
	}
	// The question that follows a goodbye repeated in the grace (see askPTRSoon).
	if !ifc.reaskAt.IsZero() && !now.Before(ifc.reaskAt) {
		ifc.reaskAt = time.Time{}
		e.send(now, ifc, laneA, message{questions: []question{{name: svcLabels, typ: typePTR}}})
	}
	if ifc.aOn && !now.Before(ifc.aNext) {
		e.send(now, ifc, laneA, e.browseQuery(now, ifc, laneA))
		ceiling := e.t.aMax
		healthy := e.bHealthy(now, ifc)
		if healthy {
			ceiling = e.t.aMaxHealthy
		}
		if healthy != ifc.bHealthyNoted {
			ifc.bHealthyNoted = healthy
			e.log.Debug("mdns: lane B hearing the link both ways changed", "interface", ifc.Name, "healthy", healthy,
				"echo", ifc.bEchoed, "heardOthers", !ifc.bForeign.IsZero(), "laneAPollCeiling", ceiling)
		}
		ifc.aGap = gapAfter(ifc.aN, ceiling)
		// What the next three polls will take, at the same ceiling.
		ifc.aHold = ifc.aGap + gapAfter(ifc.aN+1, ceiling) + gapAfter(ifc.aN+2, ceiling)
		ifc.aN++
		ifc.aNext = now.Add(ifc.aGap)
	}
	if ifc.bOn && !now.Before(ifc.bNext) {
		pkt := e.send(now, ifc, laneB, e.browseQuery(now, ifc, laneB))
		ifc.bPrevOK, ifc.bEchoed = ifc.bEchoed, false
		if pkt != nil {
			ifc.bSent, ifc.bSentAt = pkt, now
		}
		ifc.bNext = now.Add(gapAfter(ifc.bN, e.t.bMax))
		ifc.bN++
	}
	if !ifc.diagDone && now.Sub(ifc.up) >= e.t.diagAfter {
		ifc.diagDone = true
		if ifc.heard == 0 && !ifc.bEchoed {
			e.log.Info("mdns: nothing has been heard on the interface yet. That is normal if nothing there announces "+
				"services; if something should, check that a firewall allows UDP port "+portString(e.cfg.group)+" (inbound multicast, and unicast from that source port)",
				"interface", ifc.Name, "laneA", ifc.aOn, "laneB", ifc.bOn)
		}
	}
}

// bHealthy is true while multicast works on the interface in both directions: our
// last browse query on lane B came back to us (IP_MULTICAST_LOOP), which needs
// the shared socket, the group membership and the host's multicast path out in
// order, and a multicast response from another host reached us recently, which
// is what the loopback cannot show: it never leaves the local stack, so it works
// just as well when the network does not deliver multicast to this machine (an
// access point filtering multicast to Wi-Fi clients, a driver that stopped
// delivering). While both hold, lane A, which exists for the cases where
// multicast does not work, polls much less often. Without another host to hear
// (nothing on the link announces anything) it keeps its short interval, which
// costs two small packets a minute.
func (e *engine) bHealthy(now time.Time, ifc *iface) bool {
	if !ifc.bOn {
		return false
	}
	if ifc.bForeign.IsZero() || now.Sub(ifc.bForeign) >= e.t.healthWindow {
		return false
	}
	return ifc.bEchoed || (ifc.bPrevOK && now.Sub(ifc.bSentAt) < 2*time.Second)
}

// browseQuery builds the PTR query for the service type. On lane B it lists the
// instances already known on the interface whose TTL still has at least half to
// run, so that responders stay quiet about them (RFC 6762 section 7.1). Lane A
// cannot carry known answers: Avahi drops a legacy query that has any.
func (e *engine) browseQuery(now time.Time, ifc *iface, lane laneID) message {
	q := message{questions: []question{{name: svcLabels, typ: typePTR}}}
	if lane != laneB {
		return q
	}
	for _, in := range e.sortedInsts() {
		m := in.seen[ifc.Index]
		if m == nil || !m.real {
			continue
		}
		remain := m.expires.Sub(now)
		if remain < time.Second || remain < m.ttl/2 {
			continue
		}
		q.answers = append(q.answers, record{name: svcLabels, typ: typePTR, ttl: uint32(remain / time.Second), ptr: instanceName(in.label)})
	}
	// Known answers that do not fit one packet are left out; the instances they
	// name are then simply announced again, which is harmless. (RFC 6762 section
	// 7.2 would continue them in further packets; a LAN with that many MIDI
	// endpoints is not what this is for.)
	for len(q.answers) > 0 {
		if b, err := q.encode(); err == nil && len(b) <= maxQuery {
			break
		}
		q.answers = q.answers[:len(q.answers)-1]
	}
	return q
}

// send encodes q and sends it on one lane of one interface. It returns the
// datagram, or nil when nothing was sent. Lane A queries get a fresh random
// non-zero ID that a reply must echo; lane B queries carry ID 0 (RFC 6762
// section 18.1) and never set the QU bit, because a unicast reply would go to
// the shared port 5353, where which socket receives it is up to the OS.
func (e *engine) send(now time.Time, ifc *iface, lane laneID, q message) []byte {
	switch lane {
	case laneA:
		if !ifc.aOn || len(ifc.ids) >= maxOutIDs {
			return nil
		}
		q.id = e.newID(ifc)
	case laneB:
		if !ifc.bOn {
			return nil
		}
		q.id = 0
	}
	pkt, err := q.encode()
	if err != nil {
		e.warnOnce(slog.LevelWarn, "encode:"+err.Error(), "mdns: cannot build a query", "err", err)
		return nil
	}
	if lane == laneA {
		ifc.ids[q.id] = now
		ifc.idSeq[q.id] = e.gbSeq
		err = e.h.sendA(ifc.Index, pkt)
		e.stats.QueriesA++
	} else {
		err = e.h.sendB(ifc.Index, pkt)
		e.stats.QueriesB++
	}
	if err != nil {
		e.warnOnce(slog.LevelWarn, "send:"+ifc.Name+":"+lane.String()+":"+err.Error(), "mdns: cannot send a query",
			"interface", ifc.Name, "lane", lane.String(), "err", err)
		return nil
	}
	return pkt
}

// newID returns a random non-zero query ID not currently outstanding.
func (e *engine) newID(ifc *iface) uint16 {
	for {
		id := uint16(e.rnd.Uint32())
		if _, taken := ifc.ids[id]; id != 0 && !taken {
			return id
		}
	}
}

// ask sends the questions on every lane of an interface.
func (e *engine) ask(now time.Time, ifc *iface, qs ...question) {
	e.send(now, ifc, laneA, message{questions: qs})
	e.send(now, ifc, laneB, message{questions: qs})
}

// askAddrs asks for a host's A and AAAA records on every lane of an interface
// and notes that it did.
func (e *engine) askAddrs(now time.Time, ifc *iface, target name) {
	if h := e.hosts[target.key()]; h != nil {
		if h.asked == nil {
			h.asked = map[int]time.Time{}
		}
		h.asked[ifc.Index] = now
	}
	e.ask(now, ifc, question{name: target, typ: typeA}, question{name: target, typ: typeAAAA})
}

// fetchIfaces lists the interfaces to ask about an instance on: where its PTR
// was heard, or all of them when that is unknown (or the instance is only being
// resolved).
func (e *engine) fetchIfaces(in *inst) []*iface {
	var out []*iface
	all := len(in.seen) == 0
	for idx := range in.seen {
		if idx == 0 {
			all = true
		}
	}
	if all {
		for _, idx := range e.order {
			out = append(out, e.ifs[idx])
		}
		return out
	}
	idxs := make([]int, 0, len(in.seen))
	for idx := range in.seen {
		idxs = append(idxs, idx)
	}
	slices.Sort(idxs)
	for _, idx := range idxs {
		if ifc := e.ifs[idx]; ifc != nil {
			out = append(out, ifc)
		}
	}
	return out
}

// addrAsk identifies a host's address question on an interface, so that the
// instances sharing a host ask it once per round, not once each.
type addrAsk struct {
	ifc  int
	host string
}

// fetchRoom charges a round of questions about an instance's missing records and
// returns the zero time, or, when it may not be sent yet, the time at which to
// ask again. There are two buckets, each holding a number of rounds and refilling
// one per gap. The interface's (fetchBurst, fetchGap) bounds what the network is
// asked, and no round is sent while an interface already has three quarters of
// its query IDs outstanding, which are the room that polls and refresh questions
// need. The source's (fetchSrcBurst, fetchSrcGap) is the fairness: the host that
// announced the instance gets a share of the interface's bucket and no more, so
// that one that floods the link with names nobody backs with an SRV record cannot
// take every token and starve a real device that announces its PTR record alone
// (the one who comes first is no better than the one who comes last: the junk
// outnumbers a real device by hundreds to one). The source's bucket is looked at
// first and charged only with the interface's, so what it refuses costs the
// others nothing.
//
// The time returned is the one at which the bucket has room, not a fixed pause:
// every instance that waits for the same bucket is due at the same moment, so
// that the run loop wakes once for all of them (a pause of its own for each, at a
// phase of its own, made it wake ten times a second per waiting instance).
func (e *engine) fetchRoom(now time.Time, in *inst) time.Time {
	var src netip.Addr
	if len(in.announcers) > 0 {
		src = in.announcers[0].src
	}
	if src.IsValid() {
		if wait := bucketWait(e.fetchSrc[src], now, e.t.fetchSrcBurst, e.t.fetchSrcGap); wait > 0 {
			return now.Add(wait)
		}
	}
	ifcs := e.fetchIfaces(in)
	var retry time.Time
	for _, ifc := range ifcs {
		if len(ifc.ids) >= maxOutIDs*3/4 {
			// No bucket says when an ID will be free: look again at the next whole
			// second, the same for everybody who waits.
			retry = laterOf(retry, now.Add(time.Second).Truncate(time.Second))
		}
		if wait := bucketWait(ifc.fetchTAT, now, e.t.fetchBurst, e.t.fetchGap); wait > 0 {
			retry = laterOf(retry, now.Add(wait))
		}
	}
	if !retry.IsZero() {
		return retry
	}
	for _, ifc := range ifcs {
		ifc.fetchTAT = laterOf(ifc.fetchTAT, now).Add(e.t.fetchGap)
	}
	if src.IsValid() {
		if _, known := e.fetchSrc[src]; !known && len(e.fetchSrc) >= maxFetchSources {
			// Sources whose bucket has filled up again are the same as sources not
			// listed; if that is not enough somebody is making addresses up, and
			// everybody starts over with a full bucket (the interface's still holds).
			for k, tat := range e.fetchSrc {
				if !tat.After(now) {
					delete(e.fetchSrc, k)
				}
			}
			if len(e.fetchSrc) >= maxFetchSources {
				clear(e.fetchSrc)
			}
		}
		e.fetchSrc[src] = laterOf(e.fetchSrc[src], now).Add(e.t.fetchSrcGap)
	}
	return time.Time{}
}

// bucketWait is how long it is until a bucket that holds burst rounds, refills
// one per gap and would be empty at tat has room for one more. (tat is the time
// it would be empty, zero for a bucket never used: laterOf keeps the arithmetic
// away from a Duration that cannot hold the time since the year 1.)
func bucketWait(tat, now time.Time, burst int, gap time.Duration) time.Duration {
	return laterOf(tat, now).Sub(now) - time.Duration(burst-1)*gap
}

// fetch asks for an instance's SRV record, its TXT record and/or its host's
// addresses, on the interfaces where the instance lives. asked remembers the
// address questions of the round.
func (e *engine) fetch(now time.Time, in *inst, srv, txt, addrs bool, asked map[addrAsk]bool) {
	for _, ifc := range e.fetchIfaces(in) {
		n := instanceName(in.label)
		var qs []question
		if srv {
			qs = append(qs, question{name: n, typ: typeSRV})
		}
		if txt {
			qs = append(qs, question{name: n, typ: typeTXT})
		}
		if len(qs) > 0 {
			e.ask(now, ifc, qs...)
		}
		if addrs && in.srv != nil {
			if k := (addrAsk{ifc.Index, in.srv.tkey}); !asked[k] {
				asked[k] = true
				e.askAddrs(now, ifc, in.srv.target)
			}
		}
	}
}

// stageAt is when refresh stage k of a record with a genuine TTL falls due: 80,
// 85, 90 and 95 percent of its TTL (k = 0..3) plus up to 2 percent of random
// jitter (RFC 6762 section 5.2).
func stageAt(m *recMeta, k int) time.Time {
	frac := 0.80 + 0.05*float64(k) + m.jit
	return m.stamp.Add(time.Duration(float64(m.ttl) * frac))
}

// refreshAt is when a record with a genuine TTL is next due to be re-queried.
// Zero means never.
func refreshAt(m *recMeta) time.Time {
	switch {
	case !m.real:
		return time.Time{}
	case !m.catchUp.IsZero():
		return m.catchUp
	case m.stage >= 4:
		return time.Time{}
	}
	return stageAt(m, m.stage)
}

// refreshDue reports whether a refresh round for the record is due, and counts
// it. When the process was stalled (the machine slept, a laptop lid was closed)
// several stages may have passed at once; sending them one after the other,
// milliseconds apart, would be four identical rounds for every record and
// nothing could answer in between to end the sequence. So the stages that have
// passed are skipped and one catch-up round goes out, a moment later (the usual
// 20-120 ms of random delay, shared by all records that found themselves late in
// this pass, so that their questions are still merged and a single host is asked
// once); the stages that have not yet passed still follow.
func (e *engine) refreshDue(m *recMeta, now time.Time) bool {
	t := refreshAt(m)
	if t.IsZero() || now.Before(t) {
		return false
	}
	if !m.catchUp.IsZero() {
		// The catch-up round also stands for any stage that fell due while it
		// waited for its moment.
		m.catchUp = time.Time{}
		for m.stage < 4 && !now.Before(stageAt(m, m.stage)) {
			m.stage++
		}
		return true
	}
	k := m.stage
	for k < 3 && !now.Before(stageAt(m, k+1)) {
		k++
	}
	if k > m.stage {
		m.stage = k + 1
		if !e.catchAt.After(now) { // the previous round is due now or past: a new one
			e.catchAt = now.Add(e.firstDelay())
		}
		m.catchUp = e.catchAt
		return false
	}
	m.stage++
	return true
}

// hasAddr reports whether any address of the host is currently believed.
func (e *engine) hasAddr(tkey string, now time.Time) bool {
	h := e.hosts[tkey]
	if h == nil {
		return false
	}
	for _, m := range h.addrs {
		if m.alive(now) {
			return true
		}
	}
	return false
}

// complete reports whether an instance can be dialled: it has a port and an
// address.
func (e *engine) complete(in *inst, now time.Time) bool {
	return in.srv != nil && in.srv.alive(now) && e.hasAddr(in.srv.tkey, now)
}

func (e *engine) needsFetch(in *inst) bool {
	return in.fetchOn
}

// maintain keeps the cache fresh: it asks for records an instance is missing
// (with back-off) and re-queries records that are approaching the end of their
// genuine TTL.
func (e *engine) maintain(now time.Time) {
	// Hosts first, so that two instances on one host do not each advance the
	// same address record's refresh stage.
	hostDue := map[string]bool{}
	for k, h := range e.hosts {
		for _, m := range h.addrs {
			if e.refreshDue(m, now) {
				hostDue[k] = true
			}
		}
	}
	type job struct {
		in              *inst
		srv, txt, addrs bool
		// due says that the questions about missing records are due (mSRV, mTXT,
		// mAddr are what is missing); whether they are sent is decided in order, once
		// the jobs are sorted, by what the interfaces and sources may send (see fetchRoom).
		due               bool
		mSRV, mTXT, mAddr bool
	}
	var jobs []job
	refreshIfaces := map[int]bool{}
	for _, in := range e.insts {
		if len(in.seen) == 0 {
			continue
		}
		for idx, m := range in.seen {
			if e.refreshDue(m, now) {
				refreshIfaces[idx] = true
			}
		}
		// A refresh asks for the SRV and TXT pair together; missing records ask
		// only for what is missing.
		var j job
		j.in = in
		if in.srv != nil && e.refreshDue(&in.srv.recMeta, now) {
			j.srv, j.txt = true, true
		}
		if in.txt != nil && e.refreshDue(&in.txt.recMeta, now) {
			j.srv, j.txt = true, true
		}
		if in.srv != nil && hostDue[in.srv.tkey] {
			j.addrs = true
		}

		missSRV, missTXT := in.srv == nil, in.txt == nil
		missAddr := in.srv != nil && !e.hasAddr(in.srv.tkey, now)
		if !missSRV && !missTXT && !missAddr {
			in.fetchOn, in.fetchN = false, 0
		} else {
			if !in.fetchOn { // newly incomplete: ask at once
				in.fetchOn, in.fetchN, in.fetchAt = true, 0, now
			}
			if !now.Before(in.fetchAt) {
				j.due, j.mSRV, j.mTXT, j.mAddr = true, missSRV, missTXT, missAddr
			}
		}
		if j.srv || j.txt || j.addrs || j.due {
			jobs = append(jobs, j)
		}
	}
	// Instances that are known to be real (they have been resolved, or are being
	// looked for again after being lost) come before ones that are only a name; then
	// the one seen first. That order is what decides who gets a token when there are
	// fewer than there are jobs; the key is only there to make it deterministic.
	slices.SortFunc(jobs, func(a, b job) int {
		if ar, br := a.in.srv != nil || a.in.hadSRV, b.in.srv != nil || b.in.hadSRV; ar != br {
			if ar {
				return -1
			}
			return 1
		}
		if c := a.in.firstSeen.Compare(b.in.firstSeen); c != 0 {
			return c
		}
		return strings.Compare(a.in.key, b.in.key)
	})
	asked := map[addrAsk]bool{}
	for _, j := range jobs {
		if in := j.in; j.due {
			if at := e.fetchRoom(now, in); !at.IsZero() {
				// The interfaces have asked about missing records enough for now (a flood
				// of junk announcements would otherwise make every client a source of
				// queries): the same questions are due again when there is room, and the
				// back-off has not advanced.
				in.fetchAt = at
			} else {
				j.srv, j.txt, j.addrs = j.srv || j.mSRV, j.txt || j.mTXT, j.addrs || j.mAddr
				// An instance that was reported and then lost is looked for at least
				// every aMax (the cadence of lane A's polls), not every few minutes: the
				// host that fell silent may be back at any time and announces nothing
				// when its link merely recovers.
				ceiling := e.t.fetchMax
				if in.lost {
					ceiling = min(ceiling, e.t.aMax)
				}
				in.fetchAt = now.Add(gapAfter(in.fetchN, ceiling))
				in.fetchN++
			}
		}
		if j.srv || j.txt || j.addrs {
			e.fetch(now, j.in, j.srv, j.txt, j.addrs, asked)
		}
	}
	idxs := make([]int, 0, len(refreshIfaces))
	for idx := range refreshIfaces {
		idxs = append(idxs, idx)
	}
	slices.Sort(idxs)
	for _, idx := range idxs {
		if ifc := e.ifs[idx]; ifc != nil {
			e.ask(now, ifc, question{name: svcLabels, typ: typePTR})
		}
	}
}

// touch marks an instance as changed: it will be re-evaluated for publication
// once things have been quiet for the settle time. Publication waits because the
// pieces of an instance (SRV, TXT, addresses on several interfaces) arrive in
// separate packets, and reporting the first complete-looking state only to
// correct it moments later would make a consumer connect to the wrong place.
func (e *engine) touch(in *inst, now time.Time) {
	in.pubAt = now.Add(e.t.settle)
}

// touchHost marks every instance that points at the host as changed.
func (e *engine) touchHost(now time.Time, h *hostRec) {
	k := h.name.key()
	for _, in := range e.insts {
		if in.srv != nil && in.srv.tkey == k {
			e.touch(in, now)
		}
	}
}

// expire removes what has run out of time: goodbyes (which are just records
// with one second to live), TTL expiry, and the hold on lane-A-only records.
// An instance whose last PTR record goes is reported Removed; one that is still
// announced but can no longer be resolved is reported Removed after lostGrace
// unless it recovers (RFC 6762 section 10.4 allows a cache to give up on a
// record that two queries could not refresh).
func (e *engine) expire(now time.Time) {
	e.pruneWithdrawn(now)
	var gone, dropped []*inst
	for _, in := range e.insts {
		if e.unresolvedExpired(in, now) {
			dropped = append(dropped, in)
			clear(in.seen)
		}
		for idx, m := range in.seen {
			if !now.Before(m.expires) {
				delete(in.seen, idx)
			}
		}
		if in.srv != nil && !now.Before(in.srv.expires) {
			in.srv = nil
			e.touch(in, now)
		}
		if in.txt != nil && !now.Before(in.txt.expires) {
			in.txt = nil
			e.touch(in, now)
		}
		switch {
		case len(in.seen) == 0:
			gone = append(gone, in)
		case in.emitted != nil:
			switch {
			case e.complete(in, now):
				in.lostAt = time.Time{}
			case in.lostAt.IsZero():
				in.lostAt = now
			case !now.Before(in.lostAt.Add(e.t.lostGrace)):
				gone = append(gone, in)
			}
		}
	}
	// Remember the dropped ones in a stable order: which tombstone is the oldest
	// of several made in one pass must not depend on the order of a map.
	slices.SortFunc(dropped, func(a, b *inst) int { return strings.Compare(a.key, b.key) })
	for _, in := range dropped {
		e.bury(in, now)
	}
	// Report in a stable order.
	slices.SortFunc(gone, func(a, b *inst) int { return strings.Compare(a.key, b.key) })
	for _, in := range gone {
		if in.emitted != nil {
			e.removed(in)
			if len(in.seen) > 0 { // reported gone while its PTR records live on: it was lost, not withdrawn
				in.lost = true
				if lim := now.Add(e.t.aMax); in.fetchAt.After(lim) {
					in.fetchAt = lim
				}
			}
		}
		if len(in.seen) == 0 && in.refs == 0 {
			delete(e.insts, in.key)
		}
	}
	for _, h := range e.hosts {
		for a, m := range h.addrs {
			if !now.Before(m.expires) {
				delete(h.addrs, a)
				e.touchHost(now, h)
			}
		}
	}
	// A host nobody points at any more is forgotten.
	if len(e.hosts) > 0 {
		refd := make(map[string]bool, len(e.insts))
		for _, in := range e.insts {
			if in.srv != nil {
				refd[in.srv.tkey] = true
			}
		}
		for k := range e.hosts {
			if !refd[k] {
				delete(e.hosts, k)
			}
		}
	}
}

// neverResolved is true for an announced instance that nobody was ever told
// about, that never had an SRV record and that no lookup waits for: what a PTR
// record alone makes. (One that was resolved once and lost its SRV record is a
// real instance having trouble, and keeps being asked about.)
func (in *inst) neverResolved() bool {
	return in.emitted == nil && !in.hadSRV && in.refs == 0 && len(in.seen) > 0
}

// unresolvedExpired reports whether such an instance has gone without an SRV
// record for unresolvedLife since it was first seen, which asking for it
// repeatedly has not helped. (Its PTR record may claim two hours; the time is
// counted from the first sighting, so repeating the announcement does not extend
// it. The next real announcement creates it afresh.)
func (e *engine) unresolvedExpired(in *inst, now time.Time) bool {
	return in.neverResolved() && !now.Before(in.firstSeen.Add(e.t.unresolvedLife))
}

// removed tells subscribers an instance is gone.
func (e *engine) removed(in *inst) {
	ep := *in.emitted
	in.emitted, in.lostAt = nil, time.Time{}
	e.log.Debug("mdns: instance gone", "name", in.label)
	e.h.emit(Event{Kind: Removed, Instance: ep})
}

// publish reports instances whose changes have settled.
func (e *engine) publish(now time.Time) {
	var due []*inst
	for _, in := range e.insts {
		if !in.pubAt.IsZero() && !now.Before(in.pubAt) {
			due = append(due, in)
		}
	}
	slices.SortFunc(due, func(a, b *inst) int { return strings.Compare(a.key, b.key) })
	for _, in := range due {
		in.pubAt = time.Time{}
		if len(in.seen) == 0 {
			continue // being resolved but not announced: nobody is browsing for it
		}
		snap, ok := e.snapshot(in, now, time.Time{})
		if !ok || (in.emitted != nil && in.emitted.equal(snap)) {
			continue
		}
		// A responder that sends SRV and addresses but not (yet) the TXT record gets
		// a little time to, so that consumers are not told the instance twice, first
		// without and then with its TXT. After that it is reported as it is.
		if wait := in.firstSeen.Add(e.t.txtWait); in.txt == nil && in.emitted == nil && now.Before(wait) {
			in.pubAt = wait
			continue
		}
		// A change of spelling is a different name to consumers: the old one is
		// reported gone before the new one appears.
		if in.emitted != nil && in.emitted.Name != snap.Name {
			e.removed(in)
		}
		c := snap.clone()
		in.emitted, in.lostAt, in.lost = &c, time.Time{}, false
		e.log.Debug("mdns: instance", "name", snap.Name, "host", snap.Host, "port", snap.Port, "addrs", snap.Addrs, "local", snap.Local)
		e.h.emit(Event{Kind: Added, Instance: snap})
	}
}

// linkNets returns the IPv4 subnets of the interfaces an instance was heard on
// (all of them when that is only known to be "on-link, somewhere"): the addresses
// of its host that lie in them can be reached directly.
func (e *engine) linkNets(in *inst) []netip.Prefix {
	var nets []netip.Prefix
	for _, ifc := range e.fetchIfaces(in) {
		nets = append(nets, ifc.nets...)
	}
	return nets
}

// snapshot builds the Instance for an instance record. With a non-zero since,
// only addresses received at or after it count (a Resolve wants what the host
// says now, not what was cached).
func (e *engine) snapshot(in *inst, now, since time.Time) (Instance, bool) {
	if in.srv == nil || !in.srv.alive(now) {
		return Instance{}, false
	}
	h := e.hosts[in.srv.tkey]
	if h == nil {
		return Instance{}, false
	}
	var addrs []netip.Addr
	for a, m := range h.addrs {
		if m.alive(now) && !m.rx.Before(since) {
			addrs = append(addrs, a)
		}
	}
	if len(addrs) == 0 {
		return Instance{}, false
	}
	sortAddrs(addrs, e.linkNets(in))
	txt := map[string]string{}
	if in.txt != nil && in.txt.alive(now) {
		txt = parseTXT(in.txt.raw)
	}
	return Instance{Name: in.label, Host: in.srv.target.String(), Addrs: addrs, Port: int(in.srv.port), TXT: txt, Local: in.local}, true
}
