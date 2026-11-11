//go:build linux && (amd64 || arm64)

package vport

// Linux backend: virtual MIDI ports as ALSA sequencer clients.
//
// The sequencer is the system's MIDI patch bay: every application that does MIDI
// through ALSA (aconnect, RtMidi, PortMidi, Chrome's Web MIDI, JUCE, Ardour, ...)
// lists its clients and ports and connects them. A virtual port is simply a user
// client of /dev/snd/seq, so no driver, no root and no libasound are needed: this
// file talks to the kernel through ioctl and read/write on the device node, in
// pure Go.
//
// One client per port. A client has a name and each of its ports has a name, and
// applications disagree about which they show: aconnect and RtMidi show the
// client's, Chrome, PortMidi and Ardour show the port's. Only a client of its own
// with a single port of the same name makes every one of them show exactly the
// name we were given. It also makes the lifetime trivial: the client exists as
// long as its file descriptor does, so closing it removes the port, drops every
// connection and announces it to the other applications, and the kernel does the
// same if this process dies without cleaning up. The price is that user clients
// share ids 128..191, so at most 64 exist on the whole system, ours and every
// aconnect, Chrome tab and PipeWire bridge included.
//
// What other software does to the name is not ours to prevent and is by design,
// as their source code shows: Wine presents short names as "Name - Name" and cuts
// long ones to 31 bytes, and PipeWire's ALSA bridge rewrites every character
// outside letters, digits and a few symbols to '-' (so "Prophet 6.1" becomes
// "Prophet 6-1" there). Neither was run for this backend. We create the port as a
// plain generic application port and do not claim to be hardware (the
// HARDWARE|PORT type bits that real MIDI interfaces carry), which would not help
// and would change how PipeWire classifies it.
//
// Threading: the sequencer fd is registered with Go's poller (it is opened
// non-blocking), so a goroutine waiting in Read costs nothing and Close wakes it.
// One goroutine per port reads and decodes; another delivers to the handler
// through a bounded queue, exactly as the macOS backend does, so a slow network
// can hold up the reader only for a short grace period, after which a full
// kernel FIFO makes the kernel drop events and tell us (ENOSPC).
//
// The kernel never tells us that the port is gone, so the reader is also the
// port's watchdog: if it has to give up for any reason but Close, the port's
// Done channel is closed and Err says why (the optional Done/Err interface the
// engine looks for), and Emit refuses from then on. The reader also wakes every
// alsaReadPoll to read once even if nothing is signalled, which is how a FIFO
// overflow that raised no wake-up (see readLoop) is found and cleared.
//
// What goes out is paced (alsa_pace.go) and what comes in is reassembled
// (alsa_sysex.go); both files explain why.

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"emmterm/internal/seqevent"
)

// alsaReadPoll is how often the reader wakes without having been signalled. See
// readLoop.
const alsaReadPoll = 250 * time.Millisecond

// alsaDropWarnEvery is how often at most the log hears of events a subscriber
// could not take, per port.
const alsaDropWarnEvery = 10 * time.Second

// alsaRxQueueBytes bounds what waits in the queue to the handler. The queue holds
// 8192 pieces, which was once at most 8192 chunks of 55 KB; now that SysEx is
// handed over whole, a piece can be a megabyte (alsaSysExMax), so the bytes are
// counted as well.
const alsaRxQueueBytes = 32 << 20

// alsaOpen opens the sequencer device and checks that it speaks the protocol
// this code knows. Every open creates a client, which the kernel removes again
// when the file is closed.
//
// The descriptor is non-blocking, which makes os.File register it with the
// runtime's poller: Read then parks only its goroutine, and Close wakes it.
func alsaOpen() (*os.File, error) {
	f, err := os.OpenFile(alsaDevicePath, os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, alsaOpenError(err)
	}
	var v int32
	if err := alsaIoctl(f, alsaIoctlPVersion, unsafe.Pointer(&v)); err != nil {
		f.Close()
		return nil, fmt.Errorf("%s is not an ALSA sequencer (protocol version query: %w)", alsaDevicePath, err)
	}
	// Same rule as libasound: the major and minor version must be the one the
	// structures here were written for; the sub-minor only adds features.
	if major, minor := v>>16, v>>8&0xFF; major != alsaProtocolMajor || minor != alsaProtocolMinor {
		f.Close()
		return nil, fmt.Errorf("the kernel's ALSA sequencer speaks protocol %d.%d.%d, this program only knows %d.%d.x",
			major, minor, v&0xFF, alsaProtocolMajor, alsaProtocolMinor)
	}
	return f, nil
}

// alsaOpenError turns what open(2) said into something a person can act on.
func alsaOpenError(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%s does not exist, so the ALSA sequencer is not available: load it with "+
			"`sudo modprobe snd-seq` (in a container, pass the device in with --device /dev/snd): %w", alsaDevicePath, err)
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("no permission to open %s: add yourself to the audio group with "+
			"`sudo usermod -aG audio $USER` and log in again: %w", alsaDevicePath, err)
	case errors.Is(err, syscall.ENODEV):
		return fmt.Errorf("%s exists but the kernel has no ALSA sequencer driver to serve it: "+
			"try `sudo modprobe snd-seq`, or this kernel was built without CONFIG_SND_SEQUENCER: %w", alsaDevicePath, err)
	case errors.Is(err, syscall.ENXIO):
		return fmt.Errorf("%s exists but this kernel has no ALSA sound support behind it: %w", alsaDevicePath, err)
	case errors.Is(err, syscall.ENOMEM):
		return fmt.Errorf("no free ALSA sequencer client: the kernel allows 64 user clients on the whole "+
			"system, one for every application's MIDI connection, and all are taken: %w", err)
	}
	return fmt.Errorf("opening %s: %w", alsaDevicePath, err)
}

// alsaIoctl issues one sequencer ioctl. It runs inside SyscallConn().Control so
// that the descriptor cannot be closed, and its number handed to something else,
// while the call is in flight.
func alsaIoctl(f *os.File, req uintptr, arg unsafe.Pointer) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var errno syscall.Errno
	if err := rc.Control(func(fd uintptr) {
		for {
			_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(arg))
			if errno != syscall.EINTR {
				return
			}
		}
	}); err != nil {
		return err
	}
	if errno != 0 {
		return errno
	}
	return nil
}

// alsaWrite sends one buffer with a single write(2) and reports the errno as it
// is. It deliberately bypasses os.File.Write: that treats EAGAIN as "wait until
// the descriptor is writable and try again", and the sequencer uses EAGAIN for
// "this subscriber's FIFO is full", which waiting for our own descriptor would
// never cure.
func alsaWrite(f *os.File, b []byte) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var werr error
	if err := rc.Control(func(fd uintptr) {
		for {
			_, werr = syscall.Write(int(fd), b)
			if werr != syscall.EINTR {
				return
			}
		}
	}); err != nil {
		return err
	}
	return werr
}

// alsaBackend creates ports; each one is its own sequencer client.
type alsaBackend struct {
	mu     sync.Mutex
	ports  map[string]*alsaPort
	closed bool
}

// NewBackend checks that the ALSA sequencer can be used and fails now, with a
// message that says what to do, rather than at the first port. It opens the
// device once and closes it again. clientName is not used on Linux: a client
// carries the name of the one port it owns (see the comment at the top of this
// file), so there is no application-level name to show.
func NewBackend(clientName string) (Backend, error) {
	f, err := alsaOpen()
	if err != nil {
		return nil, fmt.Errorf("vport: %w", err)
	}
	f.Close()
	return &alsaBackend{ports: map[string]*alsaPort{}}, nil
}

func (b *alsaBackend) Create(name string) (Port, error) {
	if err := CheckName(name); err != nil {
		return nil, err
	}
	// The kernel would cut a longer name silently, and a cut name is exactly the
	// failure this program exists to prevent. DNS-SD labels are at most 63 bytes,
	// so a name that comes from the network never gets here.
	if len(name) > alsaMaxName {
		return nil, fmt.Errorf("vport: port name %q is %d bytes; ALSA sequencer names hold at most %d and are not truncated",
			name, len(name), alsaMaxName)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errors.New("vport: backend is closed")
	}
	if _, dup := b.ports[name]; dup {
		return nil, ErrDuplicate
	}
	p, err := alsaNewPort(name)
	if err != nil {
		return nil, fmt.Errorf("vport: creating %q: %w", name, err)
	}
	p.b = b
	b.ports[name] = p
	go p.readLoop()
	go p.deliverLoop()
	return p, nil
}

func (b *alsaBackend) Close() error {
	b.mu.Lock()
	b.closed = true
	ports := b.ports
	b.ports = map[string]*alsaPort{}
	b.mu.Unlock()
	for _, p := range ports {
		p.Close()
	}
	return nil
}

func (b *alsaBackend) forget(p *alsaPort) {
	b.mu.Lock()
	if b.ports[p.name] == p {
		delete(b.ports, p.name)
	}
	b.mu.Unlock()
}

// alsaPort is one client with one port, both named name.
type alsaPort struct {
	name         string
	b            *alsaBackend
	f            *os.File
	client, port uint8

	// Emit side. The encoder keeps running status and any SysEx in progress from
	// one Emit to the next, which is why there is exactly one per port. The mutex
	// is only there so that a caller that breaks the one-goroutine rule gets a
	// slow port instead of corrupted MIDI. The pacer's memory of its subscribers
	// and the drop reporting below live under it too.
	emitMu     sync.Mutex
	enc        *seqevent.Encoder
	wbuf       []byte
	pace       *alsaPacer
	txDropped  atomic.Uint64 // events a subscriber could not take (full FIFO, or gone)
	txReported atomic.Uint64 // how many of them the log has been told about
	txWarnAt   time.Time

	// Receive side. sx and rxWarnAt belong to the reader goroutine.
	handler  atomic.Pointer[func([]byte)]
	q        chan []byte
	qBytes   atomic.Int64  // what is in q
	qMax     atomic.Int64  // the most it may hold: alsaRxQueueBytes (a field for the tests)
	done     chan struct{} // closed by Close
	dropped  atomic.Uint64
	once     sync.Once
	sx       *alsaSysExRx
	rxWarnAt time.Time
	// SysEx given up on for memory and not yet in the log, when, and whose it was last.
	sxEvicted  int
	sxWarnAt   time.Time
	sxEvictedC uint8

	// The OS side of the port died by itself (see Done).
	dead     chan struct{}
	deadOnce sync.Once
	deadMu   sync.Mutex
	deadErr  error
}

// alsaNewPort creates the client and its port. The order matters. The client is
// named before the port exists because applications that watch the sequencer
// (Chrome is one) read a port's names when it is announced and ignore later
// renames; and a name can never be changed afterwards for the same reason, so a
// port that needs another name is closed and created again.
func alsaNewPort(name string) (p *alsaPort, err error) {
	f, err := alsaOpen()
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			f.Close() // the kernel removes the half-made client
		}
	}()

	var id int32
	if err := alsaIoctl(f, alsaIoctlClientID, unsafe.Pointer(&id)); err != nil {
		return nil, fmt.Errorf("asking for the client id: %w", err)
	}

	// Names are set with get-modify-set: the kernel insists the structure names
	// our own client and type, and writing back what it gave us leaves every other
	// setting as it was.
	ci := alsaClientInfo{Client: id}
	if err := alsaIoctl(f, alsaIoctlGetClientInfo, unsafe.Pointer(&ci)); err != nil {
		return nil, fmt.Errorf("reading the client info: %w", err)
	}
	alsaSetName(&ci.Name, name)
	if err := alsaIoctl(f, alsaIoctlSetClientInfo, unsafe.Pointer(&ci)); err != nil {
		return nil, fmt.Errorf("naming the client: %w", err)
	}

	// The default input FIFO (200 cells) cannot take a SysEx event of more than
	// 5572 bytes; with the maximum a single event may be 55972. The other pool
	// fields are zero, which the kernel reads as "leave alone".
	pool := alsaClientPool{Client: id, InputPool: alsaMaxInputPool}
	if err := alsaIoctl(f, alsaIoctlSetClientPool, unsafe.Pointer(&pool)); err != nil {
		slog.Warn("cannot enlarge the ALSA sequencer input FIFO; SysEx sent to this port is limited to about 5 KB",
			"name", name, "err", err)
	}

	pi := alsaPortInfo{
		Addr: alsaAddr{Client: uint8(id)},
		// Readable and writable by subscribers: applications can connect from the
		// port (they read what the network sent) and to it (they write what goes to
		// the network).
		Capability:   alsaCapRead | alsaCapWrite | alsaCapSubsRead | alsaCapSubsWrite,
		Type:         alsaTypeMIDIGeneric | alsaTypeApplication, // Chrome insists on the first, RtMidi on one of the two
		MIDIChannels: 16,
		MIDIVoices:   64, // as snd_seq_create_simple_port sets them
	}
	alsaSetName(&pi.Name, name)
	if err := alsaIoctl(f, alsaIoctlCreatePort, unsafe.Pointer(&pi)); err != nil {
		return nil, fmt.Errorf("creating the port: %w", err)
	}

	port := &alsaPort{
		name:   name,
		f:      f,
		client: uint8(id),
		port:   pi.Addr.Port,
		enc:    seqevent.NewEncoder(alsaSysExChunk),
		pace:   newAlsaPacer(name, alsaSeqIoctl{f: f, root: alsaAddr{Client: uint8(id), Port: pi.Addr.Port}}),
		q:      make(chan []byte, 8192),
		done:   make(chan struct{}),
		sx:     newAlsaSysExRx(),
		dead:   make(chan struct{}),
	}
	port.qMax.Store(alsaRxQueueBytes)
	return port, nil
}

func (p *alsaPort) Name() string { return p.name }

func (p *alsaPort) OnReceive(fn func([]byte)) {
	if fn == nil {
		p.handler.Store(nil)
		return
	}
	p.handler.Store(&fn)
}

// Stats reports the receive drop count. The sequencer has no stable unique ids
// like CoreMIDI's: the "unique id" of both endpoints is their address
// (client<<8 | port), the same number ListEndpoints reports, which is only
// good for as long as the port exists.
func (p *alsaPort) Stats() Stats {
	id := alsaEndpointID(p.client, p.port)
	return Stats{RxDropped: p.dropped.Load(), SourceUID: id, DestinationUID: id}
}

func alsaEndpointID(client, port uint8) int32 { return int32(client)<<8 | int32(port) }

// Emit sends MIDI to everything subscribed to the port, one sequencer event per
// message and one write per event. A write that fails because a subscriber
// cannot take the event (its FIFO is full, or it just went away) is not an
// error of this port: the others got the event, and the next one may fit; it is
// counted and the bytes carry on. An application that is not reading cannot be
// allowed to break the connection to the instrument. What it can do is make
// Emit wait: a SysEx chunk, or a plain event that would find a subscriber's
// input FIFO nearly full (a burst of them, or the events right behind a dump),
// is held back until the subscribers have room. alsa_pace.go says how long, and
// why. What matters to the caller:
//
//   - One call waits at most 30 s for a reader that is slow but alive, and that
//     bound is per call: a sustained stream of single events to such a reader is
//     throttled to its speed, for every subscriber of the port, and whatever
//     queues up in front of Emit grows meanwhile.
//   - Emit holds up everything else for the port while it waits.
//   - Close cuts a wait short (it closes p.done, which the wait watches), but
//     the engine closes a port only after the bridge that feeds it has stopped,
//     and the bridge cannot stop while Emit holds its lock. In the engine, a
//     shutdown or the removal or rename of an endpoint therefore waits for a
//     paced Emit until that Emit returns or the engine's own limit for it (10 s)
//     has run out, and only then is the port closed. A hung subscriber is waited
//     for at most 3 s, so that is the longest delay it can cause.
//
// Emit returns errAlsaClosed once the port is closed, also if Close came while
// it was running, and the error that ended the port if it died (Done).
func (p *alsaPort) Emit(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	p.emitMu.Lock()
	defer p.emitMu.Unlock()
	defer p.pace.endEmit()
	defer p.reportDrops()
	if err := p.stopped(); err != nil {
		return err
	}
	for _, c := range b {
		ev, ok := p.enc.Feed(c)
		if !ok {
			continue
		}
		if ev.Type == seqevent.SysEx {
			if !p.pace.beforeSysEx(len(ev.SysEx), p.done) {
				return errAlsaClosed
			}
		} else if !p.pace.beforePlain(p.done) {
			return errAlsaClosed
		}
		p.wbuf = alsaAppendEvent(p.wbuf[:0], p.port, ev)
		switch err := alsaWrite(p.f, p.wbuf); {
		case err == nil:
		case errors.Is(err, syscall.ENOMEM), errors.Is(err, syscall.EAGAIN),
			errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.EPERM):
			if err := p.stopped(); err != nil {
				return err
			}
			p.txDropped.Add(1)
		default:
			// A write on a descriptor that Close has just closed fails with
			// "use of closed file", which is not os.ErrClosed (only File.Write
			// translates it, and we bypass File.Write). Close closes p.done first,
			// so stopped() recognises it.
			if err := p.stopped(); err != nil {
				return err
			}
			return fmt.Errorf("vport: writing to the ALSA sequencer: %w", err)
		}
	}
	return nil
}

var errAlsaClosed = errors.New("vport: port closed")

// stopped returns the error Emit has to give because the port is closed or dead,
// or nil.
func (p *alsaPort) stopped() error {
	select {
	case <-p.done:
		return errAlsaClosed
	default:
	}
	select {
	case <-p.dead:
		return p.Err()
	default:
	}
	return nil
}

// reportDrops tells the log about events subscribers could not take, at most
// once every alsaDropWarnEvery per port with how many there were since the last
// time (the first drop is reported at once). vport.Stats has no counter for them,
// so this is how a loss becomes visible. Called at the end of every Emit, under
// emitMu, so that a burst of drops is reported by the next call even if it
// itself dropped nothing.
func (p *alsaPort) reportDrops() {
	total := p.txDropped.Load()
	reported := p.txReported.Load()
	if total == reported {
		return
	}
	now := time.Now()
	if !p.txWarnAt.IsZero() && now.Sub(p.txWarnAt) < alsaDropWarnEvery {
		return
	}
	slog.Warn("an application connected to this ALSA port cannot take MIDI (its input queue is full, or it went away); "+
		"what it misses is dropped", "name", p.name, "dropped", total-reported, "droppedInTotal", total)
	p.txReported.Store(total)
	p.txWarnAt = now
}

// alsaSeqIoctl is the pacer's view of the sequencer: ioctls on the port's own
// descriptor.
type alsaSeqIoctl struct {
	f    *os.File
	root alsaAddr // the port whose subscribers are asked about
}

func (q alsaSeqIoctl) subscriptions() (map[uint8]int, bool) {
	count := map[uint8]int{}
	for i, n := int32(0), int32(1); i < n; i++ {
		qs := alsaQuerySubs{Root: q.root, Type: alsaQuerySubsRead, Index: i}
		if err := alsaIoctl(q.f, alsaIoctlQuerySubs, unsafe.Pointer(&qs)); err != nil {
			// ENOENT is the end of the list, also at index 0: no subscriptions.
			return count, errors.Is(err, syscall.ENOENT)
		}
		count[qs.Addr.Client]++
		n = qs.NumSubs
	}
	return count, true
}

func (q alsaSeqIoctl) pool(client uint8) (size, free int, err error) {
	pool := alsaClientPool{Client: int32(client)}
	if err := alsaIoctl(q.f, alsaIoctlGetClientPool, unsafe.Pointer(&pool)); err != nil {
		return 0, 0, err
	}
	return int(pool.InputPool), int(pool.InputFree), nil
}

func (q alsaSeqIoctl) clientInfo(client uint8) (ump bool, name string, err error) {
	ci := alsaClientInfo{Client: int32(client)}
	if err := alsaIoctl(q.f, alsaIoctlGetClientInfo, unsafe.Pointer(&ci)); err != nil {
		return false, "", err
	}
	return ci.MIDIVersion > 0, alsaName(ci.Name), nil
}

// readLoop turns what applications send to the port into MIDI bytes.
//
// Each read has a deadline of alsaReadPoll, and a read that runs into it is
// simply repeated. That is not for the deadline's sake but for the read(2) that
// os.File.Read issues before it waits: an event the FIFO cannot take (a single
// SysEx above 55972 bytes, see alsaMaxInputPool) fails in its sender's write(2)
// and sets the FIFO's overflow flag WITHOUT waking anyone, since there is
// nothing in the FIFO to read. The reader then sleeps on, and the next valid
// event wakes it, only for the kernel to answer ENOSPC and throw that event away
// with the rest. The periodic read finds the flag within alsaReadPoll, so only
// an event that arrives in that window is still lost. The same wake-up serves to
// let SysEx that a sender left unfinished time out.
func (p *alsaPort) readLoop() {
	buf := make([]byte, alsaReadBuf)
	for {
		// An error here is a closed file, which the Read right below reports as
		// well, or a file that cannot have deadlines, which then waits unboundedly.
		_ = p.f.SetReadDeadline(time.Now().Add(alsaReadPoll))
		n, err := p.f.Read(buf)
		p.dropped.Add(uint64(p.sx.expire(time.Now())))
		switch {
		case err == nil:
		case errors.Is(err, os.ErrDeadlineExceeded):
			continue
		case errors.Is(err, os.ErrClosed):
			return
		case errors.Is(err, syscall.ENOSPC):
			// Our FIFO overflowed: the kernel threw its contents away and says so
			// once. The next read works. Whatever SysEx was in progress may have
			// lost a chunk now.
			p.dropped.Add(1 + uint64(p.sx.reset()))
			if now := time.Now(); p.rxWarnAt.IsZero() || now.Sub(p.rxWarnAt) >= alsaDropWarnEvery {
				p.rxWarnAt = now
				// This is also what a SysEx event of more than 55972 bytes sent to the
				// port as ONE event ends in (its sender is refused with ENOMEM): the
				// kernel's input FIFO holds at most 2000 cells, and one of exactly
				// 55945..55972 bytes needs all of them and is lost without its sender
				// being told. Such a message has to be sent in several events.
				slog.Warn("the ALSA sequencer's input queue of this port overflowed and the kernel discarded what was in it "+
					"(MIDI arrived faster than it was handed on; or a single SysEx event above 55972 bytes was sent, "+
					"which cannot be received at all and has to be split into several events)", "name", p.name)
			}
			continue
		default:
			select {
			case <-p.done:
				return // Close, not death
			default:
			}
			slog.Error("reading the ALSA sequencer failed; this port no longer works", "name", p.name, "err", err)
			p.die(fmt.Errorf("vport: reading the ALSA sequencer: %w", err))
			return
		}
		if err := alsaParseEvents(buf[:n], p.receive); err != nil {
			p.dropped.Add(1)
			slog.Warn("discarding a malformed read from the ALSA sequencer", "name", p.name, "err", err)
		}
	}
}

// receive handles one event. Anything without a MIDI form is skipped: the
// kernel also reports (un)subscriptions to the port in this stream, among other
// announcements, and those are neither data nor errors. SysEx goes through the
// reassembly of alsa_sysex.go and reaches the handler as whole messages; the
// rest is handed on as it is, and a message other than real-time ends the SysEx
// its sender had open. When deliver gives up on a piece (the handler is stuck),
// that loses a whole message and leaves no half-received one behind, so unlike
// an overflow of the kernel's FIFO it needs no reset of the reassembly.
func (p *alsaPort) receive(src alsaAddr, ev seqevent.Event) {
	if ev.Type == seqevent.SysEx {
		p.dropped.Add(uint64(p.sx.chunk(src, ev.SysEx, time.Now(), p.deliver)))
		p.reportSysExEvictions()
		return
	}
	b, err := seqevent.Decode(nil, ev)
	if err != nil || len(b) == 0 {
		return
	}
	if b[0] < 0xF8 {
		p.dropped.Add(uint64(p.sx.interrupt(src)))
	}
	p.deliver(b)
}

// reportSysExEvictions tells the log, at most once every alsaDropWarnEvery with
// how many there were, that SysEx being received was given up on to stay within
// the bound on what unfinished messages may hold (alsa_sysex.go). Every one is
// counted in RxDropped as well. Reader goroutine only.
func (p *alsaPort) reportSysExEvictions() {
	n, client := p.sx.takeEvicted()
	if n > 0 {
		p.sxEvicted += n
		p.sxEvictedC = client
	}
	if p.sxEvicted == 0 {
		return
	}
	now := time.Now()
	if !p.sxWarnAt.IsZero() && now.Sub(p.sxWarnAt) < alsaDropWarnEvery {
		return
	}
	slog.Warn("applications are sending this ALSA port more unfinished SysEx than it will hold in memory "+
		"(one client can look like 256 senders): dropped the oldest unfinished messages of the client that held the most",
		"name", p.name, "dropped", p.sxEvicted, "lastClient", p.sxEvictedC,
		"totalLimit", p.sx.totalMax, "clientLimit", p.sx.clientMax)
	p.sxEvicted = 0
	p.sxWarnAt = now
}

// deliver queues the bytes, and only if the queue is full waits a moment
// (back-pressure) before giving up on this piece. Only the reader calls it, so
// that it is the only producer of q.
func (p *alsaPort) deliver(b []byte) {
	if p.tryQueue(b) {
		return
	}
	t := time.NewTimer(200 * time.Millisecond)
	defer t.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			if p.tryQueue(b) {
				return
			}
		case <-t.C:
			p.dropped.Add(1)
			return
		case <-p.done:
			return
		}
	}
}

func (p *alsaPort) tryQueue(b []byte) bool {
	n := int64(len(b))
	if p.qBytes.Load()+n > p.qMax.Load() && p.qBytes.Load() > 0 {
		return false // a single piece is always taken when the queue is empty
	}
	select {
	case p.q <- b:
		p.qBytes.Add(n)
		return true
	default:
		return false
	}
}

func (p *alsaPort) deliverLoop() {
	for {
		select {
		case b := <-p.q:
			p.qBytes.Add(-int64(len(b)))
			if h := p.handler.Load(); h != nil {
				(*h)(b)
			} else {
				p.dropped.Add(1)
			}
		case <-p.done:
			return
		}
	}
}

// Close removes the port. Closing the descriptor is all it takes: the kernel
// deletes the client and its port, drops every connection to them and tells
// the other applications, and wakes the reader. An Emit that is waiting for a
// subscriber returns at once.
func (p *alsaPort) Close() error {
	p.b.forget(p)
	var err error
	p.once.Do(func() {
		close(p.done)
		err = p.f.Close()
		if total, reported := p.txDropped.Load(), p.txReported.Load(); total > reported {
			slog.Warn("closing an ALSA port that had events a subscriber could not take",
				"name", p.name, "dropped", total-reported, "droppedInTotal", total)
		}
	})
	return err
}

// The engine finds this by a type assertion, so a mistake in the methods would
// silently turn the recovery off; this makes it a compile error instead.
var _ interface {
	Done() <-chan struct{}
	Err() error
} = (*alsaPort)(nil)

// Done is closed when the port has died by itself: the reader gave up because
// the sequencer returned an error that is not a closed descriptor, which is
// what a sequencer that went away looks like from here. The engine then closes
// the port and creates it again. Close does not close Done, and Err says why.
func (p *alsaPort) Done() <-chan struct{} { return p.dead }

// Err is nil while the port is alive, and the reason once Done is closed.
func (p *alsaPort) Err() error {
	p.deadMu.Lock()
	defer p.deadMu.Unlock()
	return p.deadErr
}

func (p *alsaPort) die(err error) {
	p.deadOnce.Do(func() {
		p.deadMu.Lock()
		p.deadErr = err
		p.deadMu.Unlock()
		close(p.dead)
	})
}

// ListEndpoints returns every sequencer port that applications can connect to,
// as the kernel names them: a port that subscribers may read from is a source,
// one they may write to a destination (a duplex port is both). Like RtMidi it
// lists only ports of a MIDI kind and not those hidden from other clients, which
// leaves out the System client's timer and announcement ports.
func ListEndpoints() ([]Endpoint, error) {
	f, err := alsaOpen()
	if err != nil {
		return nil, fmt.Errorf("vport: %w", err)
	}
	defer f.Close()

	var sources, dests []Endpoint
	ci := alsaClientInfo{Client: -1}
	for {
		if err := alsaIoctl(f, alsaIoctlQueryNextClient, unsafe.Pointer(&ci)); err != nil {
			if errors.Is(err, syscall.ENOENT) {
				break // no client with a higher number
			}
			return nil, fmt.Errorf("vport: listing ALSA sequencer clients: %w", err)
		}
		client := alsaName(ci.Name)

		pi := alsaPortInfo{Addr: alsaAddr{Client: uint8(ci.Client), Port: 255}} // 255: "before port 0"
		for {
			if err := alsaIoctl(f, alsaIoctlQueryNextPort, unsafe.Pointer(&pi)); err != nil {
				if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENXIO) {
					break // no more ports, or the client left while we were looking
				}
				return nil, fmt.Errorf("vport: listing the ports of ALSA client %d: %w", ci.Client, err)
			}
			if pi.Capability&alsaCapNoExport != 0 || pi.Type&(alsaTypeMIDIGeneric|alsaTypeSynth|alsaTypeApplication) == 0 {
				continue
			}
			ep := Endpoint{
				Name:        alsaName(pi.Name),
				DisplayName: client + ":" + alsaName(pi.Name),
				UniqueID:    alsaEndpointID(pi.Addr.Client, pi.Addr.Port),
			}
			if pi.Capability&(alsaCapRead|alsaCapSubsRead) == alsaCapRead|alsaCapSubsRead {
				ep.Kind = "source"
				sources = append(sources, ep)
			}
			if pi.Capability&(alsaCapWrite|alsaCapSubsWrite) == alsaCapWrite|alsaCapSubsWrite {
				ep.Kind = "destination"
				dests = append(dests, ep)
			}
		}
	}
	return append(sources, dests...), nil
}
