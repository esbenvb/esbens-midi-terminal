//go:build !(darwin && cgo)

package discover

import "log/slog"

// New is not implemented on this platform yet.
func New(log *slog.Logger) (Discoverer, error) { return nil, ErrUnsupported }
