//go:build !(darwin && cgo)

package main

// noEndpointsAdvice is what browse suggests when it found nothing. These builds
// browse with internal/mdns, which opens its own multicast socket, so what can
// silence it is a firewall that drops mDNS (UDP port 5353) for emmterm, or a
// machine on another network. The build tag is the complement of the one on
// internal/discover/discover_darwin.go.
const noEndpointsAdvice = "check that this machine is on their network and that no firewall blocks mDNS (UDP port 5353) for emmterm"
