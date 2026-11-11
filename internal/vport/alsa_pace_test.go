package vport

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
)

var errAlsaFake = errors.New("fake sequencer: no such client")

// These tests run the pacing policy (alsa_pace.go) against a fake sequencer
// whose clock only moves when the pacer sleeps, so a subscriber that is hung
// for 30 seconds costs microseconds and every number below is exact. The real
// kernel is exercised by the Alsa tests in vport_linux_test.go.

// alsaFakeFifo is one subscriber's input FIFO and the application reading it.
type alsaFakeFifo struct {
	size int
	q    []int // cells of every queued event, oldest first
	ump  bool
	name string

	// The reader behaves like libasound's: when it is idle and something is
	// queued it reads EVERYTHING in one go (which is what frees cells, all at
	// once), then spends perEvent on each event of that batch before it reads
	// again. A hung reader never reads: hung.
	//
	// Real readers differ in how much a read(2) takes and in what they do between
	// reads, and the cells only come back with the read: batchMax is the most events
	// one read takes (0: everything, like a libasound reader with its default
	// buffer; 16 is snd_seq_set_input_buffer_size(448)), perBatch an extra pause
	// after every read (a reader that polls every 50 ms).
	hung      bool
	perEvent  time.Duration
	perBatch  time.Duration
	batchMax  int
	busyUntil time.Time

	minFree  int // the fewest free cells it had just before any write
	infoErr  error
	received int // events it has read
	lost     int // events that found no room, and what the overflow threw away
	overflow bool
	enospc   int
}

func (f *alsaFakeFifo) free() int {
	n := f.size
	for _, c := range f.q {
		n -= c
	}
	return n
}

// service lets the reader run up to now.
func (f *alsaFakeFifo) service(now time.Time) {
	if f.hung || now.Before(f.busyUntil) {
		return
	}
	if f.overflow { // the read the kernel answers with ENOSPC, after clearing the FIFO
		f.overflow = false
		f.enospc++
		f.lost += len(f.q)
		f.q = nil
		return
	}
	if len(f.q) == 0 {
		return
	}
	n := len(f.q)
	if f.batchMax > 0 && n > f.batchMax {
		n = f.batchMax
	}
	f.received += n
	f.busyUntil = now.Add(time.Duration(n)*f.perEvent + f.perBatch)
	f.q = f.q[n:]
}

// alsaFakeSeq is the sequencer: subscriptions, FIFOs and a clock.
type alsaFakeSeq struct {
	now    time.Time
	subs   map[uint8]int // subscriptions of the port, per client
	fifos  map[uint8]*alsaFakeFifo
	slept  time.Duration
	sleeps int
	pools  int // GET_CLIENT_POOL calls
	infos  int // GET_CLIENT_INFO calls
}

func newAlsaFakeSeq() *alsaFakeSeq {
	return &alsaFakeSeq{
		now:   time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		subs:  map[uint8]int{},
		fifos: map[uint8]*alsaFakeFifo{},
	}
}

// subscribe makes client c a subscriber with a FIFO of size cells and a reader that
// needs perEvent per event.
func (s *alsaFakeSeq) subscribe(c uint8, size int, perEvent time.Duration) *alsaFakeFifo {
	f := &alsaFakeFifo{size: size, perEvent: perEvent, minFree: size}
	s.subs[c], s.fifos[c] = 1, f
	return f
}

func (s *alsaFakeSeq) subscriptions() (map[uint8]int, bool) {
	out := map[uint8]int{}
	for c, n := range s.subs {
		out[c] = n
	}
	return out, true
}

func (s *alsaFakeSeq) pool(c uint8) (int, int, error) {
	s.pools++
	f := s.fifos[c]
	if f == nil {
		return 0, 0, errAlsaFake
	}
	return f.size, f.free(), nil
}

func (s *alsaFakeSeq) clientInfo(c uint8) (bool, string, error) {
	s.infos++
	f := s.fifos[c]
	if f == nil {
		return false, "", errAlsaFake
	}
	return f.ump, f.name, f.infoErr
}

// advance moves the clock and lets every reader run.
func (s *alsaFakeSeq) advance(d time.Duration) {
	s.now = s.now.Add(d)
	for _, f := range s.fifos {
		f.service(s.now)
	}
}

// settle lets every reader that is not hung run until it has taken everything queued for it:
// one advance gives a reader only one read, and a gradual one needs many.
func (s *alsaFakeSeq) settle() {
	for i := 0; i < 10_000_000; i++ {
		busy := false
		for _, f := range s.fifos {
			if !f.hung && (len(f.q) > 0 || f.overflow || s.now.Before(f.busyUntil)) {
				busy = true
			}
		}
		if !busy {
			return
		}
		s.advance(100 * time.Microsecond)
	}
}

func (s *alsaFakeSeq) sleep(d time.Duration, abort <-chan struct{}) bool {
	select {
	case <-abort:
		return false
	default:
	}
	s.sleeps++
	s.slept += d
	s.advance(d)
	return true
}

// write is what the kernel does with one write(2): every subscription gets the
// event in its FIFO, or, if the FIFO has no room, the overflow flag.
func (s *alsaFakeSeq) write(cost alsaCost) {
	for c, n := range s.subs {
		f := s.fifos[c]
		if fr := f.free(); fr < f.minFree {
			f.minFree = fr
		}
		for i := 0; i < n; i++ {
			k := cost.cells(f.ump)
			if f.ump {
				// UMP: the kernel delivers the SysEx as k packets, a cell each.
				for j := 0; j < k; j++ {
					f.enqueue(1)
				}
			} else {
				f.enqueue(k)
			}
		}
		f.service(s.now)
	}
}

func (f *alsaFakeFifo) enqueue(cells int) {
	if f.free() < cells {
		f.overflow = true
		f.lost++
		return
	}
	f.q = append(f.q, cells)
}

func (s *alsaFakeSeq) pacer() *alsaPacer {
	pc := newAlsaPacer("test", s)
	pc.now = func() time.Time { return s.now }
	pc.sleep = s.sleep
	return pc
}

// dump sends n bytes of SysEx the way Emit does: in chunks of 256, each after
// waitFor. It returns how long that took on the fake clock.
func (s *alsaFakeSeq) dump(t *testing.T, pc *alsaPacer, n int) time.Duration {
	t.Helper()
	start := s.now
	for sent := 0; sent < n; sent += alsaSysExChunk {
		cost := alsaSysExCost(min(alsaSysExChunk, n-sent))
		if !pc.waitFor(cost, nil) {
			t.Fatal("waitFor was aborted")
		}
		s.write(cost)
	}
	pc.endEmit()
	return s.now.Sub(start)
}

// sysex sends one SysEx message of n bytes the way Emit does, a chunk at a time, through
// the pacer's own entry point, and returns how long it took on the fake clock.
func (s *alsaFakeSeq) sysex(t *testing.T, pc *alsaPacer, n int) time.Duration {
	t.Helper()
	start := s.now
	for sent := 0; sent < n; sent += alsaSysExChunk {
		k := min(alsaSysExChunk, n-sent)
		if !pc.beforeSysEx(k, nil) {
			t.Fatal("beforeSysEx was aborted")
		}
		s.write(alsaSysExCost(k))
	}
	return s.now.Sub(start)
}

// plain sends n plain events the way Emit does, one pacer call and one write for each, with
// gap of fake time between them (what the caller needs per event). It is one Emit call
// unless perCall is set, when every event is one.
func (s *alsaFakeSeq) plain(t *testing.T, pc *alsaPacer, n int, gap time.Duration, perCall bool) time.Duration {
	t.Helper()
	start := s.now
	for i := 0; i < n; i++ {
		if !pc.beforePlain(nil) {
			t.Fatal("beforePlain was aborted")
		}
		s.write(alsaCost{legacy: 1, ump: 1})
		if gap > 0 {
			s.advance(gap)
		}
		if perCall {
			pc.endEmit()
		}
	}
	pc.endEmit()
	return s.now.Sub(start)
}

// fill queues cells until the FIFO has free cells left.
func (f *alsaFakeFifo) fillTo(free int) {
	f.q = nil
	for i := 0; i < f.size-free; i++ {
		f.q = append(f.q, 1)
	}
}

// trickle makes the reader free one queued cell every `every` of fake time, which
// is progress, if not much, though it never reads a batch.
func (s *alsaFakeSeq) trickle(pc *alsaPacer, f *alsaFakeFifo, every time.Duration) {
	next := s.now.Add(every)
	pc.sleep = func(d time.Duration, abort <-chan struct{}) bool {
		ok := s.sleep(d, abort)
		for !s.now.Before(next) && len(f.q) > 0 {
			f.q = f.q[1:]
			next = next.Add(every)
		}
		return ok
	}
}

// A cell count the pacing is built on: a chunk of 256 bytes takes 11 cells of a
// legacy client's FIFO and 43 of a UMP client's (measured on a 6.8 kernel).
func TestAlsaSysExCost(t *testing.T) {
	for _, tt := range []struct{ n, legacy, ump int }{
		{0, 1, 1}, {1, 2, 1}, {6, 2, 1}, {7, 2, 2}, {27, 2, 5}, {28, 2, 5}, {29, 3, 5},
		{255, 11, 43}, {256, 11, 43}, {257, 11, 43},
	} {
		if got := alsaSysExCost(tt.n); got.legacy != tt.legacy || got.ump != tt.ump {
			t.Errorf("alsaSysExCost(%d) = %+v, want legacy %d ump %d", tt.n, got, tt.legacy, tt.ump)
		}
	}
}

// A reader that takes a while per event but does read: lossless, however long the
// dump takes, and nobody is given up on. 20 ms and 40 ms per event are
// readers that fail with a patience of 250 ms per chunk (each batch of 18 chunks
// takes them 360 and 720 ms), which is what this replaces.
func TestAlsaPaceSlowBatchReaderLosesNothing(t *testing.T) {
	for _, per := range []time.Duration{time.Millisecond, 3 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond} {
		t.Run(per.String(), func(t *testing.T) {
			s := newAlsaFakeSeq()
			f := s.subscribe(130, 200, per)
			pc := s.pacer()
			took := s.dump(t, pc, 40000) // 157 chunks
			s.advance(time.Minute)
			if f.lost != 0 || f.enospc != 0 {
				t.Errorf("lost %d events, %d overflows", f.lost, f.enospc)
			}
			if f.received != 157 {
				t.Errorf("reader got %d events, want 157", f.received)
			}
			if pc.subs[130].stuck {
				t.Error("a reader that reads was given up on")
			}
			// All but the last 17 or so chunks, which sit in the FIFO, are paced by the
			// reader's own speed; and the pacing adds nothing to that but its polling.
			if took < 100*per || took > 157*per+200*time.Millisecond {
				t.Errorf("the dump took %v, want between %v and %v", took, 100*per, 157*per+200*time.Millisecond)
			}
			t.Logf("40000 bytes to a reader at %v per event: %v, %d sleeps", per, took, s.sleeps)
		})
	}
}

// Nobody reading: the first SysEx waits one patience, every later one goes
// straight out. The old code waited the full patience for EVERY message.
func TestAlsaPaceHungSubscriberCostsOneWindow(t *testing.T) {
	s := newAlsaFakeSeq()
	hung := s.subscribe(130, 200, 0)
	hung.hung = true
	pc := s.pacer()
	hung.fillTo(0) // full, as MIDI clock alone makes it within a few seconds

	first := s.dump(t, pc, 6)
	if first < pc.patience || first > pc.patience+10*time.Millisecond {
		t.Errorf("the first SysEx took %v, want one patience (%v)", first, pc.patience)
	}
	if !pc.subs[130].stuck {
		t.Fatal("the hung subscriber was not given up on")
	}
	sleeps := s.sleeps
	for i := 0; i < 100; i++ {
		if took := s.dump(t, pc, 6); took != 0 {
			t.Fatalf("SysEx #%d took %v after the subscriber was given up on", i, took)
		}
	}
	if s.sleeps != sleeps {
		t.Errorf("%d sleeps after the give-up", s.sleeps-sleeps)
	}
	// and the big one: 40 KB, 157 chunks, none of them waiting.
	if took := s.dump(t, pc, 40000); took != 0 {
		t.Errorf("a 40 KB dump took %v with a hung subscriber that was given up on", took)
	}
}

// The healthy subscriber is waited for chunk by chunk and never for the hung one.
func TestAlsaPaceHealthySubscriberDoesNotWaitForAHungOne(t *testing.T) {
	s := newAlsaFakeSeq()
	hung := s.subscribe(130, 200, 0)
	hung.hung = true
	good := s.subscribe(131, 200, 2*time.Millisecond)
	pc := s.pacer()
	hung.fillTo(0)

	took := s.dump(t, pc, 40000)
	// One window for the hung one, which the healthy one's own pacing runs inside
	// of: the dump takes the 157 x 2 ms the good reader needs, no more.
	if want := pc.patience; took < want || took > want+time.Second {
		t.Errorf("first dump took %v, want about the patience %v (the good reader needs about 0.3 s of it)", took, want)
	}
	if good.lost != 0 || good.enospc != 0 {
		t.Errorf("the healthy subscriber lost %d events", good.lost)
	}
	s.advance(time.Second) // not the minute that would end the cooldown of the hung one
	good.received = 0
	took = s.dump(t, pc, 40000)
	s.advance(time.Second)
	if good.lost != 0 || good.received != 157 {
		t.Errorf("second dump: healthy subscriber lost %d, got %d of 157", good.lost, good.received)
	}
	if took > 157*2*time.Millisecond+50*time.Millisecond {
		t.Errorf("second dump took %v: the hung subscriber was waited for again", took)
	}
}

// The clock restarts whenever the subscriber's free count rises, so a reader that
// makes progress is not called hung, up to the budget for one Emit; a reader that
// does not progress is, after exactly the patience.
func TestAlsaPaceProgressRestartsTheClock(t *testing.T) {
	// A reader that frees one cell every 2.5 s, under the patience. It cannot have
	// the 27 cells a chunk and its headroom need within the budget, but it is alive,
	// so the pacer waits for it until the budget is spent.
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	f.hung = true
	f.fillTo(0)
	pc := s.pacer()
	s.trickle(pc, f, 2500*time.Millisecond)
	took := s.dump(t, pc, 6)
	if took < pc.budget || took > pc.budget+50*time.Millisecond {
		t.Errorf("waited %v for a reader that frees a cell every 2.5 s, want the budget %v", took, pc.budget)
	}
	if !pc.subs[130].stuck {
		t.Error("not given up on when the budget was spent")
	}

	// The same reader at one cell every 3.5 s shows no progress for a whole
	// patience, and is given up on after it.
	s = newAlsaFakeSeq()
	f = s.subscribe(130, 200, 0)
	f.hung = true
	f.fillTo(0)
	pc = s.pacer()
	s.trickle(pc, f, 3500*time.Millisecond)
	took = s.dump(t, pc, 6)
	if took < pc.patience || took > pc.patience+10*time.Millisecond {
		t.Errorf("a reader with no progress for more than the patience was waited for %v, want %v", took, pc.patience)
	}
	if !pc.subs[130].stuck {
		t.Error("not given up on")
	}
}

// The cells our own writes take must not hide a reader's progress: the free count
// the reader's next rise is measured against is what it should be after our write.
func TestAlsaPaceProgressIsSeenThroughOurOwnWrites(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	f.hung = true
	f.fillTo(30) // room for a chunk and its headroom: the first write goes out at once
	pc := s.pacer()
	cost := alsaSysExCost(256)
	if !pc.waitFor(cost, nil) {
		t.Fatal("aborted")
	}
	s.write(cost) // 30 -> 19 free; the next chunk needs 27
	// The reader now frees a cell every 2.5 s: slow, but alive. The next chunk needs 27 free, 8 cells
	// more than there are, so it takes 20 s; the reader must not be taken for hung meanwhile.
	s.trickle(pc, f, 2500*time.Millisecond)
	start := s.now
	if !pc.waitFor(cost, nil) {
		t.Fatal("aborted")
	}
	if took := s.now.Sub(start); took < 19*time.Second || took > 21*time.Second {
		t.Errorf("waited %v for a reader that frees a cell every 2.5 s, want about 20 s", took)
	}
	if pc.subs[130].stuck {
		t.Error("a reader that was making progress was given up on")
	}
}

// A subscriber given up on is skipped until it reads something: then it is paced
// again, with a full window.
func TestAlsaPaceGivenUpSubscriberThatReadsIsPacedAgain(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 5*time.Millisecond)
	f.hung = true
	f.fillTo(0)
	pc := s.pacer()
	s.dump(t, pc, 6)
	if !pc.subs[130].stuck {
		t.Fatal("not given up on")
	}
	if took := s.dump(t, pc, 6); took != 0 {
		t.Fatalf("skipped subscriber was waited for: %v", took)
	}

	f.hung = false // the application wakes up and reads
	s.advance(time.Second)
	f.lost = 0
	took := s.dump(t, pc, 40000)
	if pc.subs[130].stuck {
		t.Error("still skipped after it read")
	}
	s.advance(time.Minute)
	if f.lost != 0 {
		t.Errorf("lost %d events after the application woke up", f.lost)
	}
	if took < 100*time.Millisecond {
		t.Errorf("the dump took %v: a reader at 5 ms per event is not being waited for", took)
	}
}

// A skipped subscriber whose free count never rises gets a short last look when
// the cooldown has passed, not another full window.
func TestAlsaPaceCooldownThenShortReprobe(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	f.hung = true
	f.fillTo(0)
	pc := s.pacer()
	s.dump(t, pc, 6)
	s.advance(pc.cooldown - time.Second)
	if took := s.dump(t, pc, 6); took != 0 {
		t.Fatalf("waited %v before the cooldown was over", took)
	}
	s.advance(2 * time.Second)
	took := s.dump(t, pc, 6)
	if took < pc.reprobe || took > pc.reprobe+10*time.Millisecond {
		t.Errorf("the look after the cooldown took %v, want %v", took, pc.reprobe)
	}
	if took := s.dump(t, pc, 6); took != 0 {
		t.Errorf("skipped again, but waited %v", took)
	}
}

// Client numbers are reused: whatever was decided about a client that has
// unsubscribed must not be held against the next one with that number.
func TestAlsaPaceForgetsClientsThatLeave(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	f.hung = true
	f.fillTo(0)
	pc := s.pacer()
	s.dump(t, pc, 6)
	if !pc.subs[130].stuck {
		t.Fatal("not given up on")
	}
	delete(s.subs, 130) // it leaves
	s.dump(t, pc, 6)
	if _, ok := pc.subs[130]; ok {
		t.Fatal("the pacer still remembers a client that has left")
	}
	// A new application gets client number 130 and is just as full.
	g := s.subscribe(130, 200, 0)
	g.hung = true
	g.fillTo(0)
	if took := s.dump(t, pc, 6); took < pc.patience {
		t.Errorf("the new client 130 was waited for only %v, it inherited the old verdict", took)
	}
}

// A UMP subscriber needs 43 cells for a chunk where a legacy one needs 11: with 40 free
// cells the legacy one has room, and the UMP one has to be waited for.
func TestAlsaPaceUMPSubscriberNeedsMoreRoom(t *testing.T) {
	for _, ump := range []bool{false, true} {
		s := newAlsaFakeSeq()
		f := s.subscribe(130, 200, 10*time.Millisecond)
		f.ump = ump
		f.fillTo(40)
		f.busyUntil = s.now.Add(100 * time.Millisecond) // the reader is busy for a while
		pc := s.pacer()
		cost := alsaSysExCost(256)
		if !pc.waitFor(cost, nil) {
			t.Fatal("aborted")
		}
		waited := s.slept > 0
		if waited != ump {
			t.Errorf("ump=%v: waited=%v with 40 free cells, want waited=%v", ump, waited, ump)
		}
		if ump && f.free() < 43 {
			t.Errorf("released a UMP chunk with only %d free cells; it takes 43", f.free())
		}
	}

	// A client whose info cannot be read is taken to be a legacy one.
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	f.ump, f.infoErr = true, errAlsaFake
	f.fillTo(40)
	pc := s.pacer()
	pc.waitFor(alsaSysExCost(256), nil)
	if s.slept != 0 {
		t.Error("a client whose info is unreadable was treated as a UMP one")
	}
}

// A whole dump to a UMP subscriber through the fake kernel: no overflow, and every
// packet arrives (31 chunks of 256 bytes at 43 cells, one of 64 bytes at 11).
func TestAlsaPaceUMPDumpLosesNothing(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, time.Millisecond)
	f.ump = true
	pc := s.pacer()
	s.dump(t, pc, 8000)
	s.advance(time.Minute)
	if f.lost != 0 || f.received != 31*43+11 {
		t.Errorf("lost %d, received %d UMP events, want %d", f.lost, f.received, 31*43+11)
	}
}

// Kernel clients (no FIFO) are not waited for; a client that is too small to ever take
// the chunk is not waited for either, since waiting cannot help.
func TestAlsaPaceSkipsWhatCannotBeWaitedFor(t *testing.T) {
	s := newAlsaFakeSeq()
	s.subscribe(14, 0, 0) // Midi Through: input pool 0
	small := s.subscribe(131, 20, 0)
	small.ump = true
	small.hung = true
	pc := s.pacer()
	if !pc.waitFor(alsaSysExCost(256), nil) { // 43 cells into a 20-cell FIFO
		t.Fatal("aborted")
	}
	if s.slept != 0 {
		t.Errorf("waited %v for a kernel client or a FIFO that can never take the chunk", s.slept)
	}
}

// A little headroom is kept beyond what the chunk takes, so a few events from
// elsewhere do not overflow the FIFO the moment the chunk is in; but never so much
// that a small FIFO cannot satisfy it.
func TestAlsaPaceHeadroom(t *testing.T) {
	cost := alsaSysExCost(256) // 11 cells
	for _, tt := range []struct {
		size, free int
		wantWait   bool
	}{
		{200, 11, true}, {200, 26, true}, {200, 27, false}, // headroom 16
		{20, 11, true}, {20, 14, true}, {20, 15, false}, // headroom min(16, (20-11)/2) = 4
		{11, 11, false}, // exactly fits: headroom 0
	} {
		s := newAlsaFakeSeq()
		f := s.subscribe(130, tt.size, 0)
		f.fillTo(tt.free)
		f.hung = true
		pc := s.pacer()
		pc.patience = 100 * time.Millisecond
		pc.waitFor(cost, nil)
		if waited := s.slept > 0; waited != tt.wantWait {
			t.Errorf("FIFO of %d with %d free: waited=%v, want %v", tt.size, tt.free, waited, tt.wantWait)
		}
	}
}

// Two subscriptions of one client write the chunk into its one FIFO twice.
func TestAlsaPaceCountsEverySubscription(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	s.subs[130] = 2
	f.fillTo(30) // room for one chunk with headroom, not for two (22 + 16)
	f.hung = true
	pc := s.pacer()
	pc.patience = 100 * time.Millisecond
	pc.waitFor(alsaSysExCost(256), nil)
	if s.slept == 0 {
		t.Error("two subscriptions were paced as one")
	}
}

// Close must cut a wait short, at once.
func TestAlsaPaceAbort(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	f.hung = true
	f.fillTo(0)
	pc := s.pacer()
	abort := make(chan struct{})
	n := 0
	inner := pc.sleep
	pc.sleep = func(d time.Duration, a <-chan struct{}) bool {
		if n++; n == 5 {
			close(abort)
		}
		return inner(d, a)
	}
	if pc.waitFor(alsaSysExCost(256), abort) {
		t.Fatal("waitFor reported room after abort")
	}
	if s.slept > 10*time.Millisecond {
		t.Errorf("waited %v after the abort", s.slept)
	}
	// Already closed: not even a look.
	pools := s.pools
	if pc.waitFor(alsaSysExCost(256), abort) {
		t.Error("room reported on a closed channel")
	}
	if s.pools != pools {
		t.Error("looked at the sequencer although it was closed")
	}
}

// A budget bounds the time of one Emit; a new Emit gets a new one.
func TestAlsaPaceBudgetIsPerEmit(t *testing.T) {
	s := newAlsaFakeSeq()
	// Two readers that each need 25 ms per event; the dump takes 157 x 25 ms = 4 s,
	// and with a budget of 2 s the end of it goes unpaced.
	a := s.subscribe(130, 200, 25*time.Millisecond)
	pc := s.pacer()
	pc.budget = 2 * time.Second
	took := s.dump(t, pc, 40000)
	s.advance(time.Minute)
	if took > 2*time.Second+100*time.Millisecond {
		t.Errorf("the dump took %v of waiting with a budget of 2 s", took)
	}
	if a.lost == 0 {
		t.Error("nothing lost although the budget cut the pacing short")
	}
	if !pc.subs[130].stuck {
		t.Error("a subscriber still lacking room when the budget ended was not given up on")
	}
	// The next Emit starts with a new budget, and the reader being alive, again
	// gets paced.
	s.advance(time.Minute)
	a.lost, a.received = 0, 0
	took = s.dump(t, pc, 2000)
	s.advance(time.Minute)
	if a.lost != 0 || a.received != 8 {
		t.Errorf("small dump after the budget: lost %d, received %d of 8", a.lost, a.received)
	}
}

// The burst counter: 64 events within a millisecond are a burst, slower is not.
func TestAlsaBurst(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	run := func(n int, gap time.Duration) (checks []int) {
		var b alsaBurst
		for i := 1; i <= n; i++ {
			if b.event(t0.Add(time.Duration(i) * gap)) {
				checks = append(checks, i)
			}
		}
		return checks
	}
	// Back to back (a few microseconds each, as in one Emit): the 65th event is
	// the first to be held until there is room for a batch of 32, then every 33rd.
	if got := run(200, 2*time.Microsecond); len(got) != 5 || got[0] != 65 || got[1] != 98 || got[2] != 131 || got[3] != 164 || got[4] != 197 {
		t.Errorf("200 events 2 us apart were checked before events %v, want 65 98 131 164 197", got)
	}
	if got := run(64, time.Microsecond); len(got) != 0 {
		t.Errorf("64 events are not yet a burst, checked before %v", got)
	}
	// Live MIDI never is one: a thousand events a second, or ten thousand, or a
	// controller sweep at 50 events per millisecond.
	for _, gap := range []time.Duration{time.Millisecond, 100 * time.Microsecond, 20 * time.Microsecond} {
		if got := run(5000, gap); len(got) != 0 {
			t.Errorf("events %v apart were taken for a burst (checked before %v...)", gap, got[:min(3, len(got))])
		}
	}
	// A short pause drains the counter only in part: 40 events, a pause that is
	// worth 19, and 40 more are not yet a burst; with a pause worth 1 they are.
	for _, tt := range []struct {
		pause time.Duration
		burst bool
	}{{300 * time.Microsecond, false}, {20 * time.Microsecond, true}} {
		var b alsaBurst
		at, got := t0, false
		for i := 0; i < 40; i++ {
			at = at.Add(time.Microsecond)
			b.event(at)
		}
		at = at.Add(tt.pause)
		for i := 0; i < 40; i++ {
			at = at.Add(time.Microsecond)
			got = b.event(at) || got
		}
		if got != tt.burst {
			t.Errorf("40 events, a pause of %v, and 40 more: burst=%v, want %v", tt.pause, got, tt.burst)
		}
	}
	// After a long pause the count starts again from nothing: a burst of 65 is found at the 65th.
	var bb alsaBurst
	for i := 0; i < 64; i++ {
		bb.event(t0.Add(time.Duration(i) * time.Microsecond))
	}
	long := t0.Add(time.Second)
	for i := 1; i <= 65; i++ {
		got := bb.event(long.Add(time.Duration(i) * time.Microsecond))
		if got != (i == 65) {
			t.Fatalf("after a pause, event %d of a burst: checked=%v", i, got)
		}
	}
	// A pause ends a burst.
	var b alsaBurst
	for i := 0; i < 60; i++ {
		b.event(t0.Add(time.Duration(i) * time.Microsecond))
	}
	later := t0.Add(10 * time.Millisecond)
	for i := 0; i < 60; i++ {
		if b.event(later.Add(time.Duration(i) * time.Microsecond)) {
			t.Fatal("two bursts of 60 events with a pause between them were taken for one")
		}
	}
}

// The time a check takes is not a pause in the burst. event() puts the counter at its
// level after a check but stamps the time before the wait; without checked() a wait of
// half a millisecond (32 events of drain) emptied the counter and the next check came
// after 65 events instead of 33, with a FIFO that had only been promised 48 free cells.
func TestAlsaBurstWaitDoesNotDrain(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, wait := range []time.Duration{0, 400 * time.Microsecond, 5 * time.Millisecond, 3 * time.Second} {
		var b alsaBurst
		at := t0
		next := func() bool { at = at.Add(time.Microsecond); return b.event(at) }
		n := 0
		for !next() {
			n++
		}
		if n != alsaBurstEvents {
			t.Fatalf("the first check came before event %d, want %d", n+1, alsaBurstEvents+1)
		}
		at = at.Add(wait) // Emit waits for room
		b.checked(at)
		n = 0
		for !next() {
			if n++; n > 100 {
				break
			}
		}
		if want := alsaBurstBatch; n != want {
			t.Errorf("after a wait of %v the next check came before event %d of the burst, want %d", wait, n+1, want+1)
		}
	}
}

// A reader that gives the cells back a few at a time, not the whole FIFO at once like the
// libasound reader the pacing was first measured with. 400 events in one call, 16 or fewer
// events per read(2), 20 us each (snd_seq_set_input_buffer_size(448)): the old code checked
// once, waited, forgot that it had (the wait drained its counter), and wrote the next 64
// events into a FIFO that had room for 48. On a real kernel the reader got 183-197 of 400.
func TestAlsaPaceGradualReaderLosesNothingInABurst(t *testing.T) {
	for _, tt := range []struct {
		batch int
		per   time.Duration
	}{{16, 20 * time.Microsecond}, {4, 20 * time.Microsecond}, {1, 50 * time.Microsecond}, {16, 100 * time.Microsecond}, {50, time.Millisecond}} {
		s := newAlsaFakeSeq()
		f := s.subscribe(130, 200, tt.per)
		f.batchMax = tt.batch
		pc := s.pacer()
		took := s.plain(t, pc, 400, time.Microsecond, false)
		s.settle()
		if f.lost != 0 || f.enospc != 0 || f.received != 400 {
			t.Errorf("batch %d at %v: received %d of 400, lost %d, %d overflows", tt.batch, tt.per, f.received, f.lost, f.enospc)
		}
		if pc.subs[130].stuck {
			t.Errorf("batch %d at %v: a reader that reads was given up on", tt.batch, tt.per)
		}
		t.Logf("400 events to a reader taking %d per read at %v each: %v", tt.batch, tt.per, took)
	}
}

// A burst that passes every check leaves the FIFO with only a few free cells (a check wants
// 32 + 16, and 33 events follow it); a pause of a millisecond used to make the next 64 events
// "ordinary", written unchecked into that FIFO: 150 events, 1 ms, 64 events to a reader that
// polls every 50 ms arrived as 1 of 215, and the dump or burst before was lost with them.
func TestAlsaPaceBurstSplitByAPauseLosesNothing(t *testing.T) {
	for _, pause := range []time.Duration{0, 100 * time.Microsecond, time.Millisecond, 3 * time.Millisecond, 40 * time.Millisecond} {
		s := newAlsaFakeSeq()
		f := s.subscribe(130, 200, 0)
		f.perBatch = 50 * time.Millisecond
		pc := s.pacer()
		s.plain(t, pc, 150, time.Microsecond, false)
		s.advance(pause)
		s.plain(t, pc, 64, time.Microsecond, false)
		s.settle()
		if f.lost != 0 || f.enospc != 0 || f.received != 214 {
			t.Errorf("pause %v: received %d of 214, lost %d, %d overflows", pause, f.received, f.lost, f.enospc)
		}
	}
}

// What a paced dump leaves behind is the same: it ends with 16..27 free cells, and plain
// events on the same port right after it, before the reader has read, overflowed the FIFO and
// took the unread dump with them ('sx 4096' then 'cc 25': 0 chunks, 1 overrun).
func TestAlsaPaceEventsRightAfterADumpLoseNothing(t *testing.T) {
	for _, after := range []int{1, 10, 17, 25, 40, 150} {
		s := newAlsaFakeSeq()
		f := s.subscribe(130, 200, 0)
		f.perBatch = 50 * time.Millisecond
		f.busyUntil = s.now.Add(40 * time.Millisecond) // between two reads
		pc := s.pacer()
		s.sysex(t, pc, 4096) // 16 chunks of 11 cells: all go out at once, 24 cells are left
		s.plain(t, pc, after, time.Microsecond, false)
		s.settle()
		if f.lost != 0 || f.enospc != 0 || f.received != 16+after {
			t.Errorf("%d events after a dump: received %d of %d, lost %d, %d overflows", after, f.received, 16+after, f.lost, f.enospc)
		}
	}
}

// Single-event Emits that follow each other faster than the reader can read, but slower
// than the burst counter's 64 a millisecond (20 us apart: 50 an ms; the c14 reviewer's
// 'ccp 650 1 20'): no burst is ever seen, and nothing but the occupancy tells that the FIFO
// is filling up. A subscriber the pacer has never looked at is found within alsaLookEvery events.
func TestAlsaPaceSlowFloodOfSingleEventsLosesNothing(t *testing.T) {
	for _, gap := range []time.Duration{20 * time.Microsecond, 40 * time.Microsecond, 100 * time.Microsecond} {
		s := newAlsaFakeSeq()
		f := s.subscribe(130, 200, 0)
		f.perBatch = 50 * time.Millisecond
		pc := s.pacer()
		s.plain(t, pc, 650, gap, true)
		s.settle()
		if f.lost != 0 || f.enospc != 0 || f.received != 650 {
			t.Errorf("events %v apart: received %d of 650, lost %d, %d overflows", gap, f.received, f.lost, f.enospc)
		}
	}
}

// A subscriber that connects while the port is busy is found, and protected from then on.
func TestAlsaPaceFindsASubscriberThatConnectsLater(t *testing.T) {
	s := newAlsaFakeSeq()
	pc := s.pacer()
	s.plain(t, pc, 1000, 20*time.Microsecond, true) // nobody is listening
	f := s.subscribe(131, 200, 0)
	f.perBatch = 50 * time.Millisecond
	s.plain(t, pc, 650, 20*time.Microsecond, true)
	s.settle()
	if f.lost != 0 || f.enospc != 0 || f.received != 650 {
		t.Errorf("received %d of 650, lost %d, %d overflows", f.received, f.lost, f.enospc)
	}
}

// Two subscriptions of one client write every event into its one FIFO twice: the estimate counts both.
func TestAlsaPaceCountsEverySubscriptionOfAPlainEvent(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	s.subs[130] = 2
	f.perBatch = 50 * time.Millisecond
	f.batchMax = 8
	pc := s.pacer()
	s.plain(t, pc, 300, time.Microsecond, false)
	s.settle()
	if f.lost != 0 || f.enospc != 0 || f.received != 600 {
		t.Errorf("received %d of 600, lost %d, %d overflows", f.received, f.lost, f.enospc)
	}
}

// What keeps up costs nothing: no waiting, and no look (an ioctl or three) per event. Ordinary
// traffic is a look in alsaLookEvery events, however many there are, a thousand a second or
// at a rate that is a burst.
func TestAlsaPaceAReaderThatKeepsUpCostsNothing(t *testing.T) {
	for _, gap := range []time.Duration{time.Millisecond, 100 * time.Microsecond, time.Microsecond} {
		s := newAlsaFakeSeq()
		f := s.subscribe(130, 200, 0) // reads everything at once
		pc := s.pacer()
		const n = 20000
		s.plain(t, pc, n, gap, true)
		if s.sleeps != 0 {
			t.Errorf("events %v apart: waited %d times for a reader that keeps up", gap, s.sleeps)
		}
		// The burst counter adds a look every 33 events while the events come faster than
		// 64 a millisecond; slower than that it is only the periodic one.
		budget := n/alsaLookEvery + 2
		if gap < alsaBurstDrain {
			budget = n/alsaBurstBatch + 2
		}
		if s.pools > budget {
			t.Errorf("events %v apart: %d looks at the subscriber in %d events, want at most %d", gap, s.pools, n, budget)
		}
		if f.lost != 0 || f.received != n {
			t.Errorf("events %v apart: received %d of %d, lost %d", gap, f.received, n, f.lost)
		}
	}
}

// With nobody subscribed the periodic look is all there is: no ioctl per event either.
func TestAlsaPaceNobodySubscribedCostsNothing(t *testing.T) {
	s := newAlsaFakeSeq()
	pc := s.pacer()
	s.plain(t, pc, 10000, 10*time.Microsecond, true)
	if s.pools != 0 || s.sleeps != 0 {
		t.Errorf("%d pool queries, %d sleeps with nobody subscribed", s.pools, s.sleeps)
	}
}

// A subscriber that does not read at all is waited for once by the plain event that finds it
// nearly full, and for the short patience of live MIDI, not the 3 s of a dump (measured on a
// real kernel: the whole stream stalled for 2.9 s, once, with the long one). After that its
// estimate does not make the pacer look every few events, and a plain event never gives it the last
// look after the cooldown (that is for SysEx, which is not live): live MIDI must not stall for it every 30 s.
func TestAlsaPaceHungSubscriberStallsLiveMIDIOnce(t *testing.T) {
	s := newAlsaFakeSeq()
	hung := s.subscribe(130, 200, 0)
	hung.hung = true
	pc := s.pacer()
	good := s.subscribe(131, 200, 0)

	var longest time.Duration
	for i := 0; i < 5000; i++ { // MIDI clock and a few notes: 1 ms apart
		before := s.now
		s.plain(t, pc, 1, 0, true)
		if d := s.now.Sub(before); d > longest {
			longest = d
		}
		s.advance(time.Millisecond)
	}
	if longest < pc.livePatience-50*time.Millisecond || longest > pc.livePatience+50*time.Millisecond {
		t.Errorf("the longest stall of a plain event was %v, want one live patience (%v)", longest, pc.livePatience)
	}
	if sub := pc.subs[130]; sub == nil || !sub.liveSkip {
		t.Error("the hung subscriber was not given up on by the live events")
	}
	if good.lost != 0 || good.received != 5000 {
		t.Errorf("the healthy subscriber got %d of 5000 (lost %d)", good.received, good.lost)
	}
	// Given up on by the live events, it does not make them look every alsaRecheck events.
	pools := s.pools
	s.plain(t, pc, 2000, 100*time.Microsecond, true)
	if got, max := s.pools-pools, 2*(2000/alsaLookEvery+2); got > max {
		t.Errorf("%d pool queries for 2000 events behind a subscriber that live events gave up on, want at most %d", got, max)
	}
	// Given up on by a SysEx as well (it has been silent for far longer than its window), it is
	// not given its last look by the plain events once the cooldown is over.
	s.sysex(t, pc, 6)
	if !pc.subs[130].stuck {
		t.Fatal("the SysEx did not give up on the hung subscriber")
	}
	sleeps, pools := s.sleeps, s.pools
	for i := 0; i < 3; i++ { // every cooldown over again
		s.advance(pc.cooldown + time.Second)
		before := s.now
		s.plain(t, pc, 2000, 100*time.Microsecond, true)
		if d := s.now.Sub(before); d > 2000*100*time.Microsecond+time.Millisecond {
			t.Fatalf("after the cooldown, 2000 plain events took %v of waiting", d-2000*100*time.Microsecond)
		}
	}
	if s.sleeps != sleeps {
		t.Errorf("%d sleeps for a subscriber that was given up on", s.sleeps-sleeps)
	}
	// 6000 events and no more than the periodic look for each: it does not look every
	// alsaRecheck events for a subscriber it has given up on.
	if got, max := s.pools-pools, 2*(6000/alsaLookEvery+2); got > max {
		t.Errorf("%d pool queries for 6000 events, want at most %d", got, max)
	}
	// A SysEx gets that look, as before.
	if took := s.sysex(t, pc, 6); took < pc.reprobe || took > pc.reprobe+10*time.Millisecond {
		t.Errorf("a SysEx after the cooldown waited %v for the hung subscriber, want the reprobe window %v", took, pc.reprobe)
	}
}

// A subscriber that live events have given up on, and that has been silent for far longer than the
// window of a SysEx, is given up on by the SysEx at once: it does not get a new window of 3 s for it.
func TestAlsaPaceASysExGivesUpAtOnceOnWhatHasBeenSilentForLong(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	f.hung = true
	pc := s.pacer()
	s.plain(t, pc, 400, time.Millisecond, true)
	if sub := pc.subs[130]; sub == nil || !sub.liveSkip || sub.stuck {
		t.Fatalf("setup: %+v", sub)
	}
	s.advance(10 * time.Second)
	if took := s.sysex(t, pc, 6); took != 0 {
		t.Errorf("a SysEx waited %v for a subscriber that has been silent for 10 s", took)
	}
	if !pc.subs[130].stuck {
		t.Error("not given up on")
	}
}

// The verdict of live events ends when the subscriber reads, and it is paced again.
func TestAlsaPaceLiveSkipEndsWhenTheSubscriberReads(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	f.hung = true
	pc := s.pacer()
	s.plain(t, pc, 400, time.Millisecond, true)
	if sub := pc.subs[130]; sub == nil || !sub.liveSkip {
		t.Fatalf("setup: %+v", sub)
	}
	f.hung = false
	f.perBatch = 50 * time.Millisecond
	s.advance(time.Second)
	s.plain(t, pc, 2*alsaLookEvery, time.Millisecond, true) // it is noticed within alsaLookEvery events
	if sub := pc.subs[130]; sub.liveSkip || sub.stuck {
		t.Errorf("still skipped after it read: %+v", sub)
	}
	s.settle()
	f.lost, f.received, f.enospc = 0, 0, 0
	s.plain(t, pc, 650, 20*time.Microsecond, true)
	s.settle()
	if f.lost != 0 || f.enospc != 0 || f.received != 650 {
		t.Errorf("received %d of 650, lost %d, %d overflows: it was not paced again", f.received, f.lost, f.enospc)
	}
}

// What live MIDI has no patience for is still paced for a dump: a reader that stops reading for
// 400 ms is given up on by the notes it is sent meanwhile (250 ms), but not by SysEx, whose window
// is 3 s, so the dump that follows is not thrown at a FIFO that is about to be read.
func TestAlsaPaceLiveGiveUpDoesNotPoisonASysExForASlowReader(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	pc := s.pacer()
	s.plain(t, pc, 1, 0, true)
	f.perBatch = 400 * time.Millisecond // busy for 400 ms after each read
	f.busyUntil = s.now.Add(400 * time.Millisecond)
	s.plain(t, pc, 300, 100*time.Microsecond, true) // the FIFO fills; the live events give up after 250 ms
	if sub := pc.subs[130]; sub == nil || !sub.liveSkip || sub.stuck {
		t.Fatalf("setup: the subscriber should be skipped by live events only: %+v", sub)
	}
	f.lost, f.received, f.enospc = 0, 0, 0
	f.q = nil // what overflowed
	f.overflow = false
	f.busyUntil = s.now.Add(300 * time.Millisecond)
	s.sysex(t, pc, 20000)
	s.settle()
	if f.lost != 0 || f.enospc != 0 || f.received != 79 {
		t.Errorf("the dump: received %d of 79 chunks, lost %d, %d overflows", f.received, f.lost, f.enospc)
	}
}

// A backlog that is flushed (a burst) to a reader that is busy for a while is waited for for the
// full patience: only single live events have the short one. (A reader that live events have
// already given up on is not waited for by a burst either: see the catch-up tests below.)
func TestAlsaPaceABurstIsWaitedForLongerThanLiveEvents(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	f.busyUntil = s.now.Add(2 * time.Second)
	pc := s.pacer()
	s.plain(t, pc, 650, time.Microsecond, false)
	s.settle()
	if f.lost != 0 || f.enospc != 0 || f.received != 650 {
		t.Errorf("received %d of 650, lost %d, %d overflows", f.received, f.lost, f.enospc)
	}
	// The look that finds a nearly full FIFO in the middle of a burst, before the counter's own
	// check, is as patient: 60 free cells and a reader that is busy for 2 s.
	s = newAlsaFakeSeq()
	f = s.subscribe(130, 200, 0)
	f.fillTo(60)
	queued := len(f.q)
	pc = s.pacer()
	pc.waitFor(alsaCost{legacy: 1, ump: 1}, nil) // a look: 60 free
	f.busyUntil = s.now.Add(2 * time.Second)
	s.plain(t, pc, 100, time.Microsecond, false)
	s.settle()
	if f.lost != 0 || f.enospc != 0 || f.received != queued+100 {
		t.Errorf("a burst behind 60 free cells: received %d of %d, lost %d, %d overflows", f.received, queued+100, f.lost, f.enospc)
	}
	// The same events one at a time, 100 us apart (a flood, but not a burst): the reader that is
	// silent for 2 s is given up on after the short patience, and what it cannot take is lost, as
	// it would be without pacing, but the stream is held up for 250 ms and no more.
	s = newAlsaFakeSeq()
	f = s.subscribe(130, 200, 0)
	f.busyUntil = s.now.Add(2 * time.Second)
	pc = s.pacer()
	var longest time.Duration
	for i := 0; i < 650; i++ {
		before := s.now
		s.plain(t, pc, 1, 100*time.Microsecond, true)
		if d := s.now.Sub(before) - 100*time.Microsecond; d > longest {
			longest = d
		}
	}
	if longest > pc.livePatience+50*time.Millisecond {
		t.Errorf("a single live event waited %v, the short patience is %v", longest, pc.livePatience)
	}
}

// alsaVerdict says in a few words what the pacer has decided about a subscriber.
func alsaVerdict(s *alsaSub) string {
	if s == nil {
		return "unknown"
	}
	return fmt.Sprintf("liveSkip=%v stuck=%v", s.liveSkip, s.stuck)
}

// The backlog that builds up during the live give-up (a 250 ms stall of the delivery goroutine) is
// handed over back to back afterwards: a burst. That burst must not wait for the hung subscriber a
// second time with the long window (measured on a real kernel: 0.25 s, then 2.75 s). The schedule
// is absolute, as a network's is: what arrived while an Emit was stalled is written as soon as it
// returns, and every event takes per of fake time (the write and what the caller does per event),
// less than the 15.6 us in which the burst counter drains one. Nothing here depends on wall time.
func TestAlsaPaceCatchUpAfterTheLiveGiveUpDoesNotWaitForTheHungSubscriberAgain(t *testing.T) {
	for _, per := range []time.Duration{3 * time.Microsecond, 10 * time.Microsecond, 14 * time.Microsecond} {
		for _, gap := range []time.Duration{2 * time.Millisecond, time.Millisecond} {
			s := newAlsaFakeSeq()
			hung := s.subscribe(130, 200, 0)
			hung.hung = true
			pc := s.pacer()
			good := s.subscribe(131, 200, 0)
			next := s.now
			n := int((20 * time.Second) / gap)
			var stalls []time.Duration
			behind := 0 // events that were written late, in a catch-up
			for i := 0; i < n; i++ {
				next = next.Add(gap)
				if d := next.Sub(s.now); d > 0 {
					s.advance(d)
				} else {
					behind++
				}
				before := s.now
				if !pc.beforePlain(nil) {
					t.Fatal("beforePlain was aborted")
				}
				s.write(alsaCost{legacy: 1, ump: 1})
				s.advance(per)
				pc.endEmit()
				if d := s.now.Sub(before) - per; d > 20*time.Millisecond {
					stalls = append(stalls, d)
				}
			}
			if behind < alsaBurstEvents+alsaBurstBatch { // enough to trip the burst counter, which needs alsaBurstEvents in a row
				t.Fatalf("per-event %v gap %v: only %d events were written late; there was no catch-up to test", per, gap, behind)
			}
			if len(stalls) != 1 || stalls[0] < pc.livePatience-50*time.Millisecond || stalls[0] > pc.livePatience+50*time.Millisecond {
				t.Errorf("per-event %v gap %v: stalls over 20 ms %v, want exactly one of about the live patience (%v)", per, gap, stalls, pc.livePatience)
			}
			if sub := pc.subs[130]; sub == nil || !sub.liveSkip || sub.stuck {
				t.Errorf("per-event %v gap %v: the hung subscriber is %s, want given up on by live events only", per, gap, alsaVerdict(sub))
			}
			if good.received != n || good.lost != 0 {
				t.Errorf("per-event %v gap %v: the healthy subscriber got %d of %d, lost %d", per, gap, good.received, n, good.lost)
			}
		}
	}
}

// What each kind of look does with a subscriber that live events have given up on and that has not
// read since (liveSkip): plain-event looks, live or burst, skip it at once and leave the verdict as it
// is; a SysEx look judges it by the long window, from its last sign of life, and may then call it
// stuck. This is the trade-off in the header of alsa_pace.go, pinned.
func TestAlsaPaceLooksAndTheLiveVerdict(t *testing.T) {
	setup := func() (*alsaFakeSeq, *alsaPacer) {
		s := newAlsaFakeSeq()
		f := s.subscribe(130, 200, 0)
		f.hung = true
		pc := s.pacer()
		s.plain(t, pc, 400, time.Millisecond, true) // the live events give up on it
		if sub := pc.subs[130]; sub == nil || !sub.liveSkip || sub.stuck {
			t.Fatalf("setup: %s", alsaVerdict(sub))
		}
		s.advance(100 * time.Millisecond)
		return s, pc
	}
	cost := alsaCost{legacy: 1, ump: 1}
	for _, look := range []alsaLook{lookLive, lookBurst} {
		s, pc := setup()
		sleeps := s.sleeps
		if !pc.wait(cost, nil, look) || s.sleeps != sleeps {
			t.Errorf("look %d: %d sleeps for a subscriber that live events had given up on", look, s.sleeps-sleeps)
		}
		if sub := pc.subs[130]; !sub.liveSkip || sub.stuck {
			t.Errorf("look %d changed the verdict: %s", look, alsaVerdict(sub))
		}
	}
	// A SysEx waits out the rest of the long window, counted from the subscriber's last sign of life
	// (the live events' own 250 ms are part of it), then gives up on it for good.
	s, pc := setup()
	start := s.now
	if !pc.waitFor(alsaSysExCost(6), nil) {
		t.Fatal("aborted")
	}
	took := s.now.Sub(start)
	if took < pc.patience-time.Second || took > pc.patience {
		t.Errorf("a SysEx waited %v for a subscriber that live events had given up on, want most of the window (%v)", took, pc.patience)
	}
	if sub := pc.subs[130]; !sub.stuck {
		t.Errorf("the SysEx did not give up on it: %s", alsaVerdict(sub))
	}
}

// A subscriber that only SysEx has given up on (live events never found it hung) gets its last look
// when the cooldown is over from a SysEx or from a burst, but never from live events: a hung
// application must not stall live MIDI every 30 s.
func TestAlsaPaceLiveEventsNeverGiveAStuckSubscriberItsLastLook(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	f.hung = true
	f.fillTo(0)
	pc := s.pacer()
	s.sysex(t, pc, 6)
	if sub := pc.subs[130]; sub == nil || !sub.stuck || sub.liveSkip {
		t.Fatalf("setup: %s", alsaVerdict(pc.subs[130]))
	}
	s.advance(pc.cooldown + time.Second)
	sleeps := s.sleeps
	s.plain(t, pc, 3*alsaLookEvery, 100*time.Microsecond, true) // live events, with their periodic look
	if s.sleeps != sleeps {
		t.Errorf("live events slept %d times for a subscriber that was given up on", s.sleeps-sleeps)
	}
	if took := s.plain(t, pc, 3*alsaLookEvery, time.Microsecond, false); took < pc.reprobe || took > pc.reprobe+50*time.Millisecond {
		t.Errorf("a burst after the cooldown waited %v for the subscriber, want its last look (%v)", took, pc.reprobe)
	}
	if !pc.subs[130].stuck {
		t.Error("the last look did not end with the subscriber given up on again")
	}
}

// The same without a stream of single events before it: one packet of many commands (a burst by
// itself) that arrives after live events have given up on a hung subscriber does not wait for it,
// and neither does a second one; a subscriber that has been given up on only by live events and is
// merely slow still gets its dump paced afterwards (the burst did not mark it stuck), and the
// burst that follows once it reads again is paced as usual.
func TestAlsaPaceABurstDoesNotWaitForASubscriberLiveEventsGaveUpOn(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	pc := s.pacer()
	s.plain(t, pc, 1, 0, true)
	f.hung = true
	good := s.subscribe(131, 200, 0)
	s.plain(t, pc, 400, 5*time.Millisecond, true) // no backlog: only the live stall
	if sub := pc.subs[130]; sub == nil || !sub.liveSkip || sub.stuck {
		t.Fatalf("setup: %+v", sub)
	}
	s.advance(300 * time.Millisecond)
	sleeps := s.sleeps
	for i := 0; i < 2; i++ {
		if took := s.plain(t, pc, 100, 3*time.Microsecond, false); took > 10*time.Millisecond || s.sleeps != sleeps {
			t.Fatalf("packet %d of 100 commands took %v and slept %d times: it waited for a subscriber live events had given up on",
				i, took, s.sleeps-sleeps)
		}
		s.advance(300 * time.Millisecond)
	}
	if sub := pc.subs[130]; !sub.liveSkip || sub.stuck {
		t.Errorf("the bursts changed the verdict: %s", alsaVerdict(sub))
	}
	if good.received != 400+200 || good.lost != 0 {
		t.Errorf("the healthy subscriber got %d of %d, lost %d", good.received, 400+200, good.lost)
	}

	// It reads again, slowly: the burst is paced for it as before, and nothing is lost.
	f.hung = false
	f.perBatch = 50 * time.Millisecond
	s.advance(time.Second)
	s.plain(t, pc, 2*alsaLookEvery, time.Millisecond, true) // it is noticed within alsaLookEvery events
	if sub := pc.subs[130]; sub.liveSkip || sub.stuck {
		t.Fatalf("still skipped after it read: %s", alsaVerdict(sub))
	}
	s.settle()
	f.lost, f.received, f.enospc = 0, 0, 0
	s.plain(t, pc, 650, time.Microsecond, false)
	s.settle()
	if f.lost != 0 || f.enospc != 0 || f.received != 650 {
		t.Errorf("a burst after it read again: received %d of 650, lost %d, %d overflows", f.received, f.lost, f.enospc)
	}
}

// The burst skips a slow reader that live events have given up on, but does not poison the dump
// that follows: only SysEx can make it stuck, and it judges a reader that is slow by the long window.
func TestAlsaPaceABurstThatSkippedASlowReaderDoesNotPoisonTheNextDump(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	pc := s.pacer()
	s.plain(t, pc, 1, 0, true)
	f.perBatch = 400 * time.Millisecond // busy for 400 ms after each read
	f.busyUntil = s.now.Add(400 * time.Millisecond)
	s.plain(t, pc, 300, 100*time.Microsecond, true) // the FIFO fills; the live events give up after 250 ms
	if sub := pc.subs[130]; sub == nil || !sub.liveSkip || sub.stuck {
		t.Fatalf("setup: %+v", sub)
	}
	sleeps := s.sleeps
	s.plain(t, pc, 100, time.Microsecond, false) // the burst: it does not wait, and loses what the reader cannot take
	if s.sleeps != sleeps {
		t.Errorf("the burst slept %d times for a reader live events had given up on", s.sleeps-sleeps)
	}
	if sub := pc.subs[130]; sub.stuck {
		t.Fatal("the burst made the slow reader stuck")
	}
	f.lost, f.received, f.enospc = 0, 0, 0
	f.q = nil // what overflowed
	f.overflow = false
	f.busyUntil = s.now.Add(300 * time.Millisecond)
	s.sysex(t, pc, 20000)
	s.settle()
	if f.lost != 0 || f.enospc != 0 || f.received != 79 {
		t.Errorf("the dump: received %d of 79 chunks, lost %d, %d overflows", f.received, f.lost, f.enospc)
	}
}

// A subscriber that was given up on and reads again is paced again by the plain events themselves.
func TestAlsaPaceStuckSubscriberThatReadsIsPacedAgainByPlainEvents(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	f.hung = true
	pc := s.pacer()
	s.plain(t, pc, 400, time.Microsecond, true)
	if sub := pc.subs[130]; sub == nil || !sub.stuck {
		t.Fatal("not given up on")
	}
	f.hung = false
	f.perBatch = 50 * time.Millisecond
	s.advance(time.Second) // it wakes up: ENOSPC for what overflowed while it was given up on
	f.lost, f.received, f.enospc = 0, 0, 0
	s.plain(t, pc, 300, time.Microsecond, true)
	s.settle()
	if sub := pc.subs[130]; sub == nil || sub.stuck {
		t.Error("still given up on after it read")
	}
	if f.lost != 0 || f.enospc != 0 || f.received != 300 {
		t.Errorf("received %d of 300, lost %d, %d overflows: it was not paced after it woke up", f.received, f.lost, f.enospc)
	}
}

// Close cuts a plain event's wait short as well.
func TestAlsaPaceAbortsAPlainEventsWait(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	f.hung = true
	f.fillTo(5) // too few for another event with its headroom
	pc := s.pacer()
	pc.subs[130] = &alsaSub{size: 200, n: 1, est: 5, okAt: s.now, patience: pc.patience}
	abort := make(chan struct{})
	n := 0
	inner := pc.sleep
	pc.sleep = func(d time.Duration, a <-chan struct{}) bool {
		if n++; n == 3 {
			close(abort)
		}
		return inner(d, a)
	}
	if pc.beforePlain(abort) {
		t.Fatal("beforePlain reported room after abort")
	}
	if s.slept > 10*time.Millisecond {
		t.Errorf("waited %v after the abort", s.slept)
	}
}

// The log must say what happened. A reader that kept freeing cells but could not keep up with a
// write that used up its budget is slow, not stopped, and was reported as "has stopped reading".
func TestAlsaPaceLogSaysWhetherTheReaderStoppedOrWasOutOfTime(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	// Alive, 25 ms per event: it frees 18 chunks' cells every 450 ms, and the budget is 2 s.
	s := newAlsaFakeSeq()
	s.subscribe(130, 200, 25*time.Millisecond)
	pc := s.pacer()
	pc.budget = 2 * time.Second
	s.dump(t, pc, 40000)
	got := log.String()
	if strings.Contains(got, "stopped reading") || !strings.Contains(got, "gave up waiting for a slow application") ||
		!strings.Contains(got, "budget=2s") || strings.Count(got, "level=WARN") != 1 {
		t.Errorf("a slow reader that ran out of budget was logged as:\n%s", got)
	}

	// Hung: nothing freed for the whole patience.
	log.Reset()
	s = newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	f.hung = true
	f.fillTo(0)
	pc = s.pacer()
	s.dump(t, pc, 6)
	got = log.String()
	if !strings.Contains(got, "has stopped reading") || strings.Contains(got, "gave up waiting") || strings.Count(got, "level=WARN") != 1 {
		t.Errorf("a hung reader was logged as:\n%s", got)
	}
}

// Between two looks the pacer counts down what it writes, so that the headroom (16 cells, for
// what other writers put into the same FIFO) is kept to the cell and not only to within the
// events between two rechecks: a FIFO with 21 free and a reader that is busy admits the
// events that leave 17, and the next one waits.
func TestAlsaPaceKeepsTheHeadroomBetweenLooks(t *testing.T) {
	for _, subs := range []int{1, 2} {
		s := newAlsaFakeSeq()
		f := s.subscribe(130, 200, 0)
		s.subs[130] = subs
		f.fillTo(20 + subs)
		queued := len(f.q)
		f.busyUntil = s.now.Add(time.Hour) // not reading for now
		pc := s.pacer()
		pc.waitFor(alsaCost{legacy: 1, ump: 1}, nil) // a look: 20+subs free, which is room for an event and its headroom
		f.busyUntil = s.now.Add(30 * time.Millisecond)
		f.perBatch = 30 * time.Millisecond
		s.plain(t, pc, 40, time.Microsecond, false)
		s.settle()
		if want := alsaRoom(subs, 200); f.minFree < want {
			t.Errorf("%d subscriptions: the FIFO was down to %d free cells before a write, want at least %d", subs, f.minFree, want)
		}
		if f.lost != 0 || f.enospc != 0 || f.received != queued+40*subs {
			t.Errorf("%d subscriptions: received %d of %d, lost %d", subs, f.received, queued+40*subs, f.lost)
		}
	}
}

// The same right behind a SysEx chunk: the look before it found 27 cells, the chunk took 11, and
// the headroom is gone unless the pacer knows that.
func TestAlsaPaceKeepsTheHeadroomBehindADumpChunk(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	f.fillTo(alsaRoom(11, 200)) // just room for one chunk
	f.busyUntil = s.now.Add(30 * time.Millisecond)
	f.perBatch = 30 * time.Millisecond
	pc := s.pacer()
	s.sysex(t, pc, 256)
	s.plain(t, pc, 10, time.Microsecond, false)
	s.settle()
	if want := alsaRoom(1, 200); f.minFree < want {
		t.Errorf("the FIFO was down to %d free cells before a plain event behind the chunk, want at least %d", f.minFree, want)
	}
	if f.lost != 0 || f.enospc != 0 {
		t.Errorf("lost %d, %d overflows", f.lost, f.enospc)
	}
}

// A subscriber that SysEx has given up on is not looked at by the plain events either: its
// estimate stays low for as long as it does not read, and must not make every event a look.
func TestAlsaPaceASubscriberThatSysExGaveUpOnDoesNotMakeEveryEventALook(t *testing.T) {
	s := newAlsaFakeSeq()
	f := s.subscribe(130, 200, 0)
	f.hung = true
	f.fillTo(0)
	pc := s.pacer()
	s.sysex(t, pc, 6)
	if sub := pc.subs[130]; sub == nil || !sub.stuck || sub.liveSkip {
		t.Fatalf("setup: %+v", sub)
	}
	sleeps, pools := s.sleeps, s.pools
	s.plain(t, pc, 2000, 100*time.Microsecond, true)
	if s.sleeps != sleeps {
		t.Errorf("%d sleeps for a subscriber that was given up on", s.sleeps-sleeps)
	}
	if got, max := s.pools-pools, 2000/alsaLookEvery+2; got > max {
		t.Errorf("%d pool queries for 2000 events, want at most %d", got, max)
	}
}
