package mdns

import (
	"net/netip"
	"slices"
	"strings"
	"time"
)

// maxTTL bounds how long any record is believed. RFC 6762 recommends 75 minutes
// for service records; a hostile or broken responder announcing 2^32 seconds
// would otherwise pin an instance for 136 years.
const maxTTL = 2 * time.Hour

// recMeta is the bookkeeping every cached record carries.
type recMeta struct {
	// rx is when the record was last received on any lane. Resolve needs
	// "received since I asked", and the cache-flush rule needs "received more than
	// a second ago".
	rx time.Time
	// stamp and ttl are when and with which TTL the record last arrived with a
	// genuine TTL (lane B). Refresh points and known-answer suppression are
	// computed from them. They are meaningless while real is false.
	stamp time.Time
	ttl   time.Duration
	// real is true once the record has been heard with its true TTL. Legacy
	// unicast replies (lane A) carry TTLs capped at 10 s whatever the announcer
	// said, so records known only from there have no real TTL and are kept alive
	// by polling instead.
	real    bool
	expires time.Time
	// dying marks a record that was withdrawn (goodbye or cache flush) and is
	// only kept for the one second RFC 6762 section 10.1 asks for. It is not
	// reported to subscribers meanwhile; a re-announcement clears it (and
	// touches the owner: see update).
	dying bool
	// stage counts the refresh queries already sent (RFC 6762 section 5.2: at 80,
	// 85, 90 and 95 percent of the TTL) and jit is the random extra fraction.
	stage int
	jit   float64
	// catchUp is when the one refresh round that makes up for several missed ones
	// is sent; zero when none is pending.
	catchUp time.Time
	// ifs are the interfaces the record was heard on; 0 stands for "on-link but
	// not attributable" (an IPv4 link-local source). A record left with no
	// interface at all is dropped (RFC 6762 section 10.3).
	ifs []int
	// src is the address the record was last received from. Address records need
	// it: a cache flush only concerns records of the host that sent it, and a
	// multi-homed host's other NIC is another source (see ingest).
	src netip.Addr
}

// srvRec is a cached SRV record.
type srvRec struct {
	recMeta
	port   uint16
	target name
	tkey   string
}

// txtRec is a cached TXT record.
type txtRec struct {
	recMeta
	raw []byte
}

// hostRec is a host name and the addresses heard for it. It exists only while
// some cached SRV record points at it, so unsolicited A records for names nobody
// asked about cost nothing.
type hostRec struct {
	name  name
	addrs map[netip.Addr]*recMeta
	// asked is when the host's addresses were last asked for, per interface.
	asked map[int]time.Time
}

// inst is a service instance.
type inst struct {
	key   string // the label, ASCII-lowercased
	label string // the label as announced: the spelling consumers are told (see respell)
	// announcers are the sources that announce the instance under its current
	// spelling (at most a few), each with the time its announcement lapses: the
	// spelling changes only when nobody else is still announcing it (see respell).
	announcers []announcer
	// seen has one entry per interface where the PTR record is alive. The
	// instance exists on the network while it is non-empty; it is reported
	// Removed when the last entry goes.
	seen  map[int]*recMeta
	srv   *srvRec
	txt   *txtRec
	local bool

	firstSeen time.Time // when the instance was created
	emitted   *Instance // what subscribers were last told; nil when they know nothing
	pubAt     time.Time // when to evaluate for publication (the settle debounce); zero when idle
	lostAt    time.Time // since when an emitted instance has been unresolvable
	fetchAt   time.Time // when to ask for missing records next
	fetchN    int
	fetchOn   bool // fetchAt is armed (the instance has had missing records since it was last complete)
	refs      int  // Resolve calls in flight that need this entry to exist
	hadSRV    bool // an SRV record has been cached for it at some time
	// lost is set when the instance was reported Removed because it could not be
	// resolved any more while its PTR records live on (the host fell silent, the
	// network was cut): such an instance is looked for often (see maintain) so
	// that it is found again soon after the host is back. Cleared when it is
	// reported again.
	lost bool
}

// announcer is a source that announced an instance, and until when that stands.
type announcer struct {
	src   netip.Addr
	until time.Time
}

// tomb is what is remembered of an instance that was dropped without ever having
// been resolved: how far its series of questions had got (n, the count, and at,
// when the next was due) and until when that is remembered. When the same name
// is announced again, the series goes on from there instead of starting over:
// RFC 6762 section 5.2 wants the gaps between questions to keep doubling, and
// a host that announces the same junk names every half minute must not turn
// every client into a source of ever new bursts of queries. A real device is not
// slowed by it: it announces its SRV record and addresses together with the PTR
// record, and an instance that arrives complete needs no question.
type tomb struct {
	n     int
	at    time.Time
	until time.Time
	seq   uint64 // which burial this is: the queue of keys (see bury) is stale for older ones
}

// tombRef is an entry of the queue of tombstones, in the order they were made.
type tombRef struct {
	key string
	seq uint64
}

// ints helpers: interface lists are tiny, so slices beat maps.

func addInts(dst []int, src []int) []int {
	for _, v := range src {
		if !slices.Contains(dst, v) {
			dst = append(dst, v)
		}
	}
	return dst
}

func removeInt(s []int, v int) []int {
	if i := slices.Index(s, v); i >= 0 {
		return slices.Delete(s, i, i+1)
	}
	return s
}

// parseTXT decodes a DNS-SD TXT record (length-prefixed strings) the way
// RFC 6763 section 6 does: a string without "=" is a key with an empty value,
// the first of a repeated key wins, a malformed tail is ignored.
func parseTXT(b []byte) map[string]string {
	m := map[string]string{}
	for len(b) > 0 {
		n := int(b[0])
		b = b[1:]
		if n > len(b) {
			break
		}
		kv := string(b[:n])
		b = b[n:]
		if kv == "" {
			continue
		}
		k, v, _ := strings.Cut(kv, "=")
		if _, dup := m[k]; !dup {
			m[k] = v
		}
	}
	return m
}

// sortAddrs orders addresses so that the same set is always reported in the same
// order (the consumer treats a reordering as a change) and the first is the one
// most likely to be reachable: the IPv4 addresses that lie in one of nets, the
// subnets of the interfaces the instance was heard on (the host's address on the
// very link we browse, not the alias, VPN or bridge address that sorts lower),
// then the other IPv4 addresses, then IPv6 ones, each group in numeric order.
func sortAddrs(a []netip.Addr, nets []netip.Prefix) {
	rank := func(x netip.Addr) int {
		switch {
		case x.Is4() && slices.ContainsFunc(nets, func(p netip.Prefix) bool { return p.Contains(x) }):
			return 0
		case x.Is4():
			return 1
		}
		return 2
	}
	slices.SortFunc(a, func(x, y netip.Addr) int {
		if c := rank(x) - rank(y); c != 0 {
			return c
		}
		return x.Compare(y)
	})
}

// alive reports whether the record is believed at now.
func (m *recMeta) alive(now time.Time) bool { return !m.dying && now.Before(m.expires) }
