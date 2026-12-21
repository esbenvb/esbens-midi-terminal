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
	// Flags is what this side offers the endpoint in its invitations: FlagSend.
	// 0 offers nothing, and the relay only passes packets through.
	Flags uint8
	// Loss loses packets to the endpoint on purpose (nil: none). See ParseLoss.
	Loss *Loss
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
// adds resend to what the Client sends when the endpoint agrees (its OK carries
// a trailer with FlagRecv):
//
//   - the Client's IN, on both ports, gets the trailer (Config.Flags);
//   - the trailer in the endpoint's OK is read and taken off, so the Client sees
//     today's bytes;
//   - the Client's RTP packets go into the history, then to the endpoint;
//   - XR from the endpoint is answered with resends, and XT probes go out when
//     the endpoint has not confirmed the last packet;
//   - CK, RS and BY are passed on unchanged both ways, and so is what the
//     endpoint sends (this phase has no receiving side).
//
// If the OK has no trailer the relay only passes packets through, and never
// sends XR or XT.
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
	on         bool // resend to the endpoint is on
	boxBye     bool
	snd        *sender
	loss       *Loss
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
		byFwd:   make(chan struct{}),
		wake:    make(chan struct{}, 1),
		done:    make(chan struct{}),
	}
	r.snd = newSender(r.toBox)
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

// Stats says what the sending side did so far.
func (r *Relay) Stats() Stats {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.snd.stats()
	st.WriteFailed = r.writeFails
	if r.loss != nil {
		st.LossDropped = r.loss.Dropped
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
		if r.cfg.Flags != 0 {
			if t, ok := WithTrailer(b, Trailer{Flags: r.cfg.Flags, Hist: HistPackets}); ok {
				b = t
			}
		}
	case isCmd(b, 'B', 'Y'):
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
	if x, ok := ParseXR(b); ok {
		if r.on && x.SSRC == r.boxSSRC {
			r.snd.onXR(time.Now(), x)
			r.kick()
		}
		r.mu.Unlock()
		return
	}
	if IsXRorXT(b) { // XT (this side does not receive with resend yet), or too short
		r.mu.Unlock()
		return
	}
	if isCmd(b, 'O', 'K') && len(b) >= 16 && r.sentIN && binary.BigEndian.Uint32(b[8:]) == r.token {
		t, ok := ParseTrailer(b)
		r.boxSSRC = binary.BigEndian.Uint32(b[12:])
		on := ok && r.cfg.Flags&FlagSend != 0 && t.Flags&FlagRecv != 0
		if !r.gotOK || on != r.on {
			r.log.Debug("endpoint answered the invitation", "trailer", ok, "flags", t.Flags, "hist", t.Hist, "resend", on)
		}
		r.on, r.gotOK = on, true
		b = StripTrailer(b)
	}
	if isCmd(b, 'B', 'Y') {
		r.boxBye = true
	}
	conn, to := r.cc, r.cliCtrl
	if data {
		conn, to = r.cd, r.cliData
	}
	r.mu.Unlock()
	if to != nil {
		_, _ = conn.WriteToUDP(b, to)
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

// timerLoop runs the paced resends, the probes and the lab's tail loss.
func (r *Relay) timerLoop() {
	defer r.wg.Done()
	t := time.NewTimer(time.Hour)
	defer t.Stop()
	for {
		r.mu.Lock()
		now := time.Now()
		if r.on {
			r.snd.tick(now)
		}
		var at time.Time
		ok := false
		if r.on {
			at, ok = r.snd.next()
		}
		if r.loss != nil {
			r.loss.tick(now)
			if la, lok := r.loss.next(); lok && (!ok || la.Before(at)) {
				at, ok = la, true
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
