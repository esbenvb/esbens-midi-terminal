package vport

// Flow control for what a Linux port sends to the applications connected to it.
//
// Like alsa_layout.go this file has no build constraint: nothing in it touches
// the operating system. The sequencer is reached through the alsaSeqQuery
// interface and time through two functions, so alsa_pace_test.go can run the
// whole policy against a fake sequencer and a fake clock on any platform, in
// microseconds, instead of waiting seconds for a real one.
//
// WHY. The kernel never blocks a writer for the sake of a slow reader. Every
// application that has connected to a port owns one input FIFO of cells (200
// by default), and a write that finds no free cell for it fails, sets the FIFO's
// overflow flag, and the application's next read(2) returns ENOSPC after the
// kernel has thrown away EVERYTHING queued for it. A SysEx message reaches us
// whole and is written as one burst of 256-byte chunks, far faster than any
// application reads, so without pacing a patch dump of a few KB destroys itself
// in the FIFO. Real hardware delivers at wire speed, which is why nothing else
// on the system has to cope with this. The pacer therefore holds a chunk back
// until every user-space subscriber has the cells for it. It does the same,
// when a subscriber's FIFO is filling up, before plain events (see below).
//
// WHAT IT PROMISES, and what it does not:
//
//   - A subscriber that is merely slow is waited for, chunk after chunk, for as
//     long as it keeps making progress (up to the budget below). "Slow" includes
//     the usual libasound reader, which takes the whole FIFO in one read(2), then
//     works through that batch (up to 18 chunks) before it reads again: the cells
//     come back once per batch, not once per chunk. So the clock that decides a
//     subscriber is hung only counts time in which its free-cell count did not
//     rise at all, and it is seconds long.
//   - A subscriber that makes no progress for that whole window is given up on
//     and from then on SKIPPED, without any waiting, until its free count rises
//     (it read something) or alsaSysExCooldown passes (a last look, with a short
//     window) or it unsubscribes. Whoever is hung therefore costs the bridge one
//     window, not one per SysEx message, and healthy subscribers are never made
//     to wait for it again. What the hung one cannot take is dropped by the
//     kernel, as it would be anyway.
//   - Live MIDI is held to a shorter leash. A single plain event that is not part
//     of a burst waits only alsaLivePatience (250 ms) for a subscriber that has
//     freed nothing, then skips it (a verdict of its own, liveSkip, which the SysEx
//     looks do not share: they judge by the long window) until it reads, and it
//     never gives a subscriber the last look after the cooldown. An application
//     that hangs therefore stalls live MIDI for 250 ms, once, and then nothing
//     until it has read again and hangs again.
//   - That verdict is honoured by EVERY plain-event look, also the one a burst
//     asks for (the counter trips, or a look in the middle of a burst finds a
//     queue nearly full): a subscriber that live events have given up on and that
//     has not read since is skipped at once, not waited for the long window. The
//     250 ms stall leaves a backlog, which the network hands over back to back,
//     and from 64 events on (a stream of 260 events a second, or one packet of
//     that many commands) that is a burst. Judged by the long window, the same
//     hung application would stall everyone for the remaining 2.75 s (measured on
//     a real kernel: a 2 ms stream stalled 0.25 s, then 2.75 s). The price: a slow
//     reader that has been given up on (silent for 250 ms with its queue nearly
//     full) loses a burst of plain events that arrives before its next read,
//     where a burst would otherwise have waited up to 3 s for it. That is no worse
//     than the live events it was already losing. Only SysEx keeps the long window
//     for it, and a burst to a reader that live events have NOT given up on is
//     still waited for.
//   - One Emit call never waits longer than alsaEmitBudget in total, however
//     slowly the subscribers drain: Emit runs on the goroutine that delivers
//     the network's MIDI, and everything queued behind it waits. When the
//     budget is used up, every subscriber that still lacks room is given up on
//     for the rest of that call. That is not the same as hung: a reader that was
//     slow but alive is paced again as soon as it reads, by the next Emit, and
//     the log says which of the two happened.
//   - The bound is per call, not per stream. Every Emit starts with a new budget,
//     and the patience starts again whenever a subscriber frees a cell, so a
//     reader that is slow but ALIVE, one that frees a cell every 100 ms (it reads
//     one event at a time, from a read(2) or with a small
//     snd_seq_set_input_buffer_size; a libasound reader with the default buffer
//     takes the whole queue per read and does not behave so), is never given up
//     on by a stream of single events: each of them waits for the reader's next
//     read, for every subscriber of the port. A sustained stream is thereby
//     throttled to the speed of the slowest reader that is alive (measured: 600
//     MIDI clocks 12.5 ms apart to such a reader took 43 s instead of 7.5 s, and
//     the healthy subscriber got the last one 35 s late), and the queue in front
//     of Emit (the RTP-MIDI client's delivery channel of 1024 packets, then the
//     socket buffer) fills up behind it, after which packets are dropped there
//     (not measured end to end), and a Note Off that was dropped stays sounding.
//     Before pacing, that one reader lost events instead. This is the policy, not
//     an oversight: a reader that is alive is waited for and one that is not is
//     skipped. It has not been changed because a reader that stays slow for long
//     and alive is rare; a budget that spans calls would be the remedy.
//   - Waiting is head-of-line blocking. While Emit waits for a slow subscriber,
//     it holds the port's lock and the goroutine that delivers the instrument's
//     MIDI: nothing else for this port reaches ANY subscriber, and the engine's
//     end of the session, which takes the same lock, waits too. A slow but live
//     reader can therefore hold the port up for as long as the budget, per call.
//   - Closing the port cuts a wait short (abort is the port's done channel), but
//     the engine closes a port only after the session that feeds it has ended,
//     and that cannot end while Emit holds the lock. So in the engine, the
//     shutdown, removal or rename of an endpoint during a paced wait is delayed
//     until the engine gives up on the session (stopWait, 10 s) and closes the
//     port anyway: by up to 10 s if a reader that is slow but alive is being
//     waited for (a dump), by up to the window if it is hung (3 s; live events
//     250 ms). The port stays visible that long. Done and Err stay responsive.
//
// Plain events (notes, controllers, clock) are paced by occupancy, not by rate. A
// look (the same code that runs before a SysEx chunk) leaves the pacer with an
// estimate of the free cells of every subscriber, which it counts down by what it
// writes; the next look replaces it. Before a plain event, a look is made if the
// estimate of any subscriber that is not given up on is below alsaTight, every
// alsaRecheck events while it stays there, at once if it is too low for the event
// (the look then waits until there is room), and in any case every alsaLookEvery
// events, which is also how a subscriber that connected meanwhile is found. A
// reader that keeps up costs one look in alsaLookEvery events and never waits;
// the burst counter (alsaBurst) remains as a quick way to find a flood before the
// first look.
//
// Known limits, none of which pacing can remove:
//
//   - Blind to other writers. A client has ONE input FIFO for all of its
//     subscriptions, and every emmterm port is paced on its own. A paced dump
//     from port A leaves the application's FIFO nearly full for its whole
//     duration; events from port B (or from any other client) that arrive
//     meanwhile can overflow it, and then the kernel discards the dump's unread
//     chunks as well. The estimate does not see them between two looks.
//     alsaHeadroom is a mitigation, a few cells of slack, not a cure; a
//     subscriber that reads every 3 ms or slower and gets 200 events/s from a
//     second port during a dump can still lose it.
//   - Kernel clients are not paced, and neither is whatever hangs off them. A
//     subscriber whose input pool reads as 0 is a client of the kernel itself,
//     and the pacer has no FIFO of cells to look at. Two kinds: the hardware MIDI
//     bridge (snd-seq-midi) of a USB or DIN interface, and snd-virmidi, have a
//     rawmidi buffer of 4096 bytes (hardware: drained at 3125 bytes a second),
//     which overflows silently, and the kernel then drops the tail of a SysEx
//     message while the write still succeeds, so a dump of more than about 4 KB
//     routed to such a client arrives truncated. Midi Through (client 14) has
//     no buffer of its own either, but it is not fine for that reason: it is a
//     forwarder. snd-seq-dummy passes each event on, at once and unpaced, to the
//     input FIFOs of the applications subscribed to IT, which are ordinary
//     200-cell FIFOs. An application reached THROUGH Midi Through (or through
//     any other client that forwards) is not paced at all and can lose a dump
//     however fast it reads, and nothing here sees it; the only trace is the
//     "cannot take MIDI" log line when the forwarded write fails. Such an
//     application has to be subscribed to the emmterm port itself.
//   - Subscribers we have not looked at. The pacer knows a subscriber from its
//     last look: one that connects, or whose FIFO has been filled by somebody
//     else, can overflow within the next alsaLookEvery events if it has fewer
//     cells than that free. A subscriber behind a pause in the traffic is as
//     good as its estimate, which only ever errs on the safe side as far as
//     emmterm's own writes go.

import (
	"log/slog"
	"time"
)

// alsaSysExChunk is the largest SysEx event we send. It is what the kernel's own
// MIDI hardware bridge uses, so every application that reads the sequencer
// already copes with SysEx arriving in pieces of at most this size, only the
// first starting with 0xF0. A bigger event than a subscriber's input FIFO holds
// (200 cells of 28 bytes by default, so 5572 bytes) could not be delivered to it
// at all.
const alsaSysExChunk = 256

const (
	// alsaSysExPatience is how long a subscriber's free-cell count may stay
	// unchanged, while it lacks the room we need, before it is called hung. It
	// has to cover one batch of a slow reader: libasound frees the cells of a
	// whole FIFO (18 chunks) in one read(2), then spends the batch's processing
	// time before the next, so a reader that needs 20 ms per event shows nothing
	// for 360 ms, and one that needs 40 ms for 720 ms. 3 s is measured to carry
	// both without loss and is still short enough that a hung application costs
	// the bridge a bearable pause, once.
	alsaSysExPatience = 3 * time.Second

	// alsaSysExReprobe is the window of the last look at a subscriber that has
	// been skipped for alsaSysExCooldown: it was hung half a minute ago, and
	// gets a short chance to have recovered without our noticing.
	alsaSysExReprobe = 500 * time.Millisecond

	// alsaLivePatience is the patience of a look made for a single plain event
	// that is not part of a burst: live MIDI, which must not stall for long
	// because some application has stopped reading. 250 ms carries a reader that
	// polls a few times a second; one that is silent for longer than that, with
	// its FIFO nearly full, is not waited for by live events any more (they are
	// written as they would be without pacing, and the kernel drops what it cannot
	// take) until it reads again. Its window is not used by SysEx and not by bursts
	// (they wait the full alsaSysExPatience), but a burst honours the verdict it
	// leads to: see lookBurst.
	alsaLivePatience = 250 * time.Millisecond

	// alsaSysExCooldown is how long a subscriber that was given up on stays
	// skipped if its free count never rises. A reader that wakes up shows itself
	// by that rise at once; this is the safety net for one whose rise we missed.
	alsaSysExCooldown = 30 * time.Second

	// alsaEmitBudget bounds the time one Emit spends waiting in total. A DIN-speed
	// reader (3 KB/s) still gets about 90 KB through it.
	alsaEmitBudget = 30 * time.Second

	// alsaHeadroom is the number of cells that must be free beyond what the next
	// write needs, or less for a small FIFO (half of what is left of it). See the
	// first limit above.
	alsaHeadroom = 16

	// alsaBurstEvents plain events within about a millisecond are a burst: no
	// live source plays 64 000 events a second, but the network hands over its
	// backlog that fast after a stall. From then on room is checked for a batch
	// of alsaBurstBatch events before each further batch. It is a quick way to
	// find a flood before the pacer knows anything about the subscribers (see
	// alsaLookEvery), not the whole of the pacing: slower floods, and what a burst
	// leaves behind, are found by occupancy.
	alsaBurstEvents = 64
	alsaBurstBatch  = 32
	alsaBurstDrain  = time.Millisecond / alsaBurstEvents // the burst counter falls by one per this

	// Occupancy of the subscribers' FIFOs, as far as the pacer can estimate it
	// (alsaSub.est): below alsaTight cells (what a burst of alsaBurstEvents
	// unchecked events and the headroom take) a subscriber is called tight and is
	// looked at every alsaRecheck events, and before every event once it cannot
	// take the next one. alsaLookEvery is the longest run of events written
	// without a look at all.
	alsaTight     = alsaBurstEvents + alsaHeadroom
	alsaRecheck   = 8
	alsaLookEvery = alsaBurstEvents

	// alsaInfoTTL is how long what we know of a client (whether it reads UMP, its
	// name) is trusted. A client declares its MIDI version right after it opens
	// the sequencer, so this is only about client numbers being reused.
	alsaInfoTTL = time.Second

	// Polling: the kernel has no way to tell us that cells became free, so a
	// waiting Emit looks again after a pause that grows from alsaPollMin to
	// alsaPollMax.
	alsaPollMin = 50 * time.Microsecond
	alsaPollMax = 2 * time.Millisecond
)

// alsaSeqQuery is what the pacer asks the sequencer. The real one (vport_linux.go)
// is a handful of ioctls.
type alsaSeqQuery interface {
	// subscriptions returns how many subscriptions of the port go to each client.
	// complete is false if the list may be missing some (a query failed halfway),
	// which only matters for forgetting clients that are gone.
	subscriptions() (count map[uint8]int, complete bool)
	// pool returns the size of the client's input FIFO in cells, and how many are
	// free. Size 0 is a kernel client, which has no FIFO.
	pool(client uint8) (size, free int, err error)
	// clientInfo returns whether the client reads UMP (MIDI 2.0 packets) instead
	// of legacy events, and its name.
	clientInfo(client uint8) (ump bool, name string, err error)
}

// alsaCost is what one write takes from a subscriber's FIFO, in cells, per
// subscription. The same event costs a legacy client and a UMP one differently.
type alsaCost struct{ legacy, ump int }

func (c alsaCost) cells(ump bool) int {
	if ump {
		return c.ump
	}
	return c.legacy
}

// alsaSysExCost is the cost of one SysEx event of n bytes. A legacy subscriber
// gets it as one event: a cell, and one more for every 28 bytes. A subscriber
// that has declared a UMP MIDI version (client_info.midi_version above 0;
// PipeWire's bridge when built for it, JUCE 8, aseqdump -u) gets it converted by
// the kernel into one UMP SysEx7 packet for every 6 bytes, each in a cell of its
// own: 43 cells for a 256-byte chunk, where a legacy client needs 11. The kernel
// drops the F0 and F7, so n/6 rounded up is a safe upper bound.
func alsaSysExCost(n int) alsaCost {
	ump := (n + 5) / 6
	if ump == 0 {
		ump = 1
	}
	return alsaCost{legacy: 1 + (n+alsaCellSize-1)/alsaCellSize, ump: ump}
}

// alsaSub is what the pacer remembers of one subscribed client between calls.
type alsaSub struct {
	free     int       // its free cells as of the last look
	okAt     time.Time // when it last had room or showed progress: the no-progress window starts here
	patience time.Duration

	// What a look found, counted down by what has been written since (charge). It
	// can only be too low as far as our own writes go: reads raise the real count,
	// and the next look replaces the estimate by it.
	size int // its FIFO, in cells
	n    int // subscriptions of the port that go to it
	est  int // free cells, as far as we can tell now

	stuck   bool // given up on: skipped until it shows progress or the cooldown passes
	stuckAt time.Time
	warned  bool // said so in the log; again only after it has shown life

	// Given up on by live plain events, whose window is short (alsaLivePatience):
	// they skip it until it shows progress, and so does every other plain-event look
	// (a burst: see lookBurst). SysEx does not, it judges by its own, longer window,
	// so a slow reader that live MIDI has no patience for still gets its dump paced.
	liveSkip bool

	ump    bool
	name   string
	infoAt time.Time
}

// alsaPacer decides when a port may write. It is used by one goroutine at a
// time (Emit, under the port's lock) and keeps its memory between calls: that is
// the point of it.
type alsaPacer struct {
	q     alsaSeqQuery
	name  string // the port's, for the log
	now   func() time.Time
	sleep func(d time.Duration, abort <-chan struct{}) bool // false if abort closed first

	// The constants above, as fields so that tests can shorten them.
	patience, reprobe, cooldown, budget, livePatience time.Duration

	subs  map[uint8]*alsaSub // by client number; only clients that are subscribed
	burst alsaBurst

	sinceLook int // cells' worth of writes (events, or chunks) since the last look

	emitStart time.Time // when the current Emit first looked at the subscribers; zero if it has not
}

func newAlsaPacer(name string, q alsaSeqQuery) *alsaPacer {
	return &alsaPacer{
		q: q, name: name,
		now: time.Now, sleep: alsaSleep,
		patience: alsaSysExPatience, reprobe: alsaSysExReprobe, cooldown: alsaSysExCooldown, budget: alsaEmitBudget,
		livePatience: alsaLivePatience,
		subs:         map[uint8]*alsaSub{},
	}
}

func alsaSleep(d time.Duration, abort <-chan struct{}) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-abort:
		return false
	}
}

// endEmit ends the budget of the Emit call that is finishing.
func (pc *alsaPacer) endEmit() { pc.emitStart = time.Time{} }

// alsaRoom is how many cells must be free for a write that takes need of them:
// the cells themselves and alsaHeadroom more, or less for a small FIFO (half of
// what is left of it).
func alsaRoom(need, size int) int { return need + min(alsaHeadroom, (size-need)/2) }

// alsaLook says what a look at the subscribers is made for, which decides how
// patient it is and whether it honours the verdict live events have given.
type alsaLook int

const (
	// lookSysEx is a look before a SysEx chunk: the long window, a last look at a
	// subscriber that was given up on once the cooldown is over, and the verdict of
	// live events (liveSkip) does not count: a reader that live events have no
	// patience for may still be slow rather than hung, and its dump is paced.
	lookSysEx alsaLook = iota
	// lookBurst is a look before a plain event that belongs to a burst (the counter
	// tripped, or the look is in the middle of one): the long window for a
	// subscriber that is waited for, and the last look after the cooldown as for
	// SysEx, but a subscriber that live events have given up on, and that has not
	// read since, is skipped at once. A backlog that is flushed after such a give-up
	// must not wait for it again.
	lookBurst
	// lookLive is a look before a single plain event outside a burst: live MIDI.
	// The short patience, its own verdict (liveSkip), skips what has been given up
	// on, and never gives a subscriber its last look after the cooldown.
	lookLive
)

// waitFor returns when every subscriber that has not been given up on has room
// for cost more cells, or has been given up on now. It returns false, at once,
// if abort is closed: a port that is being closed must not sit out the patience
// of a stalled dump (the engine closes it late, though: see the header).
func (pc *alsaPacer) waitFor(cost alsaCost, abort <-chan struct{}) bool {
	return pc.wait(cost, abort, lookSysEx)
}

// wait is waitFor for any kind of look.
func (pc *alsaPacer) wait(cost alsaCost, abort <-chan struct{}, look alsaLook) bool {
	if pc.emitStart.IsZero() {
		pc.emitStart = pc.now()
	}
	budgetEnd := pc.emitStart.Add(pc.budget)
	pause := alsaPollMin
	for {
		select {
		case <-abort:
			return false
		default:
		}
		if !pc.check(cost, budgetEnd, look) {
			return true
		}
		if !pc.sleep(pause, abort) {
			return false
		}
		if pause < alsaPollMax {
			pause *= 2
		}
	}
}

// beforeSysEx is what a port calls before it writes a SysEx chunk of n bytes: it
// waits until the subscribers have room, and charges the write against them. It
// returns false, at once, if abort is closed.
func (pc *alsaPacer) beforeSysEx(n int, abort <-chan struct{}) bool {
	cost := alsaSysExCost(n)
	if !pc.waitFor(cost, abort) {
		return false
	}
	pc.charge(cost)
	return true
}

// beforePlain is what a port calls before it writes any other event. Most of the
// time it does nothing but count; when it has to look (see the header) it waits
// until the subscribers have room, for a batch of events if it is the burst
// counter that asked, for one event otherwise. It returns false, at once, if
// abort is closed.
func (pc *alsaPacer) beforePlain(abort <-chan struct{}) bool {
	cells, look := 0, lookLive
	if pc.burst.event(pc.now()) {
		cells, look = alsaBurstBatch, lookBurst
	} else if pc.mustLook() {
		// A single event of live MIDI has the short patience; one in the middle of a
		// burst (the counter stands at its batch or above) the full one, which is
		// what a backlog flushed to a late reader needs.
		cells = 1
		if pc.burst.level >= alsaBurstBatch {
			look = lookBurst
		}
	}
	if cells > 0 {
		if !pc.wait(alsaCost{legacy: cells, ump: cells}, abort, look) {
			return false
		}
		// The time that took was no pause in the traffic: the events were held back,
		// they were not missing. Counted as drain, it would restart the burst
		// counter, and the next batch would go out unchecked.
		pc.burst.checked(pc.now())
	}
	pc.charge(alsaCost{legacy: 1, ump: 1})
	return true
}

// mustLook says whether the subscribers have to be looked at before the next plain event.
func (pc *alsaPacer) mustLook() bool {
	if pc.sinceLook >= alsaLookEvery {
		return true
	}
	for _, s := range pc.subs {
		if s.stuck || s.liveSkip || s.est >= alsaTight {
			continue
		}
		if pc.sinceLook >= alsaRecheck || s.est < alsaRoom(s.n, s.size) {
			return true
		}
	}
	return false
}

// charge counts a write that is about to be made against what the subscribers have free.
func (pc *alsaPacer) charge(cost alsaCost) {
	pc.sinceLook++
	for _, s := range pc.subs {
		s.est -= s.n * cost.cells(s.ump)
	}
}

// check looks at every subscriber once. It reports whether there is one that
// lacks room and is still being waited for.
func (pc *alsaPacer) check(cost alsaCost, budgetEnd time.Time, look alsaLook) (waiting bool) {
	now := pc.now()
	pc.sinceLook = 0
	count, complete := pc.q.subscriptions()
	if complete {
		// A client that is no longer subscribed takes its history with it: its
		// number will be given to some other application sooner or later, which
		// must not inherit the verdict.
		for c := range pc.subs {
			if count[c] == 0 {
				delete(pc.subs, c)
			}
		}
	}
	for client, n := range count {
		size, free, err := pc.q.pool(client)
		if err != nil || size == 0 {
			// Gone since we asked, or a kernel client: input pool 0. That is NOT to
			// say it is safe. A hardware bridge (snd-seq-midi) or snd-virmidi has a
			// rawmidi buffer of 4096 bytes instead, which we cannot look at and which
			// overflows silently: the kernel drops the tail of a SysEx message that
			// does not fit and still reports the write as done, so an 8000-byte dump
			// routed to a USB MIDI interface arrives truncated and nothing here knows.
			// Pacing it would mean wire speed (3125 bytes a second) for that
			// subscriber alone, with Emit blocked for as long, or scheduling the chunks
			// on a sequencer queue; neither is done. Midi Through (client 14) is a
			// kernel client too, and what is subscribed to IT is not seen either: it
			// has no buffer, but it forwards at once into the FIFOs behind it.
			continue
		}
		s := pc.subs[client]
		if s == nil {
			s = &alsaSub{free: free, okAt: now, patience: pc.patience}
			pc.subs[client] = s
		}
		s.size, s.n, s.est = size, n, free
		rose := free > s.free // somebody read: free cells only come back by a read
		s.free = free
		switch {
		case rose:
			s.okAt, s.patience = now, pc.patience
			if s.stuck || s.liveSkip {
				s.stuck, s.liveSkip, s.warned = false, false, false
			}
		case s.liveSkip && look != lookSysEx:
			// Given up on by live events and silent since: every plain-event look treats
			// it as given up on, at once. It is not judged afresh by the long window (the
			// backlog that follows the live give-up is a burst, and would wait 2.75 s for
			// the same hung application) and not marked stuck either: that is for a SysEx
			// to decide, which keeps its own window for a reader that is only slow.
			continue
		case s.stuck:
			if look == lookLive || now.Sub(s.stuckAt) < pc.cooldown {
				continue
			}
			s.stuck, s.okAt, s.patience = false, now, pc.reprobe
		}

		need := n * cost.cells(pc.isUMP(s, client, now))
		if need > size {
			// Cannot fit however long we wait (a UMP subscriber with a tiny FIFO
			// asked for a SysEx chunk). The write will fail and be counted.
			continue
		}
		if free >= alsaRoom(need, size) {
			s.okAt = now
			continue
		}
		limit := s.patience
		if look == lookLive && limit > pc.livePatience {
			limit = pc.livePatience
		}
		noProgress := now.Sub(s.okAt) >= limit
		if noProgress || !now.Before(budgetEnd) {
			if look == lookLive {
				s.liveSkip = true
			} else {
				s.stuck, s.stuckAt = true, now
			}
			if !s.warned {
				s.warned = true
				if noProgress {
					slog.Warn("an application connected to this ALSA port has stopped reading its MIDI input: "+
						"not waiting for it any more, it will lose what it cannot take",
						"name", pc.name, "client", client, "clientName", s.name, "freeCells", free, "ofCells", size,
						"waited", now.Sub(s.okAt).Round(time.Millisecond))
				} else {
					// It freed cells within the window, so it is reading, only more slowly
					// than this one write needs: the write has used up its budget.
					slog.Warn("gave up waiting for a slow application connected to this ALSA port: this write has used "+
						"up its time budget, so the rest of it is sent without waiting and the application will lose "+
						"what it cannot take; it is waited for again as soon as it reads",
						"name", pc.name, "client", client, "clientName", s.name, "freeCells", free, "ofCells", size,
						"budget", pc.budget, "sinceProgress", now.Sub(s.okAt).Round(time.Millisecond))
				}
			}
			continue
		}
		waiting = true
	}
	return waiting
}

// isUMP says whether the client reads UMP packets. A client whose info cannot be
// read counts as a legacy one, as does a kernel without UMP, where the field
// stays zero.
func (pc *alsaPacer) isUMP(s *alsaSub, client uint8, now time.Time) bool {
	if s.infoAt.IsZero() || now.Sub(s.infoAt) >= alsaInfoTTL {
		ump, name, err := pc.q.clientInfo(client)
		s.ump, s.name, s.infoAt = err == nil && ump, name, now
	}
	return s.ump
}

// alsaBurst finds bursts of plain events: a counter that grows by one for every
// event and falls by one every alsaBurstDrain. The kernel overflows a FIFO of
// 200 cells if more events arrive than the application reads in the time it
// takes to wake up, and one RTP packet, or the backlog of several after a
// network stall, can carry that many.
type alsaBurst struct {
	level int
	at    time.Time
}

// event notes a plain event written at now, and reports whether room for the
// next alsaBurstBatch events has to be checked first. After a check the counter
// stands alsaBurstBatch below the threshold, so the next check comes after that
// many more events if the burst goes on, provided checked is called when the
// check is over.
func (b *alsaBurst) event(now time.Time) bool {
	if !b.at.IsZero() {
		if drained := int(now.Sub(b.at) / alsaBurstDrain); drained >= b.level {
			b.level = 0
		} else {
			b.level -= drained
		}
	}
	b.at = now
	b.level++
	if b.level > alsaBurstEvents {
		b.level = alsaBurstEvents - alsaBurstBatch
		return true
	}
	return false
}

// checked ends a check of room that event asked for, or any other the pacer made
// before a plain event, at now. The time it took waiting does not count as drain:
// the events were held back, not absent, and a burst that has just been given its
// room is still a burst. Without this, a wait of half a millisecond (32 events'
// worth of drain) would reset the counter, and the next 64 events would be
// written without a look at a FIFO that was only promised 48 free cells.
func (b *alsaBurst) checked(now time.Time) { b.at = now }
