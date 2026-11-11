package vport

// Putting the SysEx that applications send to a Linux port back together.
//
// No build constraint, like alsa_layout.go: the logic is tested on every
// platform against a fake clock.
//
// WHY. Kernel, libasound and the MIDI hardware drivers cut a long SysEx into
// events of at most 256 bytes, and only the first carries the F0. A chunk on
// its own is therefore not a MIDI message: it is bare data bytes, which the next
// stage (rtpmidi's byte parser) takes for running-status Note On, Note Off or
// Control Change as soon as anything else has interrupted its SysEx. And
// something can: another application writing to the same port between two
// chunks, a chunk lost to a FIFO overflow (ENOSPC), or a reader that gave up.
// The tail of the dump then reaches the instrument as a stream of notes.
//
// So the SysEx of every sender (its sequencer address, client:port) is collected
// here until its F7, and only complete messages F0 .. F7 are handed on. Channel
// and system messages pass straight through, and so do real-time bytes, which
// the MIDI standard allows anywhere, inside a SysEx too, without disturbing it.
// What cannot be completed is dropped, and counted: a message idle for
// alsaSysExIdle, one that outgrows alsaSysExMax, one whose sender starts another
// F0 or any non-real-time message before the F7, a continuation whose start was
// never seen (it counts once, however many chunks follow), and everything in
// progress when the kernel reports lost events.
//
// The price is that a dump reaches the network when its F7 has arrived, not
// chunk by chunk. And a sender is what the kernel says it is: applications that
// are merged by a kernel client (Midi Through, a MIDI interface's merge) all
// arrive as that one client, and cannot be told apart.
//
// MEMORY. Every open message may grow to alsaSysExMax, and the kernel does not
// limit how many a sender has open: it fills in the sender's CLIENT number, which
// a process cannot forge, but takes the sender's PORT number as it is written,
// without checking that such a port exists. One process is therefore up to 256
// senders, and without a bound it could pin a megabyte for each, 64 processes
// 16 GB, with a trickle of continuation chunks that keeps every message from
// timing out. So what unfinished messages hold is bounded, in bytes and in
// number, in total and per kernel-verified client. When a bound is hit the
// message that goes is the oldest of the client that holds the most (its own
// when it is the one over its share), so that a hostile client gives up its own
// messages first and cannot push out a librarian's dump by flooding; each such
// message is counted as dropped, and the rest of it, arriving later without its
// start, is counted once more (see chunk).

import (
	"sync/atomic"
	"time"
)

const (
	// alsaSysExMax is the largest SysEx message collected: a patch dump of a
	// whole bank is a few hundred KB at most. Beyond it the message is dropped.
	alsaSysExMax = 1 << 20

	// alsaSysExIdle is how long a sender may leave a message unfinished. A
	// hardware bridge sends a chunk every 82 ms; a librarian that waits for a
	// device between packets takes longer than that but not seconds.
	alsaSysExIdle = 5 * time.Second

	// What unfinished messages may hold, see MEMORY above. The byte counts are
	// capacities of the buffers, which is what memory is spent on (a message that
	// has grown to 1 MiB has a buffer of up to about 1.3). 4 MiB per client is a
	// few full-size messages at once, more than any application sends; 256 open
	// messages is far more than the handful of ports that ever send SysEx at the
	// same time.
	alsaSysExBudget       = 32 << 20
	alsaSysExClientBudget = 4 << 20
	alsaSysExSources      = 256
)

// alsaOpenSysEx is the message one sender has begun.
type alsaOpenSysEx struct {
	buf  []byte // F0 and what came after it
	held int    // cap(buf) as counted in alsaSysExRx.total
	// skip: the message is being thrown away (it was too long, lost its start, or
	// was cut off by another message) and its chunks are swallowed without
	// counting until its F7 or the next F0 ends it.
	skip bool
	last time.Time // when it last grew
}

// alsaHold is what one client's open messages take.
type alsaHold struct{ bytes, n int }

func (m *alsaOpenSysEx) lost() int {
	if !m.skip && len(m.buf) > 0 {
		return 1
	}
	return 0
}

// alsaSysExRx is the per-sender state. It belongs to the one goroutine that
// reads the port.
type alsaSysExRx struct {
	open map[alsaAddr]*alsaOpenSysEx
	idle time.Duration
	max  int

	// The memory bounds (fields so that tests can shrink them), and what is held
	// against them: held by kernel-verified client number. total is atomic only so
	// that a test can read it while the reader runs; peak is the most it ever was.
	totalMax, clientMax, sources int
	total, peak                  atomic.Int64
	held                         map[uint8]*alsaHold

	evicted       int   // live messages given up on for memory, since takeEvicted
	evictedClient uint8 // of the last one
}

func newAlsaSysExRx() *alsaSysExRx {
	return &alsaSysExRx{
		open: map[alsaAddr]*alsaOpenSysEx{}, idle: alsaSysExIdle, max: alsaSysExMax,
		totalMax: alsaSysExBudget, clientMax: alsaSysExClientBudget, sources: alsaSysExSources,
		held: map[uint8]*alsaHold{},
	}
}

// account brings the totals in line with what st's buffer is now.
func (r *alsaSysExRx) account(src alsaAddr, st *alsaOpenSysEx) {
	d := cap(st.buf) - st.held
	if d == 0 {
		return
	}
	st.held += d
	t := r.total.Add(int64(d))
	if t > r.peak.Load() {
		r.peak.Store(t)
	}
	r.held[src.Client].bytes += d
}

// set makes st the message src has open, and forgets the one it had.
func (r *alsaSysExRx) set(src alsaAddr, st *alsaOpenSysEx) {
	r.forget(src)
	r.open[src] = st
	h := r.held[src.Client]
	if h == nil {
		h = &alsaHold{}
		r.held[src.Client] = h
	}
	h.n++
	r.account(src, st)
}

// forget drops src's message, if it has one, and what it held.
func (r *alsaSysExRx) forget(src alsaAddr) {
	st := r.open[src]
	if st == nil {
		return
	}
	st.buf = nil
	r.account(src, st)
	delete(r.open, src)
	h := r.held[src.Client]
	if h.n--; h.n == 0 {
		delete(r.held, src.Client)
	}
}

// chunk takes the bytes of one SysEx event from src. emit is called, at once,
// with every complete message and every real-time byte found; a message it is
// given is its own to keep. The result is how many messages were dropped.
func (r *alsaSysExRx) chunk(src alsaAddr, d []byte, now time.Time, emit func([]byte)) (dropped int) {
	st := r.open[src]
	for i := 0; i < len(d); {
		switch c := d[i]; {
		case c == 0xF0: // a new message, which ends one the sender had open
			if st != nil {
				dropped += st.lost()
			}
			st = &alsaOpenSysEx{buf: append(make([]byte, 0, 512), 0xF0)}
			r.set(src, st)
			i++
		case c == 0xF7:
			if st != nil && !st.skip {
				emit(append(st.buf, 0xF7))
			}
			r.forget(src)
			st = nil
			i++
		case c >= 0xF8: // real time: through, and the SysEx goes on
			emit([]byte{c})
			i++
		case c >= 0x80:
			// Any other status byte ends a SysEx without an F7, and what follows
			// belongs to a message that is not ours.
			if st != nil {
				dropped += st.lost()
				st.buf, st.skip = nil, true
				r.account(src, st)
			} else {
				st = &alsaOpenSysEx{skip: true}
				r.set(src, st)
			}
			i++
		default: // data bytes
			j := i
			for j < len(d) && d[j] < 0x80 {
				j++
			}
			run := d[i:j]
			i = j
			switch {
			case st == nil:
				// The start of this message was never seen: lost with an overflow,
				// or sent before this port existed, or timed out, or given up on
				// for memory.
				dropped++
				st = &alsaOpenSysEx{skip: true}
				r.set(src, st)
			case st.skip:
			case len(st.buf)+len(run) > r.max:
				dropped++
				st.buf, st.skip = nil, true
				r.account(src, st)
			default:
				st.buf = append(st.buf, run...)
				r.account(src, st)
			}
		}
		if st != nil {
			st.last = now
		}
	}
	if st != nil {
		dropped += r.relieve(src, st)
	}
	return dropped
}

// relieve gives up open messages until what is held is within the bounds again,
// after src's message keep has grown or begun. It never gives up keep itself: a
// single message is at most alsaSysExMax, far under any bound.
func (r *alsaSysExRx) relieve(src alsaAddr, keep *alsaOpenSysEx) (dropped int) {
	// A client over its own share gives up its own messages, the oldest first.
	for r.held[src.Client].bytes > r.clientMax {
		v, ok := r.victim(keep, func(a alsaAddr, st *alsaOpenSysEx) (int, bool) { return 0, a.Client == src.Client && st.held > 0 })
		if !ok {
			break
		}
		dropped += r.evict(v)
	}
	// Too much altogether: the client that holds the most gives up its oldest.
	for int(r.total.Load()) > r.totalMax {
		v, ok := r.victim(keep, func(a alsaAddr, st *alsaOpenSysEx) (int, bool) { return r.held[a.Client].bytes, st.held > 0 })
		if !ok {
			break
		}
		dropped += r.evict(v)
	}
	// Too many senders: likewise, by the number each client has.
	for len(r.open) > r.sources {
		v, ok := r.victim(keep, func(a alsaAddr, st *alsaOpenSysEx) (int, bool) { return r.held[a.Client].n, true })
		if !ok {
			break
		}
		dropped += r.evict(v)
	}
	return dropped
}

// victim finds the open message, other than keep, with the highest rank, the one
// idle longest among equals (and the lowest address among those, so that it does
// not depend on the order of the map). rank says whether a message is a candidate at all.
func (r *alsaSysExRx) victim(keep *alsaOpenSysEx, rank func(alsaAddr, *alsaOpenSysEx) (int, bool)) (best alsaAddr, found bool) {
	bestRank := 0
	var bestLast time.Time
	for src, st := range r.open {
		if st == keep {
			continue
		}
		k, ok := rank(src, st)
		if !ok {
			continue
		}
		better := !found || k > bestRank
		if !better && k == bestRank {
			better = st.last.Before(bestLast) || (st.last.Equal(bestLast) && (src.Client < best.Client || (src.Client == best.Client && src.Port < best.Port)))
		}
		if better {
			best, bestRank, bestLast, found = src, k, st.last, true
		}
	}
	return best, found
}

// evict drops src's message for memory, and counts it if it was one in progress.
func (r *alsaSysExRx) evict(src alsaAddr) (dropped int) {
	if st := r.open[src]; st != nil {
		if dropped = st.lost(); dropped > 0 {
			r.evicted += dropped
			r.evictedClient = src.Client
		}
		r.forget(src)
	}
	return dropped
}

// takeEvicted returns how many messages were given up on for memory since it was last
// called, and the client of the last, for the log.
func (r *alsaSysExRx) takeEvicted() (n int, client uint8) {
	n, client = r.evicted, r.evictedClient
	r.evicted = 0
	return n, client
}

// interrupt is called for a message that is not SysEx and not real-time from
// src: the MIDI standard says it ends a SysEx that src had open, and the
// encoder everyone's SysEx comes from (libasound's, the kernel's) does the same.
func (r *alsaSysExRx) interrupt(src alsaAddr) (dropped int) {
	if st := r.open[src]; st != nil {
		dropped = st.lost()
		r.forget(src)
	}
	return dropped
}

// reset forgets everything in progress, for when events were lost: any message
// may be missing a chunk now.
func (r *alsaSysExRx) reset() (dropped int) {
	for src, st := range r.open {
		dropped += st.lost()
		r.forget(src)
	}
	return dropped
}

// expire drops what has been idle for too long.
func (r *alsaSysExRx) expire(now time.Time) (dropped int) {
	for src, st := range r.open {
		if now.Sub(st.last) >= r.idle {
			dropped += st.lost()
			r.forget(src)
		}
	}
	return dropped
}
