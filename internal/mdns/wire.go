package mdns

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
)

// This file is the DNS wire codec. It decodes only the record types a DNS-SD
// browser needs (PTR, SRV, TXT, A, AAAA) and skips the rest, and it hands back
// names as lists of raw labels (see name). It is written for hostile input:
// every offset is bounds-checked, compression pointers may only point strictly
// backwards (so no loop can exist), a name may not exceed 255 octets once
// expanded, and a header that claims more records than the datagram could
// physically hold is rejected before anything is allocated.

// rrType is a DNS record type.
type rrType uint16

// The record types this package reads or sends.
const (
	typeA    rrType = 1
	typePTR  rrType = 12
	typeTXT  rrType = 16
	typeAAAA rrType = 28
	typeSRV  rrType = 33
)

const (
	classIN = 1

	// topBit is the top bit of the class field: "unicast response wanted" (QU) in
	// a question, "cache flush" in a resource record (RFC 6762 sections 5.4, 10.2).
	// It must be masked off before the class is compared.
	topBit = 0x8000

	flagResponse  = 0x8000
	flagAuthority = 0x0400 // AA, set by responders on answers
	flagTruncated = 0x0200

	headerLen = 12

	// maxPacket is the largest mDNS message RFC 6762 section 17 allows, and the
	// size of every receive buffer.
	maxPacket = 9000
)

// errMalformed is returned for any message that cannot be decoded.
var errMalformed = errors.New("mdns: malformed message")

// question is one entry of the question section.
type question struct {
	name    name
	typ     rrType
	unicast bool // the QU bit; this package never sets it
}

// record is one decoded resource record. Which of the data fields is meaningful
// depends on typ.
type record struct {
	name  name
	typ   rrType
	class uint16 // with the cache-flush bit already masked off
	flush bool   // the cache-flush bit
	ttl   uint32

	ptr    name       // typePTR
	target name       // typeSRV
	port   uint16     // typeSRV
	prio   uint16     // typeSRV
	weight uint16     // typeSRV
	txt    []byte     // typeTXT: the raw RDATA, length-prefixed strings
	addr   netip.Addr // typeA, typeAAAA
}

// message is a decoded DNS message.
type message struct {
	id         uint16
	response   bool
	truncated  bool
	opcode     uint8 // the header's OPCODE; mDNS only knows 0 (RFC 6762 section 18.3)
	rcode      uint8 // the header's RCODE; mDNS only knows 0 (section 18.11)
	questions  []question
	answers    []record
	authority  []record
	additional []record
}

// records returns every resource record in the message, in wire order. A
// browser treats the three sections alike: Avahi puts SRV, TXT and A in the
// answer section of a legacy-unicast reply where Apple's mDNSResponder uses the
// additional section.
func (m *message) records() []record {
	all := make([]record, 0, len(m.answers)+len(m.authority)+len(m.additional))
	all = append(all, m.answers...)
	all = append(all, m.authority...)
	return append(all, m.additional...)
}

// readName decodes the name at off, following compression pointers, and returns
// it together with the offset just past the name's own encoding (not past
// anything a pointer led to).
func readName(msg []byte, off int) (name, int, error) {
	var labels name
	next := -1
	total := 1 // the root label
	for hops := 0; hops < 128; {
		if off >= len(msg) {
			return nil, 0, errMalformed
		}
		c := int(msg[off])
		switch c & 0xC0 {
		case 0x00:
			if c == 0 {
				if next < 0 {
					next = off + 1
				}
				return labels, next, nil
			}
			if off+1+c > len(msg) {
				return nil, 0, errMalformed
			}
			if total += c + 1; total > maxName {
				return nil, 0, errMalformed
			}
			labels = append(labels, string(msg[off+1:off+1+c]))
			off += 1 + c
		case 0xC0:
			if off+2 > len(msg) {
				return nil, 0, errMalformed
			}
			ptr := int(binary.BigEndian.Uint16(msg[off:]) & 0x3FFF)
			if next < 0 {
				next = off + 2
			}
			// A pointer must point strictly backwards: that alone makes every
			// pointer chain finite, so there are no loops to detect.
			if ptr >= off {
				return nil, 0, errMalformed
			}
			off = ptr
			hops++
		default:
			// 0x40 and 0x80 label types are reserved (RFC 6891 section 6.1.1).
			return nil, 0, errMalformed
		}
	}
	return nil, 0, errMalformed
}

// decode parses msg. The records decoded before an error are still returned
// with it: each is individually well-formed, and one bad record should not hide
// the good ones in front of it.
func decode(msg []byte) (message, error) {
	var m message
	if len(msg) < headerLen {
		return m, errMalformed
	}
	m.id = binary.BigEndian.Uint16(msg)
	flags := binary.BigEndian.Uint16(msg[2:])
	m.response = flags&flagResponse != 0
	m.truncated = flags&flagTruncated != 0
	m.opcode = uint8(flags >> 11 & 0xF)
	m.rcode = uint8(flags & 0xF)
	qd := int(binary.BigEndian.Uint16(msg[4:]))
	an := int(binary.BigEndian.Uint16(msg[6:]))
	ns := int(binary.BigEndian.Uint16(msg[8:]))
	ar := int(binary.BigEndian.Uint16(msg[10:]))
	// The smallest question is 5 octets and the smallest record 11, so counts
	// that do not fit are a lie; refuse before allocating for them.
	if qd*5+(an+ns+ar)*11 > len(msg)-headerLen {
		return m, errMalformed
	}

	off := headerLen
	for i := 0; i < qd; i++ {
		n, o, err := readName(msg, off)
		if err != nil || o+4 > len(msg) {
			return m, errMalformed
		}
		cls := binary.BigEndian.Uint16(msg[o+2:])
		m.questions = append(m.questions, question{name: n, typ: rrType(binary.BigEndian.Uint16(msg[o:])), unicast: cls&topBit != 0})
		off = o + 4
	}

	for i := 0; i < an+ns+ar; i++ {
		n, o, err := readName(msg, off)
		if err != nil || o+10 > len(msg) {
			return m, errMalformed
		}
		cls := binary.BigEndian.Uint16(msg[o+2:])
		rr := record{
			name:  n,
			typ:   rrType(binary.BigEndian.Uint16(msg[o:])),
			class: cls &^ topBit,
			flush: cls&topBit != 0,
			ttl:   binary.BigEndian.Uint32(msg[o+4:]),
		}
		rdlen := int(binary.BigEndian.Uint16(msg[o+8:]))
		rd := o + 10
		end := rd + rdlen
		if end > len(msg) {
			return m, errMalformed
		}
		keep := true
		switch rr.typ {
		case typePTR:
			if rr.ptr, _, err = readName(msg[:end], rd); err != nil {
				return m, err
			}
		case typeSRV:
			if rdlen < 7 {
				return m, errMalformed
			}
			rr.prio = binary.BigEndian.Uint16(msg[rd:])
			rr.weight = binary.BigEndian.Uint16(msg[rd+2:])
			rr.port = binary.BigEndian.Uint16(msg[rd+4:])
			if rr.target, _, err = readName(msg[:end], rd+6); err != nil {
				return m, err
			}
		case typeTXT:
			rr.txt = append([]byte(nil), msg[rd:end]...)
		case typeA:
			keep = rdlen == 4
			if keep {
				rr.addr = netip.AddrFrom4([4]byte(msg[rd:end]))
			}
		case typeAAAA:
			keep = rdlen == 16
			if keep {
				rr.addr = netip.AddrFrom16([16]byte(msg[rd:end]))
			}
		default:
			keep = false // a type a browser has no use for
		}
		if keep {
			switch {
			case i < an:
				m.answers = append(m.answers, rr)
			case i < an+ns:
				m.authority = append(m.authority, rr)
			default:
				m.additional = append(m.additional, rr)
			}
		}
		off = end
	}
	return m, nil
}

// encoder builds one message with name compression, as real stacks do, so
// that what this package sends (and what the tests' fake responders send) has
// the pointer structure real packets have.
type encoder struct {
	b    []byte
	comp map[string]int // suffix (length-prefixed raw labels) -> offset of its first occurrence
}

// maxPointer is the largest offset a compression pointer can address.
const maxPointer = 0x3FFF

// putName appends n, replacing the longest already-written suffix with a pointer.
func (e *encoder) putName(n name) error {
	if n.wireLen() > maxName {
		return fmt.Errorf("mdns: name of %d octets exceeds %d", n.wireLen(), maxName)
	}
	for i := range n {
		if len(n[i]) == 0 || len(n[i]) > maxLabel {
			return fmt.Errorf("mdns: label of %d octets (must be 1 to %d)", len(n[i]), maxLabel)
		}
		k := suffixKey(n[i:])
		if off, ok := e.comp[k]; ok {
			e.b = binary.BigEndian.AppendUint16(e.b, 0xC000|uint16(off))
			return nil
		}
		if len(e.b) <= maxPointer {
			e.comp[k] = len(e.b)
		}
		e.b = append(e.b, byte(len(n[i])))
		e.b = append(e.b, n[i]...)
	}
	e.b = append(e.b, 0)
	return nil
}

// suffixKey identifies a run of labels exactly (no case folding: a pointer must
// reproduce the bytes it replaces).
func suffixKey(n name) string {
	var b []byte
	for _, l := range n {
		b = append(b, byte(len(l)))
		b = append(b, l...)
	}
	return string(b)
}

func (e *encoder) putRecord(rr record) error {
	if err := e.putName(rr.name); err != nil {
		return err
	}
	cls := rr.class
	if cls == 0 {
		cls = classIN
	}
	if rr.flush {
		cls |= topBit
	}
	e.b = binary.BigEndian.AppendUint16(e.b, uint16(rr.typ))
	e.b = binary.BigEndian.AppendUint16(e.b, cls)
	e.b = binary.BigEndian.AppendUint32(e.b, rr.ttl)
	lenAt := len(e.b)
	e.b = append(e.b, 0, 0)
	switch rr.typ {
	case typePTR:
		if err := e.putName(rr.ptr); err != nil {
			return err
		}
	case typeSRV:
		e.b = binary.BigEndian.AppendUint16(e.b, rr.prio)
		e.b = binary.BigEndian.AppendUint16(e.b, rr.weight)
		e.b = binary.BigEndian.AppendUint16(e.b, rr.port)
		if err := e.putName(rr.target); err != nil {
			return err
		}
	case typeTXT:
		e.b = append(e.b, rr.txt...)
	case typeA:
		if !rr.addr.Is4() {
			return errors.New("mdns: A record needs an IPv4 address")
		}
		a := rr.addr.As4()
		e.b = append(e.b, a[:]...)
	case typeAAAA:
		if !rr.addr.Is6() {
			return errors.New("mdns: AAAA record needs an IPv6 address")
		}
		a := rr.addr.As16()
		e.b = append(e.b, a[:]...)
	default:
		return fmt.Errorf("mdns: cannot encode record type %d", rr.typ)
	}
	binary.BigEndian.PutUint16(e.b[lenAt:], uint16(len(e.b)-lenAt-2))
	return nil
}

// encode serialises m. The question, answer, authority and additional sections
// are written in that order, each name compressed against everything before it.
func (m *message) encode() ([]byte, error) {
	e := &encoder{b: make([]byte, headerLen, 256), comp: map[string]int{}}
	binary.BigEndian.PutUint16(e.b, m.id)
	var flags uint16
	if m.response {
		flags |= flagResponse | flagAuthority
	}
	if m.truncated {
		flags |= flagTruncated
	}
	binary.BigEndian.PutUint16(e.b[2:], flags)
	binary.BigEndian.PutUint16(e.b[4:], uint16(len(m.questions)))
	binary.BigEndian.PutUint16(e.b[6:], uint16(len(m.answers)))
	binary.BigEndian.PutUint16(e.b[8:], uint16(len(m.authority)))
	binary.BigEndian.PutUint16(e.b[10:], uint16(len(m.additional)))
	for _, q := range m.questions {
		if err := e.putName(q.name); err != nil {
			return nil, err
		}
		cls := uint16(classIN)
		if q.unicast {
			cls |= topBit
		}
		e.b = binary.BigEndian.AppendUint16(e.b, uint16(q.typ))
		e.b = binary.BigEndian.AppendUint16(e.b, cls)
	}
	for _, sec := range [][]record{m.answers, m.authority, m.additional} {
		for _, rr := range sec {
			if err := e.putRecord(rr); err != nil {
				return nil, err
			}
		}
	}
	if len(e.b) > maxPacket {
		return nil, fmt.Errorf("mdns: message of %d octets exceeds %d", len(e.b), maxPacket)
	}
	return e.b, nil
}
