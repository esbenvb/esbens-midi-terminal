//go:build darwin && cgo

package main

import (
	"strings"
	"testing"
	"time"
)

// On macOS the endpoints come from the system's DNS-SD, so a firewall rule for
// emmterm and UDP port 5353 are beside the point; the Local Network permission
// is what can silence it.
func TestNoEndpointsAdviceOnMacOSPointsAtLocalNetwork(t *testing.T) {
	line := noEndpointsLine(3 * time.Second)
	for _, want := range []string{"Local Network", "Privacy & Security"} {
		if !strings.Contains(line, want) {
			t.Errorf("%q does not mention %q", line, want)
		}
	}
	for _, bad := range []string{"firewall", "5353"} {
		if strings.Contains(line, bad) {
			t.Errorf("%q mentions %q, which does not apply to the system DNS-SD", line, bad)
		}
	}
}
