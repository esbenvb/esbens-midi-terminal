package mdns

import (
	"context"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// Where is the group joined by the interface's first IPv4 address (so that an
// interface whose first address changes, a link-local one next to the real one, has
// to be joined again), and where by interface index? That is what x/net does for the
// call the Browser makes (ipv4.PacketConn.JoinGroup), per platform. The table below
// is written down from x/net's sources (ipv4/sys_*.go, ssoJoinGroup) and does not
// refer to the constant it checks.
var joinsByAddrOn = map[string]bool{
	"linux": false, "darwin": false, "freebsd": false, // MCAST_JOIN_GROUP, an interface index
	"windows": true, "netbsd": true, "openbsd": true, "dragonfly": true, // IP_ADD_MEMBERSHIP, an address
}

func TestJoinsByAddrIsWhatXNetDoesOnThisPlatform(t *testing.T) {
	want, ok := joinsByAddrOn[runtime.GOOS]
	if !ok {
		t.Skipf("no shared socket on %s", runtime.GOOS)
	}
	if joinsByAddr != want {
		t.Errorf("joinsByAddr = %v on %s, x/net joins by address = %v", joinsByAddr, runtime.GOOS, want)
	}
}

// The same against the source of the x/net version in use, when the module cache has
// it: an upgrade that changes how a platform joins must not go unnoticed.
func TestJoinsByAddrAgreesWithTheXNetSource(t *testing.T) {
	file := map[string]string{
		"linux": "sys_linux.go", "darwin": "sys_darwin.go", "freebsd": "sys_freebsd.go", "windows": "sys_windows.go",
		"dragonfly": "sys_dragonfly.go", "netbsd": "sys_bsd.go", "openbsd": "sys_bsd.go",
	}[runtime.GOOS]
	if file == "" {
		t.Skipf("no shared socket on %s", runtime.GOOS)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "go", "list", "-m", "-f", "{{.Dir}}", "golang.org/x/net").Output()
	dir := strings.TrimSpace(string(out))
	if err != nil {
		t.Skipf("cannot locate golang.org/x/net: %v", err)
	}
	if dir == "" {
		t.Skip("golang.org/x/net is not in the module cache")
	}
	src, err := os.ReadFile(filepath.Join(dir, "ipv4", file))
	if err != nil {
		t.Skipf("cannot read x/net's %s: %v", file, err)
	}
	var join string
	for _, line := range strings.Split(string(src), "\n") {
		if strings.Contains(line, "ssoJoinGroup:") {
			join = line
		}
	}
	if join == "" {
		t.Fatalf("no ssoJoinGroup in x/net's %s: its layout changed, check how JoinGroup finds the interface", file)
	}
	byAddr := strings.Contains(join, "ssoTypeIPMreq}") || strings.Contains(join, "ssoTypeIPMreq,")
	byIndex := strings.Contains(join, "ssoTypeGroupReq") || strings.Contains(join, "ssoTypeIPMreqn")
	if byAddr == byIndex {
		t.Fatalf("cannot tell from x/net's %s how the group is joined: %s", file, strings.TrimSpace(join))
	}
	if joinsByAddr != byAddr {
		t.Errorf("joinsByAddr = %v, but x/net's %s joins by address = %v: %s", joinsByAddr, file, byAddr, strings.TrimSpace(join))
	}
}

// The engine, without the constant to go by: a link-local address that the system
// lists in front of the real one (avahi-autoipd, NetworkManager's link-local
// method) leaves an interface alone where the
// group membership does not depend on it (index: Linux, macOS, FreeBSD) and rebuilds
// it where it does.
func TestLinkLocalAddressListedFirstOnThisPlatform(t *testing.T) {
	rebuild, ok := joinsByAddrOn[runtime.GOOS]
	if !ok {
		t.Skipf("no shared socket on %s", runtime.GOOS)
	}
	real := mkIface(2, "eth0", "10.94.0.1/24")
	withLL := mkIface(2, "eth0", "169.254.9.9/16", "10.94.0.1/24")
	for _, add := range []bool{true, false} {
		h := newHarness(t, withLanes(true, true))
		start, to := real, withLL
		if !add {
			start, to = withLL, real
		}
		r := &responder{p: avahiStyle, addr: netip.MustParseAddr("10.94.0.50"), svcs: []svc{oneService("Digitakt")}}
		r.svcs[0].addrs = []netip.Addr{r.addr}
		h.segment[2] = []*responder{r}
		h.setIfaces(start)
		h.run(10 * time.Second)
		h.drain()
		h.ifaces = []Iface{to}
		h.run(12 * time.Second)
		got := kinds(h.drain())
		if rebuilt := len(h.h.closedQ) != 0; rebuilt != rebuild {
			t.Errorf("%s, link-local added=%v: rebuilt = %v, want %v (events %q)", runtime.GOOS, add, rebuilt, rebuild, got)
		}
		if !rebuild && len(got) != 0 {
			t.Errorf("%s, link-local added=%v: events %q for an address the group membership does not depend on", runtime.GOOS, add, got)
		}
		if rebuild && !slices.Equal(got, []string{"removed:Digitakt", "added:Digitakt"}) {
			t.Errorf("%s, link-local added=%v: events %q, want the interface rebuilt", runtime.GOOS, add, got)
		}
	}
}
