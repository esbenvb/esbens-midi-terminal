package rtx

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"emmterm/internal/rtpmidi"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func within(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return false
}

func waitFor(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	if !within(d, cond) {
		t.Fatalf("timed out waiting for %s", what)
	}
}

// collector gathers what a Handler is given.
type collector struct {
	mu  sync.Mutex
	buf []byte
}

func (c *collector) onMIDI(_ rtpmidi.PeerInfo, d []byte) {
	c.mu.Lock()
	c.buf = append(c.buf, d...)
	c.mu.Unlock()
}

func (c *collector) len() int { c.mu.Lock(); defer c.mu.Unlock(); return len(c.buf) }

func (c *collector) got() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buf...)
}

func startServer(t *testing.T, name string) (*rtpmidi.Server, *collector) {
	t.Helper()
	col := &collector{}
	srv := rtpmidi.NewServer(rtpmidi.Config{Name: name, BindAddr: "127.0.0.1", Logger: quiet()},
		rtpmidi.Handler{OnMIDI: col.onMIDI})
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return srv, col
}

// tapLog records every packet the relay writes to the endpoint.
type tapLog struct {
	mu   sync.Mutex
	pkts [][]byte
}

func (l *tapLog) tap(b []byte) {
	l.mu.Lock()
	l.pkts = append(l.pkts, append([]byte(nil), b...))
	l.mu.Unlock()
}

func (l *tapLog) all() [][]byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([][]byte(nil), l.pkts...)
}

func dial(t *testing.T, r *Relay, h rtpmidi.Handler) *rtpmidi.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := rtpmidi.Dial(ctx, rtpmidi.Config{Name: "Synth", Logger: quiet()}, "127.0.0.1", r.CtrlPort(), h)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A session through the relay with an endpoint that knows nothing of resend:
// the relay offers it, the OK has no trailer, and from then on the relay only
// passes packets through. Nothing of the extension reaches the endpoint after
// the IN.
func TestRelayLegacyEndpointIsPassThrough(t *testing.T) {
	srv, srvGot := startServer(t, "Legacy")
	port, _ := srv.Ports()
	tl := &tapLog{}
	r, err := Listen(Config{Host: "127.0.0.1", Port: port, Flags: FlagSend | FlagRecv, BindAddr: "127.0.0.1", Log: quiet(), tap: tl.tap})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cliGot := &collector{}
	c := dial(t, r, rtpmidi.Handler{OnMIDI: cliGot.onMIDI})
	if r.Resend() || r.ResendIn() {
		t.Fatal("resend on with an endpoint whose OK has no trailer")
	}
	if c.Peer().Name != "Legacy" {
		t.Errorf("peer name %q", c.Peer().Name)
	}

	sx := append([]byte{0xF0}, bytes.Repeat([]byte{0x11, 0x22, 0x33}, 3000)...)
	sx = append(sx, 0xF7)
	want := append([]byte{0x90, 60, 100, 0x80, 60, 0}, sx...)
	c.Send(want[:6])
	c.Send(sx)
	waitFor(t, "the endpoint to get the MIDI", 5*time.Second, func() bool { return srvGot.len() >= len(want) })
	if !bytes.Equal(srvGot.got(), want) {
		t.Fatal("the endpoint got other bytes than were sent")
	}
	srv.Send([]byte{0xB0, 7, 99})
	waitFor(t, "the Client to get the endpoint's MIDI", 5*time.Second, func() bool { return cliGot.len() >= 3 })
	if !bytes.Equal(cliGot.got(), []byte{0xB0, 7, 99}) {
		t.Errorf("Client got % X", cliGot.got())
	}
	time.Sleep(100 * time.Millisecond) // a probe would have gone out by now
	c.Close()
	r.Close()

	ins, bye := 0, 0
	for _, p := range tl.all() {
		switch {
		case len(p) >= 3 && p[0] == 0xFF && p[1] == 0xFF && p[2] == 'X':
			t.Errorf("sent to a legacy endpoint: % X", p)
		case isCmd(p, 'I', 'N'):
			ins++
			if _, ok := ParseTrailer(p); !ok {
				t.Errorf("IN without the trailer: % X", p)
			}
		case isCmd(p, 'B', 'Y'):
			bye++
		}
	}
	if ins != 2 || bye != 1 {
		t.Errorf("%d INs and %d BYs reached the endpoint, want 2 and 1", ins, bye)
	}
	if st := r.Stats(); st != (Stats{}) {
		t.Errorf("stats of a pass-through: %+v", st)
	}
	waitFor(t, "the endpoint to see the BY", 2*time.Second, func() bool { return len(srv.Peers()) == 0 })
}

// fakeBox is the box, as the wire document has it, in front of an unchanged
// rtpmidi.Server that decodes what gets through and sends. Its receiving side:
// go-back-N, an XR at once on a gap and again after 50, 100 and 200 ms, XT
// answered with XR, and giving up after 600 ms. Its sending side, in phase 2 (flags
// has SEND): a boxSender. It puts the trailer (flags) on its OK only when the IN
// had one.
type fakeBox struct {
	flags uint8
	snd   *boxSender // phase 2, once the data IN came from a peer with RECV
	ring  int
	seq0  uint16 // the server's first seq, which the box numbers 0
	seqOK bool

	t          *testing.T
	ctrl, data *net.UDPConn // facing the relay
	sc, sd     *net.UDPConn // facing the server
	srvCtrl    *net.UDPAddr
	srvData    *net.UDPAddr
	done       chan struct{}
	wg         sync.WaitGroup

	mu        sync.Mutex
	relCtrl   *net.UDPAddr
	relData   *net.UDPAddr
	ext       bool    // the data IN had a trailer with SEND
	trailer   [2]bool // the last IN on the control [0] and data [1] port had a trailer
	ssrc      uint32
	have      bool
	expect    uint16
	gap       bool
	want, hi  uint16
	opened    time.Time
	tries     int
	nextAsk   time.Time
	askedFrom uint16

	recovered, gaveUp, dup, xrSent, xtSeen int
	xrSeen                                 int // from the relay
	recovery                               []time.Duration
}

// startFakeBox is a box of phase 1.
func startFakeBox(t *testing.T, srv *rtpmidi.Server) *fakeBox {
	return startFakeBox2(t, srv, FlagRecv, 0)
}

func startFakeBox2(t *testing.T, srv *rtpmidi.Server, flags uint8, ring int) *fakeBox {
	t.Helper()
	cp, dp := srv.Ports()
	b := &fakeBox{t: t, flags: flags, ring: ring, done: make(chan struct{}),
		srvCtrl: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: cp},
		srvData: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dp}}
	var err error
	if b.ctrl, b.data, err = listenPair("udp4", net.IPv4(127, 0, 0, 1)); err != nil {
		t.Fatal(err)
	}
	if b.sc, b.sd, err = listenPair("udp4", net.IPv4(127, 0, 0, 1)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*net.UDPConn{b.ctrl, b.data, b.sc, b.sd} {
		_ = c.SetReadBuffer(readBuffer)
	}
	b.wg.Add(5)
	go b.loop(b.ctrl, func(p []byte, from *net.UDPAddr) { b.fromRelay(p, from, false) })
	go b.loop(b.data, func(p []byte, from *net.UDPAddr) { b.fromRelay(p, from, true) })
	go b.loop(b.sc, func(p []byte, _ *net.UDPAddr) { b.fromServer(p, false) })
	go b.loop(b.sd, func(p []byte, _ *net.UDPAddr) { b.fromServer(p, true) })
	go b.timers()
	t.Cleanup(b.close)
	return b
}

func (b *fakeBox) port() int { return b.ctrl.LocalAddr().(*net.UDPAddr).Port }

func (b *fakeBox) close() {
	select {
	case <-b.done:
		return
	default:
	}
	close(b.done)
	for _, c := range []*net.UDPConn{b.ctrl, b.data, b.sc, b.sd} {
		c.Close()
	}
	b.wg.Wait()
}

func (b *fakeBox) loop(c *net.UDPConn, h func([]byte, *net.UDPAddr)) {
	defer b.wg.Done()
	buf := make([]byte, 65536)
	for {
		n, from, err := c.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		h(buf[:n], from)
	}
}

func (b *fakeBox) fromRelay(p []byte, from *net.UDPAddr, data bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if data {
		b.relData = from
	} else {
		b.relCtrl = from
	}
	if isCmd(p, 'I', 'N') {
		tr, ok := ParseTrailer(p)
		b.trailer[port(data)] = ok
		if data {
			b.ext = ok && tr.Flags&FlagSend != 0
			if ok && tr.Flags&FlagRecv != 0 && b.flags&FlagSend != 0 && b.snd == nil {
				b.snd = &boxSender{ssrc: b.ssrc, size: b.ring, out: func(p []byte, _ outKind) {
					_, _ = b.data.WriteToUDP(p, b.relData)
				}}
			}
		}
	}
	if x, ok := ParseXT(p); ok {
		if b.ext {
			b.onXT(x)
		}
		return
	}
	if IsXRorXT(p) {
		b.xrSeen++
		if x, ok := ParseXR(p); ok && b.snd != nil {
			b.snd.onXR(time.Now(), x)
		}
		return
	}
	to, conn := b.srvCtrl, b.sc
	if data {
		to, conn = b.srvData, b.sd
	}
	if isApple(p) || !b.ext || !data {
		_, _ = conn.WriteToUDP(p, to)
		return
	}
	seq, _, _ := RTPPeek(p)
	if !b.have {
		b.have, b.expect = true, seq
	}
	switch d := SeqDiff(seq, b.expect); {
	case d == 0:
		_, _ = b.sd.WriteToUDP(p, b.srvData)
		b.expect++
		if b.gap {
			if SeqDiff(b.expect, b.hi) > 0 {
				b.gap = false
				b.recovered += int(SeqDiff(b.hi, b.want)) + 1
				b.recovery = append(b.recovery, time.Since(b.opened))
			} else if SeqDiff(b.expect, b.askedFrom) >= perXR {
				b.ask() // the first batch is in, the gap is still open
			}
		}
	case d > 0:
		if !b.gap {
			b.gap, b.want, b.hi, b.opened, b.tries = true, b.expect, seq, time.Now(), 0
			b.ask()
		} else if SeqDiff(seq, b.hi) > 0 {
			b.hi = seq
		}
	default:
		b.dup++
	}
}

// ask sends XR{TO_END} from expect. Called with mu held.
func (b *fakeBox) ask() {
	b.askedFrom = b.expect
	b.nextAsk = time.Now().Add(50 * time.Millisecond << b.tries)
	b.send(XR{SSRC: b.ssrc, Ack: b.expect - 1, First: b.expect, Flags: XRToEnd})
}

func (b *fakeBox) send(x XR) {
	b.xrSent++
	if b.relData != nil {
		_, _ = b.data.WriteToUDP(x.Marshal(), b.relData)
	}
}

func (b *fakeBox) onXT(x XT) {
	b.xtSeen++
	if !b.have {
		return
	}
	if SeqDiff(x.Last, b.expect-1) <= 0 {
		b.send(XR{SSRC: b.ssrc, Ack: b.expect - 1, First: b.expect})
		return
	}
	if !b.gap {
		b.gap, b.want, b.hi, b.opened, b.tries = true, b.expect, x.Last, time.Now(), 0
	} else if SeqDiff(x.Last, b.hi) > 0 {
		b.hi = x.Last
	}
	if SeqDiff(b.want, x.Oldest) < 0 {
		b.giveUp()
		return
	}
	b.ask()
}

func (b *fakeBox) giveUp() {
	b.gap, b.have = false, false
	b.gaveUp++
}

func (b *fakeBox) timers() {
	defer b.wg.Done()
	t := time.NewTicker(2 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-b.done:
			return
		case <-t.C:
		}
		b.mu.Lock()
		if b.snd != nil {
			b.snd.tick(time.Now())
		}
		if b.gap {
			now := time.Now()
			switch {
			case now.Sub(b.opened) >= 600*time.Millisecond:
				b.giveUp()
			case !now.Before(b.nextAsk) && b.tries < 3:
				b.tries++
				b.ask()
			}
		}
		b.mu.Unlock()
	}
}

func (b *fakeBox) fromServer(p []byte, data bool) {
	b.mu.Lock()
	to, conn := b.relCtrl, b.ctrl
	if data {
		to, conn = b.relData, b.data
	}
	if isCmd(p, 'O', 'K') && len(p) >= 16 {
		b.ssrc = binary.BigEndian.Uint32(p[12:]) // the box's SSRC is its endpoint's
	}
	if isCmd(p, 'O', 'K') && b.trailer[port(data)] {
		p, _ = WithTrailer(p, Trailer{Flags: b.flags, Hist: uint16(b.ring / 524)})
	}
	if seq, _, ok := RTPPeek(p); ok && data { // numbered from 0 in every session
		if !b.seqOK {
			b.seq0, b.seqOK = seq, true
		}
		binary.BigEndian.PutUint16(p[2:], seq-b.seq0)
		if b.snd != nil {
			b.snd.send(time.Now(), p)
			b.mu.Unlock()
			return
		}
	}
	b.mu.Unlock()
	if to != nil {
		_, _ = conn.WriteToUDP(p, to)
	}
}

func port(data bool) int {
	if data {
		return 1
	}
	return 0
}

func (b *fakeBox) counts() (recovered, gaveUp, dup, xr, xt int, worst time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, d := range b.recovery {
		worst = max(worst, d)
	}
	return b.recovered, b.gaveUp, b.dup, b.xrSent, b.xtSeen, worst
}

// The relay against a box that receives with resend, with packets lost on the
// way: 1 MB in SysEx blocks of 9383 bytes, each sent once the endpoint has
// answered the one before (as a librarian does), arrives intact, each block
// within 700 ms.
func TestRelayRecoversLossToAnExtendedEndpoint(t *testing.T) {
	srv, srvGot := startServer(t, "Synth")
	box := startFakeBox(t, srv)
	loss, err := ParseLoss("pct:5,burst:2,tail:3/20,seed:7")
	if err != nil {
		t.Fatal(err)
	}
	r, err := Listen(Config{Host: "127.0.0.1", Port: box.port(), Flags: FlagSend, BindAddr: "127.0.0.1", Log: quiet()})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cliGot := &collector{}
	c := dial(t, r, rtpmidi.Handler{OnMIDI: cliGot.onMIDI})
	defer c.Close()
	if !r.Resend() {
		t.Fatal("resend is off with an endpoint that agreed")
	}
	// The first packet of a session gets through: a receiver cannot tell that
	// packets before the first it sees are missing.
	want := []byte{0xB0, 1, 2}
	c.Send(want)
	waitFor(t, "the first packet", 5*time.Second, func() bool { return srvGot.len() == 3 })
	r.mu.Lock()
	r.loss = loss
	r.mu.Unlock()

	const blockLen, blocks = 9383, 112 // 1.05 MB
	worstBlock := time.Duration(0)
	for i := 0; i < blocks; i++ {
		blk := make([]byte, blockLen)
		blk[0], blk[blockLen-1] = 0xF0, 0xF7
		for j := 1; j < blockLen-1; j++ {
			blk[j] = byte(i*7+j*13) & 0x7F
		}
		want = append(want, blk...)
		start := time.Now()
		c.Send(blk)
		if !within(5*time.Second, func() bool { return srvGot.len() >= len(want) }) {
			rc, gu, du, xr, xt, _ := box.counts()
			t.Fatalf("block %d did not arrive: %d of %d bytes; box: recovered %d, gave up %d, dup %d, XR %d, XT %d; relay %+v",
				i, srvGot.len(), len(want), rc, gu, du, xr, xt, r.Stats())
		}
		srv.Send([]byte{0x90, byte(i & 0x7F), 1}) // the answer the sender waits for
		waitFor(t, "the endpoint's answer", 5*time.Second, func() bool { return cliGot.len() >= 3*(i+1) })
		if d := time.Since(start); d > worstBlock {
			worstBlock = d
		}
	}
	if !bytes.Equal(srvGot.got(), want) {
		t.Fatal("the blocks arrived damaged")
	}
	recovered, gaveUp, dup, xr, xt, worst := box.counts()
	st := r.Stats()
	t.Logf("box: recovered %d, gave up %d, dup %d, XR %d, XT %d, slowest recovery %v; relay: %+v; slowest block %v",
		recovered, gaveUp, dup, xr, xt, worst, st, worstBlock)
	if gaveUp != 0 || recovered == 0 || st.Resent == 0 || st.Probes == 0 || st.LossDropped == 0 {
		t.Errorf("recovered %d, gave up %d, stats %+v: want recoveries, by request and by probe, and none given up", recovered, gaveUp, st)
	}
	if worstBlock > 700*time.Millisecond {
		t.Errorf("slowest block took %v, want under 700 ms", worstBlock)
	}
	if st.Sent < blocks*8 {
		t.Errorf("Sent %d, want at least %d", st.Sent, blocks*8)
	}
}

// The relay offers nothing (Flags 0): the IN has no trailer, the box answers
// with today's OK, and the relay passes packets through.
func TestRelayWithoutFlagsOffersNothing(t *testing.T) {
	srv, srvGot := startServer(t, "Synth")
	box := startFakeBox(t, srv)
	tl := &tapLog{}
	r, err := Listen(Config{Host: "127.0.0.1", Port: box.port(), BindAddr: "127.0.0.1", Log: quiet(), tap: tl.tap})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	c := dial(t, r, rtpmidi.Handler{})
	defer c.Close()
	if r.Resend() {
		t.Error("resend on without offering it")
	}
	c.Send([]byte{0x90, 60, 100})
	waitFor(t, "the note", 5*time.Second, func() bool { return srvGot.len() >= 3 })
	for _, p := range tl.all() {
		if _, ok := ParseTrailer(p); ok || IsXRorXT(p) {
			t.Errorf("sent % X", p)
		}
	}
}

// The trailer comes off the OK before the Client sees it, and the relay takes
// XR only with the endpoint's SSRC.
func TestRelayStripsTheTrailerAndChecksXR(t *testing.T) {
	srv, _ := startServer(t, "Synth")
	box := startFakeBox(t, srv)
	// The box never sees the three packets, so it neither has nor acknowledges them.
	loss, err := ParseLoss("drop:500,drop:501,drop:502")
	if err != nil {
		t.Fatal(err)
	}
	r, err := Listen(Config{Host: "127.0.0.1", Port: box.port(), Flags: FlagSend, Loss: loss, BindAddr: "127.0.0.1", Log: quiet()})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// Play the Client by hand, to see the bytes it would get.
	cc, cd, err := listenPair("udp4", net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	defer cd.Close()
	relay := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: r.CtrlPort()}
	relayData := &net.UDPAddr{IP: relay.IP, Port: relay.Port + 1}
	in := []byte{0xFF, 0xFF, 'I', 'N', 0, 0, 0, 2, 0x11, 0x22, 0x33, 0x44, 0xA1, 0xB2, 0xC3, 0xD4, 'C', 0}
	read := func(c *net.UDPConn) []byte {
		buf := make([]byte, 2048)
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		n, _, err := c.ReadFromUDP(buf)
		if err != nil {
			t.Fatal(err)
		}
		return buf[:n]
	}
	for _, s := range []struct {
		c  *net.UDPConn
		to *net.UDPAddr
	}{{cc, relay}, {cd, relayData}} {
		if _, err := s.c.WriteToUDP(in, s.to); err != nil {
			t.Fatal(err)
		}
		ok := read(s.c)
		if !isCmd(ok, 'O', 'K') || ok[len(ok)-1] != 0 || !bytes.Equal(ok[16:len(ok)-1], []byte("Synth")) {
			t.Fatalf("the Client got % X, want an OK that ends with the name's NUL", ok)
		}
	}
	if !r.Resend() {
		t.Fatal("resend off")
	}
	for i := uint16(0); i < 3; i++ {
		if _, err := cd.WriteToUDP(rtpNote(500+i), relayData); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "3 packets sent", 2*time.Second, func() bool { return r.Stats().Sent == 3 })

	// An XR with another SSRC is not served.
	r.mu.Lock()
	boxID := r.boxSSRC
	r.mu.Unlock()
	_, _ = box.data.WriteToUDP(XR{SSRC: boxID + 1, Ack: 499, First: 500, Flags: XRToEnd}.Marshal(), &net.UDPAddr{IP: relay.IP, Port: r.bd.LocalAddr().(*net.UDPAddr).Port})
	time.Sleep(50 * time.Millisecond)
	if st := r.Stats(); st.XR != 0 || st.Resent != 0 {
		t.Errorf("an XR with a foreign SSRC was taken: %+v", st)
	}
	_, _ = box.data.WriteToUDP(XR{SSRC: boxID, Ack: 499, First: 500, Flags: XRToEnd}.Marshal(), &net.UDPAddr{IP: relay.IP, Port: r.bd.LocalAddr().(*net.UDPAddr).Port})
	waitFor(t, "the resends", 2*time.Second, func() bool { return r.Stats().Resent == 3 })
}

func testBlock(i, n int) []byte {
	b := make([]byte, n)
	b[0], b[n-1] = 0xF0, 0xF7
	for j := 1; j < n-1; j++ {
		b[j] = byte(i*7+j*13) & 0x7F
	}
	return b
}

// stream sends b as the box does: in pieces that fill a packet of 512 bytes, one
// every gap.
func stream(srv *rtpmidi.Server, b []byte, gap time.Duration) {
	for len(b) > 0 {
		n := min(len(b), 509)
		srv.Send(b[:n])
		b = b[n:]
		time.Sleep(gap)
	}
}

// setLoss starts to lose packets. The first packet each way has to be through.
func (r *Relay) setLoss(t *testing.T, out, in string) {
	t.Helper()
	lo, err1 := ParseLoss(out)
	li, err2 := ParseLoss(in)
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	r.mu.Lock()
	r.loss, r.lossIn = lo, li
	r.mu.Unlock()
}

// session is a Client behind a relay, a fake box and a server, with the first
// packet through in both directions.
type session struct {
	srv            *rtpmidi.Server
	srvGot, cliGot *collector
	box            *fakeBox
	r              *Relay
	c              *rtpmidi.Client
	tl             *tapLog
}

var firstPacket = []byte{0xB0, 1, 2}

func startSession(t *testing.T, flags, boxFlags uint8, ring int) *session {
	t.Helper()
	s := &session{cliGot: &collector{}, tl: &tapLog{}}
	s.srv, s.srvGot = startServer(t, "Synth")
	s.box = startFakeBox2(t, s.srv, boxFlags, ring)
	var err error
	s.r, err = Listen(Config{Host: "127.0.0.1", Port: s.box.port(), Flags: flags, BindAddr: "127.0.0.1", Log: quiet(), tap: s.tl.tap})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.r.Close() })
	s.c = dial(t, s.r, rtpmidi.Handler{OnMIDI: s.cliGot.onMIDI})
	t.Cleanup(func() { s.c.Close() })
	s.c.Send(firstPacket)
	waitFor(t, "the first packet to the endpoint", 5*time.Second, func() bool { return s.srvGot.len() == 3 })
	s.srv.Send(firstPacket)
	waitFor(t, "the first packet from the endpoint", 5*time.Second, func() bool { return s.cliGot.len() == 3 })
	return s
}

// Uploads and a download at the same time, with packets of every kind lost both
// ways (the ring is big here, so that everything can be recovered at this speed):
// every block arrives intact, in both directions. The download has a packet every
// 3 ms, three times the router's pace and more: the packets that may wait behind a hole
// (maxHeld) then last longer than the third retry takes (350 ms).
func TestRelayRecoversLossBothWays(t *testing.T) {
	s := startSession(t, FlagSend|FlagRecv, FlagSend|FlagRecv, 256<<10)
	if !s.r.Resend() || !s.r.ResendIn() {
		t.Fatal("resend is off with an endpoint that agreed to both directions")
	}
	s.r.setLoss(t, "pct:2,burst:2,tail:2/20,seed:3", "pct:2,burst:3,tail:3/20,seed:4")

	const blockLen, down, up = 9383, 60, 30
	wantDown, wantUp := append([]byte(nil), firstPacket...), append([]byte(nil), firstPacket...)
	var wg sync.WaitGroup
	wg.Add(1)
	for i := 0; i < down; i++ {
		wantDown = append(wantDown, testBlock(i, blockLen)...)
	}
	go func() {
		defer wg.Done()
		for i := 0; i < down; i++ {
			stream(s.srv, testBlock(i, blockLen), 3*time.Millisecond)
			if i%10 == 9 {
				time.Sleep(100 * time.Millisecond) // a pause, so the tail is lost
			}
		}
	}()
	for i := 0; i < up; i++ {
		b := testBlock(i+50, blockLen)
		wantUp = append(wantUp, b...)
		s.c.Send(b)
		if !within(5*time.Second, func() bool { return s.srvGot.len() >= len(wantUp) }) {
			t.Fatalf("upload block %d did not arrive: %+v", i, s.r.Stats())
		}
	}
	wg.Wait()
	ok := within(5*time.Second, func() bool { return s.cliGot.len() >= len(wantDown) })
	st := s.r.Stats()
	t.Logf("relay: %+v", st)
	if !ok || !bytes.Equal(s.cliGot.got(), wantDown) {
		t.Errorf("the download arrived damaged: %d of %d bytes", s.cliGot.len(), len(wantDown))
	}
	if !bytes.Equal(s.srvGot.got(), wantUp) {
		t.Errorf("the upload arrived damaged")
	}
	if st.GaveUp != 0 || st.Recovered == 0 || st.LossInDropped == 0 || st.Resent == 0 || st.LossDropped == 0 {
		t.Errorf("want recoveries both ways and none given up")
	}
	if _, gaveUp, _, _, _, _ := s.box.counts(); gaveUp != 0 {
		t.Errorf("the endpoint gave up %d times", gaveUp)
	}
}

// What went wrong on the real device: a download at 35 KB/s loses 7 packets in a row
// and later 5. With the box's real ring, every block is intact.
func TestRelayDownloadWithBursts(t *testing.T) {
	s := startSession(t, FlagSend|FlagRecv, FlagSend|FlagRecv, boxRing)
	lost := ""
	for _, q := range append(seqs(30, 36), seqs(70, 74)...) {
		lost += fmt.Sprintf("drop:%d,", q)
	}
	s.r.setLoss(t, "", lost[:len(lost)-1])
	want := append([]byte(nil), firstPacket...)
	for i := 0; i < 6; i++ {
		want = append(want, testBlock(i, 9383)...)
		stream(s.srv, testBlock(i, 9383), 13800*time.Microsecond)
	}
	waitFor(t, "the last block", 5*time.Second, func() bool { return s.cliGot.len() >= len(want) })
	if !bytes.Equal(s.cliGot.got(), want) {
		t.Error("the download arrived damaged")
	}
	st := s.r.Stats()
	t.Logf("relay: %+v", st)
	// On a busy machine the stream can pause for more than 20 ms inside a burst. The
	// probe's answer asks to the end, and a packet that was lost since then comes
	// again before it was known to be missing: not counted as recovered.
	if st.Recovered < 8 || st.Recovered > 12 || st.GaveUp != 0 || st.LossInDropped != 12 || st.WorstRecovery > 200*time.Millisecond {
		t.Errorf("recovered %d, gave up %d, lost on purpose %d, slowest %v; want about 12, 0, 12 and one round trip",
			st.Recovered, st.GaveUp, st.LossInDropped, st.WorstRecovery)
	}
}

// Only one side has the new direction: a box of phase 1 (RECV) with this relay, and
// a relay of phase 1 (SEND) with a box of phase 2. Uploads are resent, downloads are
// passed on as they come: a lost packet costs its SysEx message and no more, nothing
// is asked for and nothing waits.
func TestRelayOneSideWithoutTheOtherDirection(t *testing.T) {
	for _, c := range []struct {
		name       string
		flags, box uint8
	}{
		{"box of phase 1", FlagSend | FlagRecv, FlagRecv},
		{"relay of phase 1", FlagSend, FlagSend | FlagRecv},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := startSession(t, c.flags, c.box, boxRing)
			if !s.r.Resend() || s.r.ResendIn() {
				t.Fatalf("resend %v, resend in %v; want only the first", s.r.Resend(), s.r.ResendIn())
			}
			s.r.setLoss(t, "pct:10,seed:5", "drop:5")
			a, b := testBlock(1, 5000), testBlock(2, 5000)
			stream(s.srv, a, time.Millisecond) // loses its 5th packet
			stream(s.srv, b, time.Millisecond)
			want := append(append([]byte(nil), firstPacket...), b...)
			waitFor(t, "the second block", 2*time.Second, func() bool { return s.cliGot.len() >= len(want) })
			if !bytes.Equal(s.cliGot.got(), want) {
				t.Error("want the second block whole and nothing of the first")
			}
			up := append([]byte(nil), firstPacket...)
			for i := 0; i < 20; i++ {
				up = append(up, testBlock(i, 9383)...)
				s.c.Send(testBlock(i, 9383))
				waitFor(t, "an upload block", 5*time.Second, func() bool { return s.srvGot.len() >= len(up) })
			}
			if !bytes.Equal(s.srvGot.got(), up) {
				t.Error("the upload arrived damaged")
			}
			st := s.r.Stats()
			if st.Resent == 0 || st.Recovered != 0 || st.GaveUp != 0 || st.DupIn != 0 || st.Asked != 0 {
				t.Errorf("stats %+v", st)
			}
			s.box.mu.Lock()
			defer s.box.mu.Unlock()
			if s.box.xrSeen != 0 || s.box.snd != nil {
				t.Errorf("the box got %d XRs, sender %v", s.box.xrSeen, s.box.snd != nil)
			}
		})
	}
}

// handClient is the Client and the box played by hand, to see every byte the relay
// passes on.
type handClient struct {
	t      *testing.T
	r      *Relay
	cc, cd *net.UDPConn // the Client
	bc, bd *net.UDPConn // the box
	rd     *net.UDPAddr // the relay's data port that faces the box
	rc     *net.UDPAddr
}

func startByHand(t *testing.T) *handClient {
	t.Helper()
	h := &handClient{t: t}
	var err error
	if h.cc, h.cd, err = listenPair("udp4", net.IPv4(127, 0, 0, 1)); err != nil {
		t.Fatal(err)
	}
	if h.bc, h.bd, err = listenPair("udp4", net.IPv4(127, 0, 0, 1)); err != nil {
		t.Fatal(err)
	}
	h.r, err = Listen(Config{Host: "127.0.0.1", Port: h.bc.LocalAddr().(*net.UDPAddr).Port, Flags: FlagSend | FlagRecv, BindAddr: "127.0.0.1", Log: quiet()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		h.r.Close()
		for _, c := range []*net.UDPConn{h.cc, h.cd, h.bc, h.bd} {
			c.Close()
		}
	})
	lo := func(p int) *net.UDPAddr { return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: p} }
	for i, c := range []struct{ cli, box *net.UDPConn }{{h.cc, h.bc}, {h.cd, h.bd}} {
		h.write(c.cli, lo(h.r.CtrlPort()+i), unhex(t, vec3IN))
		p, from := h.read(c.box)
		if !bytes.Equal(p, unhex(t, vec7IN)) {
			t.Fatalf("the box got the IN % X, want vector 7", p)
		}
		if i == 0 {
			h.rc = from
		} else {
			h.rd = from
		}
		h.write(c.box, from, unhex(t, vec8OK))
		if p, _ = h.read(c.cli); !bytes.Equal(p, unhex(t, vec3OK)) {
			t.Fatalf("the Client got the OK % X, want today's", p)
		}
	}
	if !h.r.Resend() || !h.r.ResendIn() {
		t.Fatal("resend off")
	}
	return h
}

func (h *handClient) write(c *net.UDPConn, to *net.UDPAddr, b []byte) {
	h.t.Helper()
	if _, err := c.WriteToUDP(b, to); err != nil {
		h.t.Fatal(err)
	}
}

func (h *handClient) read(c *net.UDPConn) ([]byte, *net.UDPAddr) {
	h.t.Helper()
	buf := make([]byte, 2048)
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, from, err := c.ReadFromUDP(buf)
	if err != nil {
		h.t.Fatal(err)
	}
	return buf[:n], from
}

func (h *handClient) want(c *net.UDPConn, what string, want []byte) {
	h.t.Helper()
	if got, _ := h.read(c); !bytes.Equal(got, want) {
		h.t.Fatalf("%s: got % X\nwant % X", what, got, want)
	}
}

func (h *handClient) wantNothing(c *net.UDPConn, d time.Duration) {
	h.t.Helper()
	buf := make([]byte, 2048)
	_ = c.SetReadDeadline(time.Now().Add(d))
	if n, _, err := c.ReadFromUDP(buf); err == nil {
		h.t.Fatalf("unexpected: % X", buf[:n])
	}
}

// The bytes at both ends while a hole is open: the requests of the wire document,
// the session's own commands passed at once, and after giving up the packets that
// waited, unchanged.
func TestRelayBytesWhileAHoleIsOpen(t *testing.T) {
	h := startByHand(t)
	h.write(h.bd, h.rd, boxPkt(0x41, 100))
	h.want(h.cd, "the first packet", boxPkt(0x41, 100))
	start := time.Now()
	h.write(h.bd, h.rd, boxPkt(0x49, 100))
	h.want(h.bd, "the request", unhex(t, vec9a))

	// Clock sync, feedback and unknown RTP go both ways meanwhile.
	ck := append([]byte{0xFF, 0xFF, 'C', 'K'}, make([]byte, 32)...)
	h.write(h.bd, h.rd, ck)
	h.want(h.cd, "CK from the box", ck)
	rs := []byte{0xFF, 0xFF, 'R', 'S', 0xA1, 0xB2, 0xC3, 0xD4, 0x00, 0x41, 0, 0}
	h.write(h.cc, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: h.r.CtrlPort()}, rs)
	h.want(h.bc, "RS to the box", rs)
	h.write(h.bc, h.rc, rs)
	h.want(h.cc, "RS from the box", rs)
	foreign := boxPkt(0x99, 100)
	foreign[8]++
	h.write(h.bd, h.rd, foreign)
	h.want(h.cd, "RTP of another SSRC", foreign)
	// An XT of another SSRC is neither taken nor passed on.
	h.write(h.bd, h.rd, XT{SSRC: boxSSRC + 1, Last: 0x60, Oldest: 0x60}.Marshal())
	h.wantNothing(h.cd, 20*time.Millisecond)

	h.want(h.cd, "the packet that waited", boxPkt(0x49, 100))
	if d := time.Since(start); d < 590*time.Millisecond || d > 900*time.Millisecond {
		t.Errorf("given up after %v, want 600 ms", d)
	}
	if st := h.r.Stats(); st.GaveUp != 7 || st.Recovered != 0 || st.Asked != 4 {
		t.Errorf("stats %+v, want 7 given up after 4 requests", st)
	}
}

// The box leaves with packets held: they reach the Client, then the BY. Nothing is
// asked for after it.
func TestRelayByeFromTheBoxFlushes(t *testing.T) {
	h := startByHand(t)
	for _, q := range []uint16{0, 2, 4} {
		h.write(h.bd, h.rd, boxPkt(q, 100))
	}
	waitFor(t, "the requests", 2*time.Second, func() bool { return h.r.Stats().Asked >= 2 })
	by := append([]byte{0xFF, 0xFF, 'B', 'Y'}, unhex(t, vec3OK)[4:16]...)
	h.write(h.bc, h.rc, by)
	h.want(h.cc, "the BY", by)
	for _, q := range []uint16{0, 2, 4} {
		h.want(h.cd, "what was held", boxPkt(q, 100))
	}
	asked := h.r.Stats().Asked
	h.wantNothing(h.cd, 100*time.Millisecond)
	if st := h.r.Stats(); st.Asked != asked || st.GaveUp != 2 || h.r.ResendIn() {
		t.Errorf("after the BY: %+v", st)
	}
}

// The Client leaves with packets held: they are dropped, and nothing is asked for
// after its BY.
func TestRelayByeFromTheClientDrops(t *testing.T) {
	h := startByHand(t)
	h.write(h.bd, h.rd, boxPkt(0, 100))
	h.write(h.bd, h.rd, boxPkt(2, 100))
	h.want(h.cd, "the first packet", boxPkt(0, 100))
	h.want(h.bd, "the request", XR{SSRC: testSSRC, Ack: 0, First: 1, Count: 1}.Marshal())
	by := append([]byte{0xFF, 0xFF, 'B', 'Y'}, unhex(t, vec3IN)[4:16]...)
	h.write(h.cc, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: h.r.CtrlPort()}, by)
	h.want(h.bc, "the BY", by)
	asked := h.r.Stats().Asked
	h.wantNothing(h.cd, 100*time.Millisecond)
	h.r.Close()
	if st := h.r.Stats(); st.Asked != asked || st.GaveUp != 0 {
		t.Errorf("after the BY: %+v", st)
	}
}

// An OK with another SSRC (the endpoint started again while it was being invited):
// its packets are counted from their own first seq.
func TestRelayEndpointStartsAgain(t *testing.T) {
	h := startByHand(t)
	h.write(h.bd, h.rd, boxPkt(100, 100))
	h.want(h.cd, "the first packet", boxPkt(100, 100))
	h.write(h.bd, h.rd, boxPkt(102, 100))
	waitFor(t, "the request", 2*time.Second, func() bool { return h.r.Stats().Asked == 1 })
	ok := unhex(t, vec8OK)
	ok[15]++
	h.write(h.bd, h.rd, ok)
	h.want(h.cd, "what was held", boxPkt(102, 100))
	h.want(h.cd, "the OK", StripTrailer(ok))
	for _, q := range []uint16{7, 8} {
		p := boxPkt(q, 100)
		p[11]++
		h.write(h.bd, h.rd, p)
		h.want(h.cd, "a packet of the new session", p)
	}
}

// EMMTERM_LOSS_IN takes the endpoint's data packets and XT, and nothing of the
// session's own commands.
func TestRelayLossIn(t *testing.T) {
	h := startByHand(t)
	h.write(h.bd, h.rd, boxPkt(0, 100))
	h.want(h.cd, "the first packet", boxPkt(0, 100))
	h.r.setLoss(t, "", "pct:100")
	h.write(h.bd, h.rd, boxPkt(1, 100))
	h.write(h.bd, h.rd, XT{SSRC: boxSSRC, Last: 1, Oldest: 0}.Marshal())
	ck := append([]byte{0xFF, 0xFF, 'C', 'K'}, make([]byte, 32)...)
	h.write(h.bd, h.rd, ck)
	h.want(h.cd, "CK", ck)
	if st := h.r.Stats(); st.LossInDropped != 2 || st.Asked != 0 {
		t.Errorf("stats %+v, want 2 lost and nothing asked", st)
	}
	h.r.setLoss(t, "", "drop:3,tail:1/10")
	for _, q := range []uint16{3, 2, 3} { // 3 the first time, then 2 late and 3 again: resends
		h.write(h.bd, h.rd, boxPkt(q, 100))
	}
	waitFor(t, "the request", 2*time.Second, func() bool { return h.r.Stats().Asked > 0 })
	if st := h.r.Stats(); st.LossInDropped != 1 {
		t.Errorf("stats %+v, want only the first 3 lost", st)
	}
	h.write(h.bd, h.rd, boxPkt(4, 100)) // the tail
	waitFor(t, "the lost tail", 2*time.Second, func() bool { return h.r.Stats().LossInDropped == 2 })
}
