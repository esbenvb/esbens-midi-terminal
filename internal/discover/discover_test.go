package discover

import (
	"net/netip"
	"reflect"
	"testing"
)

func TestParseTXT(t *testing.T) {
	cases := []struct {
		in   []byte
		want map[string]string
	}{
		{nil, map[string]string{}},
		{[]byte{0}, map[string]string{}}, // an empty string is the "no TXT" record
		{[]byte("\x05emm=1"), map[string]string{"emm": "1"}},
		{[]byte("\x05emx=1"), map[string]string{"emx": "1"}}, // the box offers resend (see internal/terminal)
		{[]byte("\x05emm=1\x07ver=0.1"), map[string]string{"emm": "1", "ver": "0.1"}},
		{[]byte("\x03abc"), map[string]string{"abc": ""}},
		{[]byte("\x05a=b=c"), map[string]string{"a": "b=c"}},
		{[]byte("\x03a=1\x03a=2"), map[string]string{"a": "1"}},       // first wins
		{[]byte("\x05emm=1\x09trunc"), map[string]string{"emm": "1"}}, // truncated tail dropped
	}
	for _, c := range cases {
		if got := parseTXT(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("parseTXT(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestTargetPrefersIPv4(t *testing.T) {
	v6 := netip.MustParseAddr("fe80::1%en0")
	v4 := netip.MustParseAddr("192.168.1.50")
	if h, ok := (Endpoint{Addrs: []netip.Addr{v6, v4}}).Target(); !ok || h != "192.168.1.50" {
		t.Errorf("Target = %q, %v; want the IPv4 address", h, ok)
	}
	if h, ok := (Endpoint{Addrs: []netip.Addr{v6}}).Target(); !ok || h != "fe80::1%en0" {
		t.Errorf("Target = %q, %v; want the IPv6 address with its zone", h, ok)
	}
	if _, ok := (Endpoint{}).Target(); ok {
		t.Error("Target of an endpoint without addresses should not be ok")
	}
}

func TestEndpointEqual(t *testing.T) {
	a := Endpoint{Name: "x", Host: "h.", Port: 5004, Addrs: []netip.Addr{netip.MustParseAddr("10.0.0.1")}, TXT: map[string]string{"k": "v"}}
	b := a
	b.TXT = map[string]string{"k": "v"}
	if !a.Equal(b) {
		t.Error("identical endpoints should be equal")
	}
	b.Port = 5006
	if a.Equal(b) {
		t.Error("different ports should not be equal")
	}
}
