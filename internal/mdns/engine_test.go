package mdns

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"emmterm/internal/namematrix"
)

var (
	ethA   = mkIface(2, "eth0", "192.168.1.5/24")
	devIP  = netip.MustParseAddr("192.168.1.50")
	devSrc = "192.168.1.50:5353"
)

func oneService(label string) svc {
	return svc{label: label, port: 5004, host: name{"emm", "local"}, addrs: []netip.Addr{devIP}, txt: txtOf("emm=1", "ver=0.1")}
}

// Every personality of responder, and every name, must come out byte for byte,
// once, with the right port, address and TXT. This is the project's reason to
// exist, pushed through the whole engine.
func TestNamesSurviveEveryResponderPersonality(t *testing.T) {
	for _, p := range []personality{avahiStyle, appleStyle, embeddedStyle, omittingStyle} {
		for _, n := range matrixNames() {
			t.Run(p.String()+"/"+safeName(n), func(t *testing.T) {
				h := newHarness(t)
				h.segment[2] = []*responder{{p: p, addr: devIP, svcs: []svc{oneService(n)}}}
				h.setIfaces(ethA)
				h.run(10 * time.Second)

				evs := h.drain()
				if got := names(evs, Added); len(got) != 1 || got[0] != n {
					t.Fatalf("Added = %q, want exactly %q", got, n)
				}
				in := evs[0].Instance
				if in.Port != 5004 || !slices.Equal(in.Addrs, []netip.Addr{devIP}) || in.Host != "emm.local." {
					t.Errorf("instance = %+v", in)
				}
				if in.TXT["emm"] != "1" || in.TXT["ver"] != "0.1" || len(in.TXT) != 2 {
					t.Errorf("TXT = %v", in.TXT)
				}
				if in.Local {
					t.Error("a service on another machine reported as Local")
				}
			})
		}
	}
}

func safeName(n string) string {
	var b strings.Builder
	for _, r := range n {
		if r < 0x20 || r > 0x7e {
			b.WriteString("_")
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func TestMatrixIsIncludedInNames(t *testing.T) {
	for _, n := range namematrix.Names {
		if !slices.Contains(matrixNames(), n) {
			t.Errorf("namematrix name %q is not under test", n)
		}
	}
}
