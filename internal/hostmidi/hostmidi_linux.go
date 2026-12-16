//go:build linux && (amd64 || arm64)

package hostmidi

// Linux: the ALSA sequencer ports of the sound card that snd-usb-audio makes
// for the device. The card's sequencer client is named after the USB product
// ("EMM MIDI server") and, on kernels that read the jacks' string descriptors,
// each port is "<product> <jack name>" ("EMM MIDI server JT MINI"). Older
// kernels name them "<product> MIDI <n>", which says nothing about the
// instrument; List says so.
//
// Changes are found by listing the ports once a second.

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"emmterm/internal/vport"
)

const pollEvery = time.Second

type alsaSystem struct {
	seq *vport.HWSeq

	changes chan struct{}
	stop    chan struct{}
	once    sync.Once
	wg      sync.WaitGroup
}

// New opens the sequencer client that reads and writes the device's ports.
func New(clientName string) (System, error) {
	seq, err := vport.OpenHWSeq(clientName)
	if err != nil {
		return nil, err
	}
	s := &alsaSystem{seq: seq, changes: make(chan struct{}, 1), stop: make(chan struct{})}
	s.wg.Add(1)
	go s.poll()
	return s, nil
}

func snapshot(ports []vport.HWPort) string {
	var b strings.Builder
	for _, p := range ports {
		fmt.Fprintf(&b, "%d:%d %q %q %v %v\n", p.Client, p.Port, p.ClientName, p.Name, p.Readable, p.Writable)
	}
	return b.String()
}

func (s *alsaSystem) poll() {
	defer s.wg.Done()
	t := time.NewTicker(pollEvery)
	defer t.Stop()
	ports, _ := s.seq.Ports()
	last := snapshot(ports)
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
		}
		ports, err := s.seq.Ports()
		if err != nil {
			continue
		}
		if now := snapshot(ports); now != last {
			last = now
			select {
			case s.changes <- struct{}{}:
			default:
			}
		}
	}
}

func (s *alsaSystem) Changes() <-chan struct{} { return s.changes }

func (s *alsaSystem) DeviceNames() []string {
	ports, _ := s.seq.Ports()
	var out []string
	for _, p := range ports {
		if len(out) == 0 || out[len(out)-1] != p.ClientName {
			out = append(out, p.ClientName)
		}
	}
	return out
}

// ref packs a port address into a Jack ref (never 0).
func ref(p vport.HWPort) uint32 { return 1<<16 | uint32(p.Client)<<8 | uint32(p.Port) }

// ErrNoJackNames is what List returns when the device's ports are numbered,
// not named after the jacks.
var ErrNoJackNames = errors.New("hostmidi: this kernel names the device's MIDI ports by number (\"MIDI 1\"), not after their jacks, so the instruments behind them cannot be told apart; a newer kernel names them")

func (s *alsaSystem) List(device string) ([]Jack, error) {
	ports, err := s.seq.Ports()
	if err != nil {
		return nil, err
	}
	var out []Jack
	numbered := false
	for _, p := range ports {
		if !strings.EqualFold(p.ClientName, device) {
			continue
		}
		pn, ok := ParsePortName(p.Name, p.ClientName)
		if !ok {
			continue
		}
		if pn.Jack == "" {
			numbered = true
			continue
		}
		j := Jack{Name: pn.Jack}
		if p.Readable {
			j.Source = ref(p)
		}
		if p.Writable {
			j.Dest = ref(p)
		}
		out = append(out, j)
	}
	if len(out) == 0 && numbered {
		return nil, ErrNoJackNames
	}
	return out, nil
}

func (s *alsaSystem) Open(j Jack, recv func([]byte)) (Link, error) {
	r := j.Source
	if r == 0 {
		r = j.Dest
	}
	p := vport.HWPort{Client: uint8(r >> 8), Port: uint8(r), Name: j.Name, Readable: j.Source != 0, Writable: j.Dest != 0}
	return s.seq.Connect(p, recv)
}

func (s *alsaSystem) Close() error {
	var err error
	s.once.Do(func() {
		close(s.stop)
		s.wg.Wait()
		err = s.seq.Close()
	})
	return err
}
