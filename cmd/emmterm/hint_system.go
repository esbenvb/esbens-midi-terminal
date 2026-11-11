//go:build darwin && cgo

package main

// noEndpointsAdvice is what browse suggests when it found nothing. This build
// asks the system's DNS-SD (mDNSResponder) for endpoints and opens no mDNS socket
// of its own, so a firewall rule for emmterm is beside the point; what can
// silence it is that the machine is on another network, or that macOS has not
// allowed the program to use the local network (Privacy & Security > Local
// Network, per terminal or app). The build tag is that of
// internal/discover/discover_darwin.go; hint_other.go covers the rest.
const noEndpointsAdvice = "check that this machine is on their network, and that System Settings > Privacy & Security > " +
	"Local Network allows the terminal or app you run emmterm from"
