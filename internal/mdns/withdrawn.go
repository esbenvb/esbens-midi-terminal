package mdns

import (
	"net/netip"
	"time"
)

// A legacy-unicast (lane A) reply is believed as the answer to a query we sent,
// however late it is handled: the lane-A and lane-B sockets are read by separate
// goroutines, so a reply can be handled after a multicast goodbye that the host
// sent after writing it, and a slow NIC answers up to 18 s late. Such a reply says
// that the service was there when it was written, which is no news, and
// believing it would keep a withdrawn instance (or address) for the lane-A hold,
// which is up to 15.5 minutes once lane B is healthy.
//
// So the engine remembers withdrawals, and every lane-A reply is judged by
// whether it answers a question that was asked before the withdrawal. The order
// is kept with a counter, not a clock: the run loop handles up to 64 queued
// events with one reading of the clock, so the question, the goodbyes and the
// reply can all carry the same time. gbSeq counts withdrawals; each lane-A
// question notes its value when it is sent (iface.idSeq), and a reply to it is
// ignored for what was withdrawn after that (wd). A question put after the
// withdrawal (see askPTR) carries the withdrawal's own number, so a second
// responder's answer to it still revives the record, as RFC 6762 section 10.1
// intends. A goodbye that is repeated while the record is in its grace makes that
// question stale (a reply to it is discounted for the repeat), so one more
// question follows the last goodbye of the burst (askPTRSoon).

const (
	// maxWithdrawn bounds the memory of withdrawals. A stranger can make any number
	// of them; the oldest are forgotten first, which only costs the protection
	// against a race that lasts a few milliseconds.
	maxWithdrawn = 1024
	// withdrawnLife is how long a withdrawal is remembered, in reply windows: a
	// reply is accepted for one window after its question, and the question can
	// only have been asked before the withdrawal.
	withdrawnLife = 2
)

// wdKey names what a goodbye (or a cache flush) took away, on one interface: an
// instance (name is its folded label, addr is zero) or one address of a host
// (name is the host's key). Interface 0 is "on-link somewhere" and stands for
// every interface.
type wdKey struct {
	name string
	addr netip.Addr
	idx  int
}

type wdRec struct {
	seq uint64
	at  time.Time
}

// wdRef is an entry of the queue that bounds the memory of withdrawals; it is
// stale when the key has been withdrawn again since.
type wdRef struct {
	key wdKey
	seq uint64
}

// noteWithdrawn records that something was withdrawn on the interfaces ifs.
func (e *engine) noteWithdrawn(now time.Time, k wdKey, ifs []int) {
	if !e.cfg.laneA {
		return // nothing to discount: only lane-A replies are judged by it
	}
	e.gbSeq++
	for _, idx := range ifs {
		k.idx = idx
		e.wd[k] = wdRec{e.gbSeq, now}
		e.wdQ = append(e.wdQ, wdRef{k, e.gbSeq})
	}
	e.pruneWithdrawn(now)
}

// pruneWithdrawn forgets withdrawals that can no longer matter, and the oldest
// when there are too many. The queue is in the order of the withdrawals, which is
// the order of their times.
func (e *engine) pruneWithdrawn(now time.Time) {
	for len(e.wdQ) > 0 {
		head := e.wdQ[0]
		r, live := e.wd[head.key]
		live = live && r.seq == head.seq
		if live && len(e.wdQ) <= maxWithdrawn && now.Sub(r.at) <= withdrawnLife*e.t.idWindow {
			return
		}
		if live {
			delete(e.wd, head.key)
		}
		e.wdQ = e.wdQ[1:]
	}
	e.wdQ = nil // let go of the array the front was cut off from
}

// predatesWithdrawal reports whether the lane-A reply being handled answers a
// question asked before what k names was withdrawn on its interface. (Only the
// reply's own interface counts: a host that withdrew a service on one link has
// not withdrawn it on another.)
func (e *engine) predatesWithdrawal(lane laneID, ifs []int, k wdKey) bool {
	if lane != laneA || len(e.wd) == 0 {
		return false
	}
	for _, idx := range ifs {
		for _, i := range [2]int{idx, 0} {
			k.idx = i
			if r, ok := e.wd[k]; ok && r.seq > e.asSeq {
				return true
			}
		}
	}
	return false
}
