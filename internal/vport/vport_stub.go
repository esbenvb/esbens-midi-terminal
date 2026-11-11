//go:build !(darwin && cgo) && !(linux && (amd64 || arm64)) && !(windows && amd64)

package vport

import (
	"fmt"
	"runtime"
)

// unsupported explains why this build has no virtual-port backend.
func unsupported() error {
	hint := ""
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "windows/arm64":
		// teVirtualMIDI, the driver the Windows x64 backend uses, has no ARM64 build.
		// The only route on ARM64 is Windows MIDI Services' virtual-device API.
		hint = " (the teVirtualMIDI driver has no ARM64 build; a Windows MIDI Services backend is not implemented yet)"
	case "linux/arm", "linux/386":
		hint = " (the ALSA sequencer backend supports 64-bit Linux only)"
	case "darwin/arm64", "darwin/amd64":
		hint = " (build with cgo enabled: the macOS backend is CoreMIDI)"
	}
	return fmt.Errorf("%w on %s/%s%s", ErrUnsupported, runtime.GOOS, runtime.GOARCH, hint)
}

// NewBackend is not implemented for this platform.
func NewBackend(clientName string) (Backend, error) { return nil, unsupported() }

// ListEndpoints is not implemented for this platform.
func ListEndpoints() ([]Endpoint, error) { return nil, unsupported() }
