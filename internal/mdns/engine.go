package mdns

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// laneID says which of the two cooperating transports a datagram used.
//
// Lane A is one socket per interface, on an ephemeral port, sending
// legacy-unicast queries to the group and receiving the unicast replies
// (RFC 6762 section 6.7). It needs no shared port and no group membership, so
// it works where something else owns 5353; but a default-deny Linux firewall
// drops the replies. Lane B is one socket shared on port 5353 that listens to
// the group and sends ordinary multicast queries, which responders answer by
// multicast, which firewalls allow. Neither alone is enough, so both feed one
// cache.
type laneID int

const (
	laneA laneID = iota
	laneB
)

func (l laneID) String() string {
	if l == laneA {
		return "A"
	}
	return "B"
}

// host is everything the engine asks of the outside world. The engine itself
// never touches a socket, a goroutine or a clock, which is what lets the tests
// drive it with explicit times and a recording host.
type host interface {
	// openListener opens the shared lane-B socket.
	openListener() error
	// openQuerier opens the lane-A socket for an interface, bound to bind.
	openQuerier(ifc Iface, bind netip.Addr) error
	closeQuerier(index int)
	// join and leave manage the lane-B group membership on an interface. A leave
	// that fails may have left the membership behind (on Windows the interface is
	// found through its current IPv4 address, which a vanished adapter no longer
	// has), which is why the engine then has the shared socket recreated.
	join(ifc Iface) error
	leave(ifc Iface) error
	// closeListener closes the shared socket, which drops every membership on it.
	closeListener()
	// sendA sends from the interface's lane-A socket to the group; sendB sends
	// from the shared socket, out of the interface, to the group.
	sendA(index int, pkt []byte) error
	sendB(index int, pkt []byte) error
	// emit reports a change in the set of instances.
	emit(ev Event)
	// resolved delivers the outcome of a Resolve.
	resolved(id uint64, in Instance, err error)
}

// timing holds every interval the engine uses; tests shorten or pin them.
type timing struct {
	firstMin, firstSpread time.Duration // random delay before a series' first query: 20-120 ms
	aMax, aMaxHealthy     time.Duration // lane A poll ceiling, without and with a healthy lane B
	bMax                  time.Duration // lane B query interval ceiling (RFC 6762: up to 60 minutes)
	settle                time.Duration // quiet time after the last change before reporting an instance (the macOS discoverer waits 250 ms too)
	txtWait               time.Duration // how long an instance that has no TXT record yet is held back, counted from its first sighting
	goodbye               time.Duration // how long a goodbye (TTL 0) record lingers: 1 s, RFC 6762 section 10.1
	goodbyeAsk            time.Duration // a goodbye repeated inside the grace is followed by one more question for the PTR records this much later (see askPTRSoon)
	reap                  time.Duration // the run loop wakes at least this often
	poll                  time.Duration // interface enumeration interval
	sleepGap              time.Duration // an iteration gap longer than this means the machine was suspended
	wakeCap               time.Duration // after a wake, records are given this long to prove they are alive
	lostGrace             time.Duration // an emitted instance that cannot be resolved is reported Removed after this
	idWindow              time.Duration // a unicast reply must answer a query sent this recently (RFC 6762: about 2 s; the real Pi's second NIC took up to 18 s)
	fetchFirst            time.Duration // wait before asking for records missing from the packet that announced an instance
	fetchMax              time.Duration // ceiling of the back-off for records that stay missing
	resolveSettle         time.Duration // after the last fresh record, wait this long for the rest
	resolveTimeout        time.Duration
	healthWindow          time.Duration // lane B counts as hearing the link for this long after another host's multicast response
	unresolvedLife        time.Duration // an announced instance that has no SRV record this long after it was first seen is dropped
	siblingHold           time.Duration // a source heard this recently is alive: its addresses are not doubted when another source flushes (see ingest)
	listenRetry           time.Duration // how often to retry opening the shared socket
	diagAfter             time.Duration // when to remark on an interface that has not heard anything at all
	fetchGap              time.Duration // the bucket that limits what an interface asks about missing records: one round of questions per this...
	fetchBurst            int           // ...with room for this many at once
	fetchSrcGap           time.Duration // and the one that limits what each announcing host may use of it: one round per this...
	fetchSrcBurst         int           // ...with room for this many at once
	tombLife              time.Duration // how long the back-off of an instance dropped unresolved is remembered
}

func defaultTiming() timing {
	return timing{
		firstMin: 20 * time.Millisecond, firstSpread: 100 * time.Millisecond,
		aMax: 30 * time.Second, aMaxHealthy: 5 * time.Minute,
		bMax:      60 * time.Minute,
		settle:    250 * time.Millisecond,
		txtWait:   time.Second,
		goodbye:   time.Second,
		reap:      time.Second,
		poll:      5 * time.Second,
		sleepGap:  15 * time.Second,
		wakeCap:   10 * time.Second,
		lostGrace: 10 * time.Second,
		// Generous on purpose: on the real network replies were seen to arrive
		// much later than the RFC's two seconds. The second NIC of the real
		// Mainframe Pi (Wi-Fi) answered up to 18 s late, on both lanes; a loaded
		// Avahi is slow too. A reply is only believed if it echoes a random ID from
		// a query we really sent, so a longer window costs nothing in safety that
		// mDNS has; what it costs is outstanding IDs (every query holds one for this
		// long, at most maxOutIDs of them) and a longer hold of lane-A records.
		idWindow:       30 * time.Second,
		fetchFirst:     100 * time.Millisecond,
		fetchMax:       5 * time.Minute,
		resolveSettle:  150 * time.Millisecond,
		resolveTimeout: 5 * time.Second,
		healthWindow:   5 * time.Minute,
		unresolvedLife: 30 * time.Second,
		siblingHold:    5 * time.Second,
		listenRetry:    time.Minute,
		diagAfter:      10 * time.Second,
		// A round of questions about a missing record is one datagram per lane (two
		// if the host's address is asked for too): 10 rounds a second, 25 at once,
		// is some 20 datagrams a second, 50 at once, per interface.
		fetchGap: 100 * time.Millisecond, fetchBurst: 25,
		// A host gets half of the rate, and nearly all of the burst: the share that keeps
		// one that floods the link with junk from starving the others, and room for all
		// 18 endpoints of the Mainframe to be asked for at once if they are announced
		// by their PTR records alone (a burst of 10 made the last one wait two seconds).
		fetchSrcGap: 200 * time.Millisecond, fetchSrcBurst: 20,
		tombLife: 10 * time.Minute,
		// Long enough for the rest of a burst of goodbyes to be heard first, short
		// enough for the answer to arrive inside the grace of the first one.
		goodbyeAsk: 50 * time.Millisecond,
	}
}

// Hardening caps. mDNS is unauthenticated, so anything on the link can say
// anything; these bound what a hostile or broken host can make us hold.
const (
	maxInstances = 512
	maxTXT       = 1024
	maxAddrs     = 8
	maxOutIDs    = 256
	maxResolves  = 32
	maxWarned    = 256
	// maxPeerWarned bounds the keys warnPeer remembers; it lets through at most
	// peerLogBurst messages at once and then one per peerLogEvery.
	maxPeerWarned = 64
	peerLogBurst  = 5
	// maxTombstones bounds what is remembered of instances dropped unresolved.
	maxTombstones = 512
	// maxFetchSources bounds the hosts whose use of the fetch bucket is tracked.
	maxFetchSources = 512
)

type engineConfig struct {
	group        netip.AddrPort
	laneA, laneB bool // which lanes are enabled
	log          *slog.Logger
	rnd          *rand.Rand
	h            host
	t            timing
}

// iface is an interface the engine is querying on.
type iface struct {
	Iface
	key  string
	bind netip.Addr
	nets []netip.Prefix
	up   time.Time

	aOn  bool
	aN   int           // queries sent in the current series
	aGap time.Duration // the interval to the next query
	// aHold is the time the next three queries take (their three intervals): how
	// long a record that a lane-A reply has just confirmed is believed, before the
	// reply window is added. It is not three times aGap, because the intervals
	// double during the first minute of a series.
	aHold time.Duration
	aNext time.Time
	ids   map[uint16]time.Time // query IDs outstanding on the lane-A socket
	// idSeq is the value of the engine's gbSeq when each outstanding query was
	// sent: what was withdrawn after that is not news to its reply (see withdrawn.go).
	idSeq map[uint16]uint64

	// retryAt is when a lane that could not be set up is tried again (on the
	// interface poll), retryN how many times it has been.
	retryAt time.Time
	retryN  int

	bOn      bool
	bN       int
	bNext    time.Time
	bSent    []byte // the last browse query sent on lane B, to recognise its echo
	bSentAt  time.Time
	bEchoed  bool // the latest query came back to us
	bPrevOK  bool // the one before it did
	heard    uint64
	diagDone bool
	// bForeign is when a multicast response from another host last arrived on
	// lane B and was attributed to this interface: the proof that multicast
	// from the network reaches us.
	bForeign time.Time
	// bHealthyNoted is the last state of bHealthy that was logged.
	bHealthyNoted bool

	// fetchTAT is the bucket of what is asked about missing records (see
	// fetchRoom): the time at which it would be empty.
	fetchTAT time.Time
	// reaskAt is when one more lane-A question for the PTR records is due because a
	// goodbye was repeated while the record was in its grace (see askPTRSoon).
	reaskAt time.Time
}

type engine struct {
	cfg  engineConfig
	t    timing
	log  *slog.Logger
	rnd  *rand.Rand
	h    host
	now  time.Time // the time of the latest advance
	last time.Time

	started     bool
	bOpen       bool
	listenRetry time.Time
	pollAt      time.Time
	// staleMembership is set when a leave failed, so that a group membership may
	// have been left behind on the shared socket.
	staleMembership bool

	ifs   map[int]*iface
	order []int // indexes of ifs, ascending, so every loop is deterministic
	own   map[netip.Addr]struct{}

	insts map[string]*inst
	hosts map[string]*hostRec
	ops   map[uint64]*resolveOp

	advances int // full passes made by advance; the run loop's cost, for tests

	// catchAt is when the latest catch-up round of missed refreshes is sent. All
	// records that find themselves behind schedule in one pass share it, so one
	// round goes out and it is merged like an ordinary one.
	catchAt time.Time

	// fetchSrc is each announcing host's bucket for questions about missing records
	// (see fetchRoom): the time at which it would be empty.
	fetchSrc map[netip.Addr]time.Time

	// tombs remembers instances that were dropped without ever having been
	// resolved (see bury), and tombQ is their keys in the order they were
	// entered, which is the order they expire in.
	tombs     map[string]tomb
	tombQ     []tombRef
	tombSeq   uint64
	tombScans int // tombstone queue entries looked at by bury, for tests: its cost must not grow with the table

	// gbSeq counts withdrawals, wd remembers the latest of each thing withdrawn and
	// wdQ is their order, and asSeq is, while a lane-A reply is handled, the value
	// of gbSeq when the question it answers was sent (see withdrawn.go).
	gbSeq uint64
	asSeq uint64
	wd    map[wdKey]wdRec
	wdQ   []wdRef

	warned map[string]struct{}
	// peerWarned, peerOrder and peerTAT are warnPeer's: the keys of the messages
	// whose key a peer chooses, in order of arrival, and the rate limit's state.
	peerWarned     map[string]struct{}
	peerOrder      []string
	peerTAT        time.Time
	peerSuppressed int
	stats          Stats
}

func newEngine(cfg engineConfig) *engine {
	return &engine{
		cfg: cfg, t: cfg.t, log: cfg.log, rnd: cfg.rnd, h: cfg.h,
		ifs: map[int]*iface{}, own: map[netip.Addr]struct{}{},
		insts: map[string]*inst{}, hosts: map[string]*hostRec{}, ops: map[uint64]*resolveOp{},
		warned: map[string]struct{}{}, peerWarned: map[string]struct{}{}, tombs: map[string]tomb{},
		wd: map[wdKey]wdRec{}, fetchSrc: map[netip.Addr]time.Time{},
	}
}

// start opens the shared socket and arms the interface poll. It is called once.
func (e *engine) start(now time.Time) {
	e.started = true
	e.now, e.last = now, now
	e.pollAt = now
	if e.cfg.laneB {
		e.openListener(now)
	}
}

// openListener tries to open the shared socket. When it cannot (another stack
// holds port 5353 exclusively, a policy forbids it) the engine carries on with
// lane A alone, says so once, and tries again now and then.
func (e *engine) openListener(now time.Time) {
	if err := e.h.openListener(); err != nil {
		e.warnOnce(slog.LevelWarn, "listener", "mdns: cannot open the shared mDNS socket (UDP "+portString(e.cfg.group)+"); "+
			"falling back to per-interface legacy-unicast queries only, which a default-deny firewall can block",
			"err", err)
		e.listenRetry = now.Add(e.t.listenRetry)
		return
	}
	if e.warnedBefore("listener") {
		e.log.Info("mdns: the shared mDNS socket is available now")
	}
	e.bOpen = true
	for _, idx := range e.order {
		e.joinB(now, e.ifs[idx])
	}
}

func portString(ap netip.AddrPort) string { return fmt.Sprint(ap.Port()) }

// joinB joins the group on an interface and schedules its first multicast query.
func (e *engine) joinB(now time.Time, ifc *iface) {
	if ifc.bOn {
		return
	}
	if err := e.h.join(ifc.Iface); err != nil {
		msg := "mdns: cannot join the mDNS group on the interface; it is served by legacy-unicast queries only"
		if errors.Is(err, noBuffersErr) {
			// Linux: one socket may hold 20 memberships (net.ipv4.igmp_max_memberships)
			// and every docker/libvirt bridge with an IPv4 address uses one.
			msg = "mdns: cannot join the mDNS group on the interface: the shared socket has reached the system's limit of group memberships " +
				"(Linux: net.ipv4.igmp_max_memberships, default 20, used up by interfaces with a lower index, such as container bridges); " +
				"it is served by legacy-unicast queries only, and joined when a membership is freed or the limit is raised"
		}
		e.warnOnce(slog.LevelWarn, "join:"+ifc.Name+":"+err.Error(), msg, "interface", ifc.Name, "err", err)
		return
	}
	ifc.bOn = true
	ifc.bN = 0
	ifc.bNext = now.Add(e.firstDelay())
}

// firstDelay is the random pause before the first query of a series (RFC 6762
// section 5.2: 20-120 ms), so that hosts coming up together do not collide.
func (e *engine) firstDelay() time.Duration {
	return e.t.firstMin + time.Duration(e.rnd.Int64N(int64(e.t.firstSpread)+1))
}

// pollDue reports (once per interval) that the interface list should be
// refreshed. The caller does that off the run loop, since enumeration can block.
func (e *engine) pollDue(now time.Time) bool {
	if now.Before(e.pollAt) {
		return false
	}
	e.pollAt = now.Add(e.t.poll)
	return true
}

// advance does everything that is due at now.
func (e *engine) advance(now time.Time) {
	if !e.started {
		return
	}
	e.advances++
	if gap := now.Sub(e.last); gap > e.t.sleepGap || gap < -time.Second {
		e.wake(now, gap)
	}
	e.now, e.last = now, now
	if e.cfg.laneB && !e.bOpen && !now.Before(e.listenRetry) {
		e.openListener(now)
	}
	for _, idx := range e.order {
		e.queries(now, e.ifs[idx])
	}
	e.expire(now)
	e.maintain(now)
	e.publish(now)
	e.stepOps(now)
}

// wake handles the process having been frozen (the machine slept) or the clock
// having been set: nothing can be said about what happened meanwhile. Every
// record is given ten seconds from now to prove itself, whatever its TTL says:
// a record whose TTL ran out during the sleep is revived for that long rather
// than dropped (the host is probably still there, and dropping everything would
// report every instance gone and back), and one with a long TTL is cut short (a
// host that left while we slept must not be believed for 75 minutes). Every
// interface re-queries at once (RFC 6762 section 10.3 on topology changes), and
// a lane that could not be set up is tried again at once: the network has
// probably changed meanwhile, and a retry timer of the old clock may be an hour
// ahead of the new one.
func (e *engine) wake(now time.Time, gap time.Duration) {
	e.log.Info("mdns: time jumped, treating it as a wake from sleep; re-querying", "gap", gap.Round(time.Second))
	if gap < 0 {
		e.stepBack(gap)
	}
	limit := now.Add(e.t.wakeCap)
	capMeta := func(m *recMeta) {
		if !m.dying {
			m.expires = limit
		}
	}
	for _, in := range e.insts {
		// The grace of an instance that could not be resolved cannot have run out
		// while nothing ran: it starts over (the records were revived the same way).
		if !in.lostAt.IsZero() {
			in.lostAt = now
		}
		for _, m := range in.seen {
			capMeta(m)
		}
		// The announcers' expiries are the records' (see noteAnnouncer): they get the
		// same ten seconds to be announced again, so that one that lapsed during the
		// sleep or was good for an hour more does not decide who may rename.
		for i := range in.announcers {
			in.announcers[i].until = limit
		}
		if in.srv != nil {
			capMeta(&in.srv.recMeta)
		}
		if in.txt != nil {
			capMeta(&in.txt.recMeta)
		}
	}
	for _, h := range e.hosts {
		for _, m := range h.addrs {
			capMeta(m)
		}
	}
	e.listenRetry = time.Time{}
	for _, ifc := range e.ifs {
		ifc.retryAt, ifc.retryN = time.Time{}, 0
	}
	e.restartBrowse(now)
	e.pollAt = now
}

// stepBack handles the clock having been set back by -gap: every instant the
// engine stored lies that much in the future of the new time, and would keep what
// it gates (a retry, a publication, the end of a lookup, the health of lane B,
// the lifetime of a query ID) waiting for the clock to catch up. All of them move
// back by the same amount, so that every interval stays what it was. (The ones
// wake itself re-arms are moved too, so that nothing is left behind.)
func (e *engine) stepBack(gap time.Duration) {
	sh := func(t *time.Time) {
		if !t.IsZero() {
			*t = t.Add(gap)
		}
	}
	shMeta := func(m *recMeta) {
		sh(&m.rx)
		sh(&m.stamp)
		sh(&m.expires)
		sh(&m.catchUp)
	}
	sh(&e.catchAt)
	sh(&e.peerTAT)
	for _, ifc := range e.ifs {
		sh(&ifc.up)
		sh(&ifc.bSentAt)
		sh(&ifc.bForeign)
		sh(&ifc.fetchTAT)
		sh(&ifc.reaskAt)
		for id, t := range ifc.ids {
			ifc.ids[id] = t.Add(gap)
		}
	}
	for _, in := range e.insts {
		sh(&in.firstSeen)
		sh(&in.pubAt)
		sh(&in.fetchAt)
		for _, m := range in.seen {
			shMeta(m)
		}
		for i := range in.announcers {
			sh(&in.announcers[i].until)
		}
		if in.srv != nil {
			shMeta(&in.srv.recMeta)
		}
		if in.txt != nil {
			shMeta(&in.txt.recMeta)
		}
	}
	for _, h := range e.hosts {
		for _, m := range h.addrs {
			shMeta(m)
		}
		for i, t := range h.asked {
			h.asked[i] = t.Add(gap)
		}
	}
	for k, t := range e.tombs {
		sh(&t.at)
		sh(&t.until)
		e.tombs[k] = t
	}
	for k, r := range e.wd {
		sh(&r.at)
		e.wd[k] = r
	}
	for k, t := range e.fetchSrc {
		sh(&t)
		e.fetchSrc[k] = t
	}
	for _, op := range e.ops {
		sh(&op.start)
		sh(&op.deadline)
		sh(&op.nextSRV)
		sh(&op.nextAddr)
		sh(&op.settleAt)
	}
}

// restartBrowse starts the browse query series over on every interface and
// lane: a first query within 20-120 ms, then one second later, then doubling
// (RFC 6762 section 5.2). It is what a topology change or a lost cache calls for
// (section 10.3) and what makes a host that was merely unreachable, not gone,
// reappear within seconds instead of at the next scheduled query.
func (e *engine) restartBrowse(now time.Time) {
	for _, idx := range e.order {
		ifc := e.ifs[idx]
		if ifc.aOn {
			ifc.aN, ifc.aGap, ifc.aHold, ifc.aNext = 0, time.Second, firstPollsSpan, now.Add(e.firstDelay())
		}
		if ifc.bOn {
			ifc.bN, ifc.bNext = 0, now.Add(e.firstDelay())
		}
	}
}

// nextWake is the earliest moment advance has anything to do. It is never later
// than one reap interval after the last advance, so that a long gap between two
// iterations can only mean the process was suspended.
func (e *engine) nextWake() time.Time {
	w := e.last.Add(e.t.reap)
	at := func(t time.Time) {
		if !t.IsZero() && t.Before(w) {
			w = t
		}
	}
	at(e.pollAt)
	if e.cfg.laneB && !e.bOpen {
		at(e.listenRetry)
	}
	for _, ifc := range e.ifs {
		if ifc.aOn {
			at(ifc.aNext)
		}
		if ifc.bOn {
			at(ifc.bNext)
		}
		at(ifc.reaskAt)
		if !ifc.diagDone {
			at(ifc.up.Add(e.t.diagAfter))
		}
	}
	for _, in := range e.insts {
		if in.neverResolved() {
			at(in.firstSeen.Add(e.t.unresolvedLife))
		}
		at(in.pubAt)
		if !in.lostAt.IsZero() {
			at(in.lostAt.Add(e.t.lostGrace))
		}
		for _, m := range in.seen {
			at(m.expires)
			at(refreshAt(m))
		}
		if len(in.seen) > 0 && e.needsFetch(in) {
			at(in.fetchAt)
		}
		if in.srv != nil {
			at(in.srv.expires)
			at(refreshAt(&in.srv.recMeta))
		}
		if in.txt != nil {
			at(in.txt.expires)
			at(refreshAt(&in.txt.recMeta))
		}
	}
	for _, h := range e.hosts {
		for _, m := range h.addrs {
			at(m.expires)
			at(refreshAt(m))
		}
	}
	for _, op := range e.ops {
		at(op.deadline)
		at(op.settleAt)
		if op.waitSRV {
			at(op.nextSRV)
		}
		if op.waitAddr {
			at(op.nextAddr)
		}
	}
	return w
}

// ---- logging ------------------------------------------------------------------

// warnOnce logs the first time a key is seen: hostile or broken peers must not
// be able to fill the log. The set is bounded; when it fills it starts over.
func (e *engine) warnOnce(level slog.Level, key, msg string, args ...any) {
	if _, dup := e.warned[key]; dup {
		return
	}
	if len(e.warned) >= maxWarned {
		clear(e.warned)
	}
	e.warned[key] = struct{}{}
	e.log.Log(context.Background(), level, msg, args...)
}

// peerLogEvery is the interval at which warnPeer lets a further message through.
const peerLogEvery = 10 * time.Second

// warnPeer is warnOnce for messages whose key a peer chooses (the name or host
// it announced), which a hostile or broken peer can make up without end. Those
// keys have a set of their own, bounded, forgetting the oldest first, so that
// they can never wipe the once-only diagnostics of warnOnce (the recovery
// messages depend on those), and the messages are rate limited, with the number
// that were left out said with the next one.
func (e *engine) warnPeer(now time.Time, level slog.Level, key, msg string, args ...any) {
	if _, dup := e.peerWarned[key]; dup {
		return
	}
	tat := laterOf(e.peerTAT, now)
	if tat.Sub(now) > (peerLogBurst-1)*peerLogEvery {
		e.peerSuppressed++
		return
	}
	e.peerTAT = tat.Add(peerLogEvery)
	if len(e.peerOrder) >= maxPeerWarned {
		delete(e.peerWarned, e.peerOrder[0])
		e.peerOrder = e.peerOrder[1:]
	}
	e.peerWarned[key] = struct{}{}
	e.peerOrder = append(e.peerOrder, key)
	if e.peerSuppressed > 0 {
		args = append(args, "suppressed", e.peerSuppressed)
		e.peerSuppressed = 0
	}
	e.log.Log(context.Background(), level, msg, args...)
}

func (e *engine) warnedBefore(key string) bool {
	_, ok := e.warned[key]
	return ok
}

// ---- interfaces ---------------------------------------------------------------

// setInterfaces applies a fresh interface enumeration: it refreshes the set of
// this host's own addresses (what "Local" means), brings up interfaces that
// became usable and takes down ones that went away or whose bind address or
// first IPv4 address changed (others keep their sockets: see sameBinding).
func (e *engine) setInterfaces(now time.Time, list []Iface, err error) {
	if err != nil {
		e.warnOnce(slog.LevelWarn, "ifaces:"+err.Error(), "mdns: cannot list network interfaces", "err", err)
		return
	}
	own := make(map[netip.Addr]struct{})
	usable := map[int]Iface{}
	for _, i := range list {
		for _, p := range i.Addrs {
			own[p.Addr().WithZone("")] = struct{}{}
		}
		if i.usable() {
			usable[i.Index] = i
		}
	}
	e.own = own

	for _, idx := range slices.Clone(e.order) {
		cur := e.ifs[idx]
		nu, ok := usable[idx]
		switch {
		case !ok:
			e.down(now, cur)
		case nu.key() == cur.key:
		case cur.sameBinding(nu):
			// Another address came or went, but nothing the sockets depend on
			// changed: carry on, and keep what was learned, except the addresses of
			// hosts that were only reachable through a subnet that is gone.
			e.log.Debug("mdns: interface addresses changed; sockets and cache kept", "interface", cur.Name)
			old := cur.nets
			cur.Iface, cur.key, cur.nets = nu, nu.key(), nu.nets()
			e.forgetOffLink(now, cur, old)
		default:
			e.down(now, cur)
		}
	}
	if e.staleMembership {
		e.recycleListener(now)
	}
	idxs := make([]int, 0, len(usable))
	for idx := range usable {
		if _, have := e.ifs[idx]; !have {
			idxs = append(idxs, idx)
		}
	}
	slices.Sort(idxs)
	for _, idx := range idxs {
		e.up(now, usable[idx])
	}
	// A lane that could not be set up is tried again; it may only have been too
	// early (see healLanes).
	for _, idx := range slices.Clone(e.order) {
		e.healLanes(now, e.ifs[idx])
	}

	if len(e.ifs) == 0 {
		e.warnOnce(slog.LevelWarn, "no-interface", "mdns: no usable network interface (it must be up, multicast-capable, "+
			"not loopback and have an IPv4 address); waiting for one")
	} else if e.warnedBefore("no-interface") {
		delete(e.warned, "no-interface")
		e.log.Info("mdns: a network interface is available now")
	}
}

func (e *engine) up(now time.Time, i Iface) {
	ifc := &iface{Iface: i, key: i.key(), nets: i.nets(), up: now, ids: map[uint16]time.Time{}, idSeq: map[uint16]uint64{}, aGap: time.Second, aHold: firstPollsSpan}
	ifc.bind, _ = i.bindAddr()
	e.ifs[i.Index] = ifc
	e.order = append(e.order, i.Index)
	slices.Sort(e.order)
	e.startLanes(now, ifc)
	lanes := lanesOf(ifc)
	if lanes == "" {
		e.warnOnce(slog.LevelWarn, "nolane:"+i.Name, "mdns: neither query lane works on the interface; nothing will be found there until it does",
			"interface", i.Name, "addr", ifc.bind)
	} else {
		e.log.Info("mdns: querying on interface", "interface", i.Name, "addr", ifc.bind, "lanes", lanes)
	}
	e.scheduleRetry(now, ifc)
}

// startLanes opens what is not open on an interface: its lane-A socket and its
// lane-B group membership. A failure is said once per distinct error.
func (e *engine) startLanes(now time.Time, ifc *iface) {
	if e.cfg.laneA && !ifc.aOn {
		if err := e.h.openQuerier(ifc.Iface, ifc.bind); err != nil {
			e.warnOnce(slog.LevelWarn, "querier:"+ifc.Name+":"+err.Error(),
				"mdns: cannot open a query socket on the interface", "interface", ifc.Name, "addr", ifc.bind, "err", err)
		} else {
			ifc.aOn, ifc.aN, ifc.aGap, ifc.aHold, ifc.aNext = true, 0, time.Second, firstPollsSpan, now.Add(e.firstDelay())
		}
	}
	if e.cfg.laneB && e.bOpen && !ifc.bOn {
		e.joinB(now, ifc)
	}
}

func lanesOf(ifc *iface) string {
	lanes := ""
	if ifc.aOn {
		lanes += "A"
	}
	if ifc.bOn {
		lanes += "B"
	}
	return lanes
}

// lanesMissing reports whether an enabled lane that could be on the interface is
// not. (Lane B is the shared socket's business while that socket is closed.)
func (e *engine) lanesMissing(ifc *iface) bool {
	return e.cfg.laneA && !ifc.aOn || e.cfg.laneB && e.bOpen && !ifc.bOn
}

// scheduleRetry arms the next attempt at a lane that is missing, 4 s, 8 s, 16 s
// ... up to a minute after the previous one, and forgets the back-off once none
// is missing. The attempt happens on the first interface poll after that time.
func (e *engine) scheduleRetry(now time.Time, ifc *iface) {
	if !e.lanesMissing(ifc) {
		ifc.retryN = 0
		return
	}
	ifc.retryAt = now.Add(min(4*time.Second<<min(ifc.retryN, 4), time.Minute))
	ifc.retryN++
}

// healLanes tries again the lanes of an interface that failed earlier. Opening
// them once, when the interface is first seen, is not enough: the interface
// enumeration may list an address before it can be bound (on Windows, while it is
// tentative: after boot, a resume or a Wi-Fi reconnect), and nothing would
// otherwise change that interface's key, so it would stay dead until the process
// restarts.
func (e *engine) healLanes(now time.Time, ifc *iface) {
	if !e.lanesMissing(ifc) || now.Before(ifc.retryAt) {
		return
	}
	before := lanesOf(ifc)
	e.startLanes(now, ifc)
	if after := lanesOf(ifc); after != before {
		e.log.Info("mdns: querying on interface", "interface", ifc.Name, "addr", ifc.bind, "lanes", after)
		e.warnedAndFixed(ifc)
	}
	e.scheduleRetry(now, ifc)
}

// warnedAndFixed forgets the "neither lane works" remark once a lane works, so
// that a later relapse is said again.
func (e *engine) warnedAndFixed(ifc *iface) {
	delete(e.warned, "nolane:"+ifc.Name)
}

// recycleListener closes the shared socket and opens it again, which drops every
// group membership it holds. It is what a failed leave calls for (see down):
// the membership may still exist and a join of the same group on the same
// interface would be refused, so lane B would stay dead there for good.
func (e *engine) recycleListener(now time.Time) {
	e.staleMembership = false
	if !e.bOpen {
		return
	}
	e.log.Info("mdns: could not leave the group on an interface that changed; reopening the shared socket so that no membership is left behind")
	e.h.closeListener()
	e.bOpen = false
	for _, idx := range e.order {
		ifc := e.ifs[idx]
		ifc.bOn, ifc.bSent, ifc.bEchoed, ifc.bPrevOK = false, nil, false, false
		ifc.retryN = 0
	}
	e.openListener(now)
}

// sameBinding reports whether a changed interface can keep its sockets and what
// was learned on it: same name, same address for the lane-A socket to be bound
// to, and, on the platforms that find the group membership by the interface's
// first IPv4 address (Windows, NetBSD, OpenBSD and DragonFly BSD: joinsByAddr;
// Linux, macOS and FreeBSD join by interface index), the same first IPv4
// address. A new address elsewhere, an alias, a prefix of another length all
// qualify; a replaced primary address does not (the sockets are bound to the old
// one). What the new subnets no longer cover is dealt with by forgetOffLink.
//
// The first address is the first one listed, link-local included, because that
// is what x/net joins with where it joins by address. Where it joins by index
// (Linux, macOS, FreeBSD) a 169.254.x.x address that avahi-autoipd or
// NetworkManager adds, listed before the global one, must not rebuild the
// interface (it would report every instance Removed and Added again).
func (i *iface) sameBinding(nu Iface) bool {
	return i.sameBindingBy(nu, joinsByAddr)
}

func (i *iface) sameBindingBy(nu Iface, byAddr bool) bool {
	if nu.Name != i.Name {
		return false
	}
	if b, ok := nu.bindAddr(); !ok || b != i.bind {
		return false
	}
	return !byAddr || firstV4(nu) == firstV4(i.Iface)
}

// forgetOffLink drops, on an interface that kept its sockets, the addresses of
// hosts that were reachable only through a subnet the interface has lost (old is
// what it had): they are unreachable now, and the on-link check would refuse
// their answers from here on. An instance left without an address is reported
// Removed after the grace of an unresolvable one. Records carry no source
// prefix, so the PTR, SRV and TXT records of such a host are left to expire (or
// to be refreshed, for a host that is reachable some other way) instead of being
// attributed to a subnet: what is dropped is exactly what the subnet can be
// shown to have provided, and everything on the subnets that stayed is untouched.
func (e *engine) forgetOffLink(now time.Time, ifc *iface, old []netip.Prefix) {
	gone := func(a netip.Addr) bool {
		return a.Is4() && !onLink(ifc, a) && slices.ContainsFunc(old, func(p netip.Prefix) bool { return p.Contains(a) })
	}
	for _, h := range e.hosts {
		for a, m := range h.addrs {
			if gone(a) && slices.Contains(m.ifs, ifc.Index) {
				if m.ifs = removeInt(m.ifs, ifc.Index); len(m.ifs) == 0 {
					delete(h.addrs, a)
					e.touchHost(now, h)
				}
			}
		}
	}
}

// firstV4 is the first IPv4 address in the interface's list.
func firstV4(i Iface) netip.Addr {
	for _, p := range i.Addrs {
		if p.Addr().Is4() {
			return p.Addr()
		}
	}
	return netip.Addr{}
}

// down removes an interface and forgets what was learned only there.
func (e *engine) down(now time.Time, ifc *iface) {
	if ifc.aOn {
		e.h.closeQuerier(ifc.Index)
	}
	if ifc.bOn {
		if err := e.h.leave(ifc.Iface); err != nil {
			// The interface may be gone, or (Windows) have lost the address its
			// membership is found by: the membership may still be there, and a later
			// join of the same group on the same interface would be refused. The
			// shared socket is recreated for that reason (see recycleListener).
			e.log.Debug("mdns: cannot leave the group on the interface", "interface", ifc.Name, "err", err)
			e.staleMembership = true
		}
	}
	delete(e.ifs, ifc.Index)
	e.order = slices.DeleteFunc(e.order, func(i int) bool { return i == ifc.Index })
	e.dropInterface(now, ifc.Index)
	e.log.Info("mdns: no longer querying on interface", "interface", ifc.Name)
}

// dropInterface removes every record that was heard only on the interface
// (RFC 6762 section 10.3). A record also heard elsewhere stays.
func (e *engine) dropInterface(now time.Time, idx int) {
	for _, in := range e.insts {
		if _, ok := in.seen[idx]; ok {
			delete(in.seen, idx)
			e.touch(in, now)
		}
		if s := in.srv; s != nil && slices.Contains(s.ifs, idx) {
			if s.ifs = removeInt(s.ifs, idx); len(s.ifs) == 0 {
				in.srv = nil
				e.touch(in, now)
			}
		}
		if t := in.txt; t != nil && slices.Contains(t.ifs, idx) {
			if t.ifs = removeInt(t.ifs, idx); len(t.ifs) == 0 {
				in.txt = nil
				e.touch(in, now)
			}
		}
	}
	for _, h := range e.hosts {
		for a, m := range h.addrs {
			if slices.Contains(m.ifs, idx) {
				if m.ifs = removeInt(m.ifs, idx); len(m.ifs) == 0 {
					delete(h.addrs, a)
					e.touchHost(now, h)
				}
			}
		}
	}
}

// queryable counts the interfaces with at least one working lane.
func (e *engine) queryable() (n int) {
	for _, ifc := range e.ifs {
		if ifc.aOn || ifc.bOn {
			n++
		}
	}
	return n
}

// isOwn reports whether an address belongs to this host.
func (e *engine) isOwn(a netip.Addr) bool {
	if a.IsLoopback() {
		return true
	}
	_, ok := e.own[a.WithZone("")]
	return ok
}

// attribute returns the interfaces a lane-B datagram's source address is in the
// subnet of. An IPv4 link-local source is on-link everywhere by definition (RFC
// 3927) but cannot be pinned to one interface, so unless some interface's own
// subnet contains it, it is attributed to index 0, "somewhere on-link".
func (e *engine) attribute(src netip.Addr) []int {
	var out []int
	for _, idx := range e.order {
		if inSubnet(e.ifs[idx], src) {
			out = append(out, idx)
		}
	}
	if len(out) == 0 && src.Is4() && src.IsLinkLocalUnicast() {
		out = append(out, 0)
	}
	return out
}

// inSubnet reports whether src is inside one of the interface's IPv4 subnets.
func inSubnet(ifc *iface, src netip.Addr) bool {
	if !src.Is4() {
		return false
	}
	for _, p := range ifc.nets {
		if p.Contains(src) {
			return true
		}
	}
	return false
}

// onLink is inSubnet, or an IPv4 link-local source (always on-link). It is the
// check for lane A, where the interface is known from the socket.
func onLink(ifc *iface, src netip.Addr) bool {
	return inSubnet(ifc, src) || (src.Is4() && src.IsLinkLocalUnicast())
}

// ---- helpers ------------------------------------------------------------------

func (e *engine) sortedInsts() []*inst {
	out := make([]*inst, 0, len(e.insts))
	for _, in := range e.insts {
		out = append(out, in)
	}
	slices.SortFunc(out, func(a, b *inst) int { return strings.Compare(a.key, b.key) })
	return out
}

// snapshotStats returns the counters plus the current interface list.
func (e *engine) snapshotStats() Stats {
	s := e.stats
	s.SharedSocket = e.bOpen
	s.Instances = len(e.insts)
	for _, idx := range e.order {
		s.Interfaces = append(s.Interfaces, e.ifs[idx].Name)
	}
	return s
}

// emittedInstances returns what subscribers have been told is present, in a
// stable order.
func (e *engine) emittedInstances() []Instance {
	var out []Instance
	for _, in := range e.sortedInsts() {
		if in.emitted != nil {
			out = append(out, *in.emitted)
		}
	}
	return out
}
