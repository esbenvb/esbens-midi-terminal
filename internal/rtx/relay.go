package rtx

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"time"
)

// Config configures a Relay.
type Config struct {
	Host string // the endpoint's address
	Port int    // its control port; the data port is Port+1
	// Flags is what this side offers the endpoint in its invitations: FlagSend,
	// FlagRecv or both. 0 offers nothing, and the relay only passes packets through.
	Flags uint8
	// Loss loses packets to the endpoint on purpose (nil: none). See ParseLoss.
	Loss *Loss
	// LossIn loses packets from the endpoint on purpose, before anything here sees
	// them (nil: none).
	LossIn *Loss
	// BindAddr is the local address of the sockets that face the endpoint. ""
	// means every interface of the endpoint's address family.
	BindAddr string
	Log      *slog.Logger

	tap func(b []byte) // tests: called with every packet written to the endpoint
}

// The relay's read buffers: big enough that a burst on loopback is not lost there.
const readBuffer = 4 << 20

// byWait is how long Close waits for the Client's BY to be passed on.
const byWait = 100 * time.Millisecond

// Relay sits between an unchanged rtpmidi.Client and one endpoint. The Client
// dials 127.0.0.1:CtrlPort(); the relay passes everything on, both ways, and
// adds resend to what the Client sends when the endpoint agrees (its OK carries a
// trailer with FlagRecv), and to what the endpoint sends (FlagSend):
//
//   - the Client's IN, on both ports, gets the trailer (Config.Flags);
//   - the trailer in the endpoint's OK is read and taken off, so the Client sees
//     today's bytes;
//   - the Client's RTP packets go into the history, then to the endpoint;
//   - XR from the endpoint is answered with resends, and XT probes go out when
//     the endpoint has not confirmed the last packet;
//   - the endpoint's RTP packets go through the receiver, which passes them on
//     unchanged and in order, and asks (XR) for those that are missing; XT from
//     the endpoint is answered with XR;
//   - CK, RS and BY are passed on unchanged and at once both ways. The Client's RS
//     names the last packet it was given, so it never runs ahead of the receiver;
//     it is not an acknowledgement in this extension, on either side.
//
// If the OK has no trailer the relay only passes packets through, and never
// sends XR or XT.
//
// One lock (mu) covers both directions, and everything that is written in order is
// written under it: what the timer passes on after giving up and what the endpoint
// sends at that moment stay in order. The sender and the receiver have no locks or
// goroutines of their own, and the writes do not wait for the other end (UDP).
//
// A relay serves one session: a Client that dials again gets a new one.
type Relay struct {
	cfg              Config
	log              *slog.Logger
	cc, cd           *net.UDPConn // facing the Client, on 127.0.0.1
	bc, bd           *net.UDPConn // facing the endpoint
	boxCtrl, boxData *net.UDPAddr

	mu         sync.Mutex
	cliCtrl    *net.UDPAddr // the Client's ports, from its packets
	cliData    *net.UDPAddr
	token      uint32 // of the Client's IN
	sentIN     bool
	gotOK      bool
	boxSSRC    uint32
	cliSSRC    uint32 // of the Client's IN
	on         bool   // resend to the endpoint is on
	recvOn     bool   // resend from the endpoint is on
	boxBye     bool
	snd        *sender
	rcv        *receiver
	loss       *Loss
	lossIn     *Loss
	inHave     bool // for lossIn: the highest seq from the endpoint so far
	inHi       uint16
	writeFails uint64

	byFwd  chan struct{} // closed when the Client's BY has been passed on
	byOnce sync.Once

	wake      chan struct{}
	done      chan struct{}
	wg        sync.WaitGroup
	closeOnce sync.Once
}

// Listen opens the relay's sockets and starts it.
func Listen(cfg Config) (*Relay, error) {
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	raddr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)))
	if err != nil {
		return nil, err
	}
	r := &Relay{
		cfg: cfg, log: log.With("component", "rtx", "peer", raddr.String()),
		boxCtrl: raddr,
		boxData: &net.UDPAddr{IP: raddr.IP, Port: raddr.Port + 1, Zone: raddr.Zone},
		loss:    cfg.Loss,
		lossIn:  cfg.LossIn,
		byFwd:   make(chan struct{}),
		wake:    make(chan struct{}, 1),
		done:    make(chan struct{}),
	}
	r.snd = newSender(r.toBox)
	r.rcv = newReceiver(r.toClient, func(x XR) {
		x.SSRC = r.cliSSRC
		r.toBox(x.Marshal(), outXR)
	})
	if r.cc, r.cd, err = listenPair("udp4", net.IPv4(127, 0, 0, 1)); err != nil {
		return nil, err
	}
	network := "udp4"
	if raddr.IP.To4() == nil {
		network = "udp6"
	}
	var bind net.IP
	if cfg.BindAddr != "" {
		if bind = net.ParseIP(cfg.BindAddr); bind == nil {
			r.cc.Close()
			r.cd.Close()
			return nil, fmt.Errorf("rtx: bad bind address %q", cfg.BindAddr)
		}
	}
	if r.bc, r.bd, err = listenPair(network, bind); err != nil {
		r.cc.Close()
		r.cd.Close()
		return nil, err
	}
	for _, c := range []*net.UDPConn{r.cc, r.cd, r.bc, r.bd} {
		_ = c.SetReadBuffer(readBuffer)
	}
	if cfg.Loss != nil {
		r.log.Warn("losing packets to the endpoint on purpose", "env", LossEnv, "loss", cfg.Loss.String())
	}
	if cfg.LossIn != nil {
		r.log.Warn("losing packets from the endpoint on purpose", "env", LossInEnv, "loss", cfg.LossIn.String())
	}
	r.wg.Add(5)
	go r.readLoop(r.cc, r.fromClient, false)
	go r.readLoop(r.cd, r.fromClient, true)
	go r.readLoop(r.bc, r.fromBox, false)
	go r.readLoop(r.bd, r.fromBox, true)
	go r.timerLoop()
	return r, nil
}

// listenPair binds a control port and the data port right after it.
func listenPair(network string, ip net.IP) (ctrl, data *net.UDPConn, err error) {
	for i := 0; i < 100; i++ {
		ctrl, err = net.ListenUDP(network, &net.UDPAddr{IP: ip})
		if err != nil {
			continue
		}
		cp := ctrl.LocalAddr().(*net.UDPAddr).Port
		if data, err = net.ListenUDP(network, &net.UDPAddr{IP: ip, Port: cp + 1}); err == nil {
			return ctrl, data, nil
		}
		ctrl.Close()
	}
	return nil, nil, fmt.Errorf("rtx: no free local UDP port pair: %w", err)
}

// CtrlPort is the control port on 127.0.0.1 for the Client to dial.
func (r *Relay) CtrlPort() int { return r.cc.LocalAddr().(*net.UDPAddr).Port }

// Resend reports whether the endpoint agreed to resend what this side sends.
// It is known once the Client's Dial has returned.
func (r *Relay) Resend() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.on
}

// ResendIn reports whether the endpoint agreed to resend what it sends. It is
// known once the Client's Dial has returned.
func (r *Relay) ResendIn() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.recvOn
}

// Stats says what both sides did so far.
func (r *Relay) Stats() Stats {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.snd.stats()
	r.rcv.addTo(&st)
	st.WriteFailed = r.writeFails
	if r.loss != nil {
		st.LossDropped = r.loss.Dropped
	}
	if r.lossIn != nil {
		st.LossInDropped = r.lossIn.Dropped
	}
	return st
}

// Close stops the relay. Call it after the Client's Close, whose BY it passes on.
func (r *Relay) Close() error {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		wait := r.gotOK && !r.boxBye
		r.mu.Unlock()
		if wait {
			// The Client wrote its BY before its Close returned; it only has to be read.
			t := time.NewTimer(byWait)
			select {
			case <-r.byFwd:
			case <-t.C:
			}
			t.Stop()
		}
		close(r.done)
		for _, c := range []*net.UDPConn{r.cc, r.cd, r.bc, r.bd} {
			c.Close()
		}
		r.wg.Wait()
	})
	return nil
}

func (r *Relay) readLoop(conn *net.UDPConn, handle func(b []byte, from *net.UDPAddr, data bool), data bool) {
	defer r.wg.Done()
	buf := make([]byte, 65536)
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			select {
			case <-r.done:
				return
			case <-time.After(10 * time.Millisecond):
			}
			continue
		}
		handle(buf[:n], from, data)
	}
}

func isApple(b []byte) bool { return len(b) >= 4 && b[0] == 0xFF && b[1] == 0xFF }

func isCmd(b []byte, c0, c1 byte) bool { return isApple(b) && b[2] == c0 && b[3] == c1 }

// fromClient handles a packet from the Client, on its control or data port.
func (r *Relay) fromClient(b []byte, from *net.UDPAddr, data bool) {
	if !from.IP.IsLoopback() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	conn, to := r.bc, r.boxCtrl
	if data {
		r.cliData, conn, to = from, r.bd, r.boxData
	} else {
		r.cliCtrl = from
	}
	switch {
	case IsXRorXT(b):
		return // not the Client's to send
	case isCmd(b, 'I', 'N') && len(b) >= 16:
		r.token, r.sentIN = binary.BigEndian.Uint32(b[8:]), true
		r.cliSSRC = binary.BigEndian.Uint32(b[12:])
		if r.cfg.Flags != 0 {
			if t, ok := WithTrailer(b, Trailer{Flags: r.cfg.Flags, Hist: HistPackets}); ok {
				b = t
			}
		}
	case isCmd(b, 'B', 'Y'):
		// The Client is gone: nobody is left to pass a held packet on to, and the
		// endpoint is not to be asked for anything after the BY.
		r.recvOn = false
		r.rcv.drop()
		r.write(conn, to, b)
		r.byOnce.Do(func() { close(r.byFwd) })
		return
	case !isApple(b) && data:
		if r.on {
			r.snd.send(time.Now(), b)
		} else {
			r.toBox(b, outData)
		}
		r.kick()
		return
	}
	r.write(conn, to, b)
}

// fromBox handles a packet from the endpoint, on the relay's control or data port.
func (r *Relay) fromBox(b []byte, from *net.UDPAddr, data bool) {
	if !from.IP.Equal(r.boxCtrl.IP) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	switch {
	case isExt(b, 'R'):
		if x, ok := ParseXR(b); ok && r.on && x.SSRC == r.boxSSRC {
			r.snd.onXR(now, x)
			r.kick()
		}
		return
	case isExt(b, 'T') || !isApple(b) && data:
		r.fromBoxData(now, b)
		return
	case isCmd(b, 'O', 'K') && len(b) >= 16 && r.sentIN && binary.BigEndian.Uint32(b[8:]) == r.token:
		r.onOK(b)
		b = StripTrailer(b)
	case isCmd(b, 'B', 'Y'):
		r.boxBye = true
		if r.recvOn && len(b) >= 16 && binary.BigEndian.Uint32(b[12:]) == r.boxSSRC {
			// The endpoint leaves and will not send anything again. What is held
			// goes to the Client now, as it would have gone at once without resend:
			// a Note Off can be among it.
			r.recvOn = false
			r.rcv.flush()
		}
	}
	if data {
		r.toClient(b)
	} else if r.cliCtrl != nil {
		r.writeClient(r.cc, r.cliCtrl, b)
	}
}

// onOK takes the endpoint's answer to the Client's IN. Both its OKs (control and
// data port) say the same. Called with mu held.
func (r *Relay) onOK(b []byte) {
	t, ok := ParseTrailer(b)
	ssrc := binary.BigEndian.Uint32(b[12:])
	on := ok && r.cfg.Flags&FlagSend != 0 && t.Flags&FlagRecv != 0
	recvOn := ok && r.cfg.Flags&FlagRecv != 0 && t.Flags&FlagSend != 0
	if !r.gotOK || on != r.on || recvOn != r.recvOn {
		r.log.Debug("endpoint answered the invitation", "trailer", ok, "flags", t.Flags, "hist", t.Hist, "resend", on, "resend_in", recvOn)
	}
	if r.recvOn && (!recvOn || ssrc != r.boxSSRC) {
		r.rcv.flush() // another endpoint, or the same one started again: other seqs
	}
	r.boxSSRC, r.on, r.recvOn, r.gotOK = ssrc, on, recvOn, true
}

// fromBoxData handles an RTP packet or XT from the endpoint, through the loss of
// the lab if any. Called with mu held.
func (r *Relay) fromBoxData(now time.Time, b []byte) {
	if r.lossIn == nil {
		r.receive(now, b)
		return
	}
	k := outXT
	if seq, _, ok := RTPPeek(b); ok {
		k = outResend
		if !r.inHave || SeqDiff(seq, r.inHi) > 0 {
			k, r.inHave, r.inHi = outData, true, seq
		}
	}
	r.lossIn.filter(now, b, k, func(p []byte) { r.receive(now, p) })
	r.kick() // the tail it may hold back
}

// receive handles an RTP packet or XT from the endpoint. Called with mu held.
func (r *Relay) receive(now time.Time, b []byte) {
	if isExt(b, 'T') { // never passed on, whether it is taken or not
		if x, ok := ParseXT(b); ok && r.recvOn && x.SSRC == r.boxSSRC {
			r.rcv.onXT(now, x)
			r.kick()
		}
		return
	}
	if _, ssrc, ok := RTPPeek(b); !ok || !r.recvOn || ssrc != r.boxSSRC {
		r.toClient(b)
		return
	}
	r.rcv.onPacket(now, b)
	if _, ok := r.rcv.next(); ok {
		r.kick()
	}
}

// toClient passes b on to the Client's data port. Called with mu held.
func (r *Relay) toClient(b []byte) {
	if r.cliData != nil {
		r.writeClient(r.cd, r.cliData, b)
	}
}

func (r *Relay) writeClient(conn *net.UDPConn, to *net.UDPAddr, b []byte) {
	_ = conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
	if _, err := conn.WriteToUDP(b, to); err != nil {
		r.log.Debug("write to the client failed", "err", err)
	}
}

// toBox sends b to the endpoint's data port, through the loss of the lab if
// any. Called with mu held.
func (r *Relay) toBox(b []byte, k outKind) {
	if r.loss != nil {
		r.loss.filter(time.Now(), b, k, func(p []byte) { r.write(r.bd, r.boxData, p) })
		return
	}
	r.write(r.bd, r.boxData, b)
}

// write sends b to the endpoint. Called with mu held.
func (r *Relay) write(conn *net.UDPConn, to *net.UDPAddr, b []byte) {
	if r.cfg.tap != nil {
		r.cfg.tap(b)
	}
	_ = conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
	if _, err := conn.WriteToUDP(b, to); err != nil {
		r.writeFails++
		r.log.Debug("write to the endpoint failed", "err", err)
	}
}

func (r *Relay) kick() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// timerLoop runs the paced resends and the probes, the requests and the giving up,
// and the lab's tail loss.
func (r *Relay) timerLoop() {
	defer r.wg.Done()
	t := time.NewTimer(time.Hour)
	defer t.Stop()
	for {
		r.mu.Lock()
		now := time.Now()
		var at time.Time
		ok := false
		due := func(t time.Time, pending bool) {
			if pending && (!ok || t.Before(at)) {
				at, ok = t, true
			}
		}
		if r.on {
			r.snd.tick(now)
			due(r.snd.next())
		}
		if r.recvOn {
			r.rcv.tick(now)
			due(r.rcv.next())
		}
		for _, l := range []*Loss{r.loss, r.lossIn} {
			if l != nil {
				l.tick(now)
				due(l.next())
			}
		}
		r.mu.Unlock()
		if !t.Stop() {
			select {
			case <-t.C:
			default:
			}
		}
		var fire <-chan time.Time
		if ok {
			t.Reset(time.Until(at))
			fire = t.C
		}
		select {
		case <-fire:
		case <-r.wake:
		case <-r.done:
			return
		}
	}
}
