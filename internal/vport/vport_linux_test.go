//go:build linux && (amd64 || arm64)

package vport

// These tests run against the real kernel: they need /dev/snd/seq (modprobe
// snd-seq; membership of the audio group). Without it they skip. Most of them
// look at the result from outside, the way other applications would, using
// /proc/asound/seq/clients, aconnect and aseqdump from alsa-utils, and a small
// libasound program (seqtool, built from the C source below) that sends to and
// listens on a port with libasound's own encoder and decoder. Anything that
// needs a tool skips if the tool is missing: apt install alsa-utils gcc
// libasound2-dev.

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"emmterm/internal/namematrix"
	"emmterm/internal/seqevent"
)

// ---- infrastructure ----------------------------------------------------------

func alsaRequireSequencer(t *testing.T) {
	t.Helper()
	f, err := alsaOpen()
	if err != nil {
		t.Skipf("no usable ALSA sequencer here: %v", err)
	}
	f.Close()
}

func alsaNewTestBackend(t *testing.T) Backend {
	t.Helper()
	alsaRequireSequencer(t)
	b, err := NewBackend("emmterm-vport-test")
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}

// alsaCreate makes a port and returns it as the concrete type, so tests can look at
// its address.
func alsaCreate(t *testing.T, b Backend, name string) *alsaPort {
	t.Helper()
	p, err := b.Create(name)
	if err != nil {
		t.Fatalf("Create(%q): %v", name, err)
	}
	t.Cleanup(func() { p.Close() })
	return p.(*alsaPort)
}

func (p *alsaPort) addr() string { return fmt.Sprintf("%d:%d", p.client, p.port) }

// alsaHang is the deadline for a wait that is only there to catch a hang: what is
// waited for takes milliseconds, or seconds on a machine that has been starved of
// CPU, and the wait is never meant to measure how long that is.
const alsaHang = 30 * time.Second

// alsaMidWindow tells a wait for the long window (alsaSysExPatience, 3 s) from the
// short one that is the design for live MIDI (alsaLivePatience, 250 ms) and from
// whatever a busy machine adds to either (measured: up to a second, under extreme
// starvation). An Emit that took longer than this has waited for the window.
const alsaMidWindow = alsaSysExPatience / 2

func alsaEventually(t *testing.T, what string, within time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// alsaSubscriberOf returns the client that is subscribed to receive from p and belongs
// to the process pid (or, if the kernel does not say whose a client is, has this name).
// It asks the kernel the way the pacer does, on the port's own descriptor.
func alsaSubscriberOf(p *alsaPort, pid int, name string) (client uint8, ok bool) {
	subs, _ := p.pace.q.subscriptions()
	for c := range subs {
		ci := alsaClientInfo{Client: int32(c)}
		if alsaIoctl(p.f, alsaIoctlGetClientInfo, unsafe.Pointer(&ci)) != nil {
			continue
		}
		if int(ci.Pid) == pid || alsaName(ci.Name) == name {
			return c, true
		}
	}
	return 0, false
}

// alsaSyncBuffer is a buffer that can be read while exec.Cmd is still copying a
// process's output into it.
type alsaSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *alsaSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *alsaSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// alsaProcClient is one client as the kernel lists it in /proc/asound/seq/clients.
type alsaProcClient struct {
	id    int
	name  []byte
	ports []alsaProcPort
}

type alsaProcPort struct {
	id   int
	name []byte
	caps string // the four letters, e.g. "RWe-"
}

var (
	alsaProcClientRE = regexp.MustCompile(`^Client\s+(\d+) : "(.*)" \[(User|Kernel)`)
	alsaProcPortRE   = regexp.MustCompile(`^  Port\s+(\d+) : "(.*)" \(([A-Za-z-]{4})\)`)
)

// alsaReadProc parses /proc/asound/seq/clients byte-exactly: names are whatever bytes
// the kernel prints, not decoded or quoted.
func alsaReadProc(t *testing.T) []alsaProcClient {
	t.Helper()
	raw, err := os.ReadFile("/proc/asound/seq/clients")
	if err != nil {
		t.Skipf("no /proc/asound/seq/clients: %v", err)
	}
	var out []alsaProcClient
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if m := alsaProcClientRE.FindSubmatch(line); m != nil {
			id, _ := strconv.Atoi(string(m[1]))
			out = append(out, alsaProcClient{id: id, name: m[2]})
		} else if m := alsaProcPortRE.FindSubmatch(line); m != nil && len(out) > 0 {
			id, _ := strconv.Atoi(string(m[1]))
			c := &out[len(out)-1]
			c.ports = append(c.ports, alsaProcPort{id: id, name: m[2], caps: string(m[3])})
		}
	}
	return out
}

func alsaProcHas(t *testing.T, clientID int) bool {
	t.Helper()
	for _, c := range alsaReadProc(t) {
		if c.id == clientID {
			return true
		}
	}
	return false
}

func alsaNeedTool(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s not installed", name)
	}
	return p
}

// alsaCollector is an OnReceive handler that keeps what it is given.
type alsaCollector struct {
	mu     sync.Mutex
	chunks [][]byte
}

func (c *alsaCollector) handler() func([]byte) {
	return func(b []byte) {
		c.mu.Lock()
		c.chunks = append(c.chunks, append([]byte(nil), b...))
		c.mu.Unlock()
	}
}

func (c *alsaCollector) all() (joined []byte, n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ch := range c.chunks {
		joined = append(joined, ch...)
	}
	return joined, len(c.chunks)
}

func (c *alsaCollector) waitBytes(t *testing.T, n int) []byte {
	t.Helper()
	var got []byte
	alsaEventually(t, fmt.Sprintf("%d received bytes", n), 10*time.Second, func() bool {
		got, _ = c.all()
		return len(got) >= n
	})
	return got
}

// ---- seqtool: the libasound side --------------------------------------------

// alsaSeqtoolC is a client built on libasound, so it shares no code with this
// package. "send ADDR CHUNK HEX..." connects to ADDR and sends each HEX argument
// as MIDI bytes through snd_midi_event_encode (CHUNK is the encoder's buffer, so
// a SysEx longer than it is cut into events); "senddirect" does the same
// without a subscription, addressing the destination directly. "recv ADDR COUNT
// MS [DELAY]" subscribes to ADDR, prints READY, then prints one line per event it
// receives (and waits DELAY milliseconds after each, like a slow application),
// up to COUNT or until MS milliseconds pass with nothing (with SEQTOOL_LATE_MS
// set it does not start reading until that many milliseconds after READY; SEQTOOL_IBUF,
// SEQTOOL_DELAY_US and SEQTOOL_BATCH_US make it a reader that takes few events per read(2), is
// slow per event, or polls, see below);
// "recvump ADDR MS [DELAY_US]" is a receiver that reads UMP; "hold ADDR SECONDS"
// subscribes and then never reads, like an application that has hung; "watch
// 0:1 COUNT MS" is what Chrome does, see below:
//
//	E <type> 0 <24 hex digits: the event's data union> | <MIDI bytes libasound decodes it to>
//	X <type> <length> <payload hex> | <MIDI bytes>
const alsaSeqtoolC = `
#include <alsa/asoundlib.h>
#include <poll.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

static int unhex(const char *s, unsigned char *out, size_t max) {
	size_t n = 0;
	while (s[0] && s[1]) {
		unsigned v;
		if (n >= max || sscanf(s, "%2x", &v) != 1) return -1;
		out[n++] = (unsigned char)v;
		s += 2;
	}
	return (int)n;
}
static void hex(const unsigned char *p, size_t n) { for (size_t i = 0; i < n; i++) printf("%02x", p[i]); }

int main(int argc, char **argv) {
	if (argc < 3) return 2;
	snd_seq_t *seq;
	if (snd_seq_open(&seq, "default", SND_SEQ_OPEN_DUPLEX, 0) < 0) { fprintf(stderr, "snd_seq_open failed\n"); return 2; }
	snd_seq_set_client_name(seq, "seqtool");
	int port = snd_seq_create_simple_port(seq, "seqtool",
		SND_SEQ_PORT_CAP_READ | SND_SEQ_PORT_CAP_WRITE | SND_SEQ_PORT_CAP_SUBS_READ | SND_SEQ_PORT_CAP_SUBS_WRITE,
		SND_SEQ_PORT_TYPE_MIDI_GENERIC | SND_SEQ_PORT_TYPE_APPLICATION);
	snd_seq_addr_t addr;
	if (port < 0 || snd_seq_parse_address(seq, &addr, argv[2]) < 0) { fprintf(stderr, "bad address\n"); return 2; }

	if (!strcmp(argv[1], "hold") && argc == 4) { /* subscribe and never read: an application that has stopped */
		if (snd_seq_connect_from(seq, port, addr.client, addr.port) < 0) return 2;
		printf("READY\n");
		fflush(stdout);
		sleep(atoi(argv[3]));
		return 0;
	}

	/* "watch 0:1 COUNT MS": what Chrome does. Subscribe to System:Announce and, when a client or port is
	 * announced, look up its names right then. Prints
	 *   C|N|P <event type> <client> <port> <client name hex> <port name hex> */
	if (!strcmp(argv[1], "watch") && argc == 5) {
		int count = atoi(argv[3]), idle = atoi(argv[4]);
		if (snd_seq_connect_from(seq, port, addr.client, addr.port) < 0) return 2;
		snd_seq_nonblock(seq, 1);
		struct pollfd pfd;
		snd_seq_poll_descriptors(seq, &pfd, 1, POLLIN);
		printf("READY\n");
		fflush(stdout);
		for (int got = 0; got < count;) {
			if (poll(&pfd, 1, idle) <= 0) break;
			snd_seq_event_t *ev;
			while (got < count && snd_seq_event_input(seq, &ev) >= 0) {
				if (ev->type != SND_SEQ_EVENT_CLIENT_START && ev->type != SND_SEQ_EVENT_CLIENT_CHANGE &&
				    ev->type != SND_SEQ_EVENT_PORT_START && ev->type != SND_SEQ_EVENT_PORT_CHANGE) continue;
				snd_seq_client_info_t *ci;
				snd_seq_port_info_t *pi;
				snd_seq_client_info_alloca(&ci);
				snd_seq_port_info_alloca(&pi);
				const char *cn = "", *pn = "";
				if (snd_seq_get_any_client_info(seq, ev->data.addr.client, ci) >= 0) cn = snd_seq_client_info_get_name(ci);
				if (ev->type >= SND_SEQ_EVENT_PORT_START &&
				    snd_seq_get_any_port_info(seq, ev->data.addr.client, ev->data.addr.port, pi) >= 0)
					pn = snd_seq_port_info_get_name(pi);
				printf("%u %d %d ", ev->type, ev->data.addr.client, ev->data.addr.port);
				if (cn[0]) hex((const unsigned char *)cn, strlen(cn)); else printf("-");
				printf(" ");
				if (pn[0]) hex((const unsigned char *)pn, strlen(pn)); else printf("-");
				printf("\n");
				fflush(stdout);
				got++;
			}
		}
		printf("DONE\n");
		return 0;
	}

#if SND_LIB_VERSION >= ((1 << 16) | (2 << 8) | 10) /* UMP came with alsa-lib 1.2.10 */
	/* "recvump ADDR IDLE_MS DELAY_US": a client that has declared a UMP MIDI version (PipeWire's bridge, JUCE 8,
	 * aseqdump -u), so that the kernel hands it SysEx as one UMP packet per 6 bytes. Prints, when nothing has come
	 * for IDLE_MS: UMP events=<packets> sysexbytes=<payload bytes in the sysex7 packets> overruns=<ENOSPCs> */
	if (!strcmp(argv[1], "recvump") && argc >= 4) {
		int idle = atoi(argv[3]), delay = argc > 4 ? atoi(argv[4]) : 0;
		if (snd_seq_set_client_midi_version(seq, SND_SEQ_CLIENT_UMP_MIDI_1_0) < 0) { fprintf(stderr, "no UMP\n"); return 77; }
		if (snd_seq_connect_from(seq, port, addr.client, addr.port) < 0) { fprintf(stderr, "connect failed\n"); return 2; }
		snd_seq_nonblock(seq, 1);
		struct pollfd pfd;
		snd_seq_poll_descriptors(seq, &pfd, 1, POLLIN);
		printf("READY\n");
		fflush(stdout);
		long events = 0, sysex = 0;
		int overruns = 0;
		for (;;) {
			if (poll(&pfd, 1, idle) <= 0) break;
			snd_seq_ump_event_t *ev;
			int r;
			while ((r = snd_seq_ump_event_input(seq, &ev)) >= 0) {
				if (ev->type >= 60 && ev->type <= 67) continue;
				events++;
				if (snd_seq_ev_is_ump(ev) && (ev->ump[0] >> 28) == 3) sysex += (ev->ump[0] >> 16) & 15;
				if (delay) usleep(delay);
			}
			if (r == -ENOSPC) overruns++;
		}
		printf("UMP events=%ld sysexbytes=%ld overruns=%d\nDONE\n", events, sysex, overruns);
		return 0;
	}
#endif

	if (!strcmp(argv[1], "recv") && argc >= 5) {
		int count = atoi(argv[3]), idle = atoi(argv[4]), delay = argc > 5 ? atoi(argv[5]) : 0;
		if (snd_seq_connect_from(seq, port, addr.client, addr.port) < 0) { fprintf(stderr, "connect failed\n"); return 2; }
		snd_midi_event_t *dec;
		snd_midi_event_new(1 << 16, &dec);
		snd_midi_event_no_status(dec, 1);
		/* SEQTOOL_IBUF: snd_seq_set_input_buffer_size, in bytes, which is how much one read(2) takes (448: 16 events), so
		 * that cells come back a few at a time. SEQTOOL_DELAY_US: microseconds per event. SEQTOOL_BATCH_US: a pause
		 * after every read, like an application that polls every so often. */
		if (getenv("SEQTOOL_IBUF")) snd_seq_set_input_buffer_size(seq, atoi(getenv("SEQTOOL_IBUF")));
		int delay_us = getenv("SEQTOOL_DELAY_US") ? atoi(getenv("SEQTOOL_DELAY_US")) : 0;
		int batch_us = getenv("SEQTOOL_BATCH_US") ? atoi(getenv("SEQTOOL_BATCH_US")) : 0;
		snd_seq_nonblock(seq, 1);
		struct pollfd pfd;
		snd_seq_poll_descriptors(seq, &pfd, 1, POLLIN);
		printf("READY\n");
		fflush(stdout);
		if (getenv("SEQTOOL_LATE_MS")) usleep(atoi(getenv("SEQTOOL_LATE_MS")) * 1000); /* an application that is busy for a while */
		static unsigned char out[1 << 17];
		for (int got = 0; got < count;) {
			if (poll(&pfd, 1, idle) <= 0) break;
			snd_seq_event_t *ev;
			int r;
			while (got < count && (r = snd_seq_event_input(seq, &ev)) >= 0) {
				if (ev->type >= 60 && ev->type <= 67) continue; /* announcements about connections */
				if ((ev->flags & SND_SEQ_EVENT_LENGTH_MASK) == SND_SEQ_EVENT_LENGTH_VARIABLE) {
					printf("X %u %u ", ev->type, ev->data.ext.len);
					hex(ev->data.ext.ptr, ev->data.ext.len);
				} else {
					printf("E %u 0 ", ev->type);
					hex((unsigned char *)&ev->data, 12);
				}
				long n = snd_midi_event_decode(dec, out, sizeof out, ev);
				printf(" | ");
				if (n > 0) hex(out, n);
				printf("\n");
				fflush(stdout);
				got++;
				if (delay) usleep(delay * 1000); /* a slow application */
				if (delay_us) usleep(delay_us);
			}
			if (batch_us) usleep(batch_us);
			if (r == -ENOSPC) { printf("OVERRUN\n"); fflush(stdout); }
		}
		printf("DONE\n");
		return 0;
	}

	if ((!strcmp(argv[1], "send") || !strcmp(argv[1], "senddirect")) && argc >= 5) {
		int direct = !strcmp(argv[1], "senddirect");
		if (!direct && snd_seq_connect_to(seq, port, addr.client, addr.port) < 0) { fprintf(stderr, "connect failed\n"); return 2; }
		snd_midi_event_t *enc;
		snd_midi_event_new(atoi(argv[3]), &enc);
		static unsigned char in[1 << 17];
		for (int i = 4; i < argc; i++) {
			int n = unhex(argv[i], in, sizeof in);
			if (n < 0) return 2;
			for (int pos = 0; pos < n;) {
				snd_seq_event_t ev;
				snd_seq_ev_clear(&ev);
				snd_seq_ev_set_source(&ev, port);
				if (direct) snd_seq_ev_set_dest(&ev, addr.client, addr.port); else snd_seq_ev_set_subs(&ev);
				snd_seq_ev_set_direct(&ev);
				long used = snd_midi_event_encode(enc, in + pos, n - pos, &ev);
				if (used < 0) return 2;
				pos += used;
				if (ev.type == SND_SEQ_EVENT_NONE) continue;
				int r = snd_seq_event_output_direct(seq, &ev);
				if (r < 0) { fprintf(stderr, "output failed: %s\n", snd_strerror(r)); return 3; }
			}
		}
		printf("SENT\n");
		return 0;
	}
	return 2;
}
`

var (
	alsaSeqtoolOnce sync.Once
	alsaSeqtoolBin  string
	alsaSeqtoolErr  error
)

// alsaSeqtool builds the C helper once per test run, or skips the test.
func alsaSeqtool(t *testing.T) string {
	t.Helper()
	alsaSeqtoolOnce.Do(func() {
		gcc, err := exec.LookPath("gcc")
		if err != nil {
			alsaSeqtoolErr = errors.New("gcc not installed")
			return
		}
		dir, err := os.MkdirTemp("", "seqtool")
		if err != nil {
			alsaSeqtoolErr = err
			return
		}
		src := filepath.Join(dir, "seqtool.c")
		if err := os.WriteFile(src, []byte(alsaSeqtoolC), 0o644); err != nil {
			alsaSeqtoolErr = err
			return
		}
		alsaSeqtoolBin = filepath.Join(dir, "seqtool")
		if out, err := exec.Command(gcc, "-O1", "-Wall", "-o", alsaSeqtoolBin, src, "-lasound").CombinedOutput(); err != nil {
			if bytes.Contains(out, []byte("alsa/asoundlib.h")) || bytes.Contains(out, []byte("-lasound")) {
				alsaSeqtoolErr = errors.New("libasound development files not installed")
			} else {
				alsaSeqtoolErr = fmt.Errorf("building seqtool: %v\n%s", err, out)
			}
		}
	})
	if alsaSeqtoolErr != nil {
		t.Skip(alsaSeqtoolErr)
	}
	return alsaSeqtoolBin
}

// alsaSend runs seqtool to send hex strings (MIDI bytes) to addr as an application would.
func alsaSend(t *testing.T, mode, addr string, chunk int, hexes ...string) {
	t.Helper()
	args := []string{mode, addr, strconv.Itoa(chunk)}
	for _, h := range hexes {
		args = append(args, strings.ReplaceAll(h, " ", ""))
	}
	out, err := exec.Command(alsaSeqtool(t), args...).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "SENT") {
		t.Fatalf("seqtool %s %s: %v\n%s", mode, addr, err, out)
	}
}

// alsaRecvLine is one event as an independent libasound client received it.
type alsaRecvLine struct {
	kind    byte // 'E' fixed, 'X' variable
	typ     int
	payload []byte // the data union (E) or the SysEx bytes (X)
	decoded []byte // what libasound's own decoder makes of it
}

// alsaReceiver collects seqtool's output as it arrives. It has to be read while the
// test is still sending: a listener whose stdout pipe is full stops reading the
// sequencer, and the test would be measuring that instead of the port.
type alsaReceiver struct {
	cmd  *exec.Cmd
	done chan struct{} // closed when seqtool has finished or its output has ended

	mu      sync.Mutex
	evs     []alsaRecvLine
	overrun bool
	bad     string // a line that could not be parsed
}

// alsaListen starts seqtool subscribed to addr and returns once it is connected. The
// listener's input FIFO is the default one of 200 cells, which is what most
// applications have.
func alsaListen(t *testing.T, addr string, count int) *alsaReceiver {
	return alsaListenSlowly(t, addr, count, 0)
}

// alsaListenSlowly is listen with a pause after every event, and optionally
// environment variables for seqtool (SEQTOOL_LATE_MS=400).
func alsaListenSlowly(t *testing.T, addr string, count int, delayMs int, env ...string) *alsaReceiver {
	t.Helper()
	// It gives up when nothing has come for 8 s: longer than the 3 s that a port
	// waits for a hung application before it carries on.
	cmd := exec.Command(alsaSeqtool(t), "recv", addr, strconv.Itoa(count), "8000", strconv.Itoa(delayMs))
	cmd.Env = append(os.Environ(), env...)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	out := bufio.NewReaderSize(pipe, 1<<20)
	if line, err := out.ReadString('\n'); err != nil || strings.TrimSpace(line) != "READY" {
		t.Fatalf("seqtool recv did not become ready: %q %v", line, err)
	}
	r := &alsaReceiver{cmd: cmd, done: make(chan struct{})}
	go func() {
		defer close(r.done)
		for {
			line, err := out.ReadString('\n')
			line = strings.TrimSpace(line)
			r.mu.Lock()
			switch {
			case line == "DONE":
				r.mu.Unlock()
				return
			case line == "OVERRUN":
				r.overrun = true
			case line != "":
				l, perr := alsaParseRecvLine(line)
				if perr != nil {
					r.bad = perr.Error()
				} else {
					r.evs = append(r.evs, l)
				}
			}
			r.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	return r
}

func alsaParseRecvLine(line string) (l alsaRecvLine, err error) {
	head, dec, _ := strings.Cut(line, " | ")
	f := strings.Fields(head)
	if len(f) < 3 || (f[0] != "E" && f[0] != "X") {
		return l, fmt.Errorf("unexpected line %q", line)
	}
	l.kind = f[0][0]
	if l.typ, err = strconv.Atoi(f[1]); err != nil {
		return l, err
	}
	if len(f) > 3 {
		if l.payload, err = hex.DecodeString(f[3]); err != nil {
			return l, err
		}
	}
	l.decoded, err = hex.DecodeString(dec)
	return l, err
}

// events waits until seqtool is done and returns what it saw.
func (r *alsaReceiver) events(t *testing.T) (evs []alsaRecvLine, overrun bool) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(60 * time.Second):
		t.Fatal("seqtool recv did not finish")
	}
	r.cmd.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.bad != "" {
		t.Fatalf("seqtool output: %s", r.bad)
	}
	return r.evs, r.overrun
}

func alsaJoinDecoded(evs []alsaRecvLine) []byte {
	var b []byte
	for _, e := range evs {
		b = append(b, e.decoded...)
	}
	return b
}

// alsaHexs reads a literal like "90 3c 64".
func alsaHexs(s string) []byte {
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		panic(err)
	}
	return b
}

// ---- names -------------------------------------------------------------------

var (
	alsaAconnectClientRE = regexp.MustCompile(`^client (\d+): '(.*)' \[type=(user|kernel)`)
	alsaAconnectPortRE   = regexp.MustCompile(`^\s+(\d+) '(.*)'$`)
)

// TestNamesAreVerbatim is the point of the backend: whatever the matrix holds,
// the kernel's own listing, aconnect's and ours must carry it byte for byte, for
// the client and for the port.
func TestAlsaNamesAreVerbatim(t *testing.T) {
	b := alsaNewTestBackend(t)
	before := map[string]int{}
	for _, c := range alsaReadProc(t) {
		before[string(c.name)]++
	}

	ports := map[string]*alsaPort{}
	for _, n := range namematrix.Names {
		p := alsaCreate(t, b, n)
		if p.Name() != n {
			t.Errorf("Port.Name() = %q, want %q", p.Name(), n)
		}
		ports[n] = p
	}

	// 1. The kernel's listing: exactly one new client of that name, with exactly
	// one port, of that name.
	proc := alsaReadProc(t)
	for _, n := range namematrix.Names {
		var found []alsaProcClient
		for _, c := range proc {
			if string(c.name) == n {
				found = append(found, c)
			}
		}
		if len(found) != before[n]+1 {
			t.Errorf("/proc/asound/seq/clients lists %d clients named %q (% x), want %d", len(found), n, n, before[n]+1)
		}
		for _, c := range found {
			if c.id != int(ports[n].client) {
				continue
			}
			if len(c.ports) != 1 || string(c.ports[0].name) != n {
				t.Errorf("client %q has ports %+v, want one port with the same name", n, c.ports)
			}
		}
	}

	// 2. aconnect: its client line is the name as is, its port line pads the name
	// to 16 columns.
	if aconnect, err := exec.LookPath("aconnect"); err != nil {
		t.Log("aconnect not installed: skipping that comparison")
	} else {
		out, err := exec.Command(aconnect, "-l").Output()
		if err != nil {
			t.Fatal(err)
		}
		clientName := map[int]string{}
		portName := map[int]string{}
		cur := -1
		for _, line := range strings.Split(string(out), "\n") {
			if m := alsaAconnectClientRE.FindStringSubmatch(line); m != nil {
				cur, _ = strconv.Atoi(m[1])
				clientName[cur] = m[2]
			} else if m := alsaAconnectPortRE.FindStringSubmatch(line); m != nil && cur >= 0 {
				if m[1] == "0" {
					portName[cur] = m[2]
				}
			}
		}
		for _, n := range namematrix.Names {
			id := int(ports[n].client)
			if clientName[id] != n {
				t.Errorf("aconnect -l shows client %d as %q (% x), want %q (% x)", id, clientName[id], clientName[id], n, n)
			}
			padded := n + strings.Repeat(" ", max(0, 16-len(n)))
			if portName[id] != padded {
				t.Errorf("aconnect -l shows the port of client %d as %q (% x), want %q", id, portName[id], portName[id], padded)
			}
		}
	}

	// 3. Our own listing.
	eps, err := ListEndpoints()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range namematrix.Names {
		var src, dst int
		for _, e := range eps {
			if e.Name != n {
				continue
			}
			p := ports[n]
			if e.UniqueID == alsaEndpointID(p.client, p.port) {
				if e.DisplayName != n+":"+n {
					t.Errorf("%s %q: display name %q, want %q", e.Kind, n, e.DisplayName, n+":"+n)
				}
				if st := p.Stats(); st.SourceUID != e.UniqueID || st.DestinationUID != e.UniqueID {
					t.Errorf("Stats() ids %d/%d differ from the listed id %d", st.SourceUID, st.DestinationUID, e.UniqueID)
				}
			}
			switch e.Kind {
			case "source":
				src++
			case "destination":
				dst++
			}
		}
		if src != before[n]+1 || dst != before[n]+1 {
			t.Errorf("ListEndpoints reports %d sources and %d destinations named %q (% x), want %d of each",
				src, dst, n, n, before[n]+1)
		}
	}
}

func TestAlsaNamesOfTheWrongKind(t *testing.T) {
	b := alsaNewTestBackend(t)
	nBefore := len(alsaReadProc(t))
	for _, bad := range []string{"", "nul\x00byte", "bad\xffutf8", strings.Repeat("x", 64), strings.Repeat("\xc3\xa9", 32)} {
		if _, err := b.Create(bad); err == nil {
			t.Errorf("Create(%q) succeeded, want an error", bad)
		}
	}
	// The 64-byte refusals must say so, rather than cut the name.
	_, err := b.Create(strings.Repeat("x", 64))
	if err == nil || !strings.Contains(err.Error(), "63") {
		t.Errorf("a 64-byte name: error %v does not name the 63 byte limit", err)
	}
	if got := len(alsaReadProc(t)); got != nBefore {
		t.Errorf("failed Creates left %d clients behind", got-nBefore)
	}
	// 63 bytes of 2-byte characters is the longest name that works, and it must be intact.
	long := strings.Repeat("\xc3\xa9", 31) + "a"
	p := alsaCreate(t, b, long)
	for _, c := range alsaReadProc(t) {
		if c.id == int(p.client) && string(c.name) != long {
			t.Errorf("63-byte name came back as % x", c.name)
		}
	}
}

func TestAlsaDuplicateName(t *testing.T) {
	b := alsaNewTestBackend(t)
	first := alsaCreate(t, b, "Twice")
	if _, err := b.Create("Twice"); !errors.Is(err, ErrDuplicate) {
		t.Errorf("second Create(\"Twice\") = %v, want ErrDuplicate", err)
	}
	// After the first is closed the name is free again, and it is a new client.
	first.Close()
	again := alsaCreate(t, b, "Twice")
	if again.client == first.client && alsaProcHas(t, int(first.client)) == false {
		t.Error("the re-created port is not listed")
	}
}

// ---- lifetime ----------------------------------------------------------------

func TestAlsaCloseRemovesTheClient(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Short Lived")
	id := int(p.client)
	if !alsaProcHas(t, id) {
		t.Fatalf("client %d is not listed while the port is open", id)
	}
	if err := p.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	// close(2) does not return before the kernel has released the client.
	if alsaProcHas(t, id) {
		t.Errorf("client %d still listed after Close", id)
	}
	if err := p.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if err := p.Emit([]byte{0x90, 0x40, 0x7f}); !errors.Is(err, errAlsaClosed) {
		t.Errorf("Emit on a closed port: %v, want errAlsaClosed", err)
	}
	eps, _ := ListEndpoints()
	for _, e := range eps {
		if e.Name == "Short Lived" {
			t.Errorf("%s %q still listed after Close", e.Kind, e.Name)
		}
	}
}

func TestAlsaBackendCloseRemovesEveryPort(t *testing.T) {
	alsaRequireSequencer(t)
	b, err := NewBackend("x")
	if err != nil {
		t.Fatal(err)
	}
	var ids []int
	for _, n := range []string{"One", "Two", "Three"} {
		p, err := b.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, int(p.(*alsaPort).client))
	}
	b.Close()
	for _, id := range ids {
		if alsaProcHas(t, id) {
			t.Errorf("client %d survived Backend.Close", id)
		}
	}
	if _, err := b.Create("Late"); err == nil {
		t.Error("Create after Backend.Close succeeded")
	}
}

// The kernel, not this program, cleans up when the process dies: a daemon that is
// killed must not leave ports behind for other applications to find.
func TestAlsaKillingTheProcessRemovesTheClient(t *testing.T) {
	alsaRequireSequencer(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestAlsaHelperHoldPort$")
	cmd.Env = append(os.Environ(), "EMMTERM_VPORT_HELPER=Orphan Candidate")
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	line, err := bufio.NewReader(pipe).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "CLIENT ") {
		t.Fatalf("helper did not report its client: %q %v", line, err)
	}
	id, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "CLIENT ")))
	if !alsaProcHas(t, id) {
		t.Fatalf("helper's client %d is not listed", id)
	}
	cmd.Process.Signal(syscall.SIGKILL)
	cmd.Wait()
	alsaEventually(t, "the kernel to remove the killed process's client", 5*time.Second, func() bool { return !alsaProcHas(t, id) })
}

// TestAlsaHelperHoldPort is the child of the test above; on its own it does nothing.
func TestAlsaHelperHoldPort(t *testing.T) {
	name := os.Getenv("EMMTERM_VPORT_HELPER")
	if name == "" {
		t.Skip("helper for TestAlsaKillingTheProcessRemovesTheClient")
	}
	b, err := NewBackend("helper")
	if err != nil {
		t.Fatal(err)
	}
	p, err := b.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("CLIENT %d\n", p.(*alsaPort).client)
	select {} // until killed
}

func TestAlsaTwoPortsAtOnce(t *testing.T) {
	b := alsaNewTestBackend(t)
	a := alsaCreate(t, b, "Port A")
	c := alsaCreate(t, b, "Port C")
	if a.client == c.client {
		t.Fatal("two ports share a client")
	}
	var ra, rc alsaCollector
	a.OnReceive(ra.handler())
	c.OnReceive(rc.handler())

	// Each listener hears only its own port...
	la, lc := alsaListen(t, a.addr(), 1), alsaListen(t, c.addr(), 2)
	if err := a.Emit(alsaHexs("90 3c 64")); err != nil {
		t.Fatal(err)
	}
	if err := c.Emit(alsaHexs("80 3c 00 b0 07 7f")); err != nil {
		t.Fatal(err)
	}
	evA, _ := la.events(t)
	evC, _ := lc.events(t)
	if got := alsaJoinDecoded(evA); !bytes.Equal(got, alsaHexs("90 3c 64")) {
		t.Errorf("port A's listener heard % x", got)
	}
	if got := alsaJoinDecoded(evC); !bytes.Equal(got, alsaHexs("80 3c 00 b0 07 7f")) {
		t.Errorf("port C's listener heard % x", got)
	}

	// ...and each port hears only what is sent to it.
	alsaSend(t, "senddirect", a.addr(), 256, "b1 01 02")
	alsaSend(t, "senddirect", c.addr(), 256, "c2 05")
	if got := ra.waitBytes(t, 3); !bytes.Equal(got, alsaHexs("b1 01 02")) {
		t.Errorf("port A received % x", got)
	}
	if got := rc.waitBytes(t, 2); !bytes.Equal(got, alsaHexs("c2 05")) {
		t.Errorf("port C received % x", got)
	}
	time.Sleep(100 * time.Millisecond)
	if got, _ := ra.all(); len(got) != 3 {
		t.Errorf("port A received extra bytes: % x", got)
	}
}

// ---- how other applications discover the port -------------------------------

// Chrome reads a port's names when the kernel announces the port (PORT_START),
// ignores the announcement of the client, and never looks again, so by the time
// the port appears the client must already carry its final name, and nothing may
// be renamed afterwards. This watches System:Announce the way Chrome does. A
// watcher that is slower than the creation sees final names whatever the order,
// so the order of the announcements is checked as well: the client appears, is
// renamed (CLIENT_CHANGE), and only then does the port appear, and nothing
// changes after that.
func TestAlsaNamesAreFinalWhenThePortIsAnnounced(t *testing.T) {
	b := alsaNewTestBackend(t)
	cmd := exec.Command(alsaSeqtool(t), "watch", "0:1", strconv.Itoa(4*len(namematrix.Names)+100), "400")
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	rd := bufio.NewReaderSize(pipe, 1<<20)
	if line, err := rd.ReadString('\n'); err != nil || strings.TrimSpace(line) != "READY" {
		t.Fatalf("watcher not ready: %q %v", line, err)
	}

	ports := map[int]string{} // client id -> name
	for _, n := range namematrix.Names {
		ports[int(alsaCreate(t, b, n).client)] = n
	}

	order := map[int][]int{} // client id -> announcement types in the order they came
	type seen struct{ client, port []byte }
	atStart := map[int]seen{}
	for {
		line, err := rd.ReadString('\n')
		if f := strings.Fields(line); len(f) == 5 {
			typ, _ := strconv.Atoi(f[0])
			client, _ := strconv.Atoi(f[1])
			if _, ours := ports[client]; ours {
				order[client] = append(order[client], typ)
				if typ == 63 { // PORT_START
					cn, _ := hex.DecodeString(f[3])
					pn, _ := hex.DecodeString(f[4])
					atStart[client] = seen{cn, pn}
				}
			}
		}
		if err != nil || strings.TrimSpace(line) == "DONE" {
			break
		}
	}
	for client, want := range ports {
		// 60 CLIENT_START, 62 CLIENT_CHANGE (the name), 63 PORT_START; no 65 PORT_CHANGE.
		if got := order[client]; !reflect.DeepEqual(got, []int{60, 62, 63}) {
			t.Errorf("%q: announcements came as %v, want [60 62 63]", want, got)
		}
		got, ok := atStart[client]
		if !ok {
			continue
		}
		if string(got.client) != want || string(got.port) != want {
			t.Errorf("at PORT_START the client is %q and the port %q (% x / % x), want both %q",
				got.client, got.port, got.client, got.port, want)
		}
	}
}

// alsaRawPort makes a client with one port of any capabilities and type, for ports
// the backend itself would never create.
func alsaRawPort(t *testing.T, client, port string, caps, typ uint32) (clientID int) {
	t.Helper()
	f, err := alsaOpen()
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { f.Close() })
	var id int32
	if err := alsaIoctl(f, alsaIoctlClientID, unsafe.Pointer(&id)); err != nil {
		t.Fatal(err)
	}
	ci := alsaClientInfo{Client: id}
	if err := alsaIoctl(f, alsaIoctlGetClientInfo, unsafe.Pointer(&ci)); err != nil {
		t.Fatal(err)
	}
	alsaSetName(&ci.Name, client)
	if err := alsaIoctl(f, alsaIoctlSetClientInfo, unsafe.Pointer(&ci)); err != nil {
		t.Fatal(err)
	}
	pi := alsaPortInfo{Addr: alsaAddr{Client: uint8(id)}, Capability: caps, Type: typ}
	alsaSetName(&pi.Name, port)
	if err := alsaIoctl(f, alsaIoctlCreatePort, unsafe.Pointer(&pi)); err != nil {
		t.Fatal(err)
	}
	return int(id)
}

func TestAlsaListEndpoints(t *testing.T) {
	alsaRequireSequencer(t)
	const (
		rw   = alsaCapRead | alsaCapSubsRead | alsaCapWrite | alsaCapSubsWrite
		midi = alsaTypeMIDIGeneric
	)
	cases := []struct {
		name        string
		caps, typ   uint32
		src, dst    bool
		explanation string
	}{
		{"Duplex", rw, midi, true, true, "a port that can be both read and written is listed as both"},
		{"Out Only", alsaCapRead | alsaCapSubsRead, midi, true, false, "readable by subscribers is a source"},
		{"In Only", alsaCapWrite | alsaCapSubsWrite, midi, false, true, "writable by subscribers is a destination"},
		{"Not Subscribable", alsaCapRead | alsaCapWrite, midi, false, false, "without the SUBS bits others cannot connect (System:Timer is like this)"},
		{"Hidden", rw | alsaCapNoExport, midi, false, false, "NO_EXPORT ports are for their owner alone"},
		{"No Type", rw, 0, false, false, "a port that is not of a MIDI kind is not a MIDI port"},
		{"Synth", rw, alsaTypeSynth, true, true, "synthesizer ports count"},
		{"Application", rw, alsaTypeApplication, true, true, "application ports count"},
	}
	ids := map[string]int{}
	for _, c := range cases {
		ids[c.name] = alsaRawPort(t, "List Client "+c.name, c.name, c.caps, c.typ)
	}
	eps, err := ListEndpoints()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		var src, dst int
		for _, e := range eps {
			if e.Name != c.name {
				continue
			}
			want := "List Client " + c.name + ":" + c.name
			if e.DisplayName != want {
				t.Errorf("%s: display name %q, want %q", c.name, e.DisplayName, want)
			}
			if e.UniqueID != int32(ids[c.name])<<8 {
				t.Errorf("%s: id %d, want client %d port 0 = %d", c.name, e.UniqueID, ids[c.name], int32(ids[c.name])<<8)
			}
			switch e.Kind {
			case "source":
				src++
			case "destination":
				dst++
			default:
				t.Errorf("%s: kind %q", c.name, e.Kind)
			}
		}
		if (src == 1) != c.src || (dst == 1) != c.dst || src > 1 || dst > 1 {
			t.Errorf("%s: listed as %d sources and %d destinations; %s", c.name, src, dst, c.explanation)
		}
	}
	for _, e := range eps {
		if strings.HasPrefix(e.DisplayName, "System:") {
			t.Errorf("the System client's %s port %q is listed; it is not a MIDI port", e.Kind, e.Name)
		}
	}
	// Sources first, then destinations, as the macOS listing does.
	sawDest := false
	for _, e := range eps {
		if e.Kind == "destination" {
			sawDest = true
		} else if sawDest {
			t.Errorf("source %q listed after a destination", e.Name)
		}
	}
}

// ---- the receive side under stress -------------------------------------------

// Connecting to and disconnecting from a port makes the kernel put announcements
// into the port's own read stream. They are not MIDI and must not reach the
// handler, nor count as drops.
func TestAlsaSubscriptionNoiseIsIgnored(t *testing.T) {
	alsaNeedTool(t, "aconnect")
	b := alsaNewTestBackend(t)
	peer := alsaCreate(t, b, "Noise Peer")

	// Proof that there is noise to ignore: a port nobody reads through our loop.
	probe, err := alsaNewPort("Noise Probe")
	if err != nil {
		t.Fatal(err)
	}
	defer probe.f.Close()
	connect := func(a, b string, disconnect bool) {
		args := []string{a, b}
		if disconnect {
			args = []string{"-d", a, b}
		}
		if out, err := exec.Command("aconnect", args...).CombinedOutput(); err != nil {
			t.Fatalf("aconnect %v: %v\n%s", args, err, out)
		}
	}
	connect(peer.addr(), probe.addr(), false)
	connect(peer.addr(), probe.addr(), true)
	buf := make([]byte, alsaReadBuf)
	var types []seqevent.Type
	probe.f.SetReadDeadline(time.Now().Add(2 * time.Second))
	for len(types) < 2 {
		n, err := probe.f.Read(buf)
		if err != nil {
			t.Fatalf("the probe port received %v and then: %v", types, err)
		}
		alsaParseEvents(buf[:n], func(_ alsaAddr, e seqevent.Event) { types = append(types, e.Type) })
	}
	if types[0] != 66 || types[1] != 67 {
		t.Fatalf("the probe saw event types %v, want 66 (port subscribed) and 67 (unsubscribed)", types)
	}

	// The same through a real port: nothing arrives, nothing is counted, and
	// real data after the noise still gets through.
	p := alsaCreate(t, b, "Noise Target")
	var c alsaCollector
	p.OnReceive(c.handler())
	connect(peer.addr(), p.addr(), false)
	connect(peer.addr(), p.addr(), true)
	connect(p.addr(), peer.addr(), false) // and with our port as the sender
	connect(p.addr(), peer.addr(), true)
	time.Sleep(100 * time.Millisecond)
	alsaSend(t, "senddirect", p.addr(), 256, "90 3c 64")
	if got := c.waitBytes(t, 3); !bytes.Equal(got, alsaHexs("90 3c 64")) {
		t.Errorf("received % x, want 90 3c 64", got)
	}
	if d := p.Stats().RxDropped; d != 0 {
		t.Errorf("RxDropped = %d after subscription noise", d)
	}
}

// A handler that does not return must not wedge the port: the reader gives up on
// chunks after a grace period, counts them, and carries on; once the handler
// works again, so does the port. A flood also overflows the kernel's FIFO, which
// the reader has to survive (ENOSPC).
func TestAlsaReceiveWithAHandlerThatBlocks(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Blocked Handler")
	release := make(chan struct{})
	p.OnReceive(func([]byte) { <-release })

	// 20000 note ons in one go: far more than the 8192-chunk queue and the
	// kernel's 2000-cell FIFO can hold while nobody takes anything out.
	flood := strings.Repeat("903c64", 20000)
	// The sender is told EAGAIN once our FIFO is full and gives up: that is the
	// overflow this test is after, not a failure of the test.
	exec.Command(alsaSeqtool(t), "senddirect", p.addr(), "256", flood).Run()
	alsaEventually(t, "the reader to give up on chunks it cannot hand over", 10*time.Second, func() bool {
		return p.Stats().RxDropped > 0
	})

	close(release)
	// Let the backlog drain, then show the port works as before.
	time.Sleep(300 * time.Millisecond)
	var c alsaCollector
	p.OnReceive(c.handler())
	alsaSend(t, "senddirect", p.addr(), 256, "b0 07 7f")
	alsaEventually(t, "the port to receive again", 10*time.Second, func() bool {
		got, _ := c.all()
		return bytes.HasSuffix(got, alsaHexs("b0 07 7f"))
	})
	t.Logf("RxDropped after the flood: %d", p.Stats().RxDropped)
}

func TestAlsaReceiveBeforeOnReceiveIsCounted(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "No Handler Yet")
	alsaSend(t, "senddirect", p.addr(), 256, "90 3c 64", "80 3c 00")
	alsaEventually(t, "both events to be counted as dropped", 5*time.Second, func() bool { return p.Stats().RxDropped == 2 })

	var c alsaCollector
	p.OnReceive(c.handler())
	alsaSend(t, "senddirect", p.addr(), 256, "90 3c 64")
	c.waitBytes(t, 3)
	p.OnReceive(nil) // taking the handler away discards again
	alsaSend(t, "senddirect", p.addr(), 256, "90 3c 64")
	alsaEventually(t, "the third event to be counted as dropped", 5*time.Second, func() bool { return p.Stats().RxDropped == 3 })
}

// Running out of the kernel's 64 user clients is an error, not a hang. It takes
// every free client for a moment, which other applications on the machine would
// notice, so it only runs when asked for.
func TestAlsaClientExhaustionIsAnError(t *testing.T) {
	if os.Getenv("EMMTERM_VPORT_EXHAUST") == "" {
		t.Skip("set EMMTERM_VPORT_EXHAUST=1 to use up all 64 ALSA user clients for a moment")
	}
	b := alsaNewTestBackend(t)
	var made int
	var lastErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			p, err := b.Create(fmt.Sprintf("Exhaust %d", i))
			if err != nil {
				lastErr = err
				return
			}
			t.Cleanup(func() { p.Close() })
			made++
		}
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("Create hangs when the clients are used up")
	}
	if lastErr == nil {
		t.Fatalf("created %d ports without an error", made)
	}
	if !strings.Contains(lastErr.Error(), "64") {
		t.Errorf("the error does not explain the limit: %v", lastErr)
	}
	t.Logf("%d ports, then: %v", made, lastErr)
}

// ---- the error path ----------------------------------------------------------

func TestAlsaOpenErrorsSayWhatToDo(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want []string
	}{
		{"no device node", &fs.PathError{Op: "open", Path: alsaDevicePath, Err: syscall.ENOENT}, []string{"modprobe snd-seq"}},
		{"no permission", &fs.PathError{Op: "open", Path: alsaDevicePath, Err: syscall.EACCES}, []string{"usermod -aG audio"}},
		{"no sequencer driver", &fs.PathError{Op: "open", Path: alsaDevicePath, Err: syscall.ENODEV}, []string{"snd-seq", "CONFIG_SND_SEQUENCER"}},
		{"no sound core", &fs.PathError{Op: "open", Path: alsaDevicePath, Err: syscall.ENXIO}, []string{"sound support"}},
		{"all clients taken", &fs.PathError{Op: "open", Path: alsaDevicePath, Err: syscall.ENOMEM}, []string{"64"}},
		{"anything else", &fs.PathError{Op: "open", Path: alsaDevicePath, Err: syscall.EBUSY}, []string{alsaDevicePath}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := alsaOpenError(tt.err)
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("%q does not mention %q", err, w)
				}
			}
			if !errors.Is(err, errors.Unwrap(tt.err)) {
				t.Errorf("the errno is lost: %v", err)
			}
		})
	}
}

// Run as a user that is not in the audio group, this is the real permission
// failure of a first-time Linux user.
func TestAlsaNewBackendFailsEarlyWithAdvice(t *testing.T) {
	f, err := os.OpenFile(alsaDevicePath, os.O_RDWR, 0)
	if err == nil {
		f.Close()
		t.Skip("this user can open the sequencer; run as one that cannot to see the permission error")
	}
	_, err = NewBackend("x")
	if err == nil {
		t.Fatal("NewBackend succeeded although the device cannot be opened")
	}
	t.Logf("NewBackend: %v", err)
	if errors.Is(err, fs.ErrPermission) && !strings.Contains(err.Error(), "usermod -aG audio") {
		t.Errorf("a permission failure without the advice: %v", err)
	}
}

// ---- MIDI from the port to applications (Emit) -------------------------------

// every message type the engine can be asked to send, written out with explicit
// status bytes so that what libasound decodes must equal it exactly.
var alsaEmitMessages = []struct {
	name string
	hex  string
	typ  seqevent.Type // the event type the kernel must deliver
}{
	{"note on", "90 3c 64", seqevent.NoteOn},
	{"note on, channel 16, top values", "9f 7f 7f", seqevent.NoteOn},
	{"note on velocity 0 is not turned into note off", "90 3c 00", seqevent.NoteOn},
	{"note off", "80 3c 40", seqevent.NoteOff},
	{"polyphonic aftertouch", "a3 3c 55", seqevent.KeyPress},
	{"control change", "b2 07 64", seqevent.Controller},
	{"control change, top values", "bf 7f 7f", seqevent.Controller},
	{"program change", "c4 2a", seqevent.PgmChange},
	{"channel aftertouch", "d1 66", seqevent.ChanPress},
	{"pitch bend centre", "e0 00 40", seqevent.PitchBend},
	{"pitch bend minimum", "e0 00 00", seqevent.PitchBend},
	{"pitch bend maximum", "e0 7f 7f", seqevent.PitchBend},
	{"pitch bend, channel 8, one above centre", "e7 01 40", seqevent.PitchBend},
	{"pitch bend, one below centre", "e0 7f 3f", seqevent.PitchBend},
	{"quarter frame", "f1 25", seqevent.QFrame},
	{"song position", "f2 7f 7f", seqevent.SongPos},
	{"song select", "f3 05", seqevent.SongSel},
	{"tune request", "f6", seqevent.TuneRequest},
	{"clock", "f8", seqevent.Clock},
	{"start", "fa", seqevent.Start},
	{"continue", "fb", seqevent.Continue},
	{"stop", "fc", seqevent.Stop},
	{"active sensing", "fe", seqevent.Sensing},
	{"reset", "ff", seqevent.Reset},
	{"short sysex", "f0 7e 7f 09 01 f7", seqevent.SysEx},
}

func TestAlsaEmitDeliversEveryMessageType(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Emit Test")
	l := alsaListen(t, p.addr(), len(alsaEmitMessages))
	for _, m := range alsaEmitMessages {
		if err := p.Emit(alsaHexs(m.hex)); err != nil {
			t.Fatalf("%s: %v", m.name, err)
		}
	}
	evs, overrun := l.events(t)
	if overrun {
		t.Error("the listener's FIFO overflowed")
	}
	if len(evs) != len(alsaEmitMessages) {
		t.Fatalf("listener saw %d events, want %d", len(evs), len(alsaEmitMessages))
	}
	for i, m := range alsaEmitMessages {
		if evs[i].typ != int(m.typ) {
			t.Errorf("%s: event type %d, want %d", m.name, evs[i].typ, m.typ)
		}
		if want := alsaHexs(m.hex); !bytes.Equal(evs[i].decoded, want) {
			t.Errorf("%s: libasound decodes the event to % x, want % x", m.name, evs[i].decoded, want)
		}
	}
}

// Emit may be handed a message in pieces, and several messages at once, with
// running status and real-time bytes in between: the encoder's state lives in
// the port.
func TestAlsaEmitKeepsStateBetweenCalls(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "State Test")
	l := alsaListen(t, p.addr(), 6)
	for _, piece := range []string{
		"90 3c",       // half a note on
		"64 3e",       // its end, and running status starting
		"64 f8 40 00", // a clock inside, then a third note on by running status
		"f0 01 02",    // SysEx begins...
		"f8",          // ...a clock inside it...
		"03 f7",       // ...and ends
	} {
		if err := p.Emit(alsaHexs(piece)); err != nil {
			t.Fatal(err)
		}
	}
	evs, _ := l.events(t)
	want := "90 3c 64 90 3e 64 f8 90 40 00 f8 f0 01 02 03 f7"
	if got := alsaJoinDecoded(evs); !bytes.Equal(got, alsaHexs(want)) {
		t.Errorf("listener heard % x\n want          % x", got, alsaHexs(want))
	}
	if len(evs) != 6 {
		t.Errorf("%d events, want 6", len(evs))
	}
}

// SysEx comes out in events of at most 256 bytes, only the first starting with
// F0 and only the last ending with F7, adding up to the message.
func TestAlsaEmitSysEx(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "SysEx Out")
	for _, n := range []int{0, 1, 253, 254, 255, 256, 257, 511, 3000, 8000} {
		t.Run(fmt.Sprintf("%d bytes", n), func(t *testing.T) {
			msg := []byte{0xF0}
			for i := 0; i < n; i++ {
				msg = append(msg, byte(i*7+i/128)&0x7F)
			}
			msg = append(msg, 0xF7)
			chunks := (len(msg) + 255) / 256
			l := alsaListen(t, p.addr(), chunks)
			if err := p.Emit(msg); err != nil {
				t.Fatal(err)
			}
			evs, overrun := l.events(t)
			if overrun {
				t.Fatal("the listener's FIFO overflowed")
			}
			if len(evs) != chunks {
				t.Fatalf("%d events, want %d", len(evs), chunks)
			}
			var joined []byte
			for i, e := range evs {
				if e.kind != 'X' || e.typ != int(seqevent.SysEx) {
					t.Fatalf("event %d is %c type %d", i, e.kind, e.typ)
				}
				if len(e.payload) == 0 || len(e.payload) > 256 {
					t.Errorf("chunk %d has %d bytes", i, len(e.payload))
				}
				if (i == 0) != (e.payload[0] == 0xF0) {
					t.Errorf("chunk %d starts with %#x", i, e.payload[0])
				}
				joined = append(joined, e.payload...)
			}
			if !bytes.Equal(joined, msg) {
				t.Errorf("the chunks do not add up to the message (%d bytes vs %d)", len(joined), len(msg))
			}
			if !bytes.Equal(alsaJoinDecoded(evs), msg) {
				t.Error("libasound decodes the events to something else than the message")
			}
		})
	}
}

// aseqdump is the tool people use to look at a sequencer port; what it prints
// is what a user sees.
func TestAlsaEmitAsSeenByAseqdump(t *testing.T) {
	aseqdump := alsaNeedTool(t, "aseqdump")
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Dump Me")

	cmd := exec.Command(aseqdump, "-p", p.addr())
	var out alsaSyncBuffer
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	// aseqdump connects itself; wait until the kernel shows ITS subscription to THIS
	// port. (Asking aconnect whether the machine has a connection at all is true as
	// soon as any other client has one: PipeWire, a2jmidid, a DAW, another test. The
	// first events then go to nobody, and the test fails for no defect. Even a
	// subscriber of this port is not enough: a bridge that connects to every new
	// port would do.) The client number is for the check below.
	var client uint8
	alsaEventually(t, "aseqdump to subscribe to the port", 10*time.Second, func() bool {
		var ok bool
		client, ok = alsaSubscriberOf(p, cmd.Process.Pid, "aseqdump")
		return ok
	})
	// Listed is not yet delivering: events written right after the subscription showed
	// up in the kernel's list went to nobody (measured under CPU load: some or all of
	// the first events, in about 1 run in 200; the kernel lists it a little before it
	// delivers to it). What proves that events arrive is one arriving. So stop
	// aseqdump, which then cannot read, and send a probe (Active Sensing, which
	// aseqdump prints and this test does not look for) until the kernel has put one in
	// its input FIFO.
	cmd.Process.Signal(syscall.SIGSTOP)
	alsaEventually(t, "an event to reach aseqdump", 10*time.Second, func() bool {
		if err := p.Emit(alsaHexs("fe")); err != nil {
			t.Fatal(err)
		}
		size, free, err := p.pace.q.pool(client)
		return err == nil && free < size
	})
	cmd.Process.Signal(syscall.SIGCONT)
	for _, m := range []string{"93 3c 64", "83 3c 00", "b3 07 64", "e3 00 00", "e3 7f 7f", "c3 05", "f8", "f0 01 02 03 f7"} {
		if err := p.Emit(alsaHexs(m)); err != nil {
			t.Fatal(err)
		}
	}
	// aseqdump prints what it has read after every batch of events. Wait for the last
	// one instead of for a time that a starved machine can exceed; if this version
	// buffers its output until it exits, the signal below brings it out all the same.
	for end := time.Now().Add(10 * time.Second); !strings.Contains(out.String(), "F0 01 02 03 F7") && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	cmd.Process.Signal(syscall.SIGINT)
	cmd.Wait()
	text := out.String()
	t.Logf("aseqdump printed:\n%s", text)
	for _, want := range []string{
		"Note on", "note 60, velocity 100",
		"Note off",
		"Control change", "controller 7, value 100",
		"Pitch bend", "value -8192", "value 8191",
		"Program change", "program 5",
		"Clock",
		"System exclusive", "F0 01 02 03 F7",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("aseqdump output has no %q", want)
		}
	}
}

// A reader that is slow, not stuck, must get a whole SysEx dump intact however
// long it takes: waiting for room in its FIFO is what makes that so. libasound
// frees the cells of a whole FIFO in one read, so a reader at 20 ms per event
// shows no progress for 360 ms at a time, longer than the 250 ms that Emit used
// to wait per chunk (it lost 120 of 157 chunks).
func TestAlsaEmitSysExToASlowReader(t *testing.T) {
	for _, delayMs := range []int{3, 20} {
		t.Run(fmt.Sprintf("%d ms per event", delayMs), func(t *testing.T) {
			b := alsaNewTestBackend(t)
			p := alsaCreate(t, b, "Slow Reader")
			msg := []byte{0xF0}
			for i := 0; i < 40000; i++ {
				msg = append(msg, byte(i*5+i/64)&0x7F)
			}
			msg = append(msg, 0xF7)
			chunks := (len(msg) + 255) / 256
			l := alsaListenSlowly(t, p.addr(), chunks, delayMs)
			start := time.Now()
			if err := p.Emit(msg); err != nil {
				t.Fatal(err)
			}
			took := time.Since(start)
			evs, overrun := l.events(t)
			if overrun {
				t.Error("the slow reader's FIFO overflowed")
			}
			if got := alsaJoinDecoded(evs); !bytes.Equal(got, msg) {
				t.Errorf("the reader got %d bytes, want %d, and they differ", len(got), len(msg))
			}
			// 157 chunks, 18 of which fit in the FIFO, at delayMs each: waiting happened.
			if min := time.Duration(100*delayMs) * time.Millisecond; took < min {
				t.Errorf("Emit took %v: it did not wait for the reader (at least %v expected)", took, min)
			}
			if d := p.txDropped.Load(); d != 0 {
				t.Errorf("%d events dropped", d)
			}
			t.Logf("40 KB to a reader at %d ms per event: Emit took %v", delayMs, took)
		})
	}
}

// An application that has hung must not take the others' data with it, nor hold
// the bridge up for long.
func TestAlsaEmitSysExWithAStuckSubscriber(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Stuck Subscriber")
	msg := append(append([]byte{0xF0}, bytes.Repeat([]byte{0x11}, 20000)...), 0xF7)
	chunks := (len(msg) + 255) / 256

	hold := exec.Command(alsaSeqtool(t), "hold", p.addr(), "20")
	pipe, err := hold.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := hold.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hold.Process.Kill(); hold.Wait() })
	if line, err := bufio.NewReader(pipe).ReadString('\n'); err != nil || !strings.Contains(line, "READY") {
		t.Fatalf("stuck subscriber: %q %v", line, err)
	}
	good := alsaListenSlowly(t, p.addr(), chunks, 1)
	p.pace.patience = 400 * time.Millisecond // as if 3 s, but the test is quicker

	start := time.Now()
	if err := p.Emit(msg); err != nil {
		t.Fatalf("Emit with a stuck subscriber: %v", err)
	}
	took := time.Since(start)
	evs, overrun := good.events(t)
	if overrun {
		t.Error("the healthy subscriber lost data because of the stuck one")
	}
	if got := alsaJoinDecoded(evs); !bytes.Equal(got, msg) {
		t.Errorf("the healthy subscriber got %d bytes, want %d, and they differ", len(got), len(msg))
	}
	// One patience period for the stuck one, then only the healthy one is waited for.
	if took > 5*time.Second {
		t.Errorf("Emit took %v with a stuck subscriber", took)
	}
	// What the old code did: forgot it at the end of the call and waited the
	// patience again for the next message: 20 of them took 20 patiences (8 s). The
	// healthy subscriber is slow (1 ms an event) and may be waited for a little, so
	// the bound is a few patiences, not a few milliseconds.
	start = time.Now()
	for i := 0; i < 20; i++ {
		if err := p.Emit([]byte{0xF0, 0x7D, byte(i), 0xF7}); err != nil {
			t.Fatal(err)
		}
	}
	if took, max := time.Since(start), 5*p.pace.patience; took > max {
		t.Errorf("20 more SysEx messages took %v (more than %v; the old code took %v): the subscriber that was given up on is waited for again",
			took, max, 20*p.pace.patience)
	}
	t.Logf("Emit of %d chunks took %v", chunks, took)
}

// Events that a subscriber has no room for are counted and dropped; the port, and
// the other subscribers, carry on.
func TestAlsaEmitToASubscriberThatCannotTakeEvents(t *testing.T) {
	alsaNeedTool(t, "aconnect")
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Overflowing")
	// A client that never reads: its FIFO (2000 cells, one per note on) fills up.
	idle, err := alsaNewPort("Never Reads")
	if err != nil {
		t.Fatal(err)
	}
	defer idle.f.Close()
	if out, err := exec.Command("aconnect", p.addr(), idle.addr()).CombinedOutput(); err != nil {
		t.Fatalf("aconnect: %v\n%s", err, out)
	}
	good := alsaListen(t, p.addr(), 5000)
	p.pace.patience = 300 * time.Millisecond // the bursts below are paced, and this reader is stuck
	var log bytes.Buffer
	oldLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(oldLog) })

	// In batches of 100, which is a burst to the port: every 32 events from the 65th
	// on wait for room in the FIFOs. This reader's is never emptied, and after the
	// patience it is given up on, and what it cannot take is counted.
	note := alsaHexs("90 3c 64")
	for i := 0; i < 5000; i++ {
		if err := p.Emit(note); err != nil {
			t.Fatalf("Emit #%d: %v", i, err)
		}
		if i%100 == 99 {
			time.Sleep(3 * time.Millisecond)
		}
	}
	evs, overrun := good.events(t)
	if overrun || len(evs) != 5000 {
		t.Errorf("the healthy subscriber saw %d of 5000 events (overrun %v)", len(evs), overrun)
	}
	// 5000 minus what fits in 2000 cells, less the few the kernel's own
	// announcements (the subscription) take up.
	if d := p.txDropped.Load(); d < 3000 || d > 3010 {
		t.Errorf("%d events counted as dropped, want about 3000", d)
	}
	// 3000 drops are not 3000 log lines: one when it began, and the rest when the port closes.
	if n := strings.Count(log.String(), "cannot take MIDI"); n != 1 {
		t.Errorf("%d warnings about drops, want 1:\n%s", n, log.String())
	}
	p.Close()
	if !strings.Contains(log.String(), "closing an ALSA port") || !strings.Contains(log.String(), "dropped=30") {
		t.Errorf("the summary at Close is missing or does not say how many (about 3000):\n%s", log.String())
	}
}

// A subscriber that is a kernel client (Midi Through is one) has no FIFO to wait
// for; SysEx to it must not stall.
func TestAlsaEmitSysExToAKernelClient(t *testing.T) {
	alsaNeedTool(t, "aconnect")
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "To The Kernel")
	if out, err := exec.Command("aconnect", p.addr(), "14:0").CombinedOutput(); err != nil {
		t.Skipf("no Midi Through client to connect to: %v\n%s", err, out)
	}
	msg := append(append([]byte{0xF0}, bytes.Repeat([]byte{0x22}, 8000)...), 0xF7)
	waits := alsaCountWaits(p)
	start := time.Now()
	if err := p.Emit(msg); err != nil {
		t.Fatal(err)
	}
	// Nobody else is subscribed, so nothing may be waited for at all (the count is
	// exact); a wait would have been the whole window, which is seconds.
	if n := waits.Load(); n != 0 {
		t.Errorf("Emit to a kernel client waited %d times: there is no FIFO to wait for", n)
	}
	if took := time.Since(start); took > alsaMidWindow {
		t.Errorf("Emit to a kernel client took %v", took)
	}
}

// ---- flow control of Emit ------------------------------------------------------

// alsaHungSubscriber is a client that is subscribed to p and never reads, with an input FIFO of pool cells.
func alsaHungSubscriber(t *testing.T, p *alsaPort, pool int32) *alsaPort {
	t.Helper()
	alsaNeedTool(t, "aconnect")
	s, err := alsaNewPort("Stuck Client")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.f.Close() })
	cp := alsaClientPool{Client: int32(s.client), InputPool: pool}
	if err := alsaIoctl(s.f, alsaIoctlSetClientPool, unsafe.Pointer(&cp)); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("aconnect", p.addr(), s.addr()).CombinedOutput(); err != nil {
		t.Fatalf("aconnect: %v\n%s", err, out)
	}
	return s
}

// alsaStuckSubscriber makes a client that subscribes to p and never reads, with an
// input FIFO of pool cells, and fills it with notes so that it is full from then on.
func alsaStuckSubscriber(t *testing.T, p *alsaPort, pool int32) *alsaPort {
	t.Helper()
	s := alsaHungSubscriber(t, p, pool)
	for i := 0; i < int(pool)+5; i++ {
		if err := p.Emit(alsaHexs("90 3c 64")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Microsecond) // not a burst
	}
	return s
}

// alsaCountWaits counts the pauses the port's pacer makes to wait for a subscriber. A
// wait that happened, or did not, is an exact fact; how long a wait took is a
// measurement that a busy machine can inflate, so tests that say "this must not wait
// at all" count instead of timing. Count only when no healthy subscriber that a
// starved machine could fill up is attached.
func alsaCountWaits(p *alsaPort) *atomic.Int64 {
	var n atomic.Int64
	sleep := p.pace.sleep
	p.pace.sleep = func(d time.Duration, abort <-chan struct{}) bool {
		n.Add(1)
		return sleep(d, abort)
	}
	return &n
}

// A subscriber that has hung costs the bridge one wait, not one for every SysEx
// message: Emit runs on the goroutine that delivers the network's MIDI, and the old
// code, which forgot at the end of each call, held everything up by 250 ms per
// message (4 messages a second) for as long as the application stayed hung.
func TestAlsaEmitHungSubscriberCostsOneWindowNotOnePerMessage(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "One Window")
	alsaStuckSubscriber(t, p, 20)
	p.pace.patience = 300 * time.Millisecond

	msg := []byte{0xF0, 0x7D, 1, 2, 3, 0xF7}
	start := time.Now()
	if err := p.Emit(msg); err != nil {
		t.Fatal(err)
	}
	first := time.Since(start)
	if first < p.pace.patience*9/10 || first > 2*time.Second {
		t.Errorf("the first SysEx took %v, want about the patience (%v)", first, p.pace.patience)
	}
	// Only the hung subscriber is attached, so from here on the pacer must not pause
	// at all: counted, which is exact. (The old code paused for the patience at
	// every message: 18 s for these 60.) The time is a second, loose signature.
	waits := alsaCountWaits(p)
	start = time.Now()
	for i := 0; i < 60; i++ {
		if err := p.Emit(msg); err != nil {
			t.Fatal(err)
		}
	}
	if took, max := time.Since(start), 5*p.pace.patience; took > max || waits.Load() != 0 {
		t.Errorf("60 more SysEx messages took %v (more than %v is the old code's pace of %v) and waited %d times: the hung subscriber is waited for every time",
			took, max, 60*p.pace.patience, waits.Load())
	}
	// A plain note does not wait for anything either.
	before := waits.Load()
	p.Emit(alsaHexs("90 3c 64"))
	if n := waits.Load() - before; n != 0 {
		t.Errorf("a note waited %d times for a subscriber that has been given up on", n)
	}
}

// An application that has stopped reading must not stall live MIDI for long: single events that find its
// FIFO full wait for it only alsaLivePatience, once, then skip it, while a healthy subscriber gets every
// event. (With the 3 s that SysEx waits, the whole stream of notes and clock stood still for 2.9 s.)
func TestAlsaEmitLiveMIDIStallsBrieflyForAHungSubscriber(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Live Hang")
	const n, pool = 400, 30
	l := alsaListen(t, p.addr(), n+pool+5) // the notes that fill the hung subscriber come first
	hung := alsaStuckSubscriber(t, p, pool)
	var worst time.Duration
	var slow int
	for i := 0; i < n; i++ {
		start := time.Now()
		if err := p.Emit([]byte{0xB0, 7, byte(i & 0x7F)}); err != nil {
			t.Fatal(err)
		}
		d := time.Since(start)
		if d > worst {
			worst = d
		}
		if d > 50*time.Millisecond {
			slow++
		}
		time.Sleep(time.Millisecond)
	}
	// The defect shows in seconds: the 3 s that SysEx waits (it was 2.9 s). The one
	// stall of alsaLivePatience is the design; a few more Emits that a busy machine
	// delays by 50 to 250 ms (measured under CPU hogs) are not the pacer's, so they
	// are not counted against it.
	if worst > alsaMidWindow {
		t.Errorf("the longest Emit took %v: live MIDI stalled for a hung subscriber (patience %v)", worst, alsaLivePatience)
	}
	// And what the stream ended with is the verdict live events give, not the long
	// window's: given up on by live events (liveSkip), not stuck, until it reads.
	if s := p.pace.subs[hung.client]; s == nil || !s.liveSkip || s.stuck {
		t.Errorf("the pacer's verdict on the hung subscriber is %+v, want liveSkip and not stuck", s)
	}
	evs, overrun := l.events(t)
	if overrun || len(evs) != n+pool+5 {
		t.Errorf("the healthy subscriber saw %d events (overrun %v), want %d", len(evs), overrun, n+pool+5)
	}
	t.Logf("longest Emit %v, %d slow ones", worst, slow)
}

// The live stall leaves a backlog (what arrived meanwhile), which the network hands over back to
// back: a burst. It must not wait for the hung subscriber a second time, with the 3 s of a burst
// (measured: a 2 ms stream stalled 0.25 s, then 2.75 s, and the healthy subscriber saw a hole of
// 2.75 s). The FIFO is large enough that the stall happens inside the timed stream, after about
// 184 events, on an absolute schedule like the network's.
//
// What this test asserts is the defect's own signature, a SECOND stall of seconds after the first
// of 250 ms, and nothing that a busy machine can fake. Two things it can fake, and the test copes
// with them: (1) an Emit that a preemption stretches to 50 or 250 ms is not a stall (only more than
// alsaMidWindow counts); (2) a process that is starved BEFORE the hung subscriber's FIFO fills is
// already behind its schedule, and its first look that finds the subscriber out of room is a burst
// look, which by design waits the whole 3 s window for a subscriber that live events have not given
// up on yet: the scenario was not the one under test (one 3 s stall, not 250 ms and then another),
// so that run is repeated. A 3 s first stall is only explained by that if the writer was late: a
// look is a burst look only after 32 or more events written back to back, which is 32 events late;
// on schedule it is a live event that waited the long window, which is a defect like the other.
// The defect itself is deterministic, it shows in every run that has the right scenario, so only a
// test that never gets a clean run, or whose every run shows it, fails.
func TestAlsaEmitCatchUpAfterTheLiveGiveUpDoesNotStallAgain(t *testing.T) {
	b := alsaNewTestBackend(t)
	const n, pool, attempts = 500, 200, 3
	const stall = 150 * time.Millisecond // an Emit that long waited for something

	type run struct {
		first, second   time.Duration // the first Emit over stall, and the longest one after it
		behindAtFirst   int           // events written late when the first stall began
		behind          int           // events written late in all
		liveSkip, stuck bool          // what the pacer thinks of the hung subscriber now
		events          int           // what the healthy subscriber saw
		overrun         bool
	}
	once := func(attempt int) (r run) {
		p := alsaCreate(t, b, fmt.Sprintf("Catch Up %d", attempt))
		l := alsaListen(t, p.addr(), n)
		hung := alsaHungSubscriber(t, p, pool)
		next := time.Now()
		for i := 0; i < n; i++ {
			next = next.Add(2 * time.Millisecond)
			if d := time.Until(next); d > 0 {
				time.Sleep(d)
			} else {
				r.behind++
			}
			start := time.Now()
			if err := p.Emit([]byte{0xB0, 7, byte(i & 0x7F)}); err != nil {
				t.Fatal(err)
			}
			switch d := time.Since(start); {
			case r.first == 0 && d > stall:
				r.first, r.behindAtFirst = d, r.behind
			case d > r.second && r.first != 0:
				r.second = d
			}
		}
		if s := p.pace.subs[hung.client]; s != nil {
			r.liveSkip, r.stuck = s.liveSkip, s.stuck
		}
		evs, overrun := l.events(t)
		r.events, r.overrun = len(evs), overrun
		hung.f.Close() // so that the next run starts with a clean sequencer
		p.Close()
		return r
	}

	var shown, notTheScenario int
	for attempt := 1; attempt <= attempts; attempt++ {
		r := once(attempt)
		t.Logf("run %d: first stall %v (the writer was %d events late), longest Emit after it %v, %d events late in all, liveSkip %v stuck %v",
			attempt, r.first, r.behindAtFirst, r.second, r.behind, r.liveSkip, r.stuck)
		switch {
		case r.first == 0:
			t.Fatalf("no Emit waited although the hung subscriber's FIFO of %d cells was full: the pacer did not look at it", pool)
		case r.first > alsaMidWindow && r.behindAtFirst < alsaBurstBatch:
			// 3 s, on schedule: no burst look, a live event waited the window of a burst.
			shown++
		case r.first > alsaMidWindow || r.behind < alsaBurstEvents+alsaBurstBatch:
			// The first look that found no room was a burst look (3 s, not 250 ms), or the stall
			// left no backlog: this run did not have the scenario.
			notTheScenario++
		case r.second > alsaMidWindow:
			shown++
		default:
			if !r.liveSkip || r.stuck {
				t.Errorf("the pacer's verdict on the hung subscriber is liveSkip %v stuck %v, want liveSkip and not stuck", r.liveSkip, r.stuck)
			}
			if r.overrun || r.events != n {
				t.Errorf("the healthy subscriber saw %d events (overrun %v), want %d", r.events, r.overrun, n)
			}
			return
		}
	}
	if shown > 0 {
		t.Errorf("in %d of %d runs (%d more were not the scenario) a live event on schedule waited longer than %v, or a second Emit "+
			"longer than that followed the live stall: the catch-up waited for a subscriber that live events had given up on (patience %v)",
			shown, attempts, notTheScenario, alsaMidWindow, alsaLivePatience)
	} else {
		t.Skipf("none of %d runs had the scenario (the first stall was a burst look, or left no backlog): the machine is too busy to say", attempts)
	}
}

// A subscriber that has declared a UMP MIDI version gets SysEx from the kernel as one
// packet per 6 bytes, each in a cell of its own, which is 43 cells per chunk where a
// legacy client needs 11. Paced for the 11, its FIFO overflowed and the kernel threw
// away the dump (txDropped 23 to 27, a fraction of the packets). Needs a libasound
// that knows UMP (1.2.10) and a kernel that does (6.5).
func TestAlsaEmitSysExToAUMPSubscriber(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "UMP Subscriber")
	cmd := exec.Command(alsaSeqtool(t), "recvump", p.addr(), "1500", "200")
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	rd := bufio.NewReader(pipe)
	if line, _ := rd.ReadString('\n'); strings.TrimSpace(line) != "READY" {
		cmd.Wait()
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 77 {
			t.Skip("this libasound or kernel has no UMP support")
		}
		t.Fatalf("recvump did not become ready: %q", line)
	}

	msg := []byte{0xF0}
	for i := 0; i < 8000; i++ {
		msg = append(msg, byte(i*3+i/50)&0x7F)
	}
	msg = append(msg, 0xF7)
	if err := p.Emit(msg); err != nil {
		t.Fatal(err)
	}
	var summary string
	for {
		line, err := rd.ReadString('\n')
		if strings.HasPrefix(line, "UMP ") {
			summary = strings.TrimSpace(line)
		}
		if err != nil || strings.TrimSpace(line) == "DONE" {
			break
		}
	}
	t.Logf("subscriber: %s; txDropped=%d", summary, p.txDropped.Load())
	var events, sysex, overruns int
	if _, err := fmt.Sscanf(summary, "UMP events=%d sysexbytes=%d overruns=%d", &events, &sysex, &overruns); err != nil {
		t.Fatalf("no summary from recvump: %q", summary)
	}
	if overruns != 0 || p.txDropped.Load() != 0 {
		t.Errorf("%d overruns at the subscriber, %d drops at the port", overruns, p.txDropped.Load())
	}
	// The kernel strips F0 and F7: the packets carry 8000 bytes.
	if sysex != 8000 {
		t.Errorf("the subscriber got %d SysEx bytes in %d packets, want 8000", sysex, events)
	}
}

// A burst of plain events overflows a default FIFO when the reader is late, and the
// kernel then discards everything queued, not just the excess: of 250 controller
// changes sent in one go to a reader that began reading 400 ms late, none arrived.
// The port checks for room before the next batch once it sees a burst, and waits.
func TestAlsaEmitBurstToALateReader(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Late Reader")
	const n = 650
	l := alsaListenSlowly(t, p.addr(), n, 0, "SEQTOOL_LATE_MS=400")
	var burst []byte
	for i := 0; i < n; i++ {
		burst = append(burst, 0xB0, 7, byte(i&0x7F))
	}
	start := time.Now()
	if err := p.Emit(burst); err != nil {
		t.Fatal(err)
	}
	t.Logf("Emit of %d events to a reader that is 400 ms late took %v", n, time.Since(start))
	evs, overrun := l.events(t)
	if overrun || len(evs) != n {
		t.Errorf("the reader saw %d of %d events (overrun %v)", len(evs), n, overrun)
	}
	for i, e := range evs {
		if want := []byte{0xB0, 7, byte(i & 0x7F)}; !bytes.Equal(e.decoded, want) {
			t.Fatalf("event %d is % x, want % x", i, e.decoded, want)
		}
	}
	if d := p.txDropped.Load(); d != 0 {
		t.Errorf("%d events dropped", d)
	}
}

// Ordinary traffic is not slowed: notes a millisecond apart go out at once.
func TestAlsaEmitOrdinaryTrafficIsNotHeldBack(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Ordinary")
	l := alsaListen(t, p.addr(), 300)
	var worst time.Duration
	for i := 0; i < 300; i++ {
		start := time.Now()
		if err := p.Emit([]byte{0x90, byte(i & 0x7F), 100}); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d > worst {
			worst = d
		}
		time.Sleep(time.Millisecond)
	}
	// Microseconds in fact. A pacer that holds notes back waits for the window, which is seconds; a
	// reader that a busy machine starves for a quarter of a second is waited for the live patience
	// (measured: 250 ms under CPU hogs), and that is not the defect.
	if worst > alsaMidWindow {
		t.Errorf("a single note took up to %v", worst)
	}
	if evs, overrun := l.events(t); overrun || len(evs) != 300 {
		t.Errorf("%d of 300 events (overrun %v)", len(evs), overrun)
	}
}

// alsaCC is n controller changes as one message.
func alsaCC(n int) []byte {
	var b []byte
	for i := 0; i < n; i++ {
		b = append(b, 0xB0, 7, byte(i&0x7F))
	}
	return b
}

// alsaCheckCCs checks that what a listener saw are the first n of alsaCC, in order.
func alsaCheckCCs(t *testing.T, evs []alsaRecvLine, overrun bool, n int) {
	t.Helper()
	if overrun || len(evs) != n {
		t.Errorf("the reader saw %d of %d events (overrun %v)", len(evs), n, overrun)
	}
	for i, e := range evs {
		if want := []byte{0xB0, 7, byte(i & 0x7F)}; !bytes.Equal(e.decoded, want) {
			t.Fatalf("event %d is % x, want % x", i, e.decoded, want)
		}
	}
}

// A reader that gives its cells back a few at a time. The pacing used to be measured against
// a libasound reader that takes the whole FIFO in one read(2); one that takes 16 events per
// read(2) (snd_seq_set_input_buffer_size(448)) at 20 us each got 183-197 of 400 events in one
// Emit, because the wait for room drained the burst counter and the next 64 events went out
// unchecked into a FIFO that had been promised 48 free cells.
func TestAlsaEmitBurstToAReaderThatTakesFewEventsPerRead(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Few Per Read")
	const n = 400
	l := alsaListenSlowly(t, p.addr(), n, 0, "SEQTOOL_IBUF=448", "SEQTOOL_DELAY_US=20")
	start := time.Now()
	if err := p.Emit(alsaCC(n)); err != nil {
		t.Fatal(err)
	}
	t.Logf("Emit of %d events to a reader taking 16 per read took %v", n, time.Since(start))
	evs, overrun := l.events(t)
	alsaCheckCCs(t, evs, overrun, n)
	if d := p.txDropped.Load(); d != 0 {
		t.Errorf("%d events dropped", d)
	}
}

// A burst that passes every check leaves its FIFO with 15 to 48 cells free, and a pause of a
// millisecond used to make the next 64 events "ordinary" and unchecked: 150 controller changes,
// 1 ms, 64 more, to a reader that polls every 50 ms arrived as 1 of 215 and an overrun.
func TestAlsaEmitBurstSplitByAPauseToAPollingReader(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Polling Reader")
	l := alsaListenSlowly(t, p.addr(), 1+214, 0, "SEQTOOL_BATCH_US=50000")
	if err := p.Emit(alsaHexs("90 3c 64")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond) // the reader is asleep now
	if err := p.Emit(alsaCC(150)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	if err := p.Emit(alsaCC(64)); err != nil {
		t.Fatal(err)
	}
	evs, overrun := l.events(t)
	if overrun || len(evs) != 215 {
		t.Errorf("the reader saw %d of 215 events (overrun %v)", len(evs), overrun)
	}
	if d := p.txDropped.Load(); d != 0 {
		t.Errorf("%d events dropped", d)
	}
}

// A dump ends with 16 to 27 cells free (a chunk is 11 and the headroom 16), and plain events right behind
// it on the same port, before the reader has read, used to overflow the FIFO and take the unread dump
// with them: 'sx 4096' then 25 controller changes arrived as 0 chunks and an overrun.
func TestAlsaEmitEventsRightBehindADump(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Behind A Dump")
	msg := append(append([]byte{0xF0}, bytes.Repeat([]byte{0x2A}, 4094)...), 0xF7)
	const chunks, after = 16, 25
	l := alsaListenSlowly(t, p.addr(), 1+chunks+after, 0, "SEQTOOL_BATCH_US=50000")
	if err := p.Emit(alsaHexs("90 3c 64")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := p.Emit(append(append([]byte(nil), msg...), alsaCC(after)...)); err != nil {
		t.Fatal(err)
	}
	evs, overrun := l.events(t)
	if overrun || len(evs) != 1+chunks+after {
		t.Errorf("the reader saw %d of %d events (overrun %v)", len(evs), 1+chunks+after, overrun)
	}
	var got []byte
	for _, e := range evs {
		if e.kind == 'X' {
			got = append(got, e.payload...)
		}
	}
	if !bytes.Equal(got, msg) {
		t.Errorf("the dump arrived as %d bytes, want %d, and they differ", len(got), len(msg))
	}
	if d := p.txDropped.Load(); d != 0 {
		t.Errorf("%d events dropped", d)
	}
}

// Single-event Emits 20 us apart are no burst by the counter's measure (50 an ms), but a reader that
// polls every 50 ms overflows after 200 of them all the same: the occupancy has to say so.
func TestAlsaEmitSlowFloodOfSingleEventsToAPollingReader(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Slow Flood")
	const n = 650
	l := alsaListenSlowly(t, p.addr(), n, 0, "SEQTOOL_BATCH_US=50000")
	if err := p.Emit(alsaHexs("90 3c 64")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	for i := 0; i < n-1; i++ {
		if err := p.Emit([]byte{0xB0, 7, byte(i & 0x7F)}); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(20 * time.Microsecond); time.Now().Before(end); {
		}
	}
	evs, overrun := l.events(t)
	if overrun || len(evs) != n {
		t.Errorf("the reader saw %d of %d events (overrun %v)", len(evs), n, overrun)
	}
	if d := p.txDropped.Load(); d != 0 {
		t.Errorf("%d events dropped", d)
	}
}

// alsaCountingQuery counts what the pacer asks the kernel.
type alsaCountingQuery struct {
	alsaSeqQuery
	subs, pools atomic.Int64
}

func (q *alsaCountingQuery) subscriptions() (map[uint8]int, bool) {
	q.subs.Add(1)
	return q.alsaSeqQuery.subscriptions()
}

func (q *alsaCountingQuery) pool(c uint8) (int, int, error) {
	q.pools.Add(1)
	return q.alsaSeqQuery.pool(c)
}

// What keeps up costs nothing: a reader that reads everything at once is looked at once in
// alsaLookEvery events, not for every event, and nothing ever waits.
func TestAlsaEmitToAReaderThatKeepsUpDoesNotLookAtItPerEvent(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Keeps Up")
	const n = 3000
	l := alsaListen(t, p.addr(), n)
	q := &alsaCountingQuery{alsaSeqQuery: p.pace.q}
	p.pace.q = q
	var worst time.Duration
	for i := 0; i < n; i++ {
		start := time.Now()
		if err := p.Emit([]byte{0xB0, 7, byte(i & 0x7F)}); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d > worst {
			worst = d
		}
		time.Sleep(100 * time.Microsecond)
	}
	if evs, overrun := l.events(t); overrun || len(evs) != n {
		t.Errorf("%d of %d events (overrun %v)", len(evs), n, overrun)
	}
	if got, max := int(q.pools.Load()), n/alsaLookEvery+3; got > max {
		t.Errorf("%d looks at the subscriber for %d events, want at most %d", got, n, max)
	}
	// As above: a wait is seconds; the exact fact that nothing looks per event is the count of looks.
	if worst > alsaMidWindow {
		t.Errorf("an event took up to %v", worst)
	}
	t.Logf("%d events: %d looks (%d subscription queries), the slowest Emit %v", n, q.pools.Load(), q.subs.Load(), worst)
}

// Close cuts a waiting Emit short and Emit says why: the port is closed (it used
// to say "use of closed file", and to sit out the patience first, which delays
// Ctrl-C and reconnection by as long as a slow dump takes).
func TestAlsaCloseInterruptsAnEmitThatWaits(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Interrupted")
	alsaStuckSubscriber(t, p, 20)
	p.pace.patience = 10 * time.Second // the test is about Close, not the patience
	big := append(append([]byte{0xF0}, bytes.Repeat([]byte{0x11}, 20000)...), 0xF7)
	res := make(chan error, 1)
	go func() { res <- p.Emit(big) }()
	time.Sleep(100 * time.Millisecond) // Emit is waiting for room now
	select {
	case err := <-res:
		t.Fatalf("Emit returned before Close: %v", err)
	default:
	}
	closed := time.Now()
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-res:
		if !errors.Is(err, errAlsaClosed) {
			t.Errorf("Emit returned %v, want errAlsaClosed", err)
		}
		// Sitting out the patience would be 10 s; the bound is a fraction of that, not of a second.
		if d := time.Since(closed); d > 2*time.Second {
			t.Errorf("Emit returned %v after Close", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Emit is still waiting 5 s after Close")
	}
}

// An Emit that Close overtakes at any point says "closed", never a raw write error.
func TestAlsaEmitRacingCloseReportsTheClosedPort(t *testing.T) {
	b := alsaNewTestBackend(t)
	var other int
	for i := 0; i < 150; i++ {
		p := alsaCreate(t, b, fmt.Sprintf("Racing %d", i))
		errs := make(chan error, 1)
		go func() {
			for {
				if err := p.Emit([]byte{0x90, 0x3c, 0x64, 0xF0, 1, 2, 3, 0xF7}); err != nil {
					errs <- err
					return
				}
			}
		}()
		time.Sleep(time.Duration(i%5) * 200 * time.Microsecond)
		p.Close()
		select {
		case err := <-errs:
			if !errors.Is(err, errAlsaClosed) {
				other++
				t.Errorf("Emit racing Close returned %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Emit never noticed the port was closed")
		}
		if other > 3 {
			t.Fatal("too many")
		}
	}
}

// Events a subscriber could not take are counted, and the log hears of them at most
// once every alsaDropWarnEvery with how many there were, instead of once per port
// for ever (vport.Stats has no counter for them).
func TestAlsaDropWarningsAreRateLimited(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Drop Warnings")
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	warnings := func() int { return strings.Count(log.String(), "cannot take MIDI") }

	p.reportDrops()
	if warnings() != 0 {
		t.Fatal("warned with nothing dropped")
	}
	p.txDropped.Add(1)
	p.reportDrops()
	if warnings() != 1 || !strings.Contains(log.String(), "dropped=1 ") {
		t.Fatalf("the first drop was not reported at once: %q", log.String())
	}
	for i := 0; i < 50; i++ {
		p.txDropped.Add(100)
		p.reportDrops()
	}
	if warnings() != 1 {
		t.Errorf("%d warnings within the interval, want 1", warnings())
	}
	p.txWarnAt = time.Now().Add(-alsaDropWarnEvery - time.Second) // the interval is over
	p.reportDrops()
	if warnings() != 2 || !strings.Contains(log.String(), "dropped=5000 ") {
		t.Errorf("after the interval: %d warnings, log %q; want a second one with dropped=5000", warnings(), log.String())
	}
	p.txDropped.Add(7) // unreported when the port closes
	p.Close()
	if !strings.Contains(log.String(), "closing an ALSA port") || !strings.Contains(log.String(), "dropped=7 ") {
		t.Errorf("Close did not report the 7 drops that were left: %q", log.String())
	}
}

// ---- Done and Err ---------------------------------------------------------------

// A port that is alive has an open Done and no Err, and Close does not make it look
// dead: the engine tells death from its own Close by that.
func TestAlsaDoneStaysOpenForALivePortAndForClose(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Alive")
	time.Sleep(2 * alsaReadPoll)
	select {
	case <-p.Done():
		t.Fatal("Done closed on a live port")
	default:
	}
	if err := p.Err(); err != nil {
		t.Fatalf("Err = %v on a live port", err)
	}
	p.Close()
	time.Sleep(2 * alsaReadPoll)
	select {
	case <-p.Done():
		t.Error("Close closed Done: a port that was closed on purpose is not dead")
	default:
	}
	if err := p.Err(); err != nil {
		t.Errorf("Err = %v after Close", err)
	}
}

// When the sequencer goes away under a port, the reader gives up, Done is closed, Err
// says why and Emit returns that error. The descriptor is replaced by /dev/null,
// which makes read(2) return end-of-file, like a driver that has been unloaded
// ends its readers; the kernel removes the client as it does then.
func TestAlsaDoneWhenTheSequencerGoesAway(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Dying")
	null, err := os.Open("/dev/null")
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	rc, err := p.f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var derr error
	rc.Control(func(fd uintptr) { derr = syscall.Dup3(int(null.Fd()), int(fd), 0) })
	if derr != nil {
		t.Fatal(derr)
	}
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Done was not closed after the sequencer went away")
	}
	err = p.Err()
	if err == nil {
		t.Fatal("Err is nil after Done")
	}
	t.Logf("Err: %v", err)
	if got := p.Emit([]byte{0x90, 1, 1}); got == nil || got != err {
		t.Errorf("Emit = %v, want the port's error %v", got, err)
	}
	if got := p.Emit([]byte{0xF0, 1, 0xF7}); got == nil || got != err {
		t.Errorf("Emit of SysEx = %v, want %v", got, err)
	}
	// The reader is gone, not spinning: the process uses no CPU for it.
	cpu := func() time.Duration {
		var ru syscall.Rusage
		syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
		return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
	}
	before := cpu()
	time.Sleep(500 * time.Millisecond)
	if used := cpu() - before; used > 100*time.Millisecond {
		t.Errorf("the dead port's goroutines used %v of CPU in 500 ms", used)
	}
	if err := p.Close(); err != nil {
		t.Logf("Close of a dead port: %v", err) // closing /dev/null cannot fail; just say
	}
	if err := p.Emit([]byte{0x90, 1, 1}); !errors.Is(err, errAlsaClosed) {
		t.Errorf("Emit after Close = %v, want errAlsaClosed", err)
	}
}

// ---- MIDI from applications to the port (OnReceive) --------------------------

func TestAlsaReceive(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Receive Test")

	tests := []struct {
		name string
		mode string // seqtool mode: subscribed, or addressed directly
		hex  string
		want string // what must arrive; "" means the same as hex
	}{
		{"every channel message, subscribed", "send",
			"90 3c 64 80 3c 40 a1 3c 55 b2 07 64 c3 2a d4 66 e5 00 40 e5 00 00 e5 7f 7f", ""},
		{"the same, addressed directly", "senddirect",
			"90 3c 64 80 3c 40 a1 3c 55 b2 07 64 c3 2a d4 66 e5 00 40 e5 00 00 e5 7f 7f", ""},
		{"system and real-time messages", "send", "f1 25 f2 7f 7f f3 05 f6 f8 fa fb fc fe ff", ""},
		{"real-time bytes interleaved with notes", "send", "90 3c 64 f8 80 3c 00 fa fc", ""},
		{"running status arrives expanded", "send", "90 3c 64 3e 64 40 00", "90 3c 64 90 3e 64 90 40 00"},
		{"short sysex", "send", "f0 7e 7f 09 01 f7", ""},
		{"note on velocity 0 stays as it is", "send", "93 40 00", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := alsaHexs(tt.hex)
			if tt.want != "" {
				want = alsaHexs(tt.want)
			}
			var c alsaCollector
			p.OnReceive(c.handler())
			alsaSend(t, tt.mode, p.addr(), 65536, tt.hex)
			got := c.waitBytes(t, len(want))
			time.Sleep(50 * time.Millisecond) // anything extra would show up now
			if got, _ = c.all(); !bytes.Equal(got, want) {
				t.Errorf("received % x\n want     % x", got, want)
			}
		})
	}
	if d := p.Stats().RxDropped; d != 0 {
		t.Errorf("RxDropped = %d, want 0", d)
	}
}

// An application sends a SysEx either as one event, which the 2000-cell FIFO we
// ask for holds up to 55972 bytes of, or in pieces like hardware does. The kernel
// has no flow control for a sender, so a burst of pieces larger than the FIFO
// (more than about 180 chunks of 256 bytes) can overflow it if the reader is not
// quick; the pieces here stay well inside it.
func TestAlsaReceiveSysEx(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "SysEx In")
	cases := []struct{ n, chunk int }{
		{0, 65536}, {255, 65536}, {256, 65536}, {3000, 65536}, {8000, 65536}, {50000, 65536},
		{0, 256}, {255, 256}, {256, 256}, {3000, 256}, {8000, 256}, {20000, 256},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%d bytes, encoder chunk %d", tc.n, tc.chunk), func(t *testing.T) {
			msg := []byte{0xF0}
			for i := 0; i < tc.n; i++ {
				msg = append(msg, byte(i*13+i/100)&0x7F)
			}
			msg = append(msg, 0xF7)
			var c alsaCollector
			p.OnReceive(c.handler())
			alsaSend(t, "send", p.addr(), tc.chunk, hex.EncodeToString(msg))
			got := c.waitBytes(t, len(msg))
			time.Sleep(50 * time.Millisecond)
			if got, _ = c.all(); !bytes.Equal(got, msg) {
				t.Errorf("received %d bytes, want %d, and they differ", len(got), len(msg))
			}
		})
	}
	if d := p.Stats().RxDropped; d != 0 {
		t.Errorf("RxDropped = %d, want 0", d)
	}
}

// ---- SysEx from applications is put back together ----------------------------

// alsaSender is a second client of ours that writes events of its own making to
// a port, which libasound will not do: its encoder only ever sends a SysEx
// continuation as the continuation of a message it started itself.
type alsaSender struct {
	t *testing.T
	c *alsaPort
}

func alsaNewSender(t *testing.T, name string) *alsaSender {
	t.Helper()
	c, err := alsaNewPort(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.f.Close() })
	return &alsaSender{t, c}
}

// send writes one event, addressed to the port. The error is the kernel's answer.
func (s *alsaSender) send(to *alsaPort, ev seqevent.Event) error {
	buf := alsaAppendEvent(nil, s.c.port, ev)
	buf[14], buf[15] = to.client, to.port // dest: the port, not "subscribers"
	return alsaWrite(s.c.f, buf)
}

func (s *alsaSender) sysex(to *alsaPort, b []byte) {
	s.t.Helper()
	if err := s.send(to, seqevent.Event{Type: seqevent.SysEx, SysEx: b}); err != nil {
		s.t.Fatalf("sending %d bytes of SysEx: %v", len(b), err)
	}
}

func (s *alsaSender) note(to *alsaPort, n byte) {
	s.t.Helper()
	if err := s.send(to, seqevent.Event{Type: seqevent.NoteOn, Note: n, Velocity: 100}); err != nil {
		s.t.Fatal(err)
	}
}

// alsaPieces cuts a message into chunks the way the kernel does: the first starts
// with the F0, only the last ends with the F7.
func alsaPieces(msg []byte, n int) [][]byte {
	var out [][]byte
	for len(msg) > n {
		out, msg = append(out, msg[:n]), msg[n:]
	}
	return append(out, msg)
}

// alsaSummary describes pieces for a failure message: their lengths and first bytes.
func alsaSummary(pieces [][]byte) string {
	var parts []string
	for _, b := range pieces {
		parts = append(parts, fmt.Sprintf("%d bytes from % x", len(b), b[:min(len(b), 4)]))
	}
	return "[" + strings.Join(parts, "; ") + "]"
}

func alsaPattern(n int, seed byte) []byte {
	m := []byte{0xF0}
	for i := 0; i < n; i++ {
		m = append(m, (seed+byte(i))&0x7F)
	}
	return append(m, 0xF7)
}

// Two applications write chunked SysEx to one port at the same time, and a third plays a
// note in between: each message must reach the handler whole, and in no case as bare data
// bytes that the byte parser behind it would take for running-status notes.
func TestAlsaReceiveSysExFromTwoSendersAtOnce(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Two Senders")
	var c alsaCollector
	p.OnReceive(c.handler())
	a, bb, keys := alsaNewSender(t, "Sender A"), alsaNewSender(t, "Sender B"), alsaNewSender(t, "Keyboard")
	msgA, msgB := alsaPattern(1000, 0x10), alsaPattern(700, 0x40)
	pa, pb := alsaPieces(msgA, 256), alsaPieces(msgB, 256)
	for i := 0; i < len(pa) || i < len(pb); i++ {
		if i < len(pa) {
			a.sysex(p, pa[i])
		}
		if i == 1 {
			keys.note(p, 60) // a third sender's note in the middle of both SysEx messages
		}
		if i < len(pb) {
			bb.sysex(p, pb[i])
		}
	}
	// The note, and the two messages, in the order they completed (B's is shorter).
	want := [][]byte{{0x90, 60, 100}, msgB, msgA}
	alsaEventually(t, "all three messages", 5*time.Second, func() bool { _, n := c.all(); return n >= 3 })
	time.Sleep(100 * time.Millisecond)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !reflect.DeepEqual(c.chunks, want) {
		t.Errorf("the handler got %d pieces, want the note and the messages of %d and %d bytes: %s", len(c.chunks), len(msgB), len(msgA), alsaSummary(c.chunks))
	}
	if d := p.Stats().RxDropped; d != 0 {
		t.Errorf("RxDropped = %d", d)
	}
}

// The tail of a message whose start was lost does not become notes: nothing reaches the
// handler for it, and a following message is unaffected.
func TestAlsaReceiveSysExTailWithoutAStartIsDropped(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Orphan Tail")
	var c alsaCollector
	p.OnReceive(c.handler())
	a := alsaNewSender(t, "Sender A")
	a.note(p, 61) // running status could have been left behind by this
	tail := bytes.Repeat([]byte{0x01, 0x06}, 40)
	a.sysex(p, tail) // the middle of a message...
	a.sysex(p, tail)
	a.sysex(p, append(append([]byte(nil), tail...), 0xF7)) // ...and its end
	whole := alsaPattern(50, 1)
	a.sysex(p, whole)
	alsaEventually(t, "the whole message", 5*time.Second, func() bool { _, n := c.all(); return n >= 2 })
	time.Sleep(100 * time.Millisecond)
	c.mu.Lock()
	defer c.mu.Unlock()
	if want := [][]byte{{0x90, 61, 100}, whole}; !reflect.DeepEqual(c.chunks, want) {
		t.Errorf("the handler got %s, want the note and the whole message only", alsaSummary(c.chunks))
	}
	if d := p.Stats().RxDropped; d != 1 { // the three orphan chunks are one lost message
		t.Errorf("RxDropped = %d, want 1", d)
	}
}

// A sender's own note ends its SysEx, as the MIDI standard has it: what it sends after that
// as the rest of the message is an orphan.
func TestAlsaReceiveSysExIsEndedByTheSendersOwnNote(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Own Note")
	var c alsaCollector
	p.OnReceive(c.handler())
	a := alsaNewSender(t, "Sender A")
	pieces := alsaPieces(alsaPattern(600, 7), 256)
	a.sysex(p, pieces[0])
	a.note(p, 65)
	a.sysex(p, pieces[1])
	a.sysex(p, pieces[2])
	c.waitBytes(t, 3)
	time.Sleep(100 * time.Millisecond)
	if got, _ := c.all(); !bytes.Equal(got, alsaHexs("90 41 64")) {
		t.Errorf("received % x, want the note alone", got)
	}
	if d := p.Stats().RxDropped; d != 2 { // the head that was cut off, and the orphaned rest
		t.Errorf("RxDropped = %d, want 2", d)
	}
}

// A message that is never finished is dropped, and counted, after the idle
// timeout. libasound's encoder leaves the end of a SysEx unsent when its process
// exits, which is how this happens for real.
func TestAlsaReceiveSysExNeverFinishedTimesOut(t *testing.T) {
	if testing.Short() {
		t.Skip("takes alsaSysExIdle")
	}
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Unfinished")
	var c alsaCollector
	p.OnReceive(c.handler())
	alsaNewSender(t, "Sender A").sysex(p, alsaPattern(300, 1)[:256])
	// Not dropped halfway through the timeout (a margin of seconds that a starved machine
	// cannot use up), and dropped once it is over.
	time.Sleep(alsaSysExIdle / 2)
	if d := p.Stats().RxDropped; d != 0 {
		t.Fatalf("dropped after only %v: %d", alsaSysExIdle/2, d)
	}
	alsaEventually(t, "the unfinished message to be dropped", alsaHang, func() bool { return p.Stats().RxDropped == 1 })
	if _, n := c.all(); n != 0 {
		t.Errorf("%d pieces reached the handler", n)
	}
}

// A SysEx event larger than the 2000 cells of the FIFO is refused by the kernel in the
// sender's write(2), which also flags an overflow without waking the reader. The next
// valid event used to be the one the kernel then threw away; now the reader finds the
// flag within alsaReadPoll. A message in progress is lost with the overflow and its
// tail is not forwarded.
func TestAlsaReceiveAfterAnOversizeSysEx(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Oversize")
	var c alsaCollector
	p.OnReceive(c.handler())
	a, other := alsaNewSender(t, "Sender A"), alsaNewSender(t, "Sender B")

	other.note(p, 60)
	c.waitBytes(t, 3)
	err := a.send(p, seqevent.Event{Type: seqevent.SysEx, SysEx: alsaPattern(60000, 0)})
	if !errors.Is(err, syscall.ENOMEM) {
		t.Skipf("this kernel did not refuse a 60000 byte SysEx event with ENOMEM (%v): nothing to test", err)
	}
	// The reader looks every alsaReadPoll (250 ms), and counts the overflow when it does. Wait until it
	// has, not for a time that a starved reader can overrun: one that had not yet would lose the next note.
	alsaEventually(t, "the overflow to be noticed", 10*time.Second, func() bool { return p.Stats().RxDropped == 1 })
	other.note(p, 62)
	other.note(p, 63)
	if got := c.waitBytes(t, 9); !bytes.Equal(got, alsaHexs("90 3c 64 90 3e 64 90 3f 64")) {
		t.Errorf("received % x; the note after the refused SysEx was lost", got)
	}
	if d := p.Stats().RxDropped; d != 1 {
		t.Errorf("RxDropped = %d, want 1 (the overflow)", d)
	}

	// The same with a message half received: the head, the overflow, then the tail.
	pieces := alsaPieces(alsaPattern(600, 5), 256)
	a.sysex(p, pieces[0])
	other.note(p, 64) // when this has arrived the head has been read
	c.waitBytes(t, 12)
	if err := a.send(p, seqevent.Event{Type: seqevent.SysEx, SysEx: alsaPattern(60000, 0)}); !errors.Is(err, syscall.ENOMEM) {
		t.Fatalf("second oversize SysEx: %v", err)
	}
	alsaEventually(t, "the overflow to be noticed", 10*time.Second, func() bool { return p.Stats().RxDropped == 3 }) // overflow + the head
	a.sysex(p, pieces[1])
	a.sysex(p, pieces[2])
	complete := alsaPattern(20, 9)
	a.sysex(p, complete)
	alsaEventually(t, "the next complete message", alsaHang, func() bool {
		got, _ := c.all()
		return bytes.HasSuffix(got, complete)
	})
	got, _ := c.all()
	if want := alsaHexs("90 3c 64 90 3e 64 90 3f 64 90 40 64"); !bytes.Equal(got[:12], want) || len(got) != 12+len(complete) {
		t.Errorf("received % x; the tail of the message the overflow cut was forwarded", got)
	}
	if d := p.Stats().RxDropped; d != 4 { // + the orphaned tail, once
		t.Errorf("RxDropped = %d, want 4", d)
	}
}

// SysEx now reaches the handler whole, up to a megabyte at a time, so the queue in front of
// the handler is bounded in bytes as well as in pieces: with the handler stuck, messages are
// dropped, and counted, once the bound is reached, instead of piling up in memory.
func TestAlsaReceiveQueueIsBoundedInBytes(t *testing.T) {
	b := alsaNewTestBackend(t)
	p := alsaCreate(t, b, "Byte Bound")
	const limit, size, total = 300_000, 50_000, 12
	p.qMax.Store(limit)
	release := make(chan struct{})
	var received atomic.Int64
	p.OnReceive(func([]byte) { <-release; received.Add(1) })
	a := alsaNewSender(t, "Sender A")
	drained := func() bool { // the reader has taken everything out of the kernel's FIFO
		cp := alsaClientPool{Client: int32(p.client)}
		return alsaIoctl(p.f, alsaIoctlGetClientPool, unsafe.Pointer(&cp)) == nil && cp.InputFree == cp.InputPool
	}
	for i := 0; i < total; i++ {
		a.sysex(p, alsaPattern(size, byte(i)))
		alsaEventually(t, "the reader to take a message", alsaHang, drained)
	}
	if q := p.qBytes.Load(); q > limit+size+2 {
		t.Errorf("%d bytes are queued for the handler, the bound is %d", q, limit)
	}
	dropped := p.Stats().RxDropped
	if dropped < 4 || dropped > total-5 {
		t.Errorf("%d of %d messages were dropped, want most of those that do not fit in %d bytes", dropped, total, limit)
	}
	close(release)
	alsaEventually(t, "the queue to be handed over", alsaHang, func() bool { return received.Load()+int64(dropped) == total })
	if q := p.qBytes.Load(); q != 0 {
		t.Errorf("%d bytes still counted as queued", q)
	}
}

// alsaCreateTuned is Create with the chance to change the port before its goroutines run.
func alsaCreateTuned(t *testing.T, b Backend, name string, tune func(*alsaPort)) *alsaPort {
	t.Helper()
	p, err := alsaNewPort(name)
	if err != nil {
		t.Fatal(err)
	}
	tune(p)
	ab := b.(*alsaBackend)
	p.b = ab
	ab.mu.Lock()
	ab.ports[name] = p
	ab.mu.Unlock()
	go p.readLoop()
	go p.deliverLoop()
	t.Cleanup(func() { p.Close() })
	return p
}

// The kernel fixes the sender's client number and takes its PORT number as written, so one process is
// 256 senders, and the reassembly kept up to a megabyte for each of them for as long as it was fed (64 sources
// of 1 MiB: 104 MiB of heap in 4.4 s, nothing dropped). With the bounds scaled down: a client that opens a
// message on every one of its 256 ports holds what its share allows and no more, and another client's
// dump, in progress all the while, arrives whole.
func TestAlsaReceiveOneClientCannotPinMemoryWithManySourcePorts(t *testing.T) {
	b := alsaNewTestBackend(t)
	const clientMax, totalMax = 64 << 10, 256 << 10
	p := alsaCreateTuned(t, b, "Memory Bound", func(p *alsaPort) {
		p.sx.clientMax, p.sx.totalMax = clientMax, totalMax
		// The test is about the memory bound. The librarian's message waits for the 512 hostile
		// ones, which take 3 to 4 s on a quiet machine and over 12 s on a loaded one, so with the
		// real 5 s idle timeout the message would be dropped as unfinished (correctly) and the
		// test would fail for no defect. The timeout has its own test
		// (TestAlsaReceiveSysExNeverFinishedTimesOut).
		p.sx.idle = time.Minute
	})
	var c alsaCollector
	p.OnReceive(c.handler())
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	started := time.Now()
	legit, hostile := alsaNewSender(t, "Librarian"), alsaNewSender(t, "Hostile")
	drained := func() bool { // the reader has taken everything out of the kernel's FIFO
		cp := alsaClientPool{Client: int32(p.client)}
		return alsaIoctl(p.f, alsaIoctlGetClientPool, unsafe.Pointer(&cp)) == nil && cp.InputFree == cp.InputPool
	}
	first := alsaPattern(3000, 1)[:3001] // F0 and 3000 bytes, no F7
	legit.sysex(p, first)
	alsaEventually(t, "the reader to take the first part", alsaHang, drained)
	for round := 0; round < 2; round++ {
		for port := 0; port < 256; port++ {
			buf := alsaAppendEvent(nil, uint8(port), seqevent.Event{Type: seqevent.SysEx, SysEx: alsaPattern(4000, byte(port))[:4001]})
			buf[14], buf[15] = p.client, p.port
			if err := alsaWrite(hostile.c.f, buf); err != nil {
				t.Fatalf("round %d port %d: %v", round, port, err)
			}
			alsaEventually(t, "the reader to take a message", alsaHang, drained)
		}
	}
	rest := alsaPattern(200, 9)[1:]
	legit.sysex(p, rest)
	alsaEventually(t, "the librarian's dump", alsaHang, func() bool { _, n := c.all(); return n >= 1 })
	time.Sleep(100 * time.Millisecond)

	c.mu.Lock()
	want := append(append([]byte(nil), first...), rest...)
	if len(c.chunks) != 1 || !bytes.Equal(c.chunks[0], want) {
		t.Errorf("the handler got %d messages, want the librarian's alone, %d bytes: %s", len(c.chunks), len(want), alsaSummary(c.chunks))
	}
	c.mu.Unlock()
	if peak := p.sx.peak.Load(); peak > clientMax+totalMax/4 {
		t.Errorf("the reassembly held %d bytes at the most, the share of one client is %d", peak, clientMax)
	}
	if d := p.Stats().RxDropped; d < 2*256-40 {
		t.Errorf("RxDropped = %d, want most of the 512 hostile messages", d)
	}
	// One, and one more for every alsaDropWarnEvery the test took.
	if got, max := strings.Count(log.String(), "more unfinished SysEx"), 1+int(time.Since(started)/alsaDropWarnEvery); got < 1 || got > max {
		t.Errorf("%d warnings about the memory bound, want 1 to %d (rate-limited):\n%s", got, max, log.String())
	}
	t.Logf("peak %d bytes held, RxDropped %d", p.sx.peak.Load(), p.Stats().RxDropped)
}

// ---- the layout, as the compiler sees it -------------------------------------

// TestAlsaLayoutAgainstTheCompiler closes the loop the portable test leaves open: it
// asks gcc what the uapi header says, so a table entry written from memory (and
// wrong in the same way as the struct it describes) cannot pass. It found a
// transposed pair of fields in snd_seq_query_subs once.
func TestAlsaLayoutAgainstTheCompiler(t *testing.T) {
	gcc, err := exec.LookPath("gcc")
	if err != nil {
		t.Skip("gcc not installed")
	}
	facts := alsaLayoutFacts()
	var src strings.Builder
	src.WriteString("#include <stdio.h>\n#include <stddef.h>\n#include <sys/ioctl.h>\n#include <sound/asequencer.h>\nint main(void) {\n")
	var asked []alsaLayoutFact
	for _, f := range facts {
		if f.expr != "" {
			fmt.Fprintf(&src, "printf(\"%%llu\\n\", (unsigned long long)(%s));\n", f.expr)
			asked = append(asked, f)
		}
	}
	src.WriteString("return 0;\n}\n")

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "layout.c"), []byte(src.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(gcc, "-o", filepath.Join(dir, "layout"), filepath.Join(dir, "layout.c")).CombinedOutput(); err != nil {
		if bytes.Contains(out, []byte("asequencer.h")) {
			t.Skip("kernel headers (sound/asequencer.h) not installed")
		}
		t.Fatalf("compiling the layout probe: %v\n%s", err, out)
	}
	out, err := exec.Command(filepath.Join(dir, "layout")).Output()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(string(out))
	if len(lines) != len(asked) {
		t.Fatalf("probe printed %d values for %d expressions", len(lines), len(asked))
	}
	for i, f := range asked {
		got, _ := strconv.ParseUint(lines[i], 10, 64)
		if got != f.want || got != f.got {
			t.Errorf("%s: the compiler says %#x, the table %#x, this package %#x", f.expr, got, f.want, f.got)
		}
	}
	t.Logf("%d sizes, offsets, constants and ioctl numbers agree with the compiler", len(asked))
}
