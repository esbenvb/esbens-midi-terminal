//go:build darwin || freebsd

package mdns

// joinsByAddr is false: x/net (v0.26.0: ipv4/sys_darwin.go, sys_freebsd.go) joins
// the group with MCAST_JOIN_GROUP, by interface index, and sets IP_MULTICAST_IF
// with an ip_mreqn, also by index, so which address an interface lists first
// matters to nobody. (Windows and NetBSD, OpenBSD and DragonFly BSD use
// IP_ADD_MEMBERSHIP, by address: sock_join_addr.go.)
const joinsByAddr = false
