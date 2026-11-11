//go:build netbsd || openbsd || dragonfly

package mdns

// joinsByAddr is true: x/net (v0.26.0: ipv4/sys_bsd.go, sys_dragonfly.go) joins the
// group with IP_ADD_MEMBERSHIP, by the interface's first IPv4 address (the one
// net.Interface.Addrs lists first, link-local ones included; ssoTypeIPMreq), and
// selects the outgoing interface by address too, so an interface whose first
// address changes must be joined again. (Linux, macOS and FreeBSD join by interface
// index: sock_linux.go, sock_join_index.go; Windows is like these: sock_windows.go.)
const joinsByAddr = true
