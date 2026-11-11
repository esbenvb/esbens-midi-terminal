package mdns

import (
	"fmt"
	"slices"
	"time"
	"unicode/utf8"
)

// resolveOp is one Resolve call in flight: a fresh lookup that ignores what is
// cached. The engine drives it with the same machinery as browsing; it differs
// in asking on every interface and lane at once, never with known answers (a
// responder must not stay silent just because we think we know), and in
// accepting only records received after it started.
type resolveOp struct {
	id       uint64
	in       *inst
	start    time.Time
	deadline time.Time
	// nextSRV and nextAddr are when to ask again for the SRV/TXT pair and for the
	// host's addresses. nextAddr stays zero until an SRV is known, fresh or not.
	nextSRV, nextAddr time.Time
	nSRV, nAddr       int
	// waitSRV and waitAddr say whether the lookup is still waiting for fresh SRV
	// and address records, i.e. whether nextSRV and nextAddr are live deadlines.
	waitSRV, waitAddr bool
	// settleAt is when the lookup completes if nothing else arrives: a short wait
	// after the last fresh record, so that TXT and the second address family can
	// join the first answer.
	settleAt time.Time
}

// startResolve begins a lookup. The result arrives through host.resolved, from
// stepOps, whenever it is ready; errors that can be seen at once are returned.
func (e *engine) startResolve(now time.Time, id uint64, label string) error {
	if label == "" || len(label) > maxLabel || !utf8.ValidString(label) {
		return fmt.Errorf("%w: %q cannot be a service instance name (1 to %d bytes of UTF-8)", ErrNotFound, label, maxLabel)
	}
	if len(e.ops) >= maxResolves {
		return fmt.Errorf("mdns: too many lookups in flight (%d)", maxResolves)
	}
	if e.queryable() == 0 {
		return ErrNoInterface
	}
	key := foldString(label)
	in := e.insts[key]
	if in == nil {
		in = e.newInst(key, label, now)
		in.fetchOn = false // nothing announces it; only this lookup cares
	}
	in.refs++
	e.ops[id] = &resolveOp{id: id, in: in, start: now, deadline: now.Add(e.t.resolveTimeout), nextSRV: now}
	e.stepOps(now)
	return nil
}

// cancelResolve abandons a lookup (its caller gave up).
func (e *engine) cancelResolve(id uint64) {
	if op := e.ops[id]; op != nil {
		e.endOp(op)
	}
}

func (e *engine) endOp(op *resolveOp) {
	op.in.refs--
	delete(e.ops, op.id)
}

// failAll ends every lookup with err (the Browser is closing).
func (e *engine) failAll(err error) {
	for _, id := range e.opIDs() {
		op := e.ops[id]
		e.endOp(op)
		e.h.resolved(id, Instance{}, err)
	}
}

func (e *engine) opIDs() []uint64 {
	ids := make([]uint64, 0, len(e.ops))
	for id := range e.ops {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// stepOps completes, fails or re-queries every lookup that is due.
func (e *engine) stepOps(now time.Time) {
	purged := false
	for _, id := range e.opIDs() {
		op := e.ops[id]
		in := op.in
		if in.srv != nil && op.nextAddr.IsZero() {
			op.nextAddr = now
		}

		srvFresh := in.srv != nil && !in.srv.rx.Before(op.start)
		addrFresh := false
		var latest time.Time
		if srvFresh {
			latest = in.srv.rx
			if h := e.hosts[in.srv.tkey]; h != nil {
				for _, m := range h.addrs {
					if now.Before(m.expires) && !m.rx.Before(op.start) {
						addrFresh = true
						latest = laterOf(latest, m.rx)
					}
				}
			}
			if in.txt != nil && !in.txt.rx.Before(op.start) {
				latest = laterOf(latest, in.txt.rx)
			}
		}

		if srvFresh && addrFresh {
			op.settleAt = latest.Add(e.t.resolveSettle)
			if !now.Before(op.settleAt) {
				if snap, ok := e.snapshot(in, now, op.start); ok {
					e.endOp(op)
					e.h.resolved(id, snap, nil)
					continue
				}
			}
		} else {
			op.settleAt = time.Time{}
		}

		op.waitSRV, op.waitAddr = !srvFresh, in.srv != nil && !addrFresh
		if !now.Before(op.deadline) {
			e.endOp(op)
			switch {
			case e.queryable() == 0:
				e.h.resolved(id, Instance{}, ErrNoInterface)
			case !srvFresh:
				// Nobody answered for the instance on any interface or lane: it is
				// gone. Whatever the cache still believes about it is wrong, so the
				// announcement side forgets it too and subscribers hear Removed.
				e.h.resolved(id, Instance{}, fmt.Errorf("%w: no answer for %q on %d interface(s)", ErrNotFound, in.label, len(e.order)))
				if len(in.seen) > 0 {
					clear(in.seen)
					in.srv, in.txt = nil, nil
					purged = true
				}
			default:
				e.h.resolved(id, Instance{}, fmt.Errorf("%w: host %s of %q has no address", ErrNotFound, in.srv.target, in.label))
			}
			continue
		}

		if op.waitSRV && !now.Before(op.nextSRV) {
			n := instanceName(in.label)
			for _, idx := range e.order {
				e.ask(now, e.ifs[idx], question{name: n, typ: typeSRV}, question{name: n, typ: typeTXT})
			}
			op.nextSRV = now.Add(gapAfter(op.nSRV, e.t.resolveTimeout))
			op.nSRV++
		}
		if op.waitAddr && !now.Before(op.nextAddr) {
			for _, idx := range e.order {
				e.askAddrs(now, e.ifs[idx], in.srv.target)
			}
			op.nextAddr = now.Add(gapAfter(op.nAddr, e.t.resolveTimeout))
			op.nAddr++
		}
	}
	if purged {
		e.expire(now)
		// The failed lookup says nobody answered, not that nobody is there: a host
		// that was only unreachable for a while announces nothing when it is back,
		// and the browse queries that would find it again may be minutes (lane A)
		// or up to an hour (lane B) away. Browse afresh, once however many lookups
		// failed together; the purge itself stays, so a host that is truly gone is
		// still reported Removed at once.
		e.restartBrowse(now)
	}
}

func laterOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
