// Package discover finds RTP-MIDI (AppleMIDI) endpoints on the network by
// browsing Bonjour / DNS-SD for _apple-midi._udp.
//
// The one hard requirement is that Endpoint.Name is the service instance name
// exactly as the announcer published it: it becomes the name of a local MIDI
// device, and vendor software finds the device by that name. So the macOS
// implementation asks the system's own DNS-SD API for the name instead of
// parsing DNS ourselves, and every implementation is held to
// internal/namematrix.
package discover

import (
	"context"
	"errors"
	"net/netip"
	"strings"
)

// ServiceType is the DNS-SD service type of AppleMIDI endpoints.
const ServiceType = "_apple-midi._udp"

// ErrNotFound is returned by Resolve when the service cannot be resolved.
var ErrNotFound = errors.New("discover: service not found")

// Endpoint is one discovered RTP-MIDI endpoint.
type Endpoint struct {
	// Name is the DNS-SD instance name, verbatim, unescaped, UTF-8.
	Name string
	// Host is the mDNS host name the service runs on ("emm.local.").
	Host string
	// Addrs are the host's addresses, the likeliest to be reachable first: with
	// the pure-Go browser, IPv4 addresses inside a subnet of an interface the
	// service was heard on come first, then other IPv4 addresses (an alias, VPN
	// or bridge address of the same host), then IPv6 ones, each group in numeric
	// order; the macOS system browser lists IPv4 first in arrival order. The
	// order says nothing about whether an address can actually be reached.
	Addrs []netip.Addr
	// Port is the AppleMIDI control port (the data port is Port+1).
	Port int
	// Local is true when the service is announced from this machine (it is
	// visible on the loopback or local-only interface), such as this Mac's own
	// Network MIDI session. A bridge normally ignores those.
	Local bool
	// TXT holds the service's TXT record as key/value pairs.
	TXT map[string]string
}

// Target returns the host to dial for this endpoint: the first IPv4 address
// (with the pure-Go browser, the first one in the subnet of an interface the
// service was heard on, if any), else the first address (then an IPv6 one;
// link-local ones carry their zone).
func (e Endpoint) Target() (host string, ok bool) {
	for _, a := range e.Addrs {
		if a.Is4() {
			return a.String(), true
		}
	}
	if len(e.Addrs) > 0 {
		return e.Addrs[0].String(), true
	}
	return "", false
}

// Equal reports whether two endpoints would be dialled identically.
func (e Endpoint) Equal(o Endpoint) bool {
	if e.Name != o.Name || e.Host != o.Host || e.Port != o.Port || e.Local != o.Local ||
		len(e.Addrs) != len(o.Addrs) || len(e.TXT) != len(o.TXT) {
		return false
	}
	for i := range e.Addrs {
		if e.Addrs[i] != o.Addrs[i] {
			return false
		}
	}
	for k, v := range e.TXT {
		if ov, ok := o.TXT[k]; !ok || ov != v {
			return false
		}
	}
	return true
}

// EventKind says what happened to an endpoint.
type EventKind int

const (
	// Added: the endpoint appeared, or something about it changed (address,
	// port, TXT). Receivers treat it as "this is the endpoint now".
	Added EventKind = iota + 1
	// Removed: the endpoint is gone from the network.
	Removed
)

func (k EventKind) String() string {
	switch k {
	case Added:
		return "added"
	case Removed:
		return "removed"
	}
	return "unknown"
}

// Event is one change in the set of endpoints.
type Event struct {
	Kind     EventKind
	Endpoint Endpoint
}

// Discoverer finds endpoints.
type Discoverer interface {
	// Browse starts watching the network. It first reports every endpoint that
	// is already there, then changes, until ctx ends (the channel is then
	// closed). An endpoint is reported only once its address is known, and once
	// per name however many network interfaces it is visible on.
	Browse(ctx context.Context) (<-chan Event, error)

	// Resolve looks the named endpoint up again, right now. Used before
	// re-dialling, since a host can change address while keeping its name.
	Resolve(ctx context.Context, name string) (Endpoint, error)

	Close() error
}

// parseTXT decodes a DNS-SD TXT record (a series of length-prefixed strings).
// Strings without "=" become keys with an empty value; malformed tails are
// ignored.
func parseTXT(b []byte) map[string]string {
	m := map[string]string{}
	for len(b) > 0 {
		n := int(b[0])
		b = b[1:]
		if n > len(b) {
			break
		}
		kv := string(b[:n])
		b = b[n:]
		if kv == "" {
			continue
		}
		k, v, _ := strings.Cut(kv, "=")
		if _, dup := m[k]; !dup { // first one wins, as in RFC 6763
			m[k] = v
		}
	}
	return m
}
