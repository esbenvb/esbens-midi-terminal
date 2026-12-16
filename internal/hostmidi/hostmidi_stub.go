//go:build !(darwin && cgo) && !(linux && (amd64 || arm64)) && !(windows && amd64)

package hostmidi

import (
	"fmt"
	"runtime"
)

// New is not implemented for this platform.
func New(clientName string) (System, error) {
	return nil, fmt.Errorf("%w (%s/%s): the USB ports of the router can be bridged on macOS, 64-bit Linux and Windows x64 only", ErrUnsupported, runtime.GOOS, runtime.GOARCH)
}
