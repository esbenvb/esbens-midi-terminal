package rtx

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"
)

// The environment variables that make the relay lose packets on purpose, for the
// lab: LossEnv on their way to the endpoint, LossInEnv on their way from it. See
// ParseLoss.
const (
	LossEnv   = "EMMTERM_LOSS"
	LossInEnv = "EMMTERM_LOSS_IN"
)

// Loss drops packets in one direction, to try resend out. It is set with
// EMMTERM_LOSS (to the endpoint) or EMMTERM_LOSS_IN (from it), items separated by
// commas:
//
//	pct:N      lose each packet with a probability of N percent (N may have decimals)
//	burst:N    each loss that pct starts takes N packets in a row (default 1)
//	tail:N/MS  lose the last N data packets before every pause of MS milliseconds or more
//	drop:SEQ   lose the first sending of the data packet with this RTP seq (repeatable; 0x for hex)
//	seed:N     seed of the random numbers, for a run that can be repeated
//
// Only data packets, XR and XT are touched, not the session's own commands (IN, OK,
// BY, CK, RS). EMMTERM_LOSS takes the data packets and XT of the sending side and the
// XR of the receiving side; EMMTERM_LOSS_IN takes the endpoint's data packets and XT,
// before the receiving side sees them. tail and drop touch only the first sending of
// a data packet, never a resend. tail holds back the last N data
// packets until the next one comes, so it delays a stream by N packets. Not safe
// for concurrent use: the relay holds its lock around every call.
type Loss struct {
	pct     float64
	burst   int
	tailN   int
	tailGap time.Duration
	drop    map[uint16]bool
	rnd     *rand.Rand

	left   int      // packets still to lose in the current burst
	hold   [][]byte // the tail held back
	holdAt time.Time

	Dropped uint64
}

// ParseLoss reads an EMMTERM_LOSS or EMMTERM_LOSS_IN value. An empty one is no loss
// (nil).
func ParseLoss(s string) (*Loss, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	l := &Loss{burst: 1, drop: map[uint16]bool{}}
	seed := uint64(time.Now().UnixNano())
	for _, item := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '|' || r == ' ' }) {
		k, v, ok := strings.Cut(item, ":")
		if !ok {
			return nil, fmt.Errorf("loss setting: %q is not key:value", item)
		}
		bad := func() error { return fmt.Errorf("loss setting: bad %s value %q", k, v) }
		switch k {
		case "pct":
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || f < 0 || f > 100 {
				return nil, bad()
			}
			l.pct = f / 100
		case "burst":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return nil, bad()
			}
			l.burst = n
		case "tail":
			ns, ms, ok := strings.Cut(v, "/")
			n, err1 := strconv.Atoi(ns)
			m, err2 := strconv.Atoi(ms)
			if !ok || err1 != nil || err2 != nil || n < 1 || m < 1 {
				return nil, bad()
			}
			l.tailN, l.tailGap = n, time.Duration(m)*time.Millisecond
		case "drop":
			n, err := strconv.ParseUint(v, 0, 16)
			if err != nil {
				return nil, bad()
			}
			l.drop[uint16(n)] = true
		case "seed":
			n, err := strconv.ParseUint(v, 0, 64)
			if err != nil {
				return nil, bad()
			}
			seed = n
		default:
			return nil, fmt.Errorf("loss setting: unknown item %q (pct, burst, tail, drop, seed)", k)
		}
	}
	l.rnd = rand.New(rand.NewPCG(seed, seed^0x9E3779B97F4A7C15))
	return l, nil
}

// String describes the setting, for the log.
func (l *Loss) String() string {
	if l == nil {
		return "none"
	}
	var p []string
	if l.pct > 0 {
		p = append(p, fmt.Sprintf("pct:%g", l.pct*100))
		if l.burst > 1 {
			p = append(p, fmt.Sprintf("burst:%d", l.burst))
		}
	}
	if l.tailN > 0 {
		p = append(p, fmt.Sprintf("tail:%d/%d", l.tailN, l.tailGap.Milliseconds()))
	}
	if len(l.drop) > 0 {
		p = append(p, fmt.Sprintf("drop:%d seqs", len(l.drop)))
	}
	if len(p) == 0 {
		return "none"
	}
	return strings.Join(p, ",")
}

func (l *Loss) random() bool {
	if l.left > 0 {
		l.left--
		return true
	}
	if l.pct > 0 && l.rnd.Float64() < l.pct {
		l.left = l.burst - 1
		return true
	}
	return false
}

// filter passes b to send unless it is to be lost. b may be held back (tail);
// it is copied then.
func (l *Loss) filter(now time.Time, b []byte, k outKind, send func([]byte)) {
	if k == outData {
		if seq, _, ok := RTPPeek(b); ok && l.drop[seq] {
			delete(l.drop, seq)
			l.Dropped++
			return
		}
	}
	if l.random() {
		l.Dropped++
		return
	}
	if k != outData || l.tailN == 0 {
		send(b)
		return
	}
	l.hold = append(l.hold, append([]byte(nil), b...))
	l.holdAt = now
	for len(l.hold) > l.tailN {
		send(l.hold[0])
		l.hold = l.hold[1:]
	}
}

// tick loses the held tail once the pause is long enough.
func (l *Loss) tick(now time.Time) {
	if len(l.hold) > 0 && now.Sub(l.holdAt) >= l.tailGap {
		l.Dropped += uint64(len(l.hold))
		l.hold = nil
	}
}

// next is when tick has something to do.
func (l *Loss) next() (time.Time, bool) {
	if len(l.hold) == 0 {
		return time.Time{}, false
	}
	return l.holdAt.Add(l.tailGap), true
}
