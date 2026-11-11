//go:build !(darwin && cgo)

package main

import (
	"strings"
	"testing"
	"time"
)

// These builds browse with their own mDNS socket, which a firewall can block.
func TestNoEndpointsAdvicePointsAtTheFirewall(t *testing.T) {
	line := noEndpointsLine(3 * time.Second)
	for _, want := range []string{"firewall", "5353"} {
		if !strings.Contains(line, want) {
			t.Errorf("%q does not mention %q", line, want)
		}
	}
}
