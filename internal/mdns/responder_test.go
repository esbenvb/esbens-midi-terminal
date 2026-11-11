package mdns

import (
	"net/netip"
	"time"
)

// A fake responder stands in for another machine's mDNS stack. Each personality
// reproduces the habits of a real family of stacks that the browser has to cope
// with; all of them compress names, as real stacks do.

type personality int

const (
	// avahiStyle: a legacy-unicast query is answered by unicast with the query's
	// ID, in at most 512 bytes, every record in the answer section, TTLs capped at
	// 10 and the cache-flush bit off; a legacy query carrying known answers is
	// dropped. Multicast queries get multicast answers with the extras in the
	// additional section and known-answer suppression.
	avahiStyle personality = iota
	// appleStyle: legacy replies keep the extras (SRV, TXT, A) in the additional
	// section and are not size-limited; otherwise as above.
	appleStyle
	// embeddedStyle: ignores legacy-unicast queries altogether and only ever
	// multicasts, with everything in the answer section.
	embeddedStyle
	// omittingStyle: volunteers nothing beyond what was asked (PTR only for a
	// browse), on both lanes, so every missing piece must be asked for.
	omittingStyle
	// ptrOnlyStyle: answers PTR questions with the PTR record alone and nothing
	// else, whatever is asked: a host whose service records cannot be had.
	ptrOnlyStyle
)

func (p personality) String() string {
	return [...]string{"avahi", "apple", "embedded", "omitting", "ptr-only"}[p]
}

// svc is a service a responder announces.
type svc struct {
	label string
	port  uint16
	host  name
	addrs []netip.Addr
	txt   []byte // raw TXT rdata; nil means the mandatory single empty string
}

// txtOf builds TXT rdata from key=value strings.
func txtOf(kv ...string) []byte {
	if len(kv) == 0 {
		return []byte{0}
	}
	var b []byte
	for _, s := range kv {
		b = append(b, byte(len(s)))
		b = append(b, s...)
	}
	return b
}

// reply is one datagram a responder sends; unicast ones go back to the asker.
type reply struct {
	pkt       []byte
	multicast bool
}

type responder struct {
	p    personality
	addr netip.Addr
	svcs []svc

	// knownAnswerQueries counts multicast queries that carried known answers, so
	// tests can see that suppression information reached the responder.
	knownAnswerQueries int
	// legacyWithKnownAnswers counts legacy-unicast queries that carried known
	// answers (which Avahi drops and a well-behaved browser never sends).
	legacyWithKnownAnswers int
	// queries counts every query seen, by lane.
	queries [2]int
	// delay is how long every reply takes to reach the asker (a host on a Wi-Fi
	// link with power saving answers seconds late).
	delay time.Duration
	// delays, when set, replaces delay: the replies to successive queries are
	// late by successive entries, round and round.
	delays []time.Duration
	nth    int
	// noMulticast makes the responder ignore multicast queries (a phone in Wi-Fi power
	// save): it announces when told to and answers legacy-unicast queries, nothing else.
	noMulticast bool
	// browseOnly makes it answer nothing but PTR questions for the service type.
	browseOnly bool
}

// lateness is how late the replies to the next query that is answered go out.
func (r *responder) lateness() time.Duration {
	if len(r.delays) == 0 {
		return r.delay
	}
	d := r.delays[r.nth%len(r.delays)]
	r.nth++
	return d
}

const (
	ptrTTL  = 4500
	hostTTL = 120
)

func (s svc) txtData() []byte {
	if s.txt == nil {
		return []byte{0}
	}
	return s.txt
}

// records returns the PTR, SRV and TXT records of s and its address records,
// with TTLs capped at ttlCap when it is non-zero (legacy replies) and the flush
// bit on the unique ones when flush is set.
func (s svc) records(ttlCap uint32, flush bool) (ptr, srv, txt record, addrs []record) {
	capTTL := func(t uint32) uint32 {
		if ttlCap != 0 && t > ttlCap {
			return ttlCap
		}
		return t
	}
	in := instanceName(s.label)
	ptr = record{name: svcLabels, typ: typePTR, ttl: capTTL(ptrTTL), ptr: in}
	srv = record{name: in, typ: typeSRV, ttl: capTTL(hostTTL), flush: flush, port: s.port, target: s.host}
	txt = record{name: in, typ: typeTXT, ttl: capTTL(ptrTTL), flush: flush, txt: s.txtData()}
	for _, a := range s.addrs {
		t := typeA
		if a.Is6() {
			t = typeAAAA
		}
		addrs = append(addrs, record{name: s.host, typ: t, ttl: capTTL(hostTTL), flush: flush, addr: a})
	}
	return
}

// announce is the unsolicited multicast a host sends when a service comes up:
// everything in the answer section, genuine TTLs, flush bits on unique records.
func (r *responder) announce() [][]byte {
	var out [][]byte
	for _, s := range r.svcs {
		ptr, srv, txt, addrs := s.records(0, true)
		m := message{response: true, answers: append([]record{ptr, srv, txt}, addrs...)}
		b, err := m.encode()
		if err != nil {
			panic(err)
		}
		out = append(out, b)
	}
	return out
}

// goodbye is the same announcement with every TTL zero.
func (r *responder) goodbye() [][]byte {
	var out [][]byte
	for _, s := range r.svcs {
		ptr, srv, txt, addrs := s.records(0, true)
		all := append([]record{ptr, srv, txt}, addrs...)
		for i := range all {
			all[i].ttl = 0
		}
		m := message{response: true, answers: all}
		b, err := m.encode()
		if err != nil {
			panic(err)
		}
		out = append(out, b)
	}
	return out
}

// answer returns this responder's replies to a query that arrived raw. legacy
// says the query came from a port other than 5353, i.e. wants a unicast reply.
func (r *responder) answer(raw []byte, legacy bool) []reply {
	q, err := decode(raw)
	if err != nil || q.response {
		return nil
	}
	lane := 1
	if legacy {
		lane = 0
	}
	r.queries[lane]++
	known := len(q.answers) > 0
	if known {
		if legacy {
			r.legacyWithKnownAnswers++
		} else {
			r.knownAnswerQueries++
		}
	}
	if legacy && r.p == embeddedStyle {
		return nil
	}
	if !legacy && r.noMulticast {
		return nil
	}
	if legacy && r.p == avahiStyle && (len(q.answers) > 0 || len(q.authority) > 0) {
		return nil // "Invalid legacy unicast query packet"
	}

	var ttlCap uint32
	if legacy {
		ttlCap = 10
	}
	flush := !legacy
	var answers, extra []record
	seen := map[string]bool{}
	add := func(dst *[]record, rr record) {
		k := string(rune(rr.typ)) + rr.name.key() + rr.ptr.key() + rr.addr.String()
		if !seen[k] {
			seen[k] = true
			*dst = append(*dst, rr)
		}
	}
	for _, qq := range q.questions {
		for _, s := range r.svcs {
			ptr, srv, txt, addrs := s.records(ttlCap, flush)
			if (r.p == ptrOnlyStyle || r.browseOnly) && qq.typ != typePTR {
				continue
			}
			switch {
			case qq.typ == typePTR && qq.name.equal(svcLabels):
				if r.suppressed(q, ptr) {
					continue
				}
				add(&answers, ptr)
				switch r.p {
				case omittingStyle, ptrOnlyStyle:
				case embeddedStyle:
					add(&answers, srv)
					add(&answers, txt)
					for _, a := range addrs {
						add(&answers, a)
					}
				case avahiStyle:
					dst := &extra
					if legacy {
						dst = &answers // Avahi's legacy reply has no additional section
					}
					add(dst, srv)
					add(dst, txt)
					for _, a := range addrs {
						add(dst, a)
					}
				case appleStyle:
					add(&extra, srv)
					add(&extra, txt)
					for _, a := range addrs {
						add(&extra, a)
					}
				}
			case qq.typ == typeSRV && qq.name.equal(instanceName(s.label)):
				add(&answers, srv)
			case qq.typ == typeTXT && qq.name.equal(instanceName(s.label)):
				add(&answers, txt)
			case (qq.typ == typeA || qq.typ == typeAAAA) && qq.name.equal(s.host):
				for _, a := range addrs {
					if (qq.typ == typeA) == a.addr.Is4() {
						add(&answers, a)
					}
				}
			}
		}
	}
	if len(answers) == 0 {
		return nil
	}
	m := message{response: true, answers: answers, additional: extra}
	if legacy {
		m.id = q.id
		m.questions = q.questions
	}
	b, err := m.encode()
	if err != nil {
		panic(err)
	}
	if legacy && r.p == avahiStyle {
		// Records that do not fit 512 bytes are dropped, last first.
		for len(b) > 512 {
			switch {
			case len(m.additional) > 0:
				m.additional = m.additional[:len(m.additional)-1]
			default:
				m.answers = m.answers[:len(m.answers)-1]
			}
			if b, err = m.encode(); err != nil {
				panic(err)
			}
		}
	}
	return []reply{{pkt: b, multicast: !legacy}}
}

// suppressed implements RFC 6762 section 7.1: stay silent about a record the
// asker lists as a known answer with at least half its TTL left.
func (r *responder) suppressed(q message, ptr record) bool {
	for _, k := range q.answers {
		if k.typ == typePTR && k.ptr.equal(ptr.ptr) && k.ttl >= ptr.ttl/2 {
			return true
		}
	}
	return false
}
