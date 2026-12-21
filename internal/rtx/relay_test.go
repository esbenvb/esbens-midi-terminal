package rtx

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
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
	r, err := Listen(Config{Host: "127.0.0.1", Port: port, Flags: FlagSend, BindAddr: "127.0.0.1", Log: quiet(), tap: tl.tap})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cliGot := &collector{}
	c := dial(t, r, rtpmidi.Handler{OnMIDI: cliGot.onMIDI})
	if r.Resend() {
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
	if st := r.Stats(); st.Sent != 0 || st.Probes != 0 || st.Resent != 0 {
		t.Errorf("stats of a pass-through: %+v", st)
	}
	waitFor(t, "the endpoint to see the BY", 2*time.Second, func() bool { return len(srv.Peers()) == 0 })
}

// fakeBox is the box's receiving side, as the wire document has it, in front of
// an unchanged rtpmidi.Server that decodes what gets through: go-back-N, an XR
// at once on a gap and again after 50, 100 and 200 ms, XT answered with XR,
// and giving up after 600 ms. It puts the trailer (RECV) on its OK only when
// the IN had one.
type fakeBox struct {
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
	recovery                               []time.Duration
}

func startFakeBox(t *testing.T, srv *rtpmidi.Server) *fakeBox {
	t.Helper()
	cp, dp := srv.Ports()
	b := &fakeBox{t: t, done: make(chan struct{}),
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
		}
	}
	if x, ok := ParseXT(p); ok {
		if b.ext {
			b.onXT(x)
		}
		return
	}
	if IsXRorXT(p) {
		return // the box ignores XR in this phase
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
		p, _ = WithTrailer(p, Trailer{Flags: FlagRecv})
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
